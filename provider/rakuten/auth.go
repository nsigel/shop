package rakuten

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/saucesteals/shop"
	"github.com/saucesteals/shop/internal/config"
)

const (
	statePending       = "pending"
	stateAuthenticated = "authenticated"

	pendingChallengeTTL   = 10 * time.Minute
	tokenRefreshSkew      = 60 * time.Second
	defaultAccessTokenTTL = 300 * time.Second
	defaultCookieTTL      = 24 * time.Hour

	grantTypeAuthCode      = "authorization_code"
	grantTypeRefreshToken  = "refresh_token"
	grantTypeTokenExchange = "urn:ietf:params:oauth:grant-type:token-exchange"
	tokenTypeRefreshToken  = "urn:ietf:params:oauth:token-type:refresh_token"

	cookieTokenTypeRz = "urn:r10:riam:cookie:rz"
	cookieTokenTypeRa = "urn:r10:riam:cookie:ra:i117"
	cookieTokenTypeRb = "urn:r10:riam:cookie:rb:i117"

	memberPointInfoPath    = "memberpointinfo/get/v4/"
	memberPointInfoFeature = "memberPointInfo"
)

// storedCookie preserves serialized session cookies for checkout flows.
type storedCookie struct {
	Name     string `json:"name"`
	Value    string `json:"value"`
	Domain   string `json:"domain,omitempty"`
	Path     string `json:"path,omitempty"`
	Expires  string `json:"expires,omitempty"`
	Secure   bool   `json:"secure,omitempty"`
	HttpOnly bool   `json:"httpOnly,omitempty"`
}

// authState is persisted as JSON via config.SaveAuth (0600 permissions).
type authState struct {
	State             string         `json:"state"`
	SessionID         string         `json:"sessionId,omitempty"`
	KeySeed           string         `json:"keySeed,omitempty"`
	CodeVerifier      string         `json:"codeVerifier,omitempty"`
	OAuthState        string         `json:"oauthState,omitempty"`
	PendingExpiresAt  string         `json:"pendingExpiresAt,omitempty"`
	RefreshToken      string         `json:"refreshToken,omitempty"`
	DPoPNonce         string         `json:"dpopNonce,omitempty"`
	AccessToken       string         `json:"accessToken,omitempty"`
	AccessTokenExpiry string         `json:"accessTokenExpiry,omitempty"`
	IDTokenSub        string         `json:"idTokenSub,omitempty"`
	AccountName       string         `json:"accountName,omitempty"`
	Email             string         `json:"email,omitempty"`
	RzCookie          string         `json:"rzCookie,omitempty"`
	RzExpiry          string         `json:"rzExpiry,omitempty"`
	RaCookie          string         `json:"raCookie,omitempty"`
	RaExpiry          string         `json:"raExpiry,omitempty"`
	RbCookie          string         `json:"rbCookie,omitempty"`
	RbExpiry          string         `json:"rbExpiry,omitempty"`
	CheckoutCookies   []storedCookie `json:"checkoutCookies,omitempty"`
	SSOCookies        []storedCookie `json:"ssoCookies,omitempty"`
	AuthenticatedAt   string         `json:"authenticatedAt,omitempty"`
}

func (a *authState) isPending() bool       { return a.State == statePending }
func (a *authState) isAuthenticated() bool { return a.State == stateAuthenticated }

func (a *authState) hasSSOCookies(now time.Time) bool {
	if a == nil {
		return false
	}
	for _, c := range a.SSOCookies {
		if validStoredCookie(c.Name, c.Value) && !isStoredCookieExpired(c.Expires, now) {
			return true
		}
	}
	return false
}

func (a *authState) isPendingExpired(now time.Time) bool {
	return isExpiredOrNear(a.PendingExpiresAt, now, 0)
}

func (a *authState) hasFreshCookies(now time.Time) bool {
	return a.RzCookie != "" && !isExpiredOrNear(a.RzExpiry, now, tokenRefreshSkew) &&
		a.RaCookie != "" && !isExpiredOrNear(a.RaExpiry, now, tokenRefreshSkew) &&
		a.RbCookie != "" && !isExpiredOrNear(a.RbExpiry, now, tokenRefreshSkew)
}

func (a *authState) privateKey() (ed25519.PrivateKey, error) {
	if a.KeySeed == "" {
		return nil, shop.Errorf(shop.ErrAuthFailed, "missing dpop key seed in auth state")
	}
	seed, err := base64.RawURLEncoding.DecodeString(a.KeySeed)
	if err != nil || len(seed) != ed25519.SeedSize {
		return nil, shop.Errorf(shop.ErrConfigError, "invalid dpop key seed in auth state")
	}

	return ed25519.NewKeyFromSeed(seed), nil
}

func (s *Store) acquireTokenSem(ctx context.Context) error {
	select {
	case s.tokenSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return shop.Errorf(shop.ErrNetwork, "rakuten auth cancelled: %v", ctx.Err())
	}
}

func (s *Store) releaseTokenSem() { <-s.tokenSem }

func (s *Store) reloginHint() string {
	return fmt.Sprintf("run 'shop login --store %s force=true'", s.handle)
}

// Login implements shop.Store.Login using Rakuten's RIAM OAuth 2.0 PKCE + DPoP
// flow. On an interactive desktop terminal (or when browser=true is passed), it
// launches Chromium over CDP to capture Rakuten's redirect and SSO session
// automatically. Headless/non-TTY callers receive a non-blocking OAuth
// challenge and complete login via callback='<redirect-url>'.
func (s *Store) Login(ctx context.Context, creds map[string]string) (*shop.LoginResult, error) {
	parsed, err := parseLoginCreds(creds)
	if err != nil {
		return nil, err
	}

	if parsed.checkoutCallback != "" {
		return s.completeCheckoutStepUp(ctx, parsed.checkoutCallback)
	}

	if parsed.hasPasswordCreds() {
		return s.loginWithOmni(ctx, parsed.username, parsed.password)
	}

	if parsed.hasOAuthCreds() {
		if err := s.acquireTokenSem(ctx); err != nil {
			return nil, err
		}
		defer s.releaseTokenSem()

		state, err := s.loadAuth()
		if err != nil {
			return nil, err
		}

		return s.completeLogin(ctx, state, parsed.callback, parsed.code, parsed.state, nil)
	}

	var browserBin string
	useBrowser := parsed.browser == "true"
	if parsed.browser == "" {
		browserBin, err = s.resolveAutoBrowser()
		if err != nil {
			return nil, err
		}
		useBrowser = browserBin != ""
	}

	// Explicit browser=true implies re-authentication so users recovering an
	// expired session don't hit a silent no-op.
	forceReauth := parsed.force || parsed.browser == "true"

	pendingState, res, err := s.prepareLoginLocked(useBrowser, forceReauth)
	if err != nil || !useBrowser || res.Authenticated {
		return res, err
	}

	browserRes, err := runBrowserLoginFn(ctx, browserBin, res.Challenge.URL, pendingState.OAuthState, s.authHost())
	if err != nil {
		return nil, err
	}

	if err := s.acquireTokenSem(ctx); err != nil {
		return nil, err
	}
	defer s.releaseTokenSem()

	return s.completeLogin(ctx, pendingState, browserRes.callbackURL, "", "", browserRes.ssoCookies)
}

func (s *Store) prepareLoginLocked(useBrowser, forceReauth bool) (*authState, *shop.LoginResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state, err := s.loadAuthLocked()
	if err != nil {
		return nil, nil, err
	}
	if !forceReauth && state != nil && state.isAuthenticated() {
		return nil, &shop.LoginResult{
			Authenticated: true,
			Account:       accountInfoFromState(state),
		}, nil
	}

	now := s.now()
	if !useBrowser && !forceReauth && state != nil && state.isPending() && !state.isPendingExpired(now) {
		return state, &shop.LoginResult{
			Authenticated: false,
			Challenge:     s.buildChallenge(state.CodeVerifier, state.OAuthState, state.PendingExpiresAt),
		}, nil
	}

	return s.startChallengeLocked(now)
}

// Logout implements shop.Store.Logout. It clears local credentials immediately
// under lock and revokes the refresh token on a best-effort basis outside the lock.
func (s *Store) Logout(ctx context.Context) error {
	refreshToken, err := s.clearLocalAuth()
	if refreshToken != "" {
		s.revokeTokenBestEffort(ctx, refreshToken)
	}
	return err
}

func (s *Store) clearLocalAuth() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var refreshToken string
	if state, _ := s.loadAuthLocked(); state != nil {
		refreshToken = state.RefreshToken
	}

	if err := config.DeleteAuth(s.configDir, s.handle); err != nil {
		return "", shop.Errorf(shop.ErrInternal, "delete auth: %v", err)
	}

	keys, listErr := config.ListStates(s.configDir, s.handle, nsCheckouts)
	if listErr != nil {
		return refreshToken, shop.Errorf(shop.ErrInternal, "purge checkouts: %v", listErr)
	}

	var errs []error
	for _, key := range keys {
		if delErr := config.DeleteState(s.configDir, s.handle, nsCheckouts, key); delErr != nil {
			errs = append(errs, delErr)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return refreshToken, shop.Errorf(shop.ErrInternal, "purge checkouts: %v", err)
	}

	return refreshToken, nil
}

// WhoAmI implements shop.Store.WhoAmI. It loads stored auth state and enriches
// the returned AccountInfo from Rakuten's memberPointInfo BFF on a best-effort basis.
func (s *Store) WhoAmI(ctx context.Context) (*shop.AccountInfo, error) {
	state, err := s.loadAuthenticatedAuth()
	if err != nil {
		return nil, err
	}
	info := accountInfoFromState(state)

	var memberInfo memberPointInfoData
	reqBody := bffEnvelopeRequest{
		Common: bffCommon{Include: []string{memberPointInfoFeature}},
	}

	if err := s.doBFFAuthed(ctx, memberPointInfoPath, reqBody, memberPointInfoFeature, &memberInfo); err == nil {
		if memberInfo.BasicInfo != nil {
			if name := formatMemberName(memberInfo.BasicInfo); name != "" {
				info.AccountName = name
			}
			if info.Email == "" {
				info.Email = strings.TrimSpace(memberInfo.BasicInfo.Email)
			}
		}

		// Reflect any refreshed expiry after doBFFAuthed.
		if refreshed, loadErr := s.loadAuth(); loadErr == nil && refreshed != nil && refreshed.isAuthenticated() {
			if exp := preferredExpiry(refreshed); exp != "" {
				info.ExpiresAt = exp
			}
		}
	}

	return info, nil
}

// ensureAccessToken returns a valid Bearer access token, refreshing via
// grant_type=refresh_token when the token is missing, near expiry, or matches
// failedToken (from a prior 401/403). Concurrent callers deduplicate refreshes.
func (s *Store) ensureAccessToken(ctx context.Context, failedToken string) (string, error) {
	// Fast path: check disk state without acquiring the network token semaphore.
	state, err := s.loadAuthenticatedAuth()
	if err != nil {
		return "", err
	}
	if state.AccessToken != "" && state.AccessToken != failedToken && !isExpiredOrNear(state.AccessTokenExpiry, s.now(), tokenRefreshSkew) {
		return state.AccessToken, nil
	}

	if err := s.acquireTokenSem(ctx); err != nil {
		return "", err
	}
	defer s.releaseTokenSem()

	// Double-check after acquiring the token semaphore so concurrent 401 retries
	// reuse the newly refreshed token instead of rotating refresh_token N times.
	state, err = s.loadAuthenticatedAuth()
	if err != nil {
		return "", err
	}
	if state.AccessToken != "" && state.AccessToken != failedToken && !isExpiredOrNear(state.AccessTokenExpiry, s.now(), tokenRefreshSkew) {
		return state.AccessToken, nil
	}

	priv, err := state.privateKey()
	if err != nil {
		return "", err
	}

	// RIAMRefreshFetcher sends only grant_type, client_id, and refresh_token
	// (no resource/scope — Rakuten's /sso/token rejects them on refresh_token).
	form := url.Values{
		"grant_type":    {grantTypeRefreshToken},
		"client_id":     {clientID},
		"refresh_token": {state.RefreshToken},
	}

	err = s.exchangeTokenAndPersist(ctx, priv, state, form, "rakuten token refresh returned empty access_token", func(next *authState, tok *tokenResponse) {
		next.AccessToken = tok.AccessToken
		next.AccessTokenExpiry = computeExpiry(s.now(), tok.ExpiresIn, defaultAccessTokenTTL)
	})
	if err != nil {
		return "", err
	}

	return state.AccessToken, nil
}

// ensureCookies ensures valid Rz, Ra, and Rb Rakuten session cookies, minting
// missing or near-expiry cookies via RFC 8693 token-exchange and persisting
// rotated refresh tokens and DPoP nonces.
func (s *Store) ensureCookies(ctx context.Context, forceRefresh bool) (*authState, error) {
	state, err := s.loadAuthenticatedAuth()
	if err != nil {
		return nil, err
	}
	if !forceRefresh && state.hasFreshCookies(s.now()) {
		return state, nil
	}

	if err := s.acquireTokenSem(ctx); err != nil {
		return nil, err
	}
	defer s.releaseTokenSem()

	state, err = s.loadAuthenticatedAuth()
	if err != nil {
		return nil, err
	}

	priv, err := state.privateKey()
	if err != nil {
		return nil, err
	}

	now := s.now()
	cookieChecks := []struct {
		tokenType string
		val       *string
		expiry    *string
	}{
		{cookieTokenTypeRz, &state.RzCookie, &state.RzExpiry},
		{cookieTokenTypeRa, &state.RaCookie, &state.RaExpiry},
		{cookieTokenTypeRb, &state.RbCookie, &state.RbExpiry},
	}
	for _, cc := range cookieChecks {
		if forceRefresh || *cc.val == "" || isExpiredOrNear(*cc.expiry, now, tokenRefreshSkew) {
			if err := s.mintCookie(ctx, priv, state, cc.tokenType); err != nil {
				return nil, err
			}
		}
	}

	return state, nil
}

type loginCreds struct {
	callback         string
	checkoutCallback string
	code             string
	state            string
	browser          string
	force            bool
	username         string
	password         string
}

func (c loginCreds) hasOAuthCreds() bool {
	return c.callback != "" || c.code != "" || c.state != ""
}

func (c loginCreds) hasPasswordCreds() bool {
	return c.username != "" || c.password != ""
}

func parseLoginCreds(creds map[string]string) (loginCreds, error) {
	var (
		parsed         loginCreds
		hasCheckoutKey bool
	)
	for k, v := range creds {
		switch k {
		case "callback":
			parsed.callback = strings.TrimSpace(v)
		case "checkout_callback":
			hasCheckoutKey = true
			parsed.checkoutCallback = strings.TrimSpace(v)
		case "code":
			parsed.code = strings.TrimSpace(v)
		case "state":
			parsed.state = strings.TrimSpace(v)
		case "username":
			parsed.username = strings.TrimSpace(v)
		case "password":
			parsed.password = v
		case "browser":
			b, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "invalid browser value %q; expected true or false", v)
			}
			parsed.browser = strconv.FormatBool(b)
		case "force":
			f, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "invalid force value %q; expected true or false", v)
			}
			parsed.force = f
		default:
			return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "unsupported credential key %q; expected callback, checkout_callback, username, password, browser, or force", k)
		}
	}

	if hasCheckoutKey && parsed.checkoutCallback == "" {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "checkout_callback URL is required")
	}
	if parsed.checkoutCallback != "" && (parsed.hasOAuthCreds() || parsed.hasPasswordCreds() || parsed.browser != "" || parsed.force) {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "cannot combine checkout_callback with other login parameters")
	}
	if (parsed.username != "" || parsed.password != "") && (parsed.hasOAuthCreds() || parsed.browser != "" || parsed.force) {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "cannot combine username/password with callback, code, state, browser, or force")
	}
	if parsed.username != "" && parsed.password == "" {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "password is required with username")
	}
	if parsed.password != "" && parsed.username == "" {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "username is required with password")
	}
	if parsed.callback != "" && parsed.code != "" {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "specify either callback or code, not both")
	}
	if parsed.callback != "" && parsed.state != "" {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "do not combine callback with separate state parameter")
	}
	if parsed.state != "" && parsed.callback == "" && parsed.code == "" {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "state requires code or callback")
	}
	if (parsed.browser != "" || parsed.force) && parsed.hasOAuthCreds() {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "browser/force cannot be combined with callback, code, or state")
	}

	return parsed, nil
}

func (s *Store) startChallengeLocked(now time.Time) (*authState, *shop.LoginResult, error) {
	seed, _ := generateKeyPair()
	verifier, _ := generatePKCE()
	oauthState := generateState()

	expiresAt := now.Add(pendingChallengeTTL).UTC().Format(time.RFC3339)
	state := &authState{
		State:            statePending,
		KeySeed:          base64.RawURLEncoding.EncodeToString(seed),
		CodeVerifier:     verifier,
		OAuthState:       oauthState,
		PendingExpiresAt: expiresAt,
	}

	if err := s.saveAuthLocked(state); err != nil {
		return nil, nil, err
	}

	return state, &shop.LoginResult{
		Authenticated: false,
		Challenge:     s.buildChallenge(verifier, oauthState, expiresAt),
	}, nil
}

func (s *Store) buildChallenge(verifier, oauthState, expiresAt string) *shop.Challenge {
	authURL := s.buildAuthorizeURL(pkceChallenge(verifier), oauthState)

	return &shop.Challenge{
		URL:       authURL,
		ExpiresAt: expiresAt,
		Message:   fmt.Sprintf("Open the URL above (or run 'shop login %s browser=true' on desktop), then run: shop login %s callback='<redirect-url>'", providerName, providerName),
	}
}

func (s *Store) buildAuthorizeURL(codeChallenge, oauthState string) string {
	params := url.Values{
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"response_type":         {"code"},
		"r10_client_profile":    {riamProfile},
		"resource":              {riamResource},
		"scope":                 {riamScope},
		"code_challenge":        {codeChallenge},
		"code_challenge_method": {"S256"},
		"state":                 {oauthState},
	}

	return joinURL(s.endpoints.authBaseURL, "/sso/authorize") + "?" + params.Encode()
}

func (s *Store) completeLogin(ctx context.Context, state *authState, callback, code, stateParam string, ssoCookies []storedCookie) (*shop.LoginResult, error) {
	if state == nil || !state.isPending() {
		return nil, shop.Errorf(shop.ErrAuthFailed, "no pending login challenge; run 'shop login --store %s' first", s.handle)
	}

	now := s.now()
	if state.isPendingExpired(now) {
		return nil, shop.Errorf(shop.ErrAuthTimeout, "login challenge expired; run 'shop login --store %s' again", s.handle)
	}

	authCode, returnedState, err := extractAuthCodeAndState(callback, code, stateParam)
	if err != nil {
		return nil, err
	}

	if callback != "" {
		if returnedState == "" || subtle.ConstantTimeCompare([]byte(returnedState), []byte(state.OAuthState)) != 1 {
			return nil, shop.Errorf(shop.ErrAuthFailed, "oauth state mismatch")
		}
	} else if returnedState != "" && subtle.ConstantTimeCompare([]byte(returnedState), []byte(state.OAuthState)) != 1 {
		return nil, shop.Errorf(shop.ErrAuthFailed, "oauth state mismatch")
	}

	priv, err := state.privateKey()
	if err != nil {
		return nil, err
	}
	pub := priv.Public().(ed25519.PublicKey)

	form := url.Values{
		"grant_type":    {grantTypeAuthCode},
		"client_id":     {clientID},
		"redirect_uri":  {redirectURI},
		"code":          {authCode},
		"code_verifier": {state.CodeVerifier},
		"r10_cepk":      {publicKeyExchangeFormat(pub)},
	}

	next := *state
	tok, err := s.postTokenWithDPoP(ctx, priv, &next, form, shop.ErrAuthFailed)
	if err != nil {
		if next.DPoPNonce != state.DPoPNonce {
			state.DPoPNonce = next.DPoPNonce
			if cur, loadErr := s.loadAuth(); loadErr == nil && cur != nil && cur.isPending() && cur.OAuthState == state.OAuthState {
				_ = s.saveAuth(state)
			}
		}
		return nil, err
	}
	if tok.AccessToken == "" {
		return nil, shop.Errorf(shop.ErrAuthFailed, "rakuten token exchange returned empty access_token")
	}

	now = s.now()
	next.State = stateAuthenticated
	next.SessionID = newUUIDv4()
	next.CodeVerifier = ""
	next.OAuthState = ""
	next.PendingExpiresAt = ""
	next.AccessToken = tok.AccessToken
	next.AccessTokenExpiry = computeExpiry(now, tok.ExpiresIn, defaultAccessTokenTTL)
	if tok.RefreshToken != "" {
		next.RefreshToken = tok.RefreshToken
	}
	if len(ssoCookies) > 0 {
		next.SSOCookies = ssoCookies
	}
	next.AuthenticatedAt = now.UTC().Format(time.RFC3339)

	if claims := parseIDTokenClaims(tok.IDToken); claims != nil {
		if claims.Sub != "" {
			next.IDTokenSub = claims.Sub
		}
		if claims.Email != "" {
			next.Email = claims.Email
		}
		if name := claims.displayName(); name != "" {
			next.AccountName = name
		}
	}

	// Persist immediately after code exchange so the refresh token is never
	// lost if best-effort cookie minting fails.
	if err := s.saveAuth(&next); err != nil {
		return nil, err
	}

	// Best-effort initial cookie minting; each successful exchange persists the
	// rotated refresh token and DPoP nonce.
	if next.RefreshToken != "" {
		for _, cookieType := range []string{cookieTokenTypeRz, cookieTokenTypeRa, cookieTokenTypeRb} {
			if err := s.mintCookie(ctx, priv, &next, cookieType); err != nil {
				break
			}
		}
	}

	return &shop.LoginResult{
		Authenticated: true,
		Account:       accountInfoFromState(&next),
	}, nil
}

func extractAuthCodeAndState(callback, code, stateParam string) (authCode, returnedState string, err error) {
	if callback != "" {
		u, parseErr := url.Parse(callback)
		if parseErr != nil {
			// Omit parseErr so raw OAuth code/state parameters cannot leak into logs.
			return "", "", shop.Errorf(shop.ErrInvalidInput, "invalid callback URL")
		}

		q := u.Query()
		if oauthErr := q.Get("error"); oauthErr != "" {
			if desc := q.Get("error_description"); desc != "" {
				return "", "", shop.Errorf(shop.ErrAuthFailed, "rakuten authorization failed: %s (%s)", oauthErr, desc)
			}
			return "", "", shop.Errorf(shop.ErrAuthFailed, "rakuten authorization failed: %s", oauthErr)
		}

		authCode = strings.TrimSpace(q.Get("code"))
		if authCode == "" {
			return "", "", shop.Errorf(shop.ErrInvalidInput, "callback URL missing code parameter")
		}

		return authCode, strings.TrimSpace(q.Get("state")), nil
	}

	if code == "" {
		return "", "", shop.Errorf(shop.ErrInvalidInput, "missing authorization code")
	}

	return code, stateParam, nil
}

type tokenResponse struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	IDToken          string `json:"id_token"`
	ExpiresIn        int    `json:"expires_in"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// postTokenWithDPoP POSTs form-encoded parameters to /sso/token with an EdDSA
// DPoP proof header, automatically updating state.DPoPNonce and retrying once
// on HTTP 400 use_dpop_nonce.
func (s *Store) postTokenWithDPoP(ctx context.Context, priv ed25519.PrivateKey, state *authState, form url.Values, authErrCode shop.ErrorCode) (*tokenResponse, error) {
	tokenURL := joinURL(s.endpoints.authBaseURL, "/sso/token")

	for attempt := range 2 {
		prevNonce := state.DPoPNonce
		proof, err := buildDPoPProof(priv, http.MethodPost, tokenURL, prevNonce, s.now())
		if err != nil {
			return nil, shop.Errorf(shop.ErrInternal, "build dpop proof: %v", err)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			return nil, shop.Errorf(shop.ErrInternal, "build rakuten token request: %v", err)
		}

		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", idSDKUserAgent)
		req.Header.Set("DPoP", proof)

		resp, err := s.client.Do(req)
		if err != nil {
			return nil, shop.Errorf(shop.ErrNetwork, "rakuten token request: %v", err)
		}

		body, readErr := readResponseBody(resp, "rakuten token")
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}

		newNonce := strings.TrimSpace(resp.Header.Get("DPoP-Nonce"))
		if newNonce != "" {
			state.DPoPNonce = newNonce
		}

		var tok tokenResponse
		unmarshalErr := json.Unmarshal(body, &tok)

		if resp.StatusCode == http.StatusOK {
			if unmarshalErr != nil {
				return nil, shop.Errorf(shop.ErrInternal, "parse rakuten token response: %v", unmarshalErr)
			}
			return &tok, nil
		}

		if attempt == 0 && (resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized) &&
			tok.Error == "use_dpop_nonce" && newNonce != "" && newNonce != prevNonce {
			continue
		}

		return nil, mapTokenError(resp.StatusCode, &tok, body, authErrCode)
	}

	return nil, shop.Errorf(authErrCode, "rakuten token request failed after dpop nonce retry")
}

func mapTokenError(statusCode int, tok *tokenResponse, body []byte, authErrCode shop.ErrorCode) *shop.Error {
	detail := truncateBody(body)
	if tok != nil && tok.Error != "" {
		detail = tok.Error
		if tok.ErrorDescription != "" {
			detail += ": " + tok.ErrorDescription
		}
	}

	switch {
	case statusCode == http.StatusTooManyRequests:
		return shop.Errorf(shop.ErrRateLimited, "rakuten auth rate limited (%d): %s", statusCode, detail)
	case statusCode >= 500:
		return shop.Errorf(shop.ErrStoreError, "rakuten auth server error (%d): %s", statusCode, detail)
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden || statusCode == http.StatusBadRequest:
		return shop.Errorf(authErrCode, "rakuten token request rejected (%d): %s", statusCode, detail)
	default:
		return shop.Errorf(shop.ErrStoreError, "rakuten token request failed (%d): %s", statusCode, detail)
	}
}

// exchangeTokenAndPersist performs a DPoP-authenticated /sso/token exchange,
// persists any rotated DPoPNonce or RefreshToken even on failure, applies the
// caller's state mutation, and persists the updated authState to disk.
func (s *Store) exchangeTokenAndPersist(
	ctx context.Context,
	priv ed25519.PrivateKey,
	state *authState,
	form url.Values,
	emptyErrMsg string,
	apply func(next *authState, tok *tokenResponse),
) error {
	if state.RefreshToken == "" {
		return shop.Errorf(shop.ErrAuthExpired, "refresh token missing; %s", s.reloginHint())
	}

	next := *state
	tok, err := s.postTokenWithDPoP(ctx, priv, &next, form, shop.ErrAuthExpired)
	if err != nil {
		if next.DPoPNonce != state.DPoPNonce {
			state.DPoPNonce = next.DPoPNonce
			_ = s.saveAuth(state)
		}
		return err
	}

	if tok.RefreshToken != "" {
		next.RefreshToken = tok.RefreshToken
	}
	if tok.AccessToken == "" {
		// Persist any rotated refresh token or DPoP nonce before surfacing error.
		if next.RefreshToken != state.RefreshToken || next.DPoPNonce != state.DPoPNonce {
			_ = s.saveAuth(&next)
			*state = next
		}
		return shop.Errorf(shop.ErrAuthExpired, "%s", emptyErrMsg)
	}

	apply(&next, tok)
	if err := s.saveAuth(&next); err != nil {
		return err
	}
	*state = next

	return nil
}

func (s *Store) mintCookie(ctx context.Context, priv ed25519.PrivateKey, state *authState, requestedTokenType string) error {
	form := url.Values{
		"grant_type":           {grantTypeTokenExchange},
		"client_id":            {clientID},
		"subject_token_type":   {tokenTypeRefreshToken},
		"subject_token":        {state.RefreshToken},
		"requested_token_type": {requestedTokenType},
	}

	return s.exchangeTokenAndPersist(
		ctx, priv, state, form,
		fmt.Sprintf("rakuten cookie exchange (%s) returned empty value", requestedTokenType),
		func(next *authState, tok *tokenResponse) {
			expiry := computeExpiry(s.now(), tok.ExpiresIn, defaultCookieTTL)
			switch requestedTokenType {
			case cookieTokenTypeRz:
				next.RzCookie, next.RzExpiry = tok.AccessToken, expiry
			case cookieTokenTypeRa:
				next.RaCookie, next.RaExpiry = tok.AccessToken, expiry
			case cookieTokenTypeRb:
				next.RbCookie, next.RbExpiry = tok.AccessToken, expiry
			}
		},
	)
}

func (s *Store) revokeTokenBestEffort(ctx context.Context, refreshToken string) {
	form := url.Values{
		"client_id":       {clientID},
		"token":           {refreshToken},
		"token_type_hint": {"refresh_token"},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, joinURL(s.endpoints.authBaseURL, "/sso/revoke"), strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("User-Agent", idSDKUserAgent)

	resp, err := s.client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

func (s *Store) loadAuthenticatedAuth() (*authState, error) {
	state, err := s.loadAuth()
	if err != nil {
		return nil, err
	}
	if state == nil || !state.isAuthenticated() {
		return nil, shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", s.handle)
	}
	return state, nil
}

func (s *Store) loadAuth() (*authState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadAuthLocked()
}

func (s *Store) saveAuth(state *authState) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveAuthLocked(state)
}

// updateAuthIfSessionMatches performs a locked read-modify-write against the
// stored auth file only when the on-disk session is still authenticated and
// matches expectedSessionID (preventing stale background refreshes from
// resurrecting a logged-out session or clobbering a newer login).
func (s *Store) updateAuthIfSessionMatches(expectedSessionID string, mutate func(*authState) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	latest, err := s.loadAuthLocked()
	if err != nil || latest == nil || !latest.isAuthenticated() {
		return
	}
	if expectedSessionID != "" && latest.SessionID != expectedSessionID {
		return
	}
	if mutate(latest) {
		_ = s.saveAuthLocked(latest)
	}
}

func (s *Store) loadAuthLocked() (*authState, error) {
	raw, err := config.LoadAuth(s.configDir, s.handle)
	if err != nil {
		return nil, shop.Errorf(shop.ErrConfigError, "load auth: %v", err)
	}
	if raw == nil {
		return nil, nil
	}

	var state authState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, shop.Errorf(shop.ErrConfigError, "parse auth state: %v", err)
	}

	return &state, nil
}

func (s *Store) saveAuthLocked(state *authState) error {
	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "marshal auth state: %v", err)
	}
	if err := config.SaveAuth(s.configDir, s.handle, data); err != nil {
		return shop.Errorf(shop.ErrConfigError, "save auth: %v", err)
	}

	return nil
}

type idTokenClaims struct {
	Sub        string `json:"sub"`
	Email      string `json:"email"`
	Name       string `json:"name"`
	GivenName  string `json:"given_name"`
	FamilyName string `json:"family_name"`
}

func (c *idTokenClaims) displayName() string {
	return cmp.Or(
		strings.TrimSpace(c.Name),
		strings.TrimSpace(strings.TrimSpace(c.FamilyName)+" "+strings.TrimSpace(c.GivenName)),
	)
}

func parseIDTokenClaims(idToken string) *idTokenClaims {
	parts := strings.Split(idToken, ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil
	}
	var claims idTokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil
	}
	return &claims
}

type memberPointInfoData struct {
	BasicInfo *memberBasicInfo `json:"basicInfo,omitempty"`
}

type memberBasicInfo struct {
	LastName  string `json:"lastName,omitempty"`
	FirstName string `json:"firstName,omitempty"`
	NickName  string `json:"nickName,omitempty"`
	Email     string `json:"email,omitempty"`
}

func formatMemberName(b *memberBasicInfo) string {
	if b == nil {
		return ""
	}
	return cmp.Or(
		strings.TrimSpace(strings.TrimSpace(b.LastName)+" "+strings.TrimSpace(b.FirstName)),
		strings.TrimSpace(b.NickName),
	)
}

func accountInfoFromState(state *authState) *shop.AccountInfo {
	return &shop.AccountInfo{
		Authenticated: true,
		AccountID:     state.IDTokenSub,
		AccountName:   state.AccountName,
		Email:         state.Email,
		ExpiresAt:     preferredExpiry(state),
	}
}

func preferredExpiry(state *authState) string {
	if state.RzExpiry != "" {
		return state.RzExpiry
	}
	for _, c := range state.SSOCookies {
		if c.Name == "OSSO" && c.Expires != "" {
			return c.Expires
		}
	}
	return state.AccessTokenExpiry
}

func computeExpiry(now time.Time, expiresIn int, fallback time.Duration) string {
	ttl := fallback
	if expiresIn > 0 {
		ttl = time.Duration(expiresIn) * time.Second
	}
	return now.Add(ttl).UTC().Format(time.RFC3339)
}

func isExpiredOrNear(rfc3339 string, now time.Time, skew time.Duration) bool {
	if rfc3339 == "" {
		return true
	}
	exp, err := time.Parse(time.RFC3339, rfc3339)
	if err != nil {
		return true
	}
	return !now.Add(skew).Before(exp)
}
