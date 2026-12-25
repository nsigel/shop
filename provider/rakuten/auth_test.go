package rakuten

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/saucesteals/shop"
)

var uuidV4Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type mockAuthEnv struct {
	t         *testing.T
	srv       *httptest.Server
	store     *Store
	configDir string

	mu                                                         sync.Mutex
	now                                                        time.Time
	expectedChallenge, expectedCode, expectedNonce, expectedRT string
	requireNonceOnce, nonceChallenged, failCookieMint          bool
	tokenCalls, refreshCalls, bffCalls, revokeStatus           int
	refreshDelay                                               time.Duration
	cookieMintOrder                                            []string
	revokedToken, lastBFFBearer, rejectBearer                  string
	rejectOnce                                                 bool
	memberBasic                                                map[string]any
}

func newMockAuthEnv(t *testing.T) *mockAuthEnv {
	t.Helper()
	e := &mockAuthEnv{
		t: t, configDir: t.TempDir(), now: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
		expectedCode: "auth-code-123", expectedNonce: "nonce-1", revokeStatus: http.StatusOK,
		memberBasic: map[string]any{"lastName": "Yamada", "firstName": "Hanako", "nickName": "hana"},
	}
	e.srv = httptest.NewServer(http.HandlerFunc(e.serveHTTP))
	t.Cleanup(e.srv.Close)

	s, err := New(e.configDir, e.srv.Client())
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	s.endpoints.authBaseURL = e.srv.URL
	s.endpoints.authedBFFBaseURL = e.srv.URL + "/mobile-bff/"
	s.now = func() time.Time {
		e.mu.Lock()
		defer e.mu.Unlock()
		return e.now
	}
	e.store = s
	return e
}

func (e *mockAuthEnv) authFile() string {
	return filepath.Join(e.configDir, "auth", "rakuten.co.jp.json")
}

func (e *mockAuthEnv) readPersistedAuth() authState {
	e.t.Helper()
	raw, err := os.ReadFile(e.authFile())
	var st authState
	if err != nil || json.Unmarshal(raw, &st) != nil {
		e.t.Fatalf("read/unmarshal auth file: %v", err)
	}
	return st
}

func (e *mockAuthEnv) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/sso/token":
		e.handleToken(w, r)
	case "/sso/revoke":
		_ = r.ParseForm()
		e.mu.Lock()
		e.revokedToken = r.Form.Get("token")
		status := e.revokeStatus
		e.mu.Unlock()
		w.WriteHeader(status)
	case "/mobile-bff/memberpointinfo/get/v4/":
		authHdr := r.Header.Get("Authorization")
		e.mu.Lock()
		e.bffCalls++
		e.lastBFFBearer = authHdr
		reject := e.rejectBearer != "" && authHdr == "Bearer "+e.rejectBearer
		if reject && e.rejectOnce {
			e.rejectBearer, e.rejectOnce = "", false
		}
		basic := e.memberBasic
		e.mu.Unlock()
		if reject {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_token"}`))
			return
		}
		payload, _ := json.Marshal(map[string]any{"memberPointInfo": map[string]any{"data": map[string]any{"basicInfo": basic}}})
		writeBFF(w, http.StatusMultiStatus, "partial", string(payload))
	default:
		http.NotFound(w, r)
	}
}

func (e *mockAuthEnv) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("User-Agent") != idSDKUserAgent {
		e.t.Errorf("User-Agent = %q, want %q", r.Header.Get("User-Agent"), idSDKUserAgent)
	}
	_ = r.ParseForm()
	pub, claims := verifyDPoPWire(e.t, r, e.srv.URL+"/sso/token")

	e.mu.Lock()
	e.tokenCalls++
	switch r.Form.Get("grant_type") {
	case grantTypeAuthCode:
		rawCEPK, err := base64.RawURLEncoding.DecodeString(r.Form.Get("r10_cepk"))
		if err != nil || len(rawCEPK) != 35 || string(rawCEPK[:3]) != "1a\x00" || string(rawCEPK[3:]) != string(pub) {
			e.t.Errorf("invalid r10_cepk %q for DPoP pubkey", r.Form.Get("r10_cepk"))
		}
		if e.expectedChallenge != "" {
			sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
			if got := base64.RawURLEncoding.EncodeToString(sum[:]); got != e.expectedChallenge {
				e.t.Errorf("PKCE mismatch: got %q, want %q", got, e.expectedChallenge)
			}
		}
		if r.Form.Get("client_id") != clientID || r.Form.Get("redirect_uri") != redirectURI || r.Form.Get("code") != e.expectedCode {
			e.t.Errorf("unexpected auth_code form: %v", r.Form)
		}
		if e.requireNonceOnce && !e.nonceChallenged {
			e.nonceChallenged = true
			nonce := e.expectedNonce
			e.mu.Unlock()
			writeTokenJSON(w, http.StatusBadRequest, nonce, map[string]string{"error": "use_dpop_nonce"})
			return
		}
		if e.requireNonceOnce && claims.Nonce != e.expectedNonce {
			e.t.Errorf("DPoP nonce = %q, want %q", claims.Nonce, e.expectedNonce)
		}
		e.expectedNonce, e.expectedRT = "nonce-2", "rt-1"
		e.mu.Unlock()
		writeTokenJSON(w, http.StatusOK, "nonce-2", tokenResponse{
			AccessToken: "at-1", RefreshToken: "rt-1", ExpiresIn: 300,
			IDToken: makeFakeIDToken(map[string]any{"sub": "user-sub-42", "email": "taro@example.jp", "name": "Taro Rakuten"}),
		})

	case grantTypeTokenExchange:
		if e.failCookieMint {
			e.mu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if claims.Nonce != e.expectedNonce || r.Form.Get("subject_token_type") != tokenTypeRefreshToken || r.Form.Get("subject_token") != e.expectedRT {
			e.t.Errorf("token-exchange mismatch: nonce=%q/%q rt=%q/%q", claims.Nonce, e.expectedNonce, r.Form.Get("subject_token"), e.expectedRT)
		}
		reqType := r.Form.Get("requested_token_type")
		e.cookieMintOrder = append(e.cookieMintOrder, reqType)
		idx := len(e.cookieMintOrder) + 1
		e.expectedRT, e.expectedNonce = fmt.Sprintf("rt-%d", idx), fmt.Sprintf("nonce-%d", idx+1)
		nonce, rt := e.expectedNonce, e.expectedRT
		e.mu.Unlock()
		writeTokenJSON(w, http.StatusOK, nonce, tokenResponse{AccessToken: "cookie-" + reqType, RefreshToken: rt, ExpiresIn: 86400})

	case grantTypeRefreshToken:
		if r.Form.Get("resource") != "" || r.Form.Get("scope") != "" {
			e.t.Errorf("refresh_token sent forbidden resource/scope: %v", r.Form)
		}
		delay := e.refreshDelay
		e.refreshCalls++
		n := e.refreshCalls
		e.expectedRT, e.expectedNonce = fmt.Sprintf("rt-refreshed-%d", n), fmt.Sprintf("nonce-r-%d", n)
		nonce, rt := e.expectedNonce, e.expectedRT
		e.mu.Unlock()
		if delay > 0 {
			time.Sleep(delay)
		}
		writeTokenJSON(w, http.StatusOK, nonce, tokenResponse{AccessToken: fmt.Sprintf("at-refreshed-%d", n), RefreshToken: rt, ExpiresIn: 600})

	default:
		e.mu.Unlock()
		e.t.Errorf("unexpected grant_type %q", r.Form.Get("grant_type"))
		w.WriteHeader(http.StatusBadRequest)
	}
}

func (e *mockAuthEnv) login(ctx context.Context) {
	e.t.Helper()
	ch, err := e.store.Login(ctx, nil)
	if err != nil || ch.Challenge == nil {
		e.t.Fatalf("Login(nil) = (%+v, %v)", ch, err)
	}
	u, _ := url.Parse(ch.Challenge.URL)
	e.mu.Lock()
	e.expectedChallenge = u.Query().Get("code_challenge")
	code := e.expectedCode
	e.mu.Unlock()
	if _, err := e.store.Login(ctx, map[string]string{
		"callback": redirectURI + "?state=" + url.QueryEscape(u.Query().Get("state")) + "&code=" + url.QueryEscape(code),
	}); err != nil {
		e.t.Fatalf("Login(callback) error: %v", err)
	}
}

func writeTokenJSON(w http.ResponseWriter, status int, nonce string, body any) {
	w.Header().Set("DPoP-Nonce", nonce)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func verifyDPoPWire(t *testing.T, r *http.Request, wantHTU string) (ed25519.PublicKey, dpopClaims) {
	t.Helper()
	parts := strings.Split(r.Header.Get("DPoP"), ".")
	if len(parts) != 3 {
		t.Fatalf("invalid DPoP JWT: %q", r.Header.Get("DPoP"))
	}
	hdrBytes, _ := base64.RawURLEncoding.DecodeString(parts[0])
	claimBytes, _ := base64.RawURLEncoding.DecodeString(parts[1])
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	var hdr dpopHeader
	var claims dpopClaims
	var raw map[string]any
	if json.Unmarshal(hdrBytes, &hdr) != nil || json.Unmarshal(claimBytes, &claims) != nil || json.Unmarshal(claimBytes, &raw) != nil {
		t.Fatalf("malformed DPoP JWT")
	}
	pubBytes, err := base64.RawURLEncoding.DecodeString(hdr.JWK.X)
	if hdr.Typ != "dpop+jwt" || hdr.Alg != "EdDSA" || hdr.JWK.Kty != "OKP" || hdr.JWK.Crv != "Ed25519" ||
		err != nil || len(pubBytes) != ed25519.PublicKeySize || !ed25519.Verify(pubBytes, []byte(parts[0]+"."+parts[1]), sig) {
		t.Fatalf("invalid DPoP header/signature: %+v", hdr)
	}
	if _, hasATH := raw["ath"]; hasATH || claims.HTM != r.Method || claims.HTU != wantHTU || !uuidV4Re.MatchString(claims.JTI) {
		t.Fatalf("unexpected DPoP claims: %+v", claims)
	}
	return ed25519.PublicKey(pubBytes), claims
}

func makeFakeIDToken(claims map[string]any) string {
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	pay, _ := json.Marshal(claims)
	return base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(pay) + ".sig"
}

func TestLoginLifecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("PKCE challenge, nonce retry, RT rotation, 0600 persistence, and idempotency", func(t *testing.T) {
		env := newMockAuthEnv(t)
		env.requireNonceOnce = true

		res1, err := env.store.Login(ctx, nil)
		if err != nil || res1.Authenticated || res1.Challenge == nil {
			t.Fatalf("Login(nil) = (%+v, %v)", res1, err)
		}
		u, err := url.Parse(res1.Challenge.URL)
		if err != nil {
			t.Fatalf("parse challenge URL: %v", err)
		}
		q := u.Query()
		if q.Get("client_id") != clientID || q.Get("r10_client_profile") != riamProfile ||
			q.Get("resource") != riamResource || q.Get("scope") != riamScope ||
			q.Get("code_challenge_method") != "S256" || q.Get("redirect_uri") != redirectURI ||
			q.Get("response_type") != "code" || q.Get("state") == "" || q.Get("code_challenge") == "" {
			t.Fatalf("unexpected authorize query: %v", q)
		}
		env.expectedChallenge = q.Get("code_challenge")

		if res2, err := env.store.Login(ctx, nil); err != nil || res2.Challenge == nil ||
			res2.Challenge.URL != res1.Challenge.URL || res2.Challenge.ExpiresAt != res1.Challenge.ExpiresAt {
			t.Fatalf("pending challenge changed: got %+v, want %+v", res2, res1)
		}

		_, err = env.store.Login(ctx, map[string]string{"password": "nope"})
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
		_, err = env.store.Login(ctx, map[string]string{"callback": redirectURI + "?state=wrong&code=auth-code-123"})
		assertShopErrorCode(t, err, shop.ErrAuthFailed)

		cb := redirectURI + "?state=" + url.QueryEscape(q.Get("state")) + "&code=auth-code-123"
		res3, err := env.store.Login(ctx, map[string]string{"callback": cb})
		if err != nil || !res3.Authenticated || res3.Account == nil ||
			res3.Account.AccountID != "user-sub-42" || res3.Account.Email != "taro@example.jp" || res3.Account.AccountName != "Taro Rakuten" {
			t.Fatalf("Login(callback) = (%+v, %v)", res3, err)
		}
		if env.tokenCalls != 5 || strings.Join(env.cookieMintOrder, ",") != strings.Join([]string{cookieTokenTypeRz, cookieTokenTypeRa, cookieTokenTypeRb}, ",") {
			t.Fatalf("tokenCalls=%d cookies=%v", env.tokenCalls, env.cookieMintOrder)
		}

		fi, err := os.Stat(env.authFile())
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("auth file stat = (%v, %v), want 0600", fi, err)
		}
		if p := env.readPersistedAuth(); p.RefreshToken != "rt-4" || p.DPoPNonce != "nonce-5" ||
			p.RzCookie != "cookie-"+cookieTokenTypeRz || p.RaCookie != "cookie-"+cookieTokenTypeRa || p.RbCookie != "cookie-"+cookieTokenTypeRb {
			t.Fatalf("persisted auth = %+v", p)
		}
		if res4, err := env.store.Login(ctx, nil); err != nil || !res4.Authenticated || res4.Account.AccountID != "user-sub-42" || env.tokenCalls != 5 {
			t.Fatalf("idempotent Login(nil) = (%+v, %v) tokenCalls=%d", res4, err, env.tokenCalls)
		}
	})

	t.Run("raw code and cookie-mint failure still persists rotated refresh token", func(t *testing.T) {
		env := newMockAuthEnv(t)
		env.expectedCode, env.failCookieMint = "raw-code-999", true

		ch, err := env.store.Login(ctx, nil)
		if err != nil || ch.Challenge == nil {
			t.Fatalf("Login(nil) = (%+v, %v)", ch, err)
		}
		u, _ := url.Parse(ch.Challenge.URL)
		if res, err := env.store.Login(ctx, map[string]string{"code": "raw-code-999", "state": u.Query().Get("state")}); err != nil || !res.Authenticated {
			t.Fatalf("Login(raw code) = (%+v, %v)", res, err)
		}
		if p := env.readPersistedAuth(); p.RefreshToken != "rt-1" || p.DPoPNonce != "nonce-2" {
			t.Fatalf("persisted auth lost token/nonce: %+v", p)
		}
	})
}

func TestWhoAmIAndLogout(t *testing.T) {
	ctx := context.Background()
	env := newMockAuthEnv(t)

	// Offline unauthenticated WhoAmI returns ErrAuthRequired with 0 network calls.
	_, err := env.store.WhoAmI(ctx)
	assertShopErrorCode(t, err, shop.ErrAuthRequired)
	if env.tokenCalls != 0 || env.bffCalls != 0 {
		t.Fatalf("offline WhoAmI made network calls: token=%d bff=%d", env.tokenCalls, env.bffCalls)
	}

	// Expired token auto-refreshes and enriches via 207 Multi-Status.
	env.login(ctx)
	env.mu.Lock()
	env.now = env.now.Add(10 * time.Minute)
	env.mu.Unlock()
	info1, err := env.store.WhoAmI(ctx)
	if err != nil || !info1.Authenticated || info1.AccountID != "user-sub-42" || info1.Email != "taro@example.jp" ||
		info1.AccountName != "Yamada Hanako" || env.refreshCalls != 1 || env.lastBFFBearer != "Bearer at-refreshed-1" {
		t.Fatalf("WhoAmI #1 = (%+v, %v) refresh=%d bearer=%q", info1, err, env.refreshCalls, env.lastBFFBearer)
	}

	// 401 forces refresh and retries once, falling back to nickName.
	env.mu.Lock()
	env.rejectBearer, env.rejectOnce, env.memberBasic = "at-refreshed-1", true, map[string]any{"nickName": "rakuten-nick"}
	env.mu.Unlock()
	if info2, err := env.store.WhoAmI(ctx); err != nil || info2.AccountName != "rakuten-nick" ||
		env.refreshCalls != 2 || env.bffCalls != 3 || env.lastBFFBearer != "Bearer at-refreshed-2" {
		t.Fatalf("WhoAmI #2 = (%+v, %v) refresh=%d bff=%d bearer=%q", info2, err, env.refreshCalls, env.bffCalls, env.lastBFFBearer)
	}

	// Concurrent 401 refresh dedup under -race: 16 simultaneous WhoAmI calls share 1 refresh.
	env.mu.Lock()
	env.rejectBearer, env.rejectOnce, env.refreshDelay = "at-refreshed-2", false, 15*time.Millisecond
	env.memberBasic = map[string]any{"lastName": "Dedup", "firstName": "User"}
	env.mu.Unlock()

	const workers = 16
	var wg sync.WaitGroup
	results, errs := make([]*shop.AccountInfo, workers), make([]error, workers)
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = env.store.WhoAmI(ctx)
		}(i)
	}
	wg.Wait()
	if env.refreshCalls != 3 {
		t.Fatalf("concurrent 401 refreshCalls = %d, want 3", env.refreshCalls)
	}
	for i := range workers {
		if errs[i] != nil || results[i] == nil || results[i].AccountName != "Dedup User" {
			t.Errorf("worker %d = (%+v, %v)", i, results[i], errs[i])
		}
	}

	// Logout revokes latest refresh token, removes local file, and clears session (even on 500 revoke).
	assertRemoved := func() {
		t.Helper()
		if _, err := os.Stat(env.authFile()); !os.IsNotExist(err) {
			t.Fatalf("auth file still exists: %v", err)
		}
	}
	if err := env.store.Logout(ctx); err != nil || env.revokedToken != "rt-refreshed-3" {
		t.Fatalf("Logout() err=%v revoked=%q", err, env.revokedToken)
	}
	assertRemoved()
	_, err = env.store.WhoAmI(ctx)
	assertShopErrorCode(t, err, shop.ErrAuthRequired)

	env.mu.Lock()
	env.expectedNonce, env.cookieMintOrder, env.revokeStatus = "nonce-relogin", nil, http.StatusInternalServerError
	env.mu.Unlock()
	env.login(ctx)
	if err := env.store.Logout(ctx); err != nil {
		t.Fatalf("best-effort Logout() err=%v", err)
	}
	assertRemoved()
}
