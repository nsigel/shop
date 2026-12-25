package rakuten

import (
	"context"
	"crypto/ed25519"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/saucesteals/shop"
	"github.com/saucesteals/shop/internal/config"
)

const (
	stateNone          = ""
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
	AuthenticatedAt   string         `json:"authenticatedAt,omitempty"`
}

func (a *authState) isPending() bool {
	return a.State == statePending
}

func (a *authState) isAuthenticated() bool {
	return a.State == stateAuthenticated
}

func (a *authState) isPendingExpired(now time.Time) bool {
	return isExpiredOrNear(a.PendingExpiresAt, now, 0)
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

func (s *Store) releaseTokenSem() {
	<-s.tokenSem
}

// Login implements shop.Store.Login using Rakuten's RIAM OAuth 2.0 PKCE + DPoP
// flow, and also supports checkout step-up authentication via checkout_callback.
func (s *Store) Login(ctx context.Context, creds map[string]string) (*shop.LoginResult, error) {
	parsed, err := parseLoginCreds(creds)
	if err != nil {
		return nil, err
	}

	if parsed.checkoutCallback != "" {
		return s.completeCheckoutStepUp(ctx, parsed.checkoutCallback)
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

		return s.completeLogin(ctx, state, parsed.callback, parsed.code, parsed.state)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	state, err := s.loadAuthLocked()
	if err != nil {
		return nil, err
	}

	// Already authenticated — idempotent return.
	if state != nil && state.isAuthenticated() {
		return &shop.LoginResult{
			Authenticated: true,
			Account:       accountInfoFromState(state),
		}, nil
	}

	now := s.now()

	// Active pending challenge — return the same challenge.
	if state != nil && state.isPending() && !state.isPendingExpired(now) {
		return &shop.LoginResult{
			Authenticated: false,
			Challenge:     s.buildChallenge(state.CodeVerifier, state.OAuthState, state.PendingExpiresAt),
		}, nil
	}

	return s.startChallengeLocked(now)
}

// Logout implements shop.Store.Logout. It clears local credentials immediately
// under lock and revokes the refresh token on a best-effort basis outside the lock.
func (s *Store) Logout(ctx context.Context) error {
	s.mu.Lock()
	state, _ := s.loadAuthLocked()
	var refreshToken string
	if state != nil {
		refreshToken = state.RefreshToken
	}

	if err := config.DeleteAuth(s.configDir, s.handle); err != nil {
		s.mu.Unlock()
		return shop.Errorf(shop.ErrInternal, "delete auth: %v", err)
	}
	var purgeErr error
	keys, listErr := config.ListStates(s.configDir, s.handle, nsCheckouts)
	if listErr != nil {
		purgeErr = listErr
	} else {
		for _, key := range keys {
			if delErr := config.DeleteState(s.configDir, s.handle, nsCheckouts, key); delErr != nil && purgeErr == nil {
				purgeErr = delErr
			}
		}
	}
	s.mu.Unlock()

	if refreshToken != "" {
		s.revokeTokenBestEffort(ctx, refreshToken)
	}
	if purgeErr != nil {
		return shop.Errorf(shop.ErrInternal, "purge checkouts: %v", purgeErr)
	}

	return nil
}

// WhoAmI implements shop.Store.WhoAmI. It loads stored auth state and enriches
// the returned AccountInfo with memberPointInfo from the authenticated BFF on
// a best-effort basis.
func (s *Store) WhoAmI(ctx context.Context) (*shop.AccountInfo, error) {
	state, err := s.loadAuth()
	if err != nil {
		return nil, err
	}
	if state == nil || !state.isAuthenticated() {
		return nil, shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", s.handle)
	}
	info := accountInfoFromState(state)

	var memberInfo memberPointInfoData
	reqBody := bffEnvelopeRequest{
		Common: bffCommon{
			Include: []string{memberPointInfoFeature},
		},
	}

	if err := s.doBFFAuthed(ctx, memberPointInfoPath, reqBody, memberPointInfoFeature, &memberInfo); err == nil {
		if memberInfo.BasicInfo != nil {
			if name := formatMemberName(memberInfo.BasicInfo); name != "" {
				info.AccountName = name
			}
			if info.Email == "" && strings.TrimSpace(memberInfo.BasicInfo.Email) != "" {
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
	state, err := s.loadAuth()
	if err != nil {
		return "", err
	}
	if state == nil || !state.isAuthenticated() {
		return "", shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", s.handle)
	}
	now := s.now()
	if state.AccessToken != "" && state.AccessToken != failedToken && !isExpiredOrNear(state.AccessTokenExpiry, now, tokenRefreshSkew) {
		return state.AccessToken, nil
	}

	if err := s.acquireTokenSem(ctx); err != nil {
		return "", err
	}
	defer s.releaseTokenSem()

	// Double-check after acquiring the token semaphore so concurrent 401 retries
	// reuse the newly refreshed token instead of rotating refresh_token N times.
	state, err = s.loadAuth()
	if err != nil {
		return "", err
	}
	if state == nil || !state.isAuthenticated() {
		return "", shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", s.handle)
	}

	now = s.now()
	if state.AccessToken != "" && state.AccessToken != failedToken && !isExpiredOrNear(state.AccessTokenExpiry, now, tokenRefreshSkew) {
		return state.AccessToken, nil
	}

	if state.RefreshToken == "" {
		return "", shop.Errorf(shop.ErrAuthExpired, "refresh token missing; run 'shop login --store %s' again", s.handle)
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

	next := *state
	tok, err := s.postTokenWithDPoP(ctx, priv, &next, form, shop.ErrAuthExpired)
	if err != nil {
		if next.DPoPNonce != state.DPoPNonce {
			state.DPoPNonce = next.DPoPNonce
			_ = s.saveAuth(state)
		}
		return "", err
	}

	if tok.RefreshToken != "" {
		next.RefreshToken = tok.RefreshToken
	}
	if tok.AccessToken == "" {
		// Persist any rotated refresh token or DPoP nonce before surfacing error.
		if next.RefreshToken != state.RefreshToken || next.DPoPNonce != state.DPoPNonce {
			_ = s.saveAuth(&next)
		}
		return "", shop.Errorf(shop.ErrAuthExpired, "rakuten token refresh returned empty access_token")
	}

	next.AccessToken = tok.AccessToken
	next.AccessTokenExpiry = computeExpiry(s.now(), tok.ExpiresIn, defaultAccessTokenTTL)

	if err := s.saveAuth(&next); err != nil {
		return "", err
	}

	return next.AccessToken, nil
}

// ensureCookies ensures valid Rz, Ra, and Rb RIAM session cookies, minting any
// missing or near-expiry cookies via RFC 8693 token-exchange and persisting
// rotated refresh tokens and DPoP nonces.
func (s *Store) ensureCookies(ctx context.Context, forceRefresh bool) (rz, ra, rb string, err error) {
	if !forceRefresh {
		state, loadErr := s.loadAuth()
		if loadErr != nil {
			return "", "", "", loadErr
		}
		if state == nil || !state.isAuthenticated() {
			return "", "", "", shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", s.handle)
		}
		now := s.now()
		if state.RzCookie != "" && !isExpiredOrNear(state.RzExpiry, now, tokenRefreshSkew) &&
			state.RaCookie != "" && !isExpiredOrNear(state.RaExpiry, now, tokenRefreshSkew) &&
			state.RbCookie != "" && !isExpiredOrNear(state.RbExpiry, now, tokenRefreshSkew) {
			return state.RzCookie, state.RaCookie, state.RbCookie, nil
		}
	}

	if err := s.acquireTokenSem(ctx); err != nil {
		return "", "", "", err
	}
	defer s.releaseTokenSem()

	state, err := s.loadAuth()
	if err != nil {
		return "", "", "", err
	}
	if state == nil || !state.isAuthenticated() {
		return "", "", "", shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", s.handle)
	}

	priv, err := state.privateKey()
	if err != nil {
		return "", "", "", err
	}

	now := s.now()
	needRz := forceRefresh || state.RzCookie == "" || isExpiredOrNear(state.RzExpiry, now, tokenRefreshSkew)
	needRa := forceRefresh || state.RaCookie == "" || isExpiredOrNear(state.RaExpiry, now, tokenRefreshSkew)
	needRb := forceRefresh || state.RbCookie == "" || isExpiredOrNear(state.RbExpiry, now, tokenRefreshSkew)

	if needRz {
		if err := s.mintCookie(ctx, priv, state, cookieTokenTypeRz); err != nil {
			return "", "", "", err
		}
	}
	if needRa {
		if err := s.mintCookie(ctx, priv, state, cookieTokenTypeRa); err != nil {
			return "", "", "", err
		}
	}
	if needRb {
		if err := s.mintCookie(ctx, priv, state, cookieTokenTypeRb); err != nil {
			return "", "", "", err
		}
	}

	return state.RzCookie, state.RaCookie, state.RbCookie, nil
}

type loginCreds struct {
	callback         string
	checkoutCallback string
	code             string
	state            string
}

func (c loginCreds) hasOAuthCreds() bool {
	return c.callback != "" || c.code != "" || c.state != ""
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
		default:
			return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "unsupported credential key %q; expected callback, checkout_callback, code, or state", k)
		}
	}

	if hasCheckoutKey && parsed.checkoutCallback == "" {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "checkout_callback URL is required")
	}
	if parsed.checkoutCallback != "" && parsed.hasOAuthCreds() {
		return loginCreds{}, shop.Errorf(shop.ErrInvalidInput, "cannot combine checkout_callback with callback, code, or state")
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

	return parsed, nil
}

func (s *Store) completeCheckoutStepUp(ctx context.Context, rawCallback string) (*shop.LoginResult, error) {
	state, err := s.loadAuth()
	if err != nil {
		return nil, err
	}
	if state == nil || !state.isAuthenticated() {
		return nil, shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", s.handle)
	}

	cbURL, err := url.Parse(rawCallback)
	if err != nil || (cbURL.Scheme != "http" && cbURL.Scheme != "https") || cbURL.Host == "" || cbURL.User != nil {
		// Omit rawCallback so OAuth code/state parameters cannot leak into logs.
		return nil, shop.Errorf(shop.ErrInvalidInput, "invalid checkout_callback URL")
	}

	if !isAllowedCartRedirect(nil, cbURL, s.allowedCheckoutBases()...) {
		return nil, shop.Errorf(shop.ErrInvalidInput, "checkout_callback URL host %q is not an allowed Rakuten checkout host", cbURL.Host)
	}

	rz, ra, rb, err := s.ensureCookies(ctx, false)
	if err != nil {
		return nil, err
	}

	cs, err := s.newCartSession(rz, ra, rb, true)
	if err != nil {
		return nil, err
	}

	receivedCookies, err := cs.followCheckoutCallback(ctx, cbURL)
	if err != nil {
		return nil, err
	}

	// Reload auth state under lock so we preserve any rotated tokens/nonces
	// while persisting only cookies actually received during step-up callback.
	s.mu.Lock()
	latest, loadErr := s.loadAuthLocked()
	if loadErr != nil {
		s.mu.Unlock()
		return nil, loadErr
	}
	if latest == nil || !latest.isAuthenticated() {
		s.mu.Unlock()
		return nil, shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", s.handle)
	}
	latest.CheckoutCookies = receivedCookies
	if err := s.saveAuthLocked(latest); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	account := accountInfoFromState(latest)
	s.mu.Unlock()

	return &shop.LoginResult{
		Authenticated: true,
		Account:       account,
	}, nil
}

func (s *Store) startChallengeLocked(now time.Time) (*shop.LoginResult, error) {
	seed, _, err := generateKeyPair()
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "%v", err)
	}

	verifier, _, err := generatePKCE()
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "%v", err)
	}

	oauthState, err := generateState()
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "%v", err)
	}

	expiresAt := now.Add(pendingChallengeTTL).UTC().Format(time.RFC3339)
	state := &authState{
		State:            statePending,
		KeySeed:          base64.RawURLEncoding.EncodeToString(seed),
		CodeVerifier:     verifier,
		OAuthState:       oauthState,
		PendingExpiresAt: expiresAt,
	}

	if err := s.saveAuthLocked(state); err != nil {
		return nil, err
	}

	return &shop.LoginResult{
		Authenticated: false,
		Challenge:     s.buildChallenge(verifier, oauthState, expiresAt),
	}, nil
}

func (s *Store) buildChallenge(verifier, oauthState, expiresAt string) *shop.Challenge {
	authURL := s.buildAuthorizeURL(pkceChallenge(verifier), oauthState)

	return &shop.Challenge{
		URL:       authURL,
		ExpiresAt: expiresAt,
		Message:   fmt.Sprintf("Open %s in a browser, complete Rakuten login, then run: shop login --store %s callback='<redirect-url>'", authURL, s.handle),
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

func (s *Store) completeLogin(ctx context.Context, state *authState, callback, code, stateParam string) (*shop.LoginResult, error) {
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
			_ = s.saveAuth(state)
		}
		return nil, err
	}
	if tok.AccessToken == "" {
		return nil, shop.Errorf(shop.ErrAuthFailed, "rakuten token exchange returned empty access_token")
	}

	now = s.now()
	next.State = stateAuthenticated
	next.CodeVerifier = ""
	next.OAuthState = ""
	next.PendingExpiresAt = ""
	next.AccessToken = tok.AccessToken
	next.AccessTokenExpiry = computeExpiry(now, tok.ExpiresIn, defaultAccessTokenTTL)
	if tok.RefreshToken != "" {
		next.RefreshToken = tok.RefreshToken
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
			desc := q.Get("error_description")
			if desc != "" {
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
	TokenType        string `json:"token_type"`
	ExpiresIn        int    `json:"expires_in"`
	Scope            string `json:"scope"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// postTokenWithDPoP POSTs form-encoded parameters to /sso/token with an EdDSA
// DPoP proof header, automatically updating state.DPoPNonce and retrying once
// on HTTP 400 use_dpop_nonce.
func (s *Store) postTokenWithDPoP(ctx context.Context, priv ed25519.PrivateKey, state *authState, form url.Values, authErrCode shop.ErrorCode) (*tokenResponse, error) {
	tokenURL := joinURL(s.endpoints.authBaseURL, "/sso/token")

	for attempt := 0; attempt < 2; attempt++ {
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

		// Retry once on DPoP nonce challenge only when the server returned a
		// distinct fresh nonce.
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

func (s *Store) mintCookie(ctx context.Context, priv ed25519.PrivateKey, state *authState, requestedTokenType string) error {
	if state.RefreshToken == "" {
		return shop.Errorf(shop.ErrAuthExpired, "refresh token missing; run 'shop login --store %s' again", s.handle)
	}

	form := url.Values{
		"grant_type":           {grantTypeTokenExchange},
		"client_id":            {clientID},
		"subject_token_type":   {tokenTypeRefreshToken},
		"subject_token":        {state.RefreshToken},
		"requested_token_type": {requestedTokenType},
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
		return shop.Errorf(shop.ErrAuthExpired, "rakuten cookie exchange (%s) returned empty value", requestedTokenType)
	}

	expiry := computeExpiry(s.now(), tok.ExpiresIn, defaultCookieTTL)
	switch requestedTokenType {
	case cookieTokenTypeRz:
		next.RzCookie = tok.AccessToken
		next.RzExpiry = expiry
	case cookieTokenTypeRa:
		next.RaCookie = tok.AccessToken
		next.RaExpiry = expiry
	case cookieTokenTypeRb:
		next.RbCookie = tok.AccessToken
		next.RbExpiry = expiry
	}

	if err := s.saveAuth(&next); err != nil {
		return err
	}
	*state = next

	return nil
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
	if name := strings.TrimSpace(c.Name); name != "" {
		return name
	}

	return strings.TrimSpace(strings.TrimSpace(c.FamilyName) + " " + strings.TrimSpace(c.GivenName))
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
	PointInfo *memberPointInfo `json:"pointInfo,omitempty"`
}

type memberBasicInfo struct {
	LastName  string `json:"lastName,omitempty"`
	FirstName string `json:"firstName,omitempty"`
	NickName  string `json:"nickName,omitempty"`
	Email     string `json:"email,omitempty"`
}

type memberPointInfo struct {
	HoldingPoint int64 `json:"holdingPoint,omitempty"`
	FixedPoint   int   `json:"fixedPoint,omitempty"`
	LimitedPoint int   `json:"limitedPoint,omitempty"`
	Rank         int   `json:"rank,omitempty"`
}

func formatMemberName(b *memberBasicInfo) string {
	if b == nil {
		return ""
	}
	full := strings.TrimSpace(strings.TrimSpace(b.LastName) + " " + strings.TrimSpace(b.FirstName))
	if full != "" {
		return full
	}

	return strings.TrimSpace(b.NickName)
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
