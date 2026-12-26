package rakuten

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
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

		// Cookie import keys are rejected cleanly.
		for _, bad := range []map[string]string{
			{"password": "nope"},
			{"cookies": "Rz=abc"},
			{"cookies_file": "/tmp/cookies.json"},
			{"rz": "abc"},
			{"browser": "maybe"},
		} {
			_, err = env.store.Login(ctx, bad)
			assertShopErrorCode(t, err, shop.ErrInvalidInput)
		}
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

		// force=true starts a fresh challenge even when authenticated.
		resForce, err := env.store.Login(ctx, map[string]string{"force": "true", "browser": "false"})
		if err != nil || resForce.Authenticated || resForce.Challenge == nil {
			t.Fatalf("Login(force=true) = (%+v, %v)", resForce, err)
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

func TestBrowserLoginAndSilentSSO(t *testing.T) {
	ctx := context.Background()

	t.Run("browser=true completes RIAM DPoP login and persists SSOCookies", func(t *testing.T) {
		env := newMockAuthEnv(t)
		origBrowserFn := runBrowserLoginFn
		t.Cleanup(func() { runBrowserLoginFn = origBrowserFn })

		var seenAuthURL, seenState string
		runBrowserLoginFn = func(_ context.Context, _, authURL, expectedState, authHost string) (*browserLoginResult, error) {
			seenAuthURL, seenState = authURL, expectedState
			u, _ := url.Parse(authURL)
			env.mu.Lock()
			env.expectedChallenge = u.Query().Get("code_challenge")
			env.mu.Unlock()
			return &browserLoginResult{
				callbackURL: redirectURI + "?state=" + url.QueryEscape(expectedState) + "&code=auth-code-123",
				ssoCookies: []storedCookie{{
					Name: "OSSO", Value: "osso-from-cdp", Domain: authHost, Path: "/sso",
					Expires: env.now.Add(90 * 24 * time.Hour).UTC().Format(time.RFC3339), Secure: true, HttpOnly: true,
				}},
			}, nil
		}

		res, err := env.store.Login(ctx, map[string]string{"browser": "true"})
		if err != nil || !res.Authenticated || res.Account == nil || res.Account.AccountID != "user-sub-42" {
			t.Fatalf("Login(browser=true) = (%+v, %v)", res, err)
		}
		if !strings.Contains(seenAuthURL, "client_id=ichiba_android_long") || seenState == "" {
			t.Fatalf("browser login got unexpected URL/state: url=%q state=%q", seenAuthURL, seenState)
		}
		p := env.readPersistedAuth()
		if p.RefreshToken != "rt-4" || len(p.SSOCookies) != 1 || p.SSOCookies[0].Name != "OSSO" {
			t.Fatalf("persisted auth missing RT or SSOCookies: %+v", p)
		}

		// Explicit browser=true re-authenticates even when already logged in.
		calls := 0
		runBrowserLoginFn = func(_ context.Context, _, authURL, expectedState, authHost string) (*browserLoginResult, error) {
			calls++
			u, _ := url.Parse(authURL)
			env.mu.Lock()
			env.expectedChallenge = u.Query().Get("code_challenge")
			env.mu.Unlock()
			return &browserLoginResult{
				callbackURL: redirectURI + "?state=" + url.QueryEscape(expectedState) + "&code=auth-code-123",
			}, nil
		}
		if res2, err := env.store.Login(ctx, map[string]string{"browser": "true"}); err != nil || !res2.Authenticated || calls != 1 {
			t.Fatalf("re-auth Login(browser=true) = (%+v, %v) calls=%d", res2, err, calls)
		}
	})

	t.Run("extractCallbackFromCDPEvent catches responseReceivedExtraInfo and requestWillBeSent", func(t *testing.T) {
		wantCB := redirectURI + "?code=c-123&state=st-ok"
		ev1 := json.RawMessage(fmt.Sprintf(`{"headers":{"Location":%q}}`, wantCB))
		if got := extractCallbackFromCDPEvent("Network.responseReceivedExtraInfo", ev1, "st-ok"); got != wantCB {
			t.Fatalf("extraInfo = %q, want %q", got, wantCB)
		}
		if got := extractCallbackFromCDPEvent("Network.responseReceivedExtraInfo", ev1, "st-wrong"); got != "" {
			t.Fatalf("wrong state matched: %q", got)
		}
		ev2 := json.RawMessage(fmt.Sprintf(`{"request":{"url":%q}}`, wantCB))
		if got := extractCallbackFromCDPEvent("Network.requestWillBeSent", ev2, "st-ok"); got != wantCB {
			t.Fatalf("requestWillBeSent = %q, want %q", got, wantCB)
		}
	})

	t.Run("resolveSilentSSO handles direct 302, sessionAlign form, untrusted hosts, and non-HTTPS rejection", func(t *testing.T) {
		var (
			ssoMu      sync.Mutex
			alignHits  int
			evilHits   int
			formAction string
		)
		evilSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			ssoMu.Lock()
			evilHits++
			ssoMu.Unlock()
			http.Error(w, "must not reach", http.StatusTeapot)
		}))
		t.Cleanup(evilSrv.Close)

		var ssoSrv *httptest.Server
		ssoSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/sso/authorize/":
				if r.URL.Query().Get("prompt") != "none" || !strings.Contains(r.Header.Get("Cookie"), "OSSO=osso-valid") {
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write([]byte("<html><body>login required</body></html>"))
					return
				}
				w.Header().Add("Set-Cookie", "OSAT=osat-fresh; Path=/sso; HttpOnly")
				w.Header().Add("Set-Cookie", "OSSO=osso-valid; Path=/sso; Max-Age=7776000; HttpOnly")
				if strings.Contains(r.Header.Get("Cookie"), "OSAT=osat-fresh") {
					http.Redirect(w, r, ssoSrv.URL+"/login?code=direct-code", http.StatusFound)
					return
				}
				ssoMu.Lock()
				act := formAction
				ssoMu.Unlock()
				w.Header().Set("Content-Type", "text/html")
				_, _ = fmt.Fprintf(w, `<html><body><form id="post_form" method="post" action="%s"><input type="hidden" name="align_token" value="tok-align-1"></form></body></html>`, act)
			case sessionAlignPath:
				if r.Method != http.MethodPost {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				_ = r.ParseForm()
				if r.Form.Get("align_token") != "tok-align-1" {
					http.Error(w, "bad token", http.StatusBadRequest)
					return
				}
				ssoMu.Lock()
				alignHits++
				ssoMu.Unlock()
				w.Header().Add("Set-Cookie", "Rz=rz-aligned; Domain=.rakuten.co.jp; Path=/; Max-Age=7776000")
				http.Redirect(w, r, ssoSrv.URL+"/login?code=aligned-code", http.StatusFound)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(ssoSrv.Close)

		s, err := New(t.TempDir(), ssoSrv.Client())
		if err != nil {
			t.Fatalf("New(): %v", err)
		}
		s.endpoints.authBaseURL = ssoSrv.URL
		s.endpoints.memberIDBaseURL = ssoSrv.URL
		s.endpoints.cartBaseURL = ssoSrv.URL
		s.endpoints.checkoutAPIBaseURL = ssoSrv.URL

		authURL, _ := url.Parse(ssoSrv.URL + "/sso/authorize/?client_id=rakuten_shopcart_jid_web&redirect_uri=" + url.QueryEscape(ssoSrv.URL+"/login"))

		// 1. sessionAlign path (OSSO without OSAT) -> absorbs Rz into cartCS, pure in-memory (no disk write).
		ssoMu.Lock()
		formAction = ssoSrv.URL + sessionAlignPath
		ssoMu.Unlock()
		auth := &authState{
			State:      stateAuthenticated,
			SSOCookies: []storedCookie{{Name: "OSSO", Value: "osso-valid", Domain: "127.0.0.1", Path: "/sso"}},
		}
		cs := s.initCartSession("")
		res, err := s.resolveSilentSSO(ctx, auth, authURL, cs)
		if err != nil || !strings.HasSuffix(res.callbackURL, "/login?code=aligned-code") || !res.ssoChanged || !res.alignedCookies || alignHits != 1 {
			t.Fatalf("resolveSilentSSO(sessionAlign) = (%+v, %v) alignHits=%d", res, err, alignHits)
		}
		if onDisk, _ := s.loadAuth(); onDisk != nil {
			t.Fatalf("resolveSilentSSO wrote to disk unexpectedly: %+v", onDisk)
		}

		// 2. Direct 302 path when OSAT is present.
		auth.SSOCookies = res.ssoCookies
		res2, err := s.resolveSilentSSO(ctx, auth, authURL, cs)
		if err != nil || !strings.HasSuffix(res2.callbackURL, "/login?code=direct-code") || alignHits != 1 {
			t.Fatalf("resolveSilentSSO(direct 302) = (%+v, %v) alignHits=%d", res2, err, alignHits)
		}

		// 3. Untrusted sessionAlign host is rejected with 0 requests to evilSrv.
		ssoMu.Lock()
		formAction = evilSrv.URL + sessionAlignPath
		ssoMu.Unlock()
		authOnlyOSSO := &authState{
			State:      stateAuthenticated,
			SSOCookies: []storedCookie{{Name: "OSSO", Value: "osso-valid", Domain: "127.0.0.1", Path: "/sso"}},
		}
		if _, err := s.resolveSilentSSO(ctx, authOnlyOSSO, authURL, cs); !errors.Is(err, errSilentSSOInteractive) {
			t.Fatalf("untrusted sessionAlign err = %v, want errSilentSSOInteractive", err)
		}
		if evilHits != 0 {
			t.Fatalf("evilSrv received %d hits, want 0", evilHits)
		}

		// 4. Non-HTTPS non-loopback authBaseURL is rejected.
		sHTTP, _ := New(t.TempDir(), ssoSrv.Client())
		sHTTP.endpoints.authBaseURL = "http://login.account.rakuten.com"
		httpURL, _ := url.Parse("http://login.account.rakuten.com/sso/authorize/?client_id=test")
		if _, err := sHTTP.resolveSilentSSO(ctx, &authState{SSOCookies: []storedCookie{{Name: "OSSO", Value: "v", Domain: "login.account.rakuten.com", Path: "/sso"}}}, httpURL, nil); !errors.Is(err, errSilentSSOInteractive) {
			t.Fatalf("resolveSilentSSO over non-loopback HTTP = %v, want errSilentSSOInteractive", err)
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

func TestParseLoginCredsPasswordFlow(t *testing.T) {
	valid := map[string]string{"username": "user@example.com", "password": "hunter2"}
	creds, err := parseLoginCreds(valid)
	if err != nil {
		t.Fatalf("parseLoginCreds: %v", err)
	}
	if !creds.hasPasswordCreds() || creds.username != "user@example.com" || creds.password != "hunter2" {
		t.Fatalf("parsed creds = %+v", creds)
	}

	invalid := []map[string]string{
		{"username": "user@example.com"},
		{"password": "hunter2"},
		{"username": "u@example.com", "password": "p", "browser": "true"},
		{"username": "u@example.com", "password": "p", "callback": "https://x"},
		{"username": "u@example.com", "password": "p", "code": "abc"},
		{"username": "u@example.com", "password": "p", "force": "true"},
		{"username": "u@example.com", "password": "p", "checkout_callback": "https://x"},
		{"user": "u@example.com", "password": "p"},
	}
	for _, creds := range invalid {
		if _, err := parseLoginCreds(creds); err == nil {
			t.Errorf("parseLoginCreds(%v) unexpectedly succeeded", creds)
		}
	}
}

func TestOmniHelpers(t *testing.T) {
	// Callback URL validation & payload extraction.
	if !isOAuthCallbackURL(redirectURI+"?code=abc&state=xyz") || !isOAuthCallbackURL(redirectURI+"?error=access_denied") {
		t.Error("expected valid OAuth callback URLs to match")
	}
	for _, bad := range []string{redirectURI, redirectURI + "-evil?code=1", "https://example.com/?code=1&state=2", redirectURI + "?state=only"} {
		if isOAuthCallbackURL(bad) {
			t.Errorf("isOAuthCallbackURL(%q) = true, want false", bad)
		}
	}
	if got := extractCallbackFromOmniPayload(json.RawMessage(`["code=c1","state=s1"]`)); got != redirectURI+"?code=c1&state=s1" {
		t.Errorf("array payload callback = %q", got)
	}
	if got := extractCallbackFromOmniPayload(json.RawMessage(`{"code":"c2","state":"s2"}`)); got != redirectURI+"?code=c2&state=s2" {
		t.Errorf("object payload callback = %q", got)
	}

	// JSON wire serialization preserves exact HTML chars & captured empty-string vs null fields.
	raw, err := marshalOmniJSON(omniLoginStartRequest{
		UserID:           "a&b<c>",
		AuthorizeRequest: buildOmniAuthorizeRequest("ch", "st"),
	})
	if err != nil {
		t.Fatalf("marshalOmniJSON: %v", err)
	}
	s := string(raw)
	for _, want := range []string{`"user_id":"a&b<c>"`, `"type":null`, `"linkage_token":""`, `"nonce":""`, `"r10_required_claims":""`} {
		if !strings.Contains(s, want) {
			t.Errorf("serialized start request missing %s: %s", want, s)
		}
	}

	// Default challenge session passes ctype=0 and refuses ctype=127 cleanly.
	var def defaultChallengeSession
	if cres, err := def.Solve(context.Background(), Challenge{CType: 0}); err != nil || cres != "" {
		t.Fatalf("default Solve(ctype=0) = (%q, %v)", cres, err)
	}
	_, err = def.Solve(context.Background(), Challenge{CType: 127, PageType: omniPageLoginStart, Token: "@St.ott-v3.x"})
	assertShopErrorCode(t, err, shop.ErrAuthFailed)
}

// TestOmniLiveLogin exercises Store.Login -> WhoAmI -> persisted SSO cookies
// against live login.account.rakuten.com with the built-in PoW provider
// registered process-wide via SetDefaultChallengeProvider (the same
// registration the shop CLI performs) and SHOP_RAKUTEN_LIVE=1,
// SHOP_RAKUTEN_USERNAME, and SHOP_RAKUTEN_PASSWORD are set.
func TestOmniLiveLogin(t *testing.T) {
	if os.Getenv("SHOP_RAKUTEN_LIVE") != "1" {
		t.Skip("set SHOP_RAKUTEN_LIVE=1 with SHOP_RAKUTEN_USERNAME and SHOP_RAKUTEN_PASSWORD to run live Omni login")
	}
	user := strings.TrimSpace(os.Getenv("SHOP_RAKUTEN_USERNAME"))
	pass := strings.TrimSpace(os.Getenv("SHOP_RAKUTEN_PASSWORD"))
	if user == "" || pass == "" {
		t.Skip("SHOP_RAKUTEN_USERNAME and SHOP_RAKUTEN_PASSWORD are required")
	}

	SetDefaultChallengeProvider(NewPowChallengeProvider())
	t.Cleanup(func() { SetDefaultChallengeProvider(nil) })

	store, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	res, err := store.Login(ctx, map[string]string{"username": user, "password": pass})
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if !res.Authenticated {
		t.Fatalf("expected Authenticated=true, got %+v", res)
	}

	info, err := store.WhoAmI(ctx)
	if err != nil {
		t.Fatalf("WhoAmI: %v", err)
	}
	auth, err := store.loadAuthenticatedAuth()
	if err != nil {
		t.Fatalf("loadAuthenticatedAuth: %v", err)
	}
	t.Logf("authenticated account=%q email=%q ssoCookies=%d", info.AccountName, info.Email, len(auth.SSOCookies))
	if !auth.hasSSOCookies(time.Now()) {
		t.Error("expected OSSO/OSAT SSO cookies to be persisted for silent checkout SSO")
	}
}
