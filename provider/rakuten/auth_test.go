package rakuten

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/saucesteals/shop"
)

// verifyDPoPRequest parses and cryptographically verifies the DPoP header on r,
// returning the verified Ed25519 public key and parsed claims.
func verifyDPoPRequest(t *testing.T, r *http.Request) (ed25519.PublicKey, dpopClaims) {
	t.Helper()

	proof := r.Header.Get("DPoP")
	if proof == "" {
		t.Fatalf("missing DPoP header on %s %s", r.Method, r.URL.Path)
	}
	parts := strings.Split(proof, ".")
	if len(parts) != 3 {
		t.Fatalf("invalid DPoP JWT parts: %d", len(parts))
	}

	hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatalf("decode DPoP header: %v", err)
	}
	var hdr dpopHeader
	if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
		t.Fatalf("unmarshal DPoP header: %v", err)
	}
	if hdr.Typ != "dpop+jwt" || hdr.Alg != "EdDSA" || hdr.JWK.Kty != "OKP" || hdr.JWK.Crv != "Ed25519" {
		t.Fatalf("unexpected DPoP header: %+v", hdr)
	}

	pubBytes, err := base64.RawURLEncoding.DecodeString(hdr.JWK.X)
	if err != nil || len(pubBytes) != ed25519.PublicKeySize {
		t.Fatalf("invalid DPoP JWK x: len=%d err=%v", len(pubBytes), err)
	}
	pub := ed25519.PublicKey(pubBytes)

	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		t.Fatalf("decode DPoP signature: %v", err)
	}
	if !ed25519.Verify(pub, []byte(parts[0]+"."+parts[1]), sig) {
		t.Fatalf("DPoP signature verification failed")
	}

	claimBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatalf("decode DPoP claims: %v", err)
	}
	var claims dpopClaims
	if err := json.Unmarshal(claimBytes, &claims); err != nil {
		t.Fatalf("unmarshal DPoP claims: %v", err)
	}
	if claims.HTM != r.Method {
		t.Fatalf("DPoP htm = %q, want %q", claims.HTM, r.Method)
	}

	return pub, claims
}

func makeFakeIDToken(t *testing.T, claims map[string]any) string {
	t.Helper()
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	pay, err := json.Marshal(claims)
	if err != nil {
		t.Fatalf("marshal id_token claims: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(hdr) + "." +
		base64.RawURLEncoding.EncodeToString(pay) + ".sig"
}

func TestLoginFullLifecycle(t *testing.T) {
	configDir := t.TempDir()
	ctx := context.Background()

	var (
		mu             sync.Mutex
		codeChallenge  string
		expectedNonce  = "nonce-1"
		expectedRT     string
		tokenCallCount int
		cookieCalls    []string
	)

	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sso/token" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("User-Agent") != idSDKUserAgent {
			t.Errorf("User-Agent = %q, want %q", r.Header.Get("User-Agent"), idSDKUserAgent)
		}
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}

		pub, claims := verifyDPoPRequest(t, r)

		mu.Lock()
		defer mu.Unlock()
		tokenCallCount++

		grantType := r.Form.Get("grant_type")
		switch grantType {
		case grantTypeAuthCode:
			// Verify r10_cepk matches the DPoP JWK public key.
			if got := r.Form.Get("r10_cepk"); got != publicKeyExchangeFormat(pub) {
				t.Errorf("r10_cepk = %q, want %q", got, publicKeyExchangeFormat(pub))
			}
			// Verify PKCE verifier matches challenge from authorize URL.
			if got := pkceChallenge(r.Form.Get("code_verifier")); got != codeChallenge {
				t.Errorf("pkceChallenge(verifier) = %q, want %q", got, codeChallenge)
			}
			if r.Form.Get("client_id") != clientID {
				t.Errorf("client_id = %q, want %q", r.Form.Get("client_id"), clientID)
			}
			if r.Form.Get("redirect_uri") != redirectURI {
				t.Errorf("redirect_uri = %q, want %q", r.Form.Get("redirect_uri"), redirectURI)
			}
			if r.Form.Get("code") != "auth-code-123" {
				t.Errorf("code = %q, want auth-code-123", r.Form.Get("code"))
			}

			// First call has no nonce -> simulate HTTP 400 use_dpop_nonce challenge.
			if claims.Nonce == "" {
				w.Header().Set("DPoP-Nonce", expectedNonce)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error":"use_dpop_nonce","error_description":"DPoP nonce required"}`))
				return
			}
			if claims.Nonce != expectedNonce {
				t.Errorf("DPoP nonce = %q, want %q", claims.Nonce, expectedNonce)
			}

			expectedNonce = "nonce-2"
			expectedRT = "rt-1"
			w.Header().Set("DPoP-Nonce", expectedNonce)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(tokenResponse{
				AccessToken:  "at-1",
				RefreshToken: expectedRT,
				IDToken: makeFakeIDToken(t, map[string]any{
					"sub":   "user-sub-42",
					"email": "taro@example.jp",
					"name":  "Taro Rakuten",
				}),
				ExpiresIn: 300,
			})

		case grantTypeTokenExchange:
			if claims.Nonce != expectedNonce {
				t.Errorf("token-exchange DPoP nonce = %q, want %q", claims.Nonce, expectedNonce)
			}
			if r.Form.Get("subject_token_type") != tokenTypeRefreshToken {
				t.Errorf("subject_token_type = %q", r.Form.Get("subject_token_type"))
			}
			if r.Form.Get("subject_token") != expectedRT {
				t.Errorf("subject_token = %q, want %q", r.Form.Get("subject_token"), expectedRT)
			}
			reqType := r.Form.Get("requested_token_type")
			cookieCalls = append(cookieCalls, reqType)

			idx := len(cookieCalls) + 1
			expectedRT = fmt.Sprintf("rt-%d", idx)
			expectedNonce = fmt.Sprintf("nonce-%d", idx+1)
			w.Header().Set("DPoP-Nonce", expectedNonce)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(tokenResponse{
				AccessToken:  "cookie-" + reqType,
				RefreshToken: expectedRT,
				ExpiresIn:    86400,
			})

		default:
			t.Errorf("unexpected grant_type %q", grantType)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer authServer.Close()

	s, err := New(configDir, authServer.Client())
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	s.endpoints.authBaseURL = authServer.URL

	// 1. Start challenge.
	res1, err := s.Login(ctx, nil)
	if err != nil {
		t.Fatalf("Login(nil) start error: %v", err)
	}
	if res1.Authenticated || res1.Challenge == nil {
		t.Fatalf("Login(nil) = %+v, want unauthenticated challenge", res1)
	}

	parsedAuthURL, err := url.Parse(res1.Challenge.URL)
	if err != nil {
		t.Fatalf("parse challenge URL: %v", err)
	}
	q := parsedAuthURL.Query()
	if q.Get("client_id") != clientID {
		t.Errorf("authorize client_id = %q, want %q", q.Get("client_id"), clientID)
	}
	if q.Get("r10_client_profile") != riamProfile {
		t.Errorf("authorize r10_client_profile = %q, want %q", q.Get("r10_client_profile"), riamProfile)
	}
	if q.Get("resource") != riamResource {
		t.Errorf("authorize resource = %q, want %q", q.Get("resource"), riamResource)
	}
	if q.Get("scope") != riamScope {
		t.Errorf("authorize scope = %q, want %q", q.Get("scope"), riamScope)
	}
	if q.Get("code_challenge_method") != "S256" {
		t.Errorf("authorize code_challenge_method = %q, want S256", q.Get("code_challenge_method"))
	}
	if q.Get("redirect_uri") != redirectURI {
		t.Errorf("authorize redirect_uri = %q, want %q", q.Get("redirect_uri"), redirectURI)
	}
	if q.Get("response_type") != "code" {
		t.Errorf("authorize response_type = %q, want code", q.Get("response_type"))
	}
	oauthState := q.Get("state")
	codeChallenge = q.Get("code_challenge")
	if oauthState == "" || codeChallenge == "" {
		t.Fatalf("authorize URL missing state or code_challenge: %s", res1.Challenge.URL)
	}

	// 2. Re-calling Login(nil) while pending returns the exact same challenge.
	res2, err := s.Login(ctx, nil)
	if err != nil {
		t.Fatalf("Login(nil) pending error: %v", err)
	}
	if res2.Authenticated || res2.Challenge == nil || res2.Challenge.URL != res1.Challenge.URL || res2.Challenge.ExpiresAt != res1.Challenge.ExpiresAt {
		t.Fatalf("pending challenge changed: got %+v, want %+v", res2.Challenge, res1.Challenge)
	}

	// 3. Unknown credential key rejected with ErrInvalidInput.
	if _, err := s.Login(ctx, map[string]string{"password": "nope"}); err == nil {
		t.Fatalf("expected error for unknown credential key")
	} else if se, ok := err.(*shop.Error); !ok || se.Code != shop.ErrInvalidInput {
		t.Fatalf("unknown key error = %v, want ErrInvalidInput", err)
	}

	// 4. State mismatch rejected with ErrAuthFailed.
	badCallback := redirectURI + "?state=wrong-state&code=auth-code-123"
	if _, err := s.Login(ctx, map[string]string{"callback": badCallback}); err == nil {
		t.Fatalf("expected error for state mismatch")
	} else if se, ok := err.(*shop.Error); !ok || se.Code != shop.ErrAuthFailed {
		t.Fatalf("state mismatch error = %v, want ErrAuthFailed", err)
	}

	// 5. Complete login with valid callback URL (triggers use_dpop_nonce retry + Rz/Ra/Rb mint).
	goodCallback := redirectURI + "?state=" + url.QueryEscape(oauthState) + "&code=auth-code-123"
	res3, err := s.Login(ctx, map[string]string{"callback": goodCallback})
	if err != nil {
		t.Fatalf("Login(callback) error: %v", err)
	}
	if !res3.Authenticated || res3.Account == nil {
		t.Fatalf("Login(callback) = %+v, want authenticated account", res3)
	}
	if res3.Account.AccountID != "user-sub-42" || res3.Account.Email != "taro@example.jp" || res3.Account.AccountName != "Taro Rakuten" {
		t.Fatalf("unexpected AccountInfo: %+v", res3.Account)
	}

	// Verify 5 token calls: 1 failed (use_dpop_nonce) + 1 succeeded code exchange + 3 cookie exchanges.
	mu.Lock()
	gotCalls := tokenCallCount
	gotCookieCalls := append([]string(nil), cookieCalls...)
	mu.Unlock()
	if gotCalls != 5 {
		t.Fatalf("tokenCallCount = %d, want 5", gotCalls)
	}
	if strings.Join(gotCookieCalls, ",") != strings.Join([]string{cookieTokenTypeRz, cookieTokenTypeRa, cookieTokenTypeRb}, ",") {
		t.Fatalf("cookie mint order = %v, want [Rz, Ra, Rb]", gotCookieCalls)
	}

	// Verify auth file persisted with 0600 permissions and rotated refresh token + nonce + cookies.
	authFile := filepath.Join(configDir, "auth", "rakuten.co.jp.json")
	fi, err := os.Stat(authFile)
	if err != nil {
		t.Fatalf("stat auth file: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("auth file mode = %o, want 0600", fi.Mode().Perm())
	}
	rawAuth, err := os.ReadFile(authFile)
	if err != nil {
		t.Fatalf("read auth file: %v", err)
	}
	var persisted authState
	if err := json.Unmarshal(rawAuth, &persisted); err != nil {
		t.Fatalf("unmarshal persisted auth: %v", err)
	}
	if persisted.RefreshToken != "rt-4" {
		t.Errorf("persisted RefreshToken = %q, want rt-4", persisted.RefreshToken)
	}
	if persisted.DPoPNonce != "nonce-5" {
		t.Errorf("persisted DPoPNonce = %q, want nonce-5", persisted.DPoPNonce)
	}
	if persisted.RzCookie != "cookie-"+cookieTokenTypeRz || persisted.RaCookie != "cookie-"+cookieTokenTypeRa || persisted.RbCookie != "cookie-"+cookieTokenTypeRb {
		t.Errorf("unexpected persisted cookies: Rz=%q Ra=%q Rb=%q", persisted.RzCookie, persisted.RaCookie, persisted.RbCookie)
	}

	// 6. Idempotent Login(nil) when already authenticated does not call auth server again.
	res4, err := s.Login(ctx, nil)
	if err != nil {
		t.Fatalf("idempotent Login(nil) error: %v", err)
	}
	if !res4.Authenticated || res4.Account == nil || res4.Account.AccountID != "user-sub-42" {
		t.Fatalf("idempotent Login(nil) = %+v", res4)
	}
	mu.Lock()
	if tokenCallCount != 5 {
		t.Errorf("idempotent Login(nil) made unexpected network call: count=%d", tokenCallCount)
	}
	mu.Unlock()
}

func TestWhoAmIRefresh401RetryAndLogout(t *testing.T) {
	configDir := t.TempDir()
	ctx := context.Background()

	seed, _, err := generateKeyPair()
	if err != nil {
		t.Fatalf("generateKeyPair: %v", err)
	}

	var (
		mu            sync.Mutex
		refreshCount  int
		bffCalls      int
		revokedToken  string
		activeToken   = "at-fresh"
		lastBFFBearer string
	)

	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		switch r.URL.Path {
		case "/sso/token":
			verifyDPoPRequest(t, r)
			if r.Form.Get("grant_type") != grantTypeRefreshToken {
				t.Errorf("grant_type = %q, want refresh_token", r.Form.Get("grant_type"))
			}
			if r.Form.Get("resource") != "" || r.Form.Get("scope") != "" {
				t.Errorf("refresh_token must not send resource=%q or scope=%q", r.Form.Get("resource"), r.Form.Get("scope"))
			}

			mu.Lock()
			refreshCount++
			n := refreshCount
			activeToken = fmt.Sprintf("at-refreshed-%d", n)
			newRT := fmt.Sprintf("rt-refreshed-%d", n)
			mu.Unlock()

			w.Header().Set("DPoP-Nonce", fmt.Sprintf("nonce-r-%d", n))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(tokenResponse{
				AccessToken:  activeToken,
				RefreshToken: newRT,
				ExpiresIn:    600,
			})

		case "/sso/revoke":
			mu.Lock()
			revokedToken = r.Form.Get("token")
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		default:
			http.NotFound(w, r)
		}
	}))
	defer authServer.Close()

	bffServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mobile-bff/memberpointinfo/get/v4/" {
			http.NotFound(w, r)
			return
		}

		mu.Lock()
		bffCalls++
		callNum := bffCalls
		lastBFFBearer = r.Header.Get("Authorization")
		mu.Unlock()

		// Simulate 401 on the 2nd BFF call (tests force-refresh & retry-once flow).
		if callNum == 2 {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMultiStatus)
		if callNum == 1 {
			_, _ = w.Write([]byte(`{
				"status": "partial",
				"body": {
					"memberPointInfo": {
						"data": {
							"basicInfo": {"lastName": "Yamada", "firstName": "Hanako", "nickName": "hana"},
							"pointInfo": {"totalPoint": 1234}
						}
					}
				}
			}`))
			return
		}

		// Return nickName fallback when lastName/firstName are empty.
		_, _ = w.Write([]byte(`{
			"status": "partial",
			"body": {
				"memberPointInfo": {
					"data": {
						"basicInfo": {"nickName": "rakuten-nick"},
						"pointInfo": {"totalPoint": 5678}
					}
				}
			}
		}`))
	}))
	defer bffServer.Close()

	s, err := New(configDir, authServer.Client())
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	s.endpoints.authBaseURL = authServer.URL
	s.endpoints.authedBFFBaseURL = bffServer.URL + "/mobile-bff/"

	// Unauthenticated WhoAmI returns ErrAuthRequired.
	if _, err := s.WhoAmI(ctx); !shop.IsAuthRequired(err) {
		t.Fatalf("unauthenticated WhoAmI error = %v, want ErrAuthRequired", err)
	}

	// Seed an authenticated state with an EXPIRED access token.
	rzExp := time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339)
	initial := &authState{
		State:             stateAuthenticated,
		KeySeed:           base64.RawURLEncoding.EncodeToString(seed),
		RefreshToken:      "rt-initial",
		DPoPNonce:         "nonce-0",
		AccessToken:       "at-expired",
		AccessTokenExpiry: time.Now().Add(-5 * time.Minute).UTC().Format(time.RFC3339),
		IDTokenSub:        "sub-99",
		Email:             "hanako@example.jp",
		RzCookie:          "rz-val",
		RzExpiry:          rzExp,
	}
	s.mu.Lock()
	if err := s.saveAuthLocked(initial); err != nil {
		s.mu.Unlock()
		t.Fatalf("saveAuthLocked: %v", err)
	}
	s.mu.Unlock()

	// 1st WhoAmI: expired access token triggers automatic refresh, then succeeds on 207 Multi-Status.
	info1, err := s.WhoAmI(ctx)
	if err != nil {
		t.Fatalf("WhoAmI #1 error: %v", err)
	}
	if !info1.Authenticated || info1.AccountID != "sub-99" || info1.Email != "hanako@example.jp" || info1.AccountName != "Yamada Hanako" || info1.ExpiresAt != rzExp {
		t.Fatalf("WhoAmI #1 = %+v, unexpected", info1)
	}

	mu.Lock()
	if refreshCount != 1 {
		t.Errorf("after WhoAmI #1 refreshCount = %d, want 1", refreshCount)
	}
	if lastBFFBearer != "Bearer at-refreshed-1" {
		t.Errorf("WhoAmI #1 bearer = %q, want Bearer at-refreshed-1", lastBFFBearer)
	}
	mu.Unlock()

	// 2nd WhoAmI: cached token is not expired, BFF returns 401 -> forces refresh -> retries once and succeeds!
	info2, err := s.WhoAmI(ctx)
	if err != nil {
		t.Fatalf("WhoAmI #2 error: %v", err)
	}
	if info2.AccountName != "rakuten-nick" {
		t.Fatalf("WhoAmI #2 AccountName = %q, want rakuten-nick (nickname fallback)", info2.AccountName)
	}

	mu.Lock()
	if refreshCount != 2 {
		t.Errorf("after WhoAmI #2 refreshCount = %d, want 2", refreshCount)
	}
	if bffCalls != 3 {
		t.Errorf("after WhoAmI #2 bffCalls = %d, want 3 (1 + 401 + retry)", bffCalls)
	}
	if lastBFFBearer != "Bearer at-refreshed-2" {
		t.Errorf("WhoAmI #2 retry bearer = %q, want Bearer at-refreshed-2", lastBFFBearer)
	}
	mu.Unlock()

	// Logout revokes latest refresh token, removes auth file, and clears in-memory state.
	if err := s.Logout(ctx); err != nil {
		t.Fatalf("Logout() error: %v", err)
	}
	mu.Lock()
	if revokedToken != "rt-refreshed-2" {
		t.Errorf("revoked token = %q, want rt-refreshed-2", revokedToken)
	}
	mu.Unlock()

	if _, err := os.Stat(filepath.Join(configDir, "auth", "rakuten.co.jp.json")); !os.IsNotExist(err) {
		t.Fatalf("auth file still exists after Logout: err=%v", err)
	}
	if _, err := s.WhoAmI(ctx); !shop.IsAuthRequired(err) {
		t.Fatalf("WhoAmI after Logout error = %v, want ErrAuthRequired", err)
	}
}

func TestEnsureCookiesRefreshesExpiredAndRotates(t *testing.T) {
	configDir := t.TempDir()
	ctx := context.Background()

	seed, _, err := generateKeyPair()
	if err != nil {
		t.Fatalf("generateKeyPair: %v", err)
	}

	var (
		mu      sync.Mutex
		curRT   = "rt-0"
		exchSeq int
		minted  []string
	)
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		verifyDPoPRequest(t, r)

		mu.Lock()
		defer mu.Unlock()
		if got := r.Form.Get("subject_token"); got != curRT {
			t.Errorf("subject_token = %q, want %q", got, curRT)
		}
		exchSeq++
		curRT = fmt.Sprintf("rt-%d", exchSeq)
		reqType := r.Form.Get("requested_token_type")
		minted = append(minted, reqType)

		w.Header().Set("DPoP-Nonce", fmt.Sprintf("nonce-%d", exchSeq))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tokenResponse{
			AccessToken:  fmt.Sprintf("val-%d", exchSeq),
			RefreshToken: curRT,
			ExpiresIn:    3600,
		})
	}))
	defer authServer.Close()

	s, err := New(configDir, authServer.Client())
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	s.endpoints.authBaseURL = authServer.URL

	s.mu.Lock()
	err = s.saveAuthLocked(&authState{
		State:        stateAuthenticated,
		KeySeed:      base64.RawURLEncoding.EncodeToString(seed),
		RefreshToken: "rt-0",
		RzCookie:     "existing-rz",
		RzExpiry:     time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
		// Ra expired, Rb missing -> only Ra and Rb should be minted.
		RaCookie: "expired-ra",
		RaExpiry: time.Now().Add(-1 * time.Minute).UTC().Format(time.RFC3339),
	})
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("saveAuthLocked: %v", err)
	}

	rz, ra, rb, err := s.ensureCookies(ctx, false)
	if err != nil {
		t.Fatalf("ensureCookies() error: %v", err)
	}
	if rz != "existing-rz" || ra != "val-1" || rb != "val-2" {
		t.Fatalf("cookies = (%q, %q, %q), want (existing-rz, val-1, val-2)", rz, ra, rb)
	}

	mu.Lock()
	defer mu.Unlock()
	if strings.Join(minted, ",") != cookieTokenTypeRa+","+cookieTokenTypeRb {
		t.Fatalf("minted = %v, want [Ra, Rb]", minted)
	}
}

func TestConcurrentEnsureAccessToken(t *testing.T) {
	configDir := t.TempDir()
	ctx := context.Background()

	seed, _, err := generateKeyPair()
	if err != nil {
		t.Fatalf("generateKeyPair: %v", err)
	}

	var refreshCalls atomic.Int32
	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		verifyDPoPRequest(t, r)
		n := refreshCalls.Add(1)
		time.Sleep(15 * time.Millisecond)

		w.Header().Set("DPoP-Nonce", fmt.Sprintf("nonce-c-%d", n))
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tokenResponse{
			AccessToken:  fmt.Sprintf("concurrent-token-%d", n),
			RefreshToken: fmt.Sprintf("concurrent-rt-%d", n),
			ExpiresIn:    600,
		})
	}))
	defer authServer.Close()

	s, err := New(configDir, authServer.Client())
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	s.endpoints.authBaseURL = authServer.URL

	s.mu.Lock()
	err = s.saveAuthLocked(&authState{
		State:             stateAuthenticated,
		KeySeed:           base64.RawURLEncoding.EncodeToString(seed),
		RefreshToken:      "rt-concurrent-0",
		AccessToken:       "at-stale",
		AccessTokenExpiry: time.Now().Add(-10 * time.Second).UTC().Format(time.RFC3339),
	})
	s.mu.Unlock()
	if err != nil {
		t.Fatalf("saveAuthLocked: %v", err)
	}

	const workers = 16
	var wg sync.WaitGroup
	tokens := make([]string, workers)
	errs := make([]error, workers)

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tokens[idx], errs[idx] = s.ensureAccessToken(ctx, "")
		}(i)
	}
	wg.Wait()

	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("refreshCalls = %d, want exactly 1 (single-flight under tokenSem)", got)
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Errorf("worker %d error: %v", i, errs[i])
		}
		if tokens[i] != "concurrent-token-1" {
			t.Errorf("worker %d token = %q, want concurrent-token-1", i, tokens[i])
		}
	}

	// Simulate N concurrent goroutines all failing with the same rejected token:
	// only ONE refresh rotation must execute.
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			tokens[idx], errs[idx] = s.ensureAccessToken(ctx, "concurrent-token-1")
		}(i)
	}
	wg.Wait()

	if got := refreshCalls.Load(); got != 2 {
		t.Fatalf("refreshCalls after concurrent 401 retry = %d, want exactly 2", got)
	}
	for i := 0; i < workers; i++ {
		if errs[i] != nil {
			t.Errorf("retry worker %d error: %v", i, errs[i])
		}
		if tokens[i] != "concurrent-token-2" {
			t.Errorf("retry worker %d token = %q, want concurrent-token-2", i, tokens[i])
		}
	}
}

func TestLoginRawCodeAndCookieMintFailurePreservesRefreshToken(t *testing.T) {
	configDir := t.TempDir()
	ctx := context.Background()

	authServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		verifyDPoPRequest(t, r)

		switch r.Form.Get("grant_type") {
		case grantTypeAuthCode:
			w.Header().Set("DPoP-Nonce", "nonce-after-code")
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(tokenResponse{
				AccessToken:  "at-code",
				RefreshToken: "rt-preserved",
				ExpiresIn:    300,
			})
		case grantTypeTokenExchange:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"server_error"}`))
		}
	}))
	defer authServer.Close()

	s, err := New(configDir, authServer.Client())
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	s.endpoints.authBaseURL = authServer.URL

	chRes, err := s.Login(ctx, nil)
	if err != nil {
		t.Fatalf("Login(nil) error: %v", err)
	}
	parsed, _ := url.Parse(chRes.Challenge.URL)
	oauthState := parsed.Query().Get("state")

	res, err := s.Login(ctx, map[string]string{
		"code":  "raw-code-999",
		"state": oauthState,
	})
	if err != nil {
		t.Fatalf("Login(code) error: %v", err)
	}
	if !res.Authenticated {
		t.Fatalf("expected Authenticated=true even when best-effort cookie minting fails")
	}

	rawAuth, err := os.ReadFile(filepath.Join(configDir, "auth", "rakuten.co.jp.json"))
	if err != nil {
		t.Fatalf("read auth file: %v", err)
	}
	var persisted authState
	if err := json.Unmarshal(rawAuth, &persisted); err != nil {
		t.Fatalf("unmarshal auth: %v", err)
	}
	if persisted.RefreshToken != "rt-preserved" || persisted.DPoPNonce != "nonce-after-code" {
		t.Fatalf("persisted state lost refresh token or nonce: %+v", persisted)
	}
}
