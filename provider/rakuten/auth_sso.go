package rakuten

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/html"

	"github.com/saucesteals/shop"
)

const (
	sessionAlignPath      = "/rms/nid/sessionAlign"
	maxSilentSSOBodyBytes = 64 << 10
)

// errSilentSSOInteractive is returned by resolveSilentSSO when Rakuten's SSO
// endpoint requires interactive sign-in (or no usable SSO cookies exist).
var errSilentSSOInteractive = errors.New("rakuten silent sso requires interactive login")

type silentSSOResult struct {
	callbackURL    string
	ssoCookies     []storedCookie
	ssoChanged     bool
	alignedCookies bool
}

// resolveSilentSSO attempts a pure in-memory prompt=none OAuth authorize hop
// against Rakuten's SSO host using auth.SSOCookies, following Rakuten's
// sessionAlign auto-POST form when OSAT needs re-alignment. It never writes
// to disk; callers decide whether and when to persist rotated cookies.
func (s *Store) resolveSilentSSO(ctx context.Context, auth *authState, authorizeURL *url.URL, cartCS *cartSession) (*silentSSOResult, error) {
	if auth == nil || authorizeURL == nil || !auth.hasSSOCookies(s.now()) {
		return nil, errSilentSSOInteractive
	}
	authBase, err := url.Parse(s.endpoints.authBaseURL)
	if err != nil || !isAllowedSilentOrigin(authBase) {
		return nil, errSilentSSOInteractive
	}
	if authorizeURL.User != nil ||
		!strings.EqualFold(authorizeURL.Scheme, authBase.Scheme) ||
		!strings.EqualFold(authorizeURL.Host, authBase.Host) ||
		(authorizeURL.Path != "/sso/authorize" && authorizeURL.Path != "/sso/authorize/") {
		return nil, errSilentSSOInteractive
	}

	silentURL := *authorizeURL
	q := silentURL.Query()
	q.Set("prompt", "none")
	silentURL.RawQuery = q.Encode()

	ssoCS := s.initCartSession("")
	now := s.now()
	for _, c := range auth.SSOCookies {
		if !isStoredCookieExpired(c.Expires, now) {
			ssoCS.addStoredCookie(c)
		}
	}
	cookieHdr := ssoCS.cookieHeaderForURL(&silentURL)
	if cookieHdr == "" {
		return nil, errSilentSSOInteractive
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, silentURL.String(), nil)
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "build rakuten silent sso request: %v", err)
	}
	req.Header.Set("User-Agent", webUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Accept-Language", "ja-JP")
	req.Header.Set("Cookie", cookieHdr)

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "rakuten silent sso request: %s", sanitizeCallbackError(err))
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, maxSilentSSOBodyBytes))
	_ = resp.Body.Close()

	res := &silentSSOResult{}
	if setKeys, delKeys := ssoCS.absorbSetCookies(&silentURL, resp.Header.Values("Set-Cookie")); len(setKeys) > 0 || len(delKeys) > 0 {
		res.ssoCookies = ssoCS.exportCookies()
		res.ssoChanged = true
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, mapHTTPStatusError(resp.StatusCode, "rakuten silent sso", truncateBody(body), true)
	}
	if isRedirectStatus(resp.StatusCode) {
		cb, ok := s.validateSilentSSORedirect(&silentURL, resp.Header.Get("Location"))
		if !ok {
			return nil, errSilentSSOInteractive
		}
		res.callbackURL = cb
		return res, nil
	}
	if resp.StatusCode != http.StatusOK || readErr != nil {
		return nil, errSilentSSOInteractive
	}

	// When OSAT is absent or expired, Rakuten returns an auto-submitting
	// sessionAlign form that re-aligns Rz/Ra/Rb and redirects to the callback.
	actionRaw, formVals, ok := extractSessionAlignForm(body)
	if !ok {
		return nil, errSilentSSOInteractive
	}
	alignURL, ok := s.validateSessionAlignURL(&silentURL, actionRaw)
	if !ok {
		return nil, errSilentSSOInteractive
	}

	alignReq, err := http.NewRequestWithContext(ctx, http.MethodPost, alignURL.String(), strings.NewReader(formVals.Encode()))
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "build rakuten sessionAlign request: %v", err)
	}
	authOrigin := authBase.Scheme + "://" + authBase.Host
	alignReq.Header.Set("User-Agent", webUserAgent)
	alignReq.Header.Set("Accept", "text/html,application/xhtml+xml")
	alignReq.Header.Set("Accept-Language", "ja-JP")
	alignReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	alignReq.Header.Set("Origin", authOrigin)
	alignReq.Header.Set("Referer", authOrigin+"/")
	if cartCS != nil {
		if hdr := cartCS.cookieHeaderForURL(alignURL); hdr != "" {
			alignReq.Header.Set("Cookie", hdr)
		}
	}

	alignResp, err := s.client.Do(alignReq)
	if err != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "rakuten sessionAlign request: %s", sanitizeCallbackError(err))
	}
	alignBody, _ := io.ReadAll(io.LimitReader(alignResp.Body, 4096))
	_ = alignResp.Body.Close()

	if alignResp.StatusCode == http.StatusTooManyRequests || alignResp.StatusCode >= 500 {
		return nil, mapHTTPStatusError(alignResp.StatusCode, "rakuten sessionAlign", truncateBody(alignBody), true)
	}

	if alignSetCookies := alignResp.Header.Values("Set-Cookie"); len(alignSetCookies) > 0 && cartCS != nil {
		if setKeys, delKeys := cartCS.absorbSetCookies(alignURL, alignSetCookies); len(setKeys) > 0 || len(delKeys) > 0 {
			res.alignedCookies = true
		}
	}

	if !isRedirectStatus(alignResp.StatusCode) {
		return nil, errSilentSSOInteractive
	}
	cb, ok := s.validateSilentSSORedirect(alignURL, alignResp.Header.Get("Location"))
	if !ok {
		return nil, errSilentSSOInteractive
	}
	res.callbackURL = cb
	return res, nil
}

func isAllowedSilentOrigin(u *url.URL) bool {
	if u == nil || u.Host == "" || u.User != nil {
		return false
	}
	if strings.EqualFold(u.Scheme, "https") {
		return true
	}
	return strings.EqualFold(u.Scheme, "http") && isLoopbackHost(strings.ToLower(strings.TrimSuffix(u.Hostname(), ".")))
}

func (s *Store) validateSilentSSORedirect(baseURL *url.URL, rawLoc string) (string, bool) {
	loc := strings.TrimSpace(rawLoc)
	if loc == "" {
		return "", false
	}
	nextURL, err := baseURL.Parse(loc)
	if err != nil || nextURL.Query().Get("error") != "" {
		return "", false
	}
	if !isAllowedCartRedirect(nil, nextURL, s.allowedCheckoutBases()...) {
		return "", false
	}
	return nextURL.String(), true
}

func (s *Store) validateSessionAlignURL(baseURL *url.URL, rawAction string) (*url.URL, bool) {
	memberBase, err := url.Parse(s.endpoints.memberIDBaseURL)
	if err != nil || !isAllowedSilentOrigin(memberBase) {
		return nil, false
	}
	actionURL, err := baseURL.Parse(strings.TrimSpace(rawAction))
	if err != nil || actionURL.User != nil {
		return nil, false
	}
	if !strings.EqualFold(actionURL.Scheme, memberBase.Scheme) || !strings.EqualFold(actionURL.Host, memberBase.Host) || actionURL.Path != sessionAlignPath {
		return nil, false
	}
	return actionURL, true
}

func extractSessionAlignForm(body []byte) (string, url.Values, bool) {
	tok := html.NewTokenizer(bytes.NewReader(body))
	var (
		inForm bool
		action string
		vals   url.Values
	)
	for {
		tt := tok.Next()
		if tt == html.ErrorToken {
			return "", nil, false
		}
		switch tt {
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := tok.TagName()
			if bytes.EqualFold(name, []byte("form")) && hasAttr {
				var id, act, method string
				for hasAttr {
					var k, v []byte
					k, v, hasAttr = tok.TagAttr()
					switch strings.ToLower(string(k)) {
					case "id":
						id = strings.TrimSpace(string(v))
					case "action":
						act = html.UnescapeString(strings.TrimSpace(string(v)))
					case "method":
						method = strings.ToLower(strings.TrimSpace(string(v)))
					}
				}
				if act != "" && (id == "post_form" || method == "post") {
					inForm, action, vals = true, act, url.Values{}
				}
			} else if inForm && bytes.EqualFold(name, []byte("input")) && hasAttr {
				var kName, vVal string
				for hasAttr {
					var k, v []byte
					k, v, hasAttr = tok.TagAttr()
					switch strings.ToLower(string(k)) {
					case "name":
						kName = html.UnescapeString(string(v))
					case "value":
						vVal = html.UnescapeString(string(v))
					}
				}
				if kName != "" {
					vals.Set(kName, vVal)
				}
			}
		case html.EndTagToken:
			name, _ := tok.TagName()
			if inForm && bytes.EqualFold(name, []byte("form")) {
				if vals.Get("align_token") != "" {
					return action, vals, true
				}
				inForm = false
			}
		}
	}
}

func (s *Store) persistSilentSSOCookies(auth *authState, res *silentSSOResult, cs *cartSession) {
	if auth == nil || res == nil || (!res.ssoChanged && !res.alignedCookies) {
		return
	}
	var rz, rzExp, ra, raExp, rb, rbExp string
	if res.alignedCookies && cs != nil {
		if sc, ok := cs.cookies[cookieKey{name: "Rz", domain: canonicalDomain, path: "/"}]; ok && !sc.hostOnly {
			rz, rzExp = sc.cookie.Value, sc.cookie.Expires
		}
		if sc, ok := cs.cookies[cookieKey{name: "Ra", domain: canonicalDomain, path: "/"}]; ok && !sc.hostOnly {
			ra, raExp = sc.cookie.Value, sc.cookie.Expires
		}
		if sc, ok := cs.cookies[cookieKey{name: "Rb", domain: canonicalDomain, path: "/"}]; ok && !sc.hostOnly {
			rb, rbExp = sc.cookie.Value, sc.cookie.Expires
		}
	}

	apply := func(st *authState) {
		if res.ssoChanged {
			st.SSOCookies = res.ssoCookies
		}
		if rz != "" {
			st.RzCookie, st.RzExpiry = rz, cmp.Or(rzExp, st.RzExpiry)
		}
		if ra != "" {
			st.RaCookie, st.RaExpiry = ra, cmp.Or(raExp, st.RaExpiry)
		}
		if rb != "" {
			st.RbCookie, st.RbExpiry = rb, cmp.Or(rbExp, st.RbExpiry)
		}
	}
	apply(auth)
	s.updateAuthIfSessionMatches(auth.SessionID, func(latest *authState) bool {
		apply(latest)
		return true
	})
}

func (s *Store) completeCheckoutStepUp(ctx context.Context, rawCallback string) (*shop.LoginResult, error) {
	if _, err := s.loadAuthenticatedAuth(); err != nil {
		return nil, err
	}

	cbURL, err := url.Parse(rawCallback)
	if err != nil || (cbURL.Scheme != "http" && cbURL.Scheme != "https") || cbURL.Host == "" || cbURL.User != nil {
		// Omit rawCallback so OAuth code/state parameters cannot leak into logs.
		return nil, shop.Errorf(shop.ErrInvalidInput, "invalid checkout_callback URL")
	}

	if !isAllowedCartRedirect(nil, cbURL, s.allowedCheckoutBases()...) {
		return nil, shop.Errorf(shop.ErrInvalidInput, "checkout_callback URL host %q is not an allowed Rakuten checkout host", cbURL.Host)
	}

	auth, err := s.ensureCookies(ctx, false)
	if err != nil {
		return nil, err
	}

	cs := s.newCartSession(auth, true)
	receivedCookies, err := cs.followCheckoutCallback(ctx, cbURL, auth)
	if err != nil {
		return nil, err
	}

	// Reload auth state under lock so we preserve any rotated tokens/nonces
	// while persisting only cookies actually received during step-up callback.
	account, err := s.saveCheckoutCookies(auth.SessionID, receivedCookies)
	if err != nil {
		return nil, err
	}

	return &shop.LoginResult{
		Authenticated: true,
		Account:       account,
	}, nil
}

func (s *Store) saveCheckoutCookies(expectedSessionID string, cookies []storedCookie) (*shop.AccountInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	latest, err := s.loadAuthLocked()
	if err != nil {
		return nil, err
	}
	if latest == nil || !latest.isAuthenticated() {
		return nil, shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", s.handle)
	}
	if expectedSessionID != "" && latest.SessionID != expectedSessionID {
		return nil, shop.Errorf(shop.ErrAuthExpired, "rakuten session changed during checkout login; retry checkout")
	}
	latest.CheckoutCookies = cookies
	if err := s.saveAuthLocked(latest); err != nil {
		return nil, err
	}

	return accountInfoFromState(latest), nil
}
