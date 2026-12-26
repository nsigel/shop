package rakuten

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/saucesteals/shop"
)

// Headless Omni login: drives login.account.rakuten.com's v2/login APIs the
// same way the Elm SPA does, solving the r10-challenger PoW challenges in
// between, so a username/password login needs no browser.

// loginAPIRequest is the body of POST /v2/login, which initializes the login
// session server-side and validates the OAuth authorize context.
type loginAPIRequest struct {
	AuthorizeRequest authorizeRequest `json:"authorize_request"`
}

// loginStartRequest is the body of POST /v2/login/start.
type loginStartRequest struct {
	UserID            string           `json:"user_id"`
	Type              *string          `json:"type"`
	LinkageToken      string           `json:"linkage_token"`
	WithoutSSO        bool             `json:"without_sso"`
	AuthorizeRequest  authorizeRequest `json:"authorize_request"`
	Challenge         challengeField   `json:"challenge"`
	Bio               bioCounters      `json:"bio"`
	Rat               ratPayload       `json:"rat"`
	WebAuthnSupported bool             `json:"webauthn_supported"`
}

// loginCompleteRequest is the body of POST /v2/login/complete.
type loginCompleteRequest struct {
	UserKey                  string         `json:"user_key"`
	Token                    string         `json:"token"`
	TrustDevice              bool           `json:"trust_device"`
	RevokeToken              any            `json:"revoke_token"`
	Challenge                challengeField `json:"challenge"`
	PasskeyCreationRequested bool           `json:"passkey_creation_requested"`
}

// challengeField is the challenge answer validated by the login APIs.
type challengeField struct {
	Cres  string `json:"cres"`
	Token string `json:"token"`
}

// authorizeRequest mirrors the SPA's authorize_request object with the exact
// field order observed in live traffic.
type authorizeRequest struct {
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

// loginStartResponse is the parsed v2/login/start body.
type loginStartResponse struct {
	UserID string   `json:"user_id"`
	Token  string   `json:"token"`
	Type   string   `json:"type"`
	Types  []string `json:"types"`
}

// loginCompleteResponse is the parsed v2/login/complete body. On success the
// SPA receives redirect_uri (plus a payload with the OAuth response
// parameters); on failure an error object.
type loginCompleteResponse struct {
	RedirectURI string          `json:"redirect_uri"`
	Payload     json.RawMessage `json:"payload"`
	Error       *loginAPIError  `json:"error"`
}

type loginAPIError struct {
	Code       string          `json:"code"`
	Message    string          `json:"message"`
	CodeExpiry json.RawMessage `json:"code_expiry"`
	Action     json.RawMessage `json:"action"`
	Token      string          `json:"token"`
	Email      string          `json:"email"`
}

// pushBioCounters mirrors the web component's ChallengerEventData field order
// (constructor order), which differs from the login APIs' bio encoding.
type pushBioCounters struct {
	StartTime int64 `json:"start_time"`
	MC        int   `json:"mc"`
	MM        int   `json:"mm"`
	KP        int   `json:"kp"`
	TS        int   `json:"ts"`
}

// pushBotD is the BotD verdict the web component collects and ships with the
// telemetry push.
type pushBotD struct {
	IsBot   bool   `json:"isBot"`
	BotType string `json:"botType"`
}

// pushRequest is the body the web component POSTs to {capi}/p through
// Utils.cFetch (text/plain content type).
type pushRequest struct {
	CID  string          `json:"cid"`
	Bio  pushBioCounters `json:"bio"`
	BotD pushBotD        `json:"botd"`
}

// pushChallengeTelemetry fires the web component's getData() telemetry push
// (bio counters plus BotD verdict) directly to the challenger API, the way the
// browser does between login/start and the password-step challenge mint.
// Failures are surfaced to the caller but are telemetry-only.
func (s *Store) pushChallengeTelemetry(ctx context.Context, cid, trackingID string, bio bioCounters) error {
	if cid == "" {
		return nil
	}
	base := strings.TrimRight(s.endpoints.challengerAPIBaseURL, "/")
	endpoint := base + "/p?tracking_id=" + url.QueryEscape(trackingID)

	body, err := marshalFPJSON(pushRequest{
		CID:  cid,
		Bio:  pushBioCounters{StartTime: bio.StartTime, MC: bio.MC, MM: bio.MM, KP: bio.KP, TS: bio.TS},
		BotD: pushBotD{IsBot: false, BotType: ""},
	})
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "marshal rakuten telemetry push: %v", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "build rakuten telemetry push: %v", err)
	}
	setLoginAPIHeaders(req, s.endpoints.authBaseURL, nil)
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	req.Header.Set("Origin", strings.TrimRight(s.endpoints.authBaseURL, "/"))

	resp, err := s.client.Do(req)
	if err != nil {
		return shop.Errorf(shop.ErrNetwork, "rakuten telemetry push: %v", err)
	}
	raw, readErr := readResponseBody(resp, "rakuten telemetry push")
	closeErr := resp.Body.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return shop.Errorf(shop.ErrNetwork, "close rakuten telemetry push: %v", closeErr)
	}
	if resp.StatusCode != http.StatusOK {
		return mapHTTPStatusError(resp.StatusCode, "rakuten telemetry push", truncateBody(raw), false)
	}
	return nil
}

// loginWithPassword runs the headless Omni login end-to-end: it solves the
// r10-challenger PoW challenges, submits the credentials through the v2/login
// APIs, and exchanges the resulting authorization code via completeLogin.
func (s *Store) loginWithPassword(ctx context.Context, username, password string) (*shop.LoginResult, error) {
	if err := s.acquireTokenSem(ctx); err != nil {
		return nil, err
	}
	defer s.releaseTokenSem()

	callback, err := s.headlessLogin(ctx, username, password)
	if err != nil {
		return nil, err
	}

	state, err := s.loadAuth()
	if err != nil {
		return nil, err
	}
	return s.completeLogin(ctx, state, callback, "", "", nil)
}

// headlessLogin performs the full Omni password login flow without a browser:
//
//	GET  /sso/authorize            (opens the OAuth session, sets ODID)
//	POST /v2/login                  (validates the authorize context)
//	POST /util/gc LOGIN_START       (mints PoW challenge + token)
//	POST /v2/login/start            (submits cres + token, username)
//	POST /util/gc LOGIN_COMPLETE_PASSWORD
//	POST /v2/login/complete         (submits password + fresh cres + token)
//
// On success it returns the RIAM OAuth callback URL carrying the authorization
// code, ready for completeLogin.
func (s *Store) headlessLogin(ctx context.Context, username, password string) (string, error) {
	state, err := s.startHeadlessOAuthState()
	if err != nil {
		return "", err
	}

	authorizeURL := s.buildAuthorizeURL(pkceChallenge(state.CodeVerifier), state.OAuthState)
	cookies, err := s.openAuthorizeSession(ctx, authorizeURL)
	if err != nil {
		return "", err
	}

	// The SPA uses an independent correlation UUID as tracking_id, distinct
	// from the OAuth state.
	trackingID := newUUIDv4()
	now := s.now()
	authReq := authorizeRequest{
		ClientID:            clientID,
		RedirectURI:         redirectURI,
		Scope:               riamScope,
		ResponseType:        "code",
		UILocales:           s.challengeLang(),
		State:               state.OAuthState,
		Nonce:               "",
		Display:             "page",
		CodeChallenge:       pkceChallenge(state.CodeVerifier),
		CodeChallengeMethod: "S256",
		R10RequiredClaims:   "",
		R10GuestLogin:       false,
		R10DisableIntra:     true,
		R10ClientProfile:    riamProfile,
		Resource:            riamResource,
	}

	// Initialize the login session (validates client_id/redirect_uri/scope).
	if _, err := s.postLoginAPI(ctx, http.MethodPost, "/v2/login", loginAPIRequest{AuthorizeRequest: authReq}, trackingID, cookies); err != nil {
		return "", err
	}

	rat := androidRat(defaultAndroidProfile())
	bio := newBioCounters(now.UnixMilli())

	// Mint and solve the LOGIN_START challenge.
	startChallenge, err := s.getChallenge(ctx, pageTypeLoginStart, trackingID, rat, cookies)
	if err != nil {
		return "", err
	}
	startSolution, err := s.solveChallenge(startChallenge)
	if err != nil {
		return "", err
	}

	// Submit the username with the solved challenge.
	startResp := loginStartResponse{}
	startBody := loginStartRequest{
		UserID:            username,
		AuthorizeRequest:  authReq,
		Challenge:         challengeField{Cres: startSolution.Cres, Token: startChallenge.Token},
		Bio:               bio,
		Rat:               rat,
		WebAuthnSupported: false,
	}
	if err := s.postLoginAPIInto(ctx, "/v2/login/start", startBody, trackingID, cookies, &startResp); err != nil {
		return "", err
	}
	if startResp.Type != "password" {
		return "", shop.Errorf(shop.ErrAuthFailed,
			"rakuten account requires interactive step-up %q; use 'shop login --store %s browser=true'",
			startResp.Type, s.handle)
	}
	if startResp.Token == "" {
		return "", shop.Errorf(shop.ErrAuthFailed, "rakuten login start returned no session token")
	}

	// Fire the web component's telemetry push (bio + BotD) with the
	// login/start challenge cid, exactly like the browser's getData().
	// Telemetry-only: the login APIs do not gate on this push.
	_ = s.pushChallengeTelemetry(ctx, startChallenge.CData.Body.Result.CID, trackingID, bio)

	// Mint and solve the LOGIN_COMPLETE_PASSWORD challenge.
	completeChallenge, err := s.getChallenge(ctx, pageTypeLoginCompletePass, trackingID, rat, cookies)
	if err != nil {
		return "", err
	}
	completeSolution, err := s.solveChallenge(completeChallenge)
	if err != nil {
		return "", err
	}

	// Submit the password with the fresh challenge answer.
	completeResp := loginCompleteResponse{}
	completeBody := loginCompleteRequest{
		UserKey:   password,
		Token:     startResp.Token,
		Challenge: challengeField{Cres: completeSolution.Cres, Token: completeChallenge.Token},
	}
	if err := s.postLoginAPIInto(ctx, "/v2/login/complete", completeBody, trackingID, cookies, &completeResp); err != nil {
		return "", err
	}
	if completeResp.Error != nil {
		return "", mapLoginAPIError(completeResp.Error)
	}

	callback := completeResp.RedirectURI
	if callback == "" && len(completeResp.Payload) > 0 {
		callback = callbackFromPayload(completeResp.Payload)
	}
	if !strings.HasPrefix(callback, redirectURI) {
		return "", shop.Errorf(shop.ErrAuthFailed, "rakuten login complete returned no oauth redirect")
	}

	return callback, nil
}

// startHeadlessOAuthState creates and persists a fresh pending OAuth state for
// the headless login flow.
func (s *Store) startHeadlessOAuthState() (*authState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	state, _, err := s.startChallengeLocked(s.now())
	if err != nil {
		return nil, err
	}
	return state, nil
}

// openAuthorizeSession GETs the /sso/authorize URL. The endpoint responds with
// the Omni SPA page and sets the ODID device cookie; the HTML itself is not
// needed by the headless flow.
func (s *Store) openAuthorizeSession(ctx context.Context, authorizeURL string) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, authorizeURL, nil)
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "build rakuten authorize request: %v", err)
	}
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8,application/signed-exchange;v=b3;q=0.7")
	req.Header.Set("Accept-Language", "en-US")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Upgrade-Insecure-Requests", "1")

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "rakuten authorize page: %v", err)
	}
	_, readErr := readResponseBody(resp, "rakuten authorize page")
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "close rakuten authorize response: %v", closeErr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, mapHTTPStatusError(resp.StatusCode, "rakuten authorize page", "", false)
	}

	cookies := map[string]string{}
	for _, c := range resp.Cookies() {
		cookies[c.Name] = c.Value
	}
	return cookies, nil
}

// postLoginAPI sends a JSON POST to a v2/login endpoint and discards the body.
func (s *Store) postLoginAPI(ctx context.Context, method, path string, body any, trackingID string, cookies map[string]string) ([]byte, error) {
	return s.postLoginAPICall(ctx, method, path, body, trackingID, cookies)
}

// postLoginAPIInto sends a JSON POST and decodes the response into dest.
func (s *Store) postLoginAPIInto(ctx context.Context, path string, body any, trackingID string, cookies map[string]string, dest any) error {
	raw, err := s.postLoginAPICall(ctx, http.MethodPost, path, body, trackingID, cookies)
	if err != nil {
		return err
	}
	if dest == nil {
		return nil
	}
	if err := json.Unmarshal(raw, dest); err != nil {
		return shop.Errorf(shop.ErrInternal, "parse rakuten %s response: %v", path, err)
	}
	return nil
}

func (s *Store) postLoginAPICall(ctx context.Context, method, path string, body any, trackingID string, cookies map[string]string) ([]byte, error) {
	payload, err := marshalFPJSON(body)
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "marshal rakuten %s request: %v", path, err)
	}

	base := strings.TrimRight(s.endpoints.authBaseURL, "/")
	req, err := http.NewRequestWithContext(ctx, method, base+path, strings.NewReader(string(payload)))
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "build rakuten %s request: %v", path, err)
	}
	setLoginAPIHeaders(req, s.endpoints.authBaseURL, cookies)
	if trackingID != "" {
		req.Header.Set("X-Correlation-ID", trackingID)
		req.Header.Set("X-Device-Touch-Capable", "true")
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "rakuten %s request: %v", path, err)
	}
	raw, readErr := readResponseBody(resp, "rakuten "+path)
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "close rakuten %s response: %v", path, closeErr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, mapHTTPStatusError(resp.StatusCode, "rakuten "+path, truncateBody(raw), false)
	}
	return raw, nil
}

// mapLoginAPIError converts a v2/login error object into a shop.Error.
func mapLoginAPIError(apiErr *loginAPIError) error {
	code := apiErr.Code
	switch code {
	case "invalid_credentials", "wrong_password", "password_incorrect", "user_not_found", "invalid_user":
		return shop.Errorf(shop.ErrAuthFailed, "rakuten rejected the login credentials (%s)", code)
	case "challenge_failed", "invalid_challenge", "challenge_expired":
		return shop.Errorf(shop.ErrAuthFailed, "rakuten rejected the bot protection challenge (%s)", code)
	case "too_many_attempts", "rate_limited", "locked":
		return shop.Errorf(shop.ErrRateLimited, "rakuten rate limited the login (%s)", code)
	}
	if apiErr.Message != "" {
		return shop.Errorf(shop.ErrAuthFailed, "rakuten login failed (%s): %s", code, apiErr.Message)
	}
	return shop.Errorf(shop.ErrAuthFailed, "rakuten login failed (%s)", code)
}

// callbackFromPayload extracts the OAuth callback URL from a login/complete
// payload: either a list of "key=value" strings or a redirect object.
func callbackFromPayload(raw json.RawMessage) string {
	var pairs []string
	if err := json.Unmarshal(raw, &pairs); err == nil {
		values := url.Values{}
		for _, pair := range pairs {
			if k, v, ok := strings.Cut(pair, "="); ok {
				values.Set(k, v)
			}
		}
		if code := values.Get("code"); code != "" {
			cb := redirectURI + "?code=" + url.QueryEscape(code)
			if state := values.Get("state"); state != "" {
				cb += "&state=" + url.QueryEscape(state)
			}
			return cb
		}
		return ""
	}

	var obj struct {
		RedirectURI string `json:"redirect_uri"`
		Code        string `json:"code"`
		State       string `json:"state"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Code != "" {
		base := obj.RedirectURI
		if base == "" {
			base = redirectURI
		}
		if !strings.Contains(base, "?") {
			base += "?"
		} else {
			base += "&"
		}
		cb := base + "code=" + url.QueryEscape(obj.Code)
		if obj.State != "" {
			cb += "&state=" + url.QueryEscape(obj.State)
		}
		return cb
	}
	return ""
}
