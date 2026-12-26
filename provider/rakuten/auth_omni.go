package rakuten

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/saucesteals/shop"
)

const (
	omniUILocale = "ja-JP"

	omniPageLoginStart            = "LOGIN_START"
	omniPageLoginCompletePassword = "LOGIN_COMPLETE_PASSWORD"

	omniChallengeEmpty = 0
)

// Challenge holds the server-issued r10-challenger response from POST /util/gc.
type Challenge struct {
	ClientID   string
	TrackingID string
	PageType   string
	Lang       string
	CData      string
	MData      string
	Token      string
	CType      int
	CID        string
}

// ChallengeSession holds per-login solver state for a single Omni login flow.
// Wire-encoded JSON payloads use json.RawMessage so callers preserve exact key
// order verbatim. Returning nil omits that field or skips the optional step.
type ChallengeSession interface {
	// Rat returns the JSON-encoded rat payload sent to /util/gc and /v2/login/start.
	Rat() json.RawMessage
	// Bio returns the JSON-encoded bio counters sent to /v2/login/start.
	Bio() json.RawMessage
	// Solve resolves a challenge returned by POST /util/gc and returns cres.
	Solve(ctx context.Context, ch Challenge) (cres string, err error)
	// TelemetryPush returns the optional JSON payload POSTed to
	// {challengerAPIBaseURL}/p?tracking_id=... between /v2/login/start and
	// LOGIN_COMPLETE_PASSWORD. Returning nil skips the push.
	TelemetryPush(cid string) json.RawMessage
}

// ChallengeProvider creates a per-login ChallengeSession for Omni login.
type ChallengeProvider interface {
	NewSession(ctx context.Context, trackingID, lang string) (ChallengeSession, error)
}

var (
	defaultChallengeProviderMu sync.RWMutex
	defaultChallengeProvider   ChallengeProvider
)

// SetDefaultChallengeProvider registers a package-wide ChallengeProvider used
// by Store.Login(username, password) when no per-store provider is configured.
// Call this from an init() or test setup to route CLI and Store logins through
// auth_omni.go with a custom solver. Passing nil clears it.
func SetDefaultChallengeProvider(p ChallengeProvider) {
	defaultChallengeProviderMu.Lock()
	defaultChallengeProvider = p
	defaultChallengeProviderMu.Unlock()
}

func getDefaultChallengeProvider() ChallengeProvider {
	defaultChallengeProviderMu.RLock()
	defer defaultChallengeProviderMu.RUnlock()
	return defaultChallengeProvider
}

// SetChallengeProvider configures the ChallengeProvider used for request-based
// Omni login on this Store, overriding any package-wide default. Passing nil
// clears the per-store override.
func (s *Store) SetChallengeProvider(p ChallengeProvider) {
	s.mu.Lock()
	s.challengeProvider = p
	s.mu.Unlock()
}

func (s *Store) activeChallengeProvider() ChallengeProvider {
	s.mu.Lock()
	p := s.challengeProvider
	s.mu.Unlock()
	if p != nil {
		return p
	}
	return getDefaultChallengeProvider()
}

func (s *Store) hasChallengeProvider() bool {
	return s.activeChallengeProvider() != nil
}

func (s *Store) newChallengeSession(ctx context.Context, trackingID, lang string) (ChallengeSession, error) {
	p := s.activeChallengeProvider()
	if p == nil {
		return defaultChallengeSession{}, nil
	}
	sess, err := p.NewSession(ctx, trackingID, lang)
	if err != nil {
		return nil, err
	}
	if sess == nil {
		return defaultChallengeSession{}, nil
	}
	return sess, nil
}

type defaultChallengeSession struct{}

func (defaultChallengeSession) Rat() json.RawMessage                 { return nil }
func (defaultChallengeSession) Bio() json.RawMessage                 { return nil }
func (defaultChallengeSession) TelemetryPush(string) json.RawMessage { return nil }

func (defaultChallengeSession) Solve(_ context.Context, ch Challenge) (string, error) {
	if ch.CType == omniChallengeEmpty {
		return "", nil
	}
	return "", shop.Errorf(
		shop.ErrAuthFailed,
		"rakuten r10-challenger issued %s challenge (ctype=%d) for %s; no solver configured (use browser login or SetChallengeProvider)",
		omniChallengeTypeName(ch.CType), ch.CType, ch.PageType,
	).WithDetails(map[string]any{
		"ctype":         ch.CType,
		"challengeType": omniChallengeTypeName(ch.CType),
		"pageType":      ch.PageType,
		"token":         ch.Token,
		"cid":           ch.CID,
	})
}

// --- Omni JSON wire types (matching live login.account.rakuten.com traffic) ---

type omniAuthorizeRequest struct {
	ClientID                   string `json:"client_id"`
	RedirectURI                string `json:"redirect_uri"`
	Scope                      string `json:"scope"`
	ResponseType               string `json:"response_type"`
	UILocales                  string `json:"ui_locales"`
	State                      string `json:"state"`
	MaxAge                     any    `json:"max_age"`
	Nonce                      string `json:"nonce"`
	Display                    string `json:"display"`
	CodeChallenge              string `json:"code_challenge"`
	CodeChallengeMethod        string `json:"code_challenge_method"`
	R10RequiredClaims          string `json:"r10_required_claims"`
	R10Audience                string `json:"r10_audience"`
	R10JIDServiceID            string `json:"r10_jid_service_id"`
	R10PreferredAuthentication any    `json:"r10_preferred_authentication"`
	R10GuestLogin              bool   `json:"r10_guest_login"`
	R10DisableIntra            bool   `json:"r10_disable_intra"`
	R10ForceAccount            any    `json:"r10_force_account"`
	R10OwnScope                any    `json:"r10_own_scope"`
	R10Rejection               any    `json:"r10_rejection"`
	Token                      any    `json:"token"`
	R10ClientProfile           string `json:"r10_client_profile"`
	Resource                   string `json:"resource"`
}

func buildOmniAuthorizeRequest(codeChallenge, oauthState string) omniAuthorizeRequest {
	return omniAuthorizeRequest{
		ClientID:            clientID,
		RedirectURI:         redirectURI,
		Scope:               riamScope,
		ResponseType:        "code",
		UILocales:           omniUILocale,
		State:               oauthState,
		Display:             "page",
		CodeChallenge:       codeChallenge,
		CodeChallengeMethod: "S256",
		R10GuestLogin:       false,
		R10DisableIntra:     true,
		R10ClientProfile:    riamProfile,
		Resource:            riamResource,
	}
}

type omniChallengeField struct {
	Cres  string `json:"cres"`
	Token string `json:"token"`
}

type omniLoginInitRequest struct {
	AuthorizeRequest omniAuthorizeRequest `json:"authorize_request"`
}

type omniGCRequest struct {
	PageType string          `json:"page_type"`
	Lang     string          `json:"lang"`
	Rat      json.RawMessage `json:"rat,omitempty"`
}

type omniGCResponse struct {
	CData string `json:"cdata"`
	MData string `json:"mdata,omitempty"`
	Token string `json:"token,omitempty"`
}

type omniLoginStartRequest struct {
	UserID            string               `json:"user_id"`
	Type              *string              `json:"type"`
	LinkageToken      string               `json:"linkage_token"`
	WithoutSSO        bool                 `json:"without_sso"`
	AuthorizeRequest  omniAuthorizeRequest `json:"authorize_request"`
	Challenge         omniChallengeField   `json:"challenge"`
	Bio               json.RawMessage      `json:"bio,omitempty"`
	Rat               json.RawMessage      `json:"rat,omitempty"`
	WebAuthnSupported bool                 `json:"webauthn_supported"`
}

type omniLoginStartSwitchRequest struct {
	Token     string             `json:"token"`
	Type      string             `json:"type"`
	Challenge omniChallengeField `json:"challenge"`
}

type omniLoginCompleteRequest struct {
	UserKey                  string             `json:"user_key"`
	Token                    string             `json:"token"`
	TrustDevice              bool               `json:"trust_device"`
	RevokeToken              any                `json:"revoke_token"`
	Challenge                omniChallengeField `json:"challenge"`
	PasskeyCreationRequested bool               `json:"passkey_creation_requested"`
}

type omniAPIError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type omniLoginStepResponse struct {
	UserID      string          `json:"user_id,omitempty"`
	Token       string          `json:"token,omitempty"`
	Type        string          `json:"type,omitempty"`
	Types       []string        `json:"types,omitempty"`
	RedirectURI string          `json:"redirect_uri,omitempty"`
	Payload     json.RawMessage `json:"payload,omitempty"`
	Action      string          `json:"action,omitempty"`
	Error       *omniAPIError   `json:"error,omitempty"`
}

// --- Omni login session & flow ---

type omniSession struct {
	store      *Store
	authOrigin *url.URL
	cookies    *cartSession
	trackingID string
	sticky     string
}

func (s *Store) newOmniSession() (*omniSession, error) {
	authOrigin, err := url.Parse(s.endpoints.authBaseURL)
	if err != nil || authOrigin.Scheme == "" || authOrigin.Host == "" {
		return nil, shop.Errorf(shop.ErrInternal, "invalid rakuten auth base URL %q", s.endpoints.authBaseURL)
	}
	return &omniSession{
		store:      s,
		authOrigin: authOrigin,
		cookies:    s.initCartSession(""),
	}, nil
}

func (o *omniSession) originHeader() string {
	return o.authOrigin.Scheme + "://" + o.authOrigin.Host
}

func (o *omniSession) absorbHeaders(reqURL *url.URL, hdr http.Header) {
	o.cookies.absorbSetCookies(reqURL, hdr.Values("Set-Cookie"))
	if sticky := strings.TrimSpace(hdr.Get("X-Membership-Sticky")); sticky != "" {
		o.sticky = sticky
	}
	if o.trackingID == "" {
		if cid := strings.TrimSpace(hdr.Get("X-Correlation-ID")); cid != "" {
			o.trackingID = cid
		}
	}
}

// loginWithOmni performs a request-based Rakuten Omni password login
// (GET /sso/authorize -> POST /v2/login -> POST /util/gc -> POST /v2/login/start
// -> optional /v1.0/p telemetry push -> POST /util/gc -> POST /v2/login/complete
// -> RIAM PKCE+DPoP /sso/token + cookie minting), persisting captured SSO
// cookies (OSSO/OSAT) so checkout silent SSO runs purely over HTTP.
func (s *Store) loginWithOmni(ctx context.Context, username, password string) (*shop.LoginResult, error) {
	if err := s.acquireTokenSem(ctx); err != nil {
		return nil, err
	}
	defer s.releaseTokenSem()

	now := s.now()
	seed, _ := generateKeyPair()
	verifier, _ := generatePKCE()
	pendingState := &authState{
		State:            statePending,
		KeySeed:          base64.RawURLEncoding.EncodeToString(seed),
		CodeVerifier:     verifier,
		OAuthState:       generateState(),
		PendingExpiresAt: now.Add(pendingChallengeTTL).UTC().Format(time.RFC3339),
	}

	omni, err := s.newOmniSession()
	if err != nil {
		return nil, err
	}

	codeChallenge := pkceChallenge(pendingState.CodeVerifier)
	authURL := s.buildAuthorizeURL(codeChallenge, pendingState.OAuthState)

	// Step 1: Open /sso/authorize (sets ODID cookie and X-Correlation-ID).
	if directCB, err := omni.bootstrapAuthorize(ctx, authURL); err != nil {
		return nil, err
	} else if directCB != "" {
		return s.completeLogin(ctx, pendingState, directCB, "", "", omni.cookies.exportCookies())
	}

	solver, err := s.newChallengeSession(ctx, omni.trackingID, omniUILocale)
	if err != nil {
		return nil, err
	}

	authReq := buildOmniAuthorizeRequest(codeChallenge, pendingState.OAuthState)

	// Step 2: Initialize login session server-side.
	if _, err := omni.postJSON(ctx, "/v2/login", omniLoginInitRequest{AuthorizeRequest: authReq}); err != nil {
		return nil, err
	}

	// Step 3: Mint & resolve LOGIN_START challenge.
	startCh, startCres, err := omni.solveStepChallenge(ctx, solver, omniPageLoginStart)
	if err != nil {
		return nil, err
	}

	// Step 4: Submit username with type=null (matches live Omni SPA).
	var startResp omniLoginStepResponse
	startReq := omniLoginStartRequest{
		UserID:            username,
		AuthorizeRequest:  authReq,
		Challenge:         omniChallengeField{Cres: startCres, Token: startCh.Token},
		Bio:               rawJSONOrNil(solver.Bio()),
		Rat:               rawJSONOrNil(solver.Rat()),
		WebAuthnSupported: false,
	}
	if err := omni.postJSONInto(ctx, "/v2/login/start", startReq, &startResp); err != nil {
		return nil, err
	}
	if startResp.Error != nil {
		return nil, mapOmniLoginError(startResp.Error)
	}
	if cb, done, err := omni.resolveStepRedirect(ctx, &startResp); err != nil {
		return nil, err
	} else if done {
		return s.completeLogin(ctx, pendingState, cb, "", "", omni.cookies.exportCookies())
	}
	if startResp.Action != "" {
		return nil, shop.Errorf(shop.ErrAuthFailed, "rakuten login requires interactive action %q; %s", startResp.Action, s.reloginHint())
	}

	flowToken := strings.TrimSpace(startResp.Token)
	if flowToken == "" {
		return nil, shop.Errorf(shop.ErrAuthFailed, "rakuten /v2/login/start returned no flow token")
	}

	// Switch to password when another auth method is primary and password is offered.
	if startResp.Type != "" && startResp.Type != "password" {
		if !slices.Contains(startResp.Types, "password") {
			return nil, shop.Errorf(shop.ErrAuthFailed, "rakuten account requires %q authentication (password login not offered); %s", startResp.Type, s.reloginHint())
		}
		switchCh, switchCres, err := omni.solveStepChallenge(ctx, solver, omniPageLoginStart)
		if err != nil {
			return nil, err
		}
		var switchResp omniLoginStepResponse
		if err := omni.postJSONInto(ctx, "/v2/login/start/switch", omniLoginStartSwitchRequest{
			Token:     flowToken,
			Type:      "password",
			Challenge: omniChallengeField{Cres: switchCres, Token: switchCh.Token},
		}, &switchResp); err != nil {
			return nil, err
		}
		if switchResp.Error != nil {
			return nil, mapOmniLoginError(switchResp.Error)
		}
		if tok := strings.TrimSpace(switchResp.Token); tok != "" {
			flowToken = tok
		}
	}

	// Optional telemetry push to {challengerAPIBaseURL}/p (best-effort, matching <r10-challenger>).
	if payload := rawJSONOrNil(solver.TelemetryPush(startCh.CID)); len(payload) > 0 {
		omni.pushTelemetryBestEffort(ctx, payload)
	}

	// Step 5: Mint & resolve LOGIN_COMPLETE_PASSWORD challenge.
	completeCh, completeCres, err := omni.solveStepChallenge(ctx, solver, omniPageLoginCompletePassword)
	if err != nil {
		return nil, err
	}

	// Step 6: Submit password and capture SSO cookies + OAuth callback.
	var completeResp omniLoginStepResponse
	completeReq := omniLoginCompleteRequest{
		UserKey:   strings.TrimSpace(password),
		Token:     flowToken,
		Challenge: omniChallengeField{Cres: completeCres, Token: completeCh.Token},
	}
	if err := omni.postJSONInto(ctx, "/v2/login/complete", completeReq, &completeResp); err != nil {
		return nil, err
	}
	if completeResp.Error != nil {
		return nil, mapOmniLoginError(completeResp.Error)
	}
	if cb, done, err := omni.resolveStepRedirect(ctx, &completeResp); err != nil {
		return nil, err
	} else if done {
		return s.completeLogin(ctx, pendingState, cb, "", "", omni.cookies.exportCookies())
	}
	if completeResp.Action != "" {
		return nil, shop.Errorf(shop.ErrAuthFailed, "rakuten login requires interactive action %q; %s", completeResp.Action, s.reloginHint())
	}
	return nil, shop.Errorf(shop.ErrAuthFailed, "rakuten /v2/login/complete returned no OAuth redirect")
}

// --- Omni HTTP transport helpers ---

func (o *omniSession) bootstrapAuthorize(ctx context.Context, rawAuthURL string) (string, error) {
	authURL, err := url.Parse(rawAuthURL)
	if err != nil {
		return "", shop.Errorf(shop.ErrInternal, "parse rakuten authorize URL: %v", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, authURL.String(), nil)
	if err != nil {
		return "", shop.Errorf(shop.ErrInternal, "build rakuten authorize request: %v", err)
	}
	req.Header.Set("User-Agent", webUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	req.Header.Set("Accept-Language", omniUILocale)
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Upgrade-Insecure-Requests", "1")
	if hdr := o.cookies.cookieHeaderForURL(authURL); hdr != "" {
		req.Header.Set("Cookie", hdr)
	}

	resp, err := o.store.client.Do(req)
	if err != nil {
		return "", shop.Errorf(shop.ErrNetwork, "rakuten authorize request: %v", err)
	}
	body, readErr := readResponseBody(resp, "rakuten authorize")
	_ = resp.Body.Close()

	o.absorbHeaders(authURL, resp.Header)
	if o.trackingID == "" {
		o.trackingID = newUUIDv4()
	}

	if isRedirectStatus(resp.StatusCode) {
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if isOAuthCallbackURL(loc) {
			return loc, nil
		}
		return "", shop.Errorf(shop.ErrStoreError, "rakuten authorize returned unexpected redirect (%d)", resp.StatusCode)
	}
	if readErr != nil {
		return "", readErr
	}
	if resp.StatusCode != http.StatusOK {
		return "", mapHTTPStatusError(resp.StatusCode, "rakuten authorize", truncateBody(body), false)
	}
	return "", nil
}

func (o *omniSession) solveStepChallenge(ctx context.Context, solver ChallengeSession, pageType string) (Challenge, string, error) {
	gcPath := "/util/gc?" + url.Values{
		"client_id":   {clientID},
		"tracking_id": {o.trackingID},
	}.Encode()

	var gcResp omniGCResponse
	if err := o.postJSONInto(ctx, gcPath, omniGCRequest{
		PageType: pageType,
		Lang:     omniUILocale,
		Rat:      rawJSONOrNil(solver.Rat()),
	}, &gcResp); err != nil {
		return Challenge{}, "", err
	}

	// Live /util/gc responses wrap the challenge descriptor as
	// {"status":200,"body":{"status":"OK","result":{"cid":...,"ctype":...}}},
	// the shape challengeCData was verified against from real traffic.
	var cdata challengeCData
	if strings.TrimSpace(gcResp.CData) != "" {
		_ = json.Unmarshal([]byte(gcResp.CData), &cdata)
	}

	ch := Challenge{
		ClientID:   clientID,
		TrackingID: o.trackingID,
		PageType:   pageType,
		Lang:       omniUILocale,
		CData:      gcResp.CData,
		MData:      gcResp.MData,
		Token:      gcResp.Token,
		CType:      cdata.Body.Result.CType,
		CID:        cdata.Body.Result.CID,
	}
	cres, err := solver.Solve(ctx, ch)
	if err != nil {
		return Challenge{}, "", err
	}
	return ch, cres, nil
}

func (o *omniSession) pushTelemetryBestEffort(ctx context.Context, payload json.RawMessage) {
	base := strings.TrimRight(o.store.endpoints.challengerAPIBaseURL, "/")
	if base == "" {
		return
	}
	endpoint := base + "/p?tracking_id=" + url.QueryEscape(o.trackingID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return
	}
	origin := o.originHeader()
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", omniUILocale)
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/")
	req.Header.Set("User-Agent", webUserAgent)
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Dest", "empty")

	resp, err := o.store.client.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
}

func (o *omniSession) postJSONInto(ctx context.Context, path string, body any, dest any) error {
	raw, err := o.postJSON(ctx, path, body)
	if err != nil {
		return err
	}
	if dest == nil || len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dest); err != nil {
		return shop.Errorf(shop.ErrInternal, "parse rakuten %s response: %v", path, err)
	}
	return nil
}

func (o *omniSession) postJSON(ctx context.Context, path string, body any) ([]byte, error) {
	payload, err := marshalOmniJSON(body)
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "marshal rakuten %s request: %v", path, err)
	}
	reqURL, err := url.Parse(joinURL(o.store.endpoints.authBaseURL, path))
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "parse rakuten %s URL: %v", path, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, reqURL.String(), bytes.NewReader(payload))
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "build rakuten %s request: %v", path, err)
	}
	origin := o.originHeader()
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", omniUILocale)
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", origin+"/")
	req.Header.Set("User-Agent", webUserAgent)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	if o.trackingID != "" {
		req.Header.Set("X-Correlation-ID", o.trackingID)
		req.Header.Set("X-Device-Touch-Capable", "true")
	}
	if o.sticky != "" {
		req.Header.Set("X-Membership-Sticky", o.sticky)
	}
	if hdr := o.cookies.cookieHeaderForURL(reqURL); hdr != "" {
		req.Header.Set("Cookie", hdr)
	}

	resp, err := o.store.client.Do(req)
	if err != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "rakuten %s request: %v", path, err)
	}
	raw, readErr := readResponseBody(resp, "rakuten "+path)
	_ = resp.Body.Close()

	o.absorbHeaders(reqURL, resp.Header)

	if readErr != nil {
		return nil, readErr
	}
	if resp.StatusCode != http.StatusOK {
		var errBody struct {
			Error *omniAPIError `json:"error"`
		}
		if json.Unmarshal(raw, &errBody) == nil && errBody.Error != nil && (errBody.Error.Code != "" || errBody.Error.Message != "") {
			return nil, mapOmniLoginError(errBody.Error)
		}
		return nil, mapHTTPStatusError(resp.StatusCode, "rakuten "+path, truncateBody(raw), false)
	}
	return raw, nil
}

// resolveStepRedirect extracts the OAuth callback URL from a v2/login/start or
// v2/login/complete response. When redirect_uri points to authBaseURL (such as
// /sso/authorize?...&prompt=none), it follows the hop with the captured SSO
// cookies to observe the 302 Location custom-scheme callback.
func (o *omniSession) resolveStepRedirect(ctx context.Context, resp *omniLoginStepResponse) (string, bool, error) {
	if cb := extractCallbackFromOmniPayload(resp.Payload); cb != "" {
		return cb, true, nil
	}
	rawRedirect := strings.TrimSpace(resp.RedirectURI)
	if rawRedirect == "" {
		return "", false, nil
	}
	if isOAuthCallbackURL(rawRedirect) {
		return rawRedirect, true, nil
	}

	nextURL, err := o.authOrigin.Parse(rawRedirect)
	if err != nil {
		return "", false, shop.Errorf(shop.ErrStoreError, "rakuten login returned invalid redirect_uri")
	}
	cb, err := o.followAuthorizeRedirect(ctx, nextURL)
	if err != nil {
		return "", false, err
	}
	return cb, true, nil
}

func (o *omniSession) followAuthorizeRedirect(ctx context.Context, startURL *url.URL) (string, error) {
	currentURL := startURL
	for range maxCartRedirects {
		if currentURL == nil || currentURL.User != nil ||
			!strings.EqualFold(currentURL.Scheme, o.authOrigin.Scheme) ||
			!strings.EqualFold(currentURL.Host, o.authOrigin.Host) {
			return "", shop.Errorf(shop.ErrStoreError, "rakuten login redirect targeted unexpected host %q", currentURL.Host)
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL.String(), nil)
		if err != nil {
			return "", shop.Errorf(shop.ErrInternal, "build rakuten authorize redirect request: %v", err)
		}
		req.Header.Set("User-Agent", webUserAgent)
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		req.Header.Set("Accept-Language", omniUILocale)
		if hdr := o.cookies.cookieHeaderForURL(currentURL); hdr != "" {
			req.Header.Set("Cookie", hdr)
		}

		resp, err := o.store.client.Do(req)
		if err != nil {
			return "", shop.Errorf(shop.ErrNetwork, "rakuten authorize redirect: %s", sanitizeCallbackError(err))
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()

		o.absorbHeaders(currentURL, resp.Header)

		if !isRedirectStatus(resp.StatusCode) {
			return "", shop.Errorf(shop.ErrAuthFailed, "rakuten authorize redirect did not issue OAuth callback (status %d)", resp.StatusCode)
		}
		loc := strings.TrimSpace(resp.Header.Get("Location"))
		if loc == "" {
			return "", shop.Errorf(shop.ErrStoreError, "rakuten authorize redirect missing Location header")
		}
		if isOAuthCallbackURL(loc) {
			return loc, nil
		}
		nextURL, err := currentURL.Parse(loc)
		if err != nil {
			return "", shop.Errorf(shop.ErrStoreError, "rakuten authorize redirect returned invalid Location header")
		}
		currentURL = nextURL
	}
	return "", shop.Errorf(shop.ErrStoreError, "rakuten authorize redirect exceeded %d hops", maxCartRedirects)
}

func isOAuthCallbackURL(raw string) bool {
	if !strings.HasPrefix(raw, redirectURI+"?") {
		return false
	}
	u, err := url.Parse(raw)
	if err != nil {
		return false
	}
	q := u.Query()
	return strings.TrimSpace(q.Get("code")) != "" || strings.TrimSpace(q.Get("error")) != ""
}

func extractCallbackFromOmniPayload(payload json.RawMessage) string {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}

	var pairs []string
	if json.Unmarshal(trimmed, &pairs) == nil && len(pairs) > 0 {
		vals := url.Values{}
		for _, pair := range pairs {
			if k, v, ok := strings.Cut(pair, "="); ok {
				vals.Set(strings.TrimSpace(k), strings.TrimSpace(v))
			}
		}
		if vals.Get("code") != "" {
			return redirectURI + "?" + vals.Encode()
		}
	}

	var obj struct {
		Code  string `json:"code"`
		State string `json:"state"`
	}
	if json.Unmarshal(trimmed, &obj) == nil && strings.TrimSpace(obj.Code) != "" {
		vals := url.Values{"code": {strings.TrimSpace(obj.Code)}}
		if st := strings.TrimSpace(obj.State); st != "" {
			vals.Set("state", st)
		}
		return redirectURI + "?" + vals.Encode()
	}
	return ""
}

func marshalOmniJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func rawJSONOrNil(raw json.RawMessage) json.RawMessage {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		return trimmed
	}
	return nil
}

func omniChallengeTypeName(ctype int) string {
	switch ctype {
	case 0:
		return "EMPTY"
	case 1, 3, 7, 15:
		return "CAPTCHA"
	case 31, 63:
		return "VIBER"
	case 127, 128, 129:
		return "POW"
	case 255, 511:
		return "SMS"
	case 4095:
		return "COMBINED"
	case 8191:
		return "HONEYPOT"
	case 16383:
		return "FAIL"
	default:
		return "UNKNOWN"
	}
}

func mapOmniLoginError(apiErr *omniAPIError) *shop.Error {
	code := strings.TrimSpace(apiErr.Code)
	msg := strings.TrimSpace(apiErr.Message)
	switch code {
	case "invalid_credentials", "wrong_password", "password_incorrect", "user_not_found", "invalid_user":
		return shop.Errorf(shop.ErrAuthFailed, "rakuten rejected login credentials (%s)", code)
	case "challenge_failed", "invalid_challenge", "challenge_expired":
		return shop.Errorf(shop.ErrAuthFailed, "rakuten rejected r10-challenger verification (%s)", code)
	case "too_many_attempts", "rate_limited", "locked":
		return shop.Errorf(shop.ErrRateLimited, "rakuten rate limited login (%s)", code)
	}
	if msg != "" && code != "" {
		return shop.Errorf(shop.ErrAuthFailed, "rakuten login failed (%s): %s", code, msg)
	}
	return shop.Errorf(shop.ErrAuthFailed, "rakuten login failed (%s)", cmp.Or(code, msg, "unknown_error"))
}
