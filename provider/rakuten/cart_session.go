package rakuten

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/saucesteals/shop"
	"golang.org/x/net/html"
)

const (
	cartBootstrapPath = "/cart/"
	maxCartRedirects  = 5
	uiAPIClientID     = "dui-sp"

	initialStateVarName  = "window.__INITIAL_STATE__"
	checkoutTokenVarName = "window.__CHECKOUT_TOKEN__"

	minInt64Float = -float64(1 << 63)
	maxInt64Float = float64(1 << 63)
)

// cartSession manages cookies, CSRF token rotation, last-visited page URL, and
// server-issued tab state across Rakuten's cart/checkout web pages and UI-API
// without ever mutating Store.client or leaking cookies to foreign domains.
type cartSession struct {
	store       *Store
	cookies     map[cookieKey]sessionCookie
	csrfToken   string
	tabID       string
	lastPageURL string
}

type cookieKey struct {
	name   string
	domain string // normalized lowercase without leading dot, or ""
	path   string // normalized path starting with "/"
}

type sessionCookie struct {
	cookie   storedCookie
	hostOnly bool
}

type cartStatePayload struct {
	ClientTabID       string                          `json:"clientTabId,omitempty"`
	UIControl         *cartUIControl                  `json:"uiControl,omitempty"`
	CheckoutUser      *cartCheckoutUser               `json:"checkoutUser,omitempty"`
	ShopDisplayOrder  *cartShopDisplayOrder           `json:"shopDisplayOrder,omitempty"`
	Shops             map[string]cartShop             `json:"shops,omitempty"`
	ShopItems         map[string]cartShopItems        `json:"shopItems,omitempty"`
	ShopItemSubtotals map[string]cartShopItemSubtotal `json:"shopItemSubtotals,omitempty"`
}

func (p *cartStatePayload) hasCartState() bool {
	return p != nil && p.ShopDisplayOrder != nil && p.ShopItems != nil
}

type cartUIControl struct {
	ClientTabID string            `json:"clientTabId,omitempty"`
	ActionLog   *cartUIControlLog `json:"actionLog,omitempty"`
}

type cartUIControlLog struct {
	TabID string `json:"tabId,omitempty"`
}

type tabIDEnvelope struct {
	ClientTabID string         `json:"clientTabId,omitempty"`
	UIControl   *cartUIControl `json:"uiControl,omitempty"`
}

type cartCheckoutUser struct {
	IsLoggedIn bool `json:"isLoggedIn"`
}

type cartShopDisplayOrder struct {
	Cart []flexString `json:"cart,omitempty"`
}

type cartShop struct {
	ShopID   flexInt64 `json:"shopId,omitempty"`
	ShopName string    `json:"shopName,omitempty"`
	ShopURL  string    `json:"shopUrl,omitempty"`
}

type cartShopItems struct {
	ItemDisplayOrder []string                `json:"itemDisplayOrder,omitempty"`
	Items            map[string]cartLineItem `json:"items,omitempty"`
}

type cartLineItem struct {
	OrderLineID     string        `json:"orderLineId,omitempty"`
	ShopID          flexInt64     `json:"shopId,omitempty"`
	ItemID          flexInt64     `json:"itemId,omitempty"`
	ItemName        string        `json:"itemName,omitempty"`
	ItemURL         string        `json:"itemUrl,omitempty"`
	ImageURL        string        `json:"imageUrl,omitempty"`
	Price           flexInt64     `json:"price,omitempty"`
	Quantity        flexInt       `json:"quantity,omitempty"`
	QuantityLimit   flexInt       `json:"quantityLimit,omitempty"`
	ShippingFeeType flexString    `json:"shippingFeeType,omitempty"`
	IsBuyLater      bool          `json:"isBuyLater,omitempty"`
	VariantID       flexString    `json:"variantId,omitempty"`
	Skus            []cartItemSKU `json:"skus,omitempty"`
}

type cartItemSKU struct {
	AxisName       string `json:"axisName,omitempty"`
	AxisChoiceName string `json:"axisChoiceName,omitempty"`
}

type cartShopItemSubtotal struct {
	ItemTotalPrice flexInt64 `json:"itemTotalPrice,omitempty"`
	ItemTotalCount flexInt   `json:"itemTotalCount,omitempty"`
}

type uiAPIErrorEnvelope struct {
	Error *uiAPIError `json:"error,omitempty"`
}

type uiAPIError struct {
	ErrorType    string `json:"errorType,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
	ErrorCode    string `json:"errorCode,omitempty"`
}

// bootstrapCartSession initializes an authenticated Rakuten cart/checkout web
// session via GET <cartBaseURL>/cart/ and extracts window.__INITIAL_STATE__ and
// optional window.__CHECKOUT_TOKEN__. If the initial page reports
// checkoutUser.isLoggedIn == false (or returns 401/403 or redirects to a
// Rakuten login host), it forces a single RIAM cookie refresh and retries once
// without reloading stale persisted CheckoutCookies.
func (s *Store) bootstrapCartSession(ctx context.Context) (*cartSession, *cartStatePayload, error) {
	rz, ra, rb, err := s.ensureCookies(ctx, false)
	if err != nil {
		return nil, nil, err
	}

	cs, err := s.newCartSession(rz, ra, rb, true)
	if err != nil {
		return nil, nil, err
	}

	state, err := cs.loadCartState(ctx)
	if err == nil && state != nil && state.CheckoutUser != nil && state.CheckoutUser.IsLoggedIn {
		return cs, state, nil
	}
	if err != nil && !shop.IsAuthExpired(err) {
		return nil, nil, err
	}

	// Retry once with freshly minted RIAM session cookies and a clean session
	// (skipping persisted CheckoutCookies that may carry expired session state).
	rz, ra, rb, err = s.ensureCookies(ctx, true)
	if err != nil {
		return nil, nil, err
	}

	cs, err = s.newCartSession(rz, ra, rb, false)
	if err != nil {
		return nil, nil, err
	}

	state, err = cs.loadCartState(ctx)
	if err != nil {
		return nil, nil, err
	}
	if state == nil || state.CheckoutUser == nil || !state.CheckoutUser.IsLoggedIn {
		return nil, nil, shop.Errorf(shop.ErrAuthExpired, "rakuten cart session not authenticated; run 'shop login --store %s' again", s.handle)
	}

	return cs, state, nil
}

func (s *Store) newCartSession(rz, ra, rb string, includePersistedCheckoutCookies bool) (*cartSession, error) {
	tabID, err := newUUIDv4()
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "generate cart tab id: %v", err)
	}

	cs := &cartSession{
		store:   s,
		cookies: make(map[cookieKey]sessionCookie),
		tabID:   tabID,
	}

	// Apply RIAM Rz/Ra/Rb first so checkout-scoped cookies from step-up auth
	// (Ra/Rb/Rq/jichiba-checkout-context) can cleanly overlay them, while
	// preserving fresher RIAM Rz/Ra/Rb when present.
	cs.setAuthCookie("Rz", rz)
	cs.setAuthCookie("Ra", ra)
	cs.setAuthCookie("Rb", rb)

	if includePersistedCheckoutCookies {
		if state, loadErr := s.loadAuth(); loadErr == nil && state != nil {
			now := s.now()
			riamAuth := map[string]struct {
				val    string
				expiry string
			}{
				"Rz": {val: rz, expiry: state.RzExpiry},
				"Ra": {val: ra, expiry: state.RaExpiry},
				"Rb": {val: rb, expiry: state.RbExpiry},
			}
			for _, c := range state.CheckoutCookies {
				name := strings.TrimSpace(c.Name)
				val := strings.TrimSpace(c.Value)
				if !isValidCookieName(name) || !isValidCookieValue(val) {
					continue
				}
				var cookieExp time.Time
				if c.Expires != "" {
					exp, parseErr := parseCookieExpires(c.Expires)
					if parseErr == nil {
						if !exp.After(now) {
							continue
						}
						cookieExp = exp
					}
				}
				// Preserve fresher RIAM Rz/Ra/Rb when present; only overlay
				// persisted Rz/Ra/Rb if it carries a strictly later expiry than
				// the corresponding RIAM expiry.
				if riam, isAuth := riamAuth[name]; isAuth {
					if !isCheckoutAuthCookieFresher(cookieExp, riam.val, riam.expiry) {
						continue
					}
				}
				sc := buildSessionCookie(c)
				// Only delete the base .rakuten.co.jp Ra/Rb/Rz entry when the
				// overriding cookie is domain-scoped (!hostOnly) and covers BOTH
				// cartBaseURL and checkoutAPIBaseURL.
				if name == "Ra" || name == "Rb" || name == "Rz" {
					if s.cookieCoversCheckoutBases(sc) {
						delete(cs.cookies, cookieKey{name: name, domain: canonicalDomain, path: "/"})
					}
				}
				cs.addStoredCookie(c)
			}
		}
	}

	return cs, nil
}

func isCheckoutAuthCookieFresher(cookieExp time.Time, riamVal, riamExpiryStr string) bool {
	if strings.TrimSpace(riamVal) == "" {
		return true
	}
	if cookieExp.IsZero() {
		return false
	}
	if riamExpiryStr != "" {
		if riamExp, err := time.Parse(time.RFC3339, riamExpiryStr); err == nil {
			return cookieExp.After(riamExp)
		}
	}
	return true
}

func authCookieExpiry(state *authState, name string) string {
	if state == nil {
		return ""
	}
	switch name {
	case "Rz":
		return state.RzExpiry
	case "Ra":
		return state.RaExpiry
	case "Rb":
		return state.RbExpiry
	default:
		return ""
	}
}

func authCookieValue(state *authState, name string) string {
	if state == nil {
		return ""
	}
	switch name {
	case "Rz":
		return state.RzCookie
	case "Ra":
		return state.RaCookie
	case "Rb":
		return state.RbCookie
	default:
		return ""
	}
}

func (s *Store) cookieCoversCheckoutBases(sc sessionCookie) bool {
	if sc.hostOnly {
		return false
	}
	if normalizeCookieDomain(sc.cookie.Domain) == "" {
		return false
	}
	if normalizeCookiePath(sc.cookie.Path) != "/" {
		return false
	}

	cartU, err1 := url.Parse(s.endpoints.cartBaseURL)
	apiU, err2 := url.Parse(s.endpoints.checkoutAPIBaseURL)
	if err1 != nil || err2 != nil || cartU.Host == "" || apiU.Host == "" {
		return false
	}

	cartRoot := &url.URL{Scheme: cartU.Scheme, Host: cartU.Host, Path: "/"}
	apiRoot := &url.URL{Scheme: apiU.Scheme, Host: apiU.Host, Path: "/"}

	return cookieMatchesURL(sc, cartRoot) && cookieMatchesURL(sc, apiRoot)
}

func buildSessionCookie(c storedCookie) sessionCookie {
	name := strings.TrimSpace(c.Name)
	val := strings.TrimSpace(c.Value)
	path := normalizeCookiePath(c.Path)
	keyDom := normalizeCookieDomain(c.Domain)
	hostOnly := c.Domain != "" && !strings.HasPrefix(strings.TrimSpace(c.Domain), ".")
	storedDom := strings.TrimSpace(c.Domain)
	if keyDom != "" && !hostOnly {
		storedDom = "." + keyDom
	}
	return sessionCookie{
		cookie: storedCookie{
			Name:     name,
			Value:    val,
			Domain:   storedDom,
			Path:     path,
			Expires:  c.Expires,
			Secure:   c.Secure,
			HttpOnly: c.HttpOnly,
		},
		hostOnly: hostOnly,
	}
}

func (cs *cartSession) addStoredCookie(c storedCookie) {
	name := strings.TrimSpace(c.Name)
	val := strings.TrimSpace(c.Value)
	if !isValidCookieName(name) || !isValidCookieValue(val) {
		return
	}
	sc := buildSessionCookie(c)
	keyDom := normalizeCookieDomain(sc.cookie.Domain)
	cs.cookies[cookieKey{name: name, domain: keyDom, path: sc.cookie.Path}] = sc
}

// overlayFreshRIAMCookies overlays fresh RIAM Rz/Ra/Rb onto a restored
// checkout session without clobbering checkout-specific cookies (e.g.
// jichiba-checkout-context, Rq, Rp) or strictly fresher checkout-scoped auth
// cookies.
func (cs *cartSession) overlayFreshRIAMCookies(rz, ra, rb string) {
	var state *authState
	if loaded, err := cs.store.loadAuth(); err == nil {
		state = loaded
	}

	entries := []struct {
		name      string
		val       string
		expiryStr string
	}{
		{name: "Rz", val: strings.TrimSpace(rz), expiryStr: authCookieExpiry(state, "Rz")},
		{name: "Ra", val: strings.TrimSpace(ra), expiryStr: authCookieExpiry(state, "Ra")},
		{name: "Rb", val: strings.TrimSpace(rb), expiryStr: authCookieExpiry(state, "Rb")},
	}

	now := cs.store.now()
	for _, e := range entries {
		if e.val == "" || !isValidCookieValue(e.val) {
			continue
		}

		hasFresherCovering := false
		for k, sc := range cs.cookies {
			if k.name != e.name {
				continue
			}
			var existingExp time.Time
			if sc.cookie.Expires != "" {
				if parsed, err := parseCookieExpires(sc.cookie.Expires); err == nil {
					if !parsed.After(now) {
						delete(cs.cookies, k)
						continue
					}
					existingExp = parsed
				}
			}
			if isCheckoutAuthCookieFresher(existingExp, e.val, e.expiryStr) {
				if cs.store.cookieCoversCheckoutBases(sc) {
					hasFresherCovering = true
				}
				continue
			}
			delete(cs.cookies, k)
		}

		if !hasFresherCovering {
			cs.cookies[cookieKey{name: e.name, domain: canonicalDomain, path: "/"}] = sessionCookie{
				cookie: storedCookie{
					Name:   e.name,
					Value:  e.val,
					Domain: "." + canonicalDomain,
					Path:   "/",
				},
				hostOnly: false,
			}
		}
	}
}

func (s *Store) restoreCartSession(saved *checkoutState) *cartSession {
	cs := &cartSession{
		store:       s,
		cookies:     make(map[cookieKey]sessionCookie),
		csrfToken:   saved.CSRFToken,
		tabID:       saved.TabID,
		lastPageURL: saved.LastPageURL,
	}

	now := s.now()
	for _, c := range saved.Cookies {
		if c.Expires != "" {
			if exp, err := parseCookieExpires(c.Expires); err == nil && !exp.After(now) {
				continue
			}
		}
		cs.addStoredCookie(c)
	}

	return cs
}

func (cs *cartSession) setAuthCookie(name, val string) {
	val = strings.TrimSpace(val)
	if !isValidCookieName(name) || val == "" || !isValidCookieValue(val) {
		return
	}
	// Remove any stale persisted cookies with the same name so fresh RIAM
	// cookies always win cleanly without duplicates.
	for k := range cs.cookies {
		if k.name == name {
			delete(cs.cookies, k)
		}
	}
	cs.cookies[cookieKey{name: name, domain: canonicalDomain, path: "/"}] = sessionCookie{
		cookie: storedCookie{
			Name:   name,
			Value:  val,
			Domain: "." + canonicalDomain,
			Path:   "/",
		},
		hostOnly: false,
	}
}

// loadCartState fetches GET <cartBaseURL>/cart/ via loadPageState and parses
// the cart initial state payload.
func (cs *cartSession) loadCartState(ctx context.Context) (*cartStatePayload, error) {
	var state cartStatePayload
	if _, err := cs.loadPageState(ctx, joinURL(cs.store.endpoints.cartBaseURL, cartBootstrapPath), &state); err != nil {
		return nil, err
	}

	return &state, nil
}

// loadPageState fetches an authenticated Rakuten cart/checkout HTML page,
// following up to maxCartRedirects redirects within the origin host or
// *.step.rakuten.co.jp (returning ErrAuthExpired immediately on redirects to
// Rakuten login hosts), accumulating Set-Cookie headers verbatim, tracking
// lastPageURL, absorbing window.__CHECKOUT_TOKEN__ and server-issued
// uiControl.clientTabId, and unmarshaling window.__INITIAL_STATE__ into dest.
func (cs *cartSession) loadPageState(ctx context.Context, pageURL string, dest any) (json.RawMessage, error) {
	originURL, err := url.Parse(pageURL)
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "parse rakuten page URL: %v", err)
	}

	currentURL := originURL
	for redirects := 0; ; redirects++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL.String(), nil)
		if err != nil {
			return nil, shop.Errorf(shop.ErrInternal, "build rakuten page request: %v", err)
		}

		req.Header.Set("User-Agent", ichibaAppUserAgent)
		req.Header.Set("Accept-Language", "ja-JP")
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		if hdr := cs.cookieHeaderForURL(currentURL); hdr != "" {
			req.Header.Set("Cookie", hdr)
		}

		resp, err := cs.store.client.Do(req)
		if err != nil {
			return nil, shop.Errorf(shop.ErrNetwork, "rakuten cart request (%s): %s", sanitizeURLForError(currentURL), sanitizeCallbackError(err))
		}

		cs.absorbSetCookies(currentURL, resp.Header.Values("Set-Cookie"))
		if tok := strings.TrimSpace(resp.Header.Get("x-csrf-token")); tok != "" {
			cs.csrfToken = tok
		}

		if isRedirectStatus(resp.StatusCode) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if redirects >= maxCartRedirects {
				return nil, shop.Errorf(shop.ErrStoreError, "rakuten cart bootstrap exceeded %d redirects", maxCartRedirects)
			}

			loc := strings.TrimSpace(resp.Header.Get("Location"))
			if loc == "" {
				return nil, shop.Errorf(shop.ErrStoreError, "rakuten cart redirect (%d) missing Location header", resp.StatusCode)
			}

			nextURL, parseErr := currentURL.Parse(loc)
			if parseErr != nil {
				return nil, shop.Errorf(shop.ErrStoreError, "rakuten cart invalid redirect URL: %s", sanitizeCallbackError(parseErr))
			}
			if isRakutenAuthRedirect(nextURL, cs.store.endpoints.authBaseURL, originURL) {
				return nil, shop.Errorf(shop.ErrAuthExpired, "rakuten cart redirected to auth host %q; session expired", nextURL.Host).
					WithDetails(map[string]any{"checkoutAuthUrl": nextURL.String()})
			}
			if !cs.isAllowedRedirect(originURL, nextURL) {
				return nil, shop.Errorf(shop.ErrStoreError, "rakuten cart redirect to untrusted host %q", nextURL.Host)
			}

			currentURL = nextURL
			continue
		}

		body, readErr := readResponseBody(resp, "rakuten cart")
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}

		if resp.StatusCode != http.StatusOK {
			return nil, mapCartPageHTTPStatusError(resp.StatusCode, body)
		}

		cs.lastPageURL = currentURL.String()

		htmlStr := string(body)
		if tok, ok := extractJSStringLiteral(htmlStr, checkoutTokenVarName); ok && tok != "" {
			cs.csrfToken = tok
		}

		rawState, err := extractJSObjectLiteral(htmlStr, initialStateVarName)
		if err != nil {
			return nil, shop.Errorf(shop.ErrStoreError, "extract rakuten cart state: %v", err)
		}

		cs.absorbTabIDFromJSON(rawState)

		if dest != nil {
			if err := json.Unmarshal(rawState, dest); err != nil {
				return nil, shop.Errorf(shop.ErrInternal, "parse rakuten cart initial state: %v", err)
			}
		}

		return json.RawMessage(rawState), nil
	}
}

func sanitizeURLForError(u *url.URL) string {
	if u == nil {
		return ""
	}
	clean := &url.URL{
		Scheme: u.Scheme,
		Host:   u.Host,
		Path:   u.Path,
	}
	return clean.String()
}

func sanitizeCallbackError(err error) string {
	for {
		var ue *url.Error
		if !errors.As(err, &ue) || ue.Err == nil {
			break
		}
		err = ue.Err
	}
	msg := err.Error()
	// net/http's Client.Do formats unparseable redirect Location headers with
	// %v (not %w), embedding the raw Location URL (including ?code=&state=).
	if strings.Contains(msg, "failed to parse Location header") {
		return "invalid redirect Location header"
	}
	if strings.Contains(msg, "malformed MIME header") {
		return "malformed HTTP response header"
	}
	return msg
}

// followCheckoutCallback fetches a checkout step-up callback URL, following
// allowed *.step.rakuten.co.jp / configured cart & checkout API redirects and
// absorbing all Set-Cookie headers into the session. It returns only the valid,
// non-expired cookies actually received via Set-Cookie during the callback flow.
func (cs *cartSession) followCheckoutCallback(ctx context.Context, callbackURL *url.URL) ([]storedCookie, error) {
	currentURL := callbackURL
	receivedKeys := make(map[cookieKey]bool)

	for redirects := 0; ; redirects++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL.String(), nil)
		if err != nil {
			return nil, shop.Errorf(shop.ErrInternal, "build rakuten checkout callback request (%s): %s", sanitizeURLForError(currentURL), sanitizeCallbackError(err))
		}

		req.Header.Set("User-Agent", ichibaAppUserAgent)
		req.Header.Set("Accept-Language", "ja-JP")
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/json")
		if hdr := cs.cookieHeaderForURL(currentURL); hdr != "" {
			req.Header.Set("Cookie", hdr)
		}

		resp, err := cs.store.client.Do(req)
		if err != nil {
			return nil, shop.Errorf(shop.ErrNetwork, "rakuten checkout callback request (%s): %s", sanitizeURLForError(currentURL), sanitizeCallbackError(err))
		}

		setKeys, deletedKeys := cs.absorbSetCookies(currentURL, resp.Header.Values("Set-Cookie"))
		for _, k := range deletedKeys {
			delete(receivedKeys, k)
		}
		for _, k := range setKeys {
			receivedKeys[k] = true
		}
		if tok := strings.TrimSpace(resp.Header.Get("x-csrf-token")); tok != "" {
			cs.csrfToken = tok
		}

		if isRedirectStatus(resp.StatusCode) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if redirects >= maxCartRedirects {
				return nil, shop.Errorf(shop.ErrStoreError, "rakuten checkout callback exceeded %d redirects", maxCartRedirects)
			}

			loc := strings.TrimSpace(resp.Header.Get("Location"))
			if loc == "" {
				return nil, shop.Errorf(shop.ErrStoreError, "rakuten checkout callback redirect (%d) missing Location header", resp.StatusCode)
			}

			nextURL, parseErr := currentURL.Parse(loc)
			if parseErr != nil {
				return nil, shop.Errorf(shop.ErrStoreError, "rakuten checkout callback invalid redirect URL (%s): %s", sanitizeURLForError(currentURL), sanitizeCallbackError(parseErr))
			}
			if isRakutenAuthRedirect(nextURL, cs.store.endpoints.authBaseURL, callbackURL) {
				return nil, shop.Errorf(shop.ErrAuthFailed, "rakuten checkout callback redirected to auth host %q; retry checkout login", nextURL.Host)
			}
			if !cs.isAllowedRedirect(callbackURL, nextURL) {
				return nil, shop.Errorf(shop.ErrStoreError, "rakuten checkout callback redirect to untrusted host %q", nextURL.Host)
			}

			currentURL = nextURL
			continue
		}

		body, readErr := readResponseBody(resp, "rakuten checkout callback")
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}

		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, shop.Errorf(shop.ErrAuthFailed, "rakuten checkout callback rejected (%d)", resp.StatusCode)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, mapCartPageHTTPStatusError(resp.StatusCode, body)
		}

		cs.lastPageURL = currentURL.String()

		// For any non-deletion Ra/Rb/Rz actually received during callback, only
		// delete the base RIAM .rakuten.co.jp entry if the received cookie is
		// fresher than RIAM, domain-scoped (!hostOnly), and covers both
		// cartBaseURL and checkoutAPIBaseURL.
		var riamState *authState
		if st, loadErr := cs.store.loadAuth(); loadErr == nil {
			riamState = st
		}
		now := cs.store.now()
		for k := range receivedKeys {
			if k.name != "Ra" && k.name != "Rb" && k.name != "Rz" {
				continue
			}
			sc, ok := cs.cookies[k]
			if !ok {
				continue
			}
			var cookieExp time.Time
			if sc.cookie.Expires != "" {
				if parsed, err := parseCookieExpires(sc.cookie.Expires); err == nil {
					if !parsed.After(now) {
						continue
					}
					cookieExp = parsed
				}
			}
			if !isCheckoutAuthCookieFresher(cookieExp, authCookieValue(riamState, k.name), authCookieExpiry(riamState, k.name)) {
				continue
			}
			if !cs.store.cookieCoversCheckoutBases(sc) {
				continue
			}
			baseKey := cookieKey{name: k.name, domain: canonicalDomain, path: "/"}
			if k != baseKey {
				delete(cs.cookies, baseKey)
			}
		}

		return cs.exportCookiesForKeys(receivedKeys), nil
	}
}

// doUIAPI sends a request to Rakuten's cart/checkout UI-API
// (<checkoutAPIBaseURL>/<path>), carrying accumulated session cookies,
// x-csrf-token, optional x-client-tab-id, and rotating csrfToken, tabID, and
// cookies from every response.
func (cs *cartSession) doUIAPI(ctx context.Context, method, path string, body any, useTabID bool, dest any) error {
	var bodyReader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return shop.Errorf(shop.ErrInternal, "marshal rakuten ui-api request: %v", err)
		}
		bodyReader = bytes.NewReader(payload)
	}

	reqID, err := newUUIDv4()
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "generate rakuten ui-api request id: %v", err)
	}

	rawURL := joinURL(cs.store.endpoints.checkoutAPIBaseURL, path)
	reqURL, err := url.Parse(rawURL)
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "parse rakuten ui-api URL: %v", err)
	}

	req, err := http.NewRequestWithContext(ctx, method, reqURL.String(), bodyReader)
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "build rakuten ui-api request: %v", err)
	}

	referer := cs.lastPageURL
	if referer == "" {
		referer = joinURL(cs.store.endpoints.cartBaseURL, cartBootstrapPath)
	}
	origin := originFromURL(referer)

	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-client-id", uiAPIClientID)
	req.Header.Set("x-co-request-id", reqID)
	req.Header.Set("Origin", origin)
	req.Header.Set("Referer", referer)
	req.Header.Set("User-Agent", ichibaAppUserAgent)
	req.Header.Set("Accept-Language", "ja-JP")
	if useTabID && cs.tabID != "" {
		req.Header.Set("x-client-tab-id", cs.tabID)
	}
	if cs.csrfToken != "" {
		req.Header.Set("x-csrf-token", cs.csrfToken)
	}
	if hdr := cs.cookieHeaderForURL(reqURL); hdr != "" {
		req.Header.Set("Cookie", hdr)
	}

	resp, err := cs.store.client.Do(req)
	if err != nil {
		return shop.Errorf(shop.ErrNetwork, "rakuten ui-api request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := readResponseBody(resp, "rakuten ui-api")
	if err != nil {
		return err
	}

	// Always absorb updated cookies and rotated CSRF token even on error responses.
	cs.absorbSetCookies(reqURL, resp.Header.Values("Set-Cookie"))
	if tok := strings.TrimSpace(resp.Header.Get("x-csrf-token")); tok != "" {
		cs.csrfToken = tok
	}

	trimmed := bytes.TrimSpace(respBody)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		cs.absorbTabIDFromJSON(trimmed)

		var errEnv uiAPIErrorEnvelope
		if json.Unmarshal(trimmed, &errEnv) == nil && errEnv.Error != nil &&
			(strings.TrimSpace(errEnv.Error.ErrorType) != "" ||
				strings.TrimSpace(errEnv.Error.ErrorCode) != "" ||
				strings.TrimSpace(errEnv.Error.ErrorMessage) != "") {
			return mapUIAPIError(resp.StatusCode, errEnv.Error)
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mapUIAPIHTTPStatusError(resp.StatusCode, respBody)
	}

	if dest != nil && len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, dest); err != nil {
			return shop.Errorf(shop.ErrInternal, "parse rakuten ui-api response: %v", err)
		}
	}

	return nil
}

func (cs *cartSession) absorbTabIDFromJSON(raw []byte) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return
	}

	var env tabIDEnvelope
	if err := json.Unmarshal(trimmed, &env); err != nil {
		return
	}
	if tid := extractClientTabID(env.ClientTabID, env.UIControl); tid != "" {
		cs.tabID = tid
	}
}

func extractClientTabID(topLevel string, uiControl *cartUIControl) string {
	if uiControl != nil {
		if tid := strings.TrimSpace(uiControl.ClientTabID); tid != "" {
			return tid
		}
		if uiControl.ActionLog != nil {
			if tid := strings.TrimSpace(uiControl.ActionLog.TabID); tid != "" {
				return tid
			}
		}
	}
	if tid := strings.TrimSpace(topLevel); tid != "" {
		return tid
	}

	return ""
}

// absorbSetCookies parses raw Set-Cookie headers while preserving quoted
// cookie values (e.g. cart-key="...") verbatim and tracking structured Domain,
// Path, Expires, Secure, and HttpOnly attributes so scoped deletions never
// clobber cookies on other domains or paths. It returns the cookie keys that
// were set and deleted.
func (cs *cartSession) absorbSetCookies(reqURL *url.URL, headers []string) (setKeys, deletedKeys []cookieKey) {
	now := cs.store.now()
	for _, raw := range headers {
		nameVal, attrPart, _ := strings.Cut(raw, ";")
		name, val, hasEq := strings.Cut(nameVal, "=")
		name = strings.TrimSpace(name)
		val = strings.TrimSpace(val)
		if !hasEq || !isValidCookieName(name) || !isValidCookieValue(val) {
			continue
		}

		var (
			hasMaxAge bool
			maxAge    int64
			hasExp    bool
			expTime   time.Time
			hasDomain bool
			dom       string
			path      string
			secure    bool
			httpOnly  bool
		)

		for attrPart != "" {
			var attr string
			attr, attrPart, _ = strings.Cut(attrPart, ";")
			attr = strings.TrimSpace(attr)
			if attr == "" {
				continue
			}
			k, v, ok := strings.Cut(attr, "=")
			k = strings.ToLower(strings.TrimSpace(k))
			if !ok {
				switch k {
				case "secure":
					secure = true
				case "httponly":
					httpOnly = true
				}
				continue
			}
			v = strings.TrimSpace(v)
			switch k {
			case "max-age":
				if n, err := strconv.ParseInt(v, 10, 64); err == nil {
					hasMaxAge = true
					maxAge = n
				}
			case "expires":
				if t, err := parseCookieExpires(v); err == nil {
					hasExp = true
					expTime = t
				}
			case "domain":
				norm := normalizeCookieDomain(v)
				if norm != "" {
					hasDomain = true
					dom = norm
				}
			case "path":
				if strings.HasPrefix(v, "/") {
					path = v
				}
			}
		}

		if path == "" {
			path = defaultCookiePath(reqURL)
		}

		var (
			keyDomain    string
			storedDomain string
			hostOnly     bool
		)
		if hasDomain {
			if !isAcceptableCookieDomain(dom, reqURL) {
				continue
			}
			keyDomain = dom
			storedDomain = "." + dom
			hostOnly = false
		} else if reqURL != nil && reqURL.Hostname() != "" {
			host := strings.ToLower(strings.TrimSuffix(reqURL.Hostname(), "."))
			keyDomain = host
			storedDomain = host
			hostOnly = true
		}

		key := cookieKey{
			name:   name,
			domain: keyDomain,
			path:   path,
		}

		// Per RFC 6265, Max-Age takes precedence over Expires.
		var expiresStr string
		if hasMaxAge {
			if maxAge <= 0 {
				delete(cs.cookies, key)
				deletedKeys = append(deletedKeys, key)
				continue
			}
			const maxSeconds = int64(10 * 365 * 24 * 3600)
			if maxAge > maxSeconds {
				maxAge = maxSeconds
			}
			expiresStr = now.Add(time.Duration(maxAge) * time.Second).UTC().Format(time.RFC3339)
		} else if hasExp {
			if !expTime.After(now) {
				delete(cs.cookies, key)
				deletedKeys = append(deletedKeys, key)
				continue
			}
			expiresStr = expTime.UTC().Format(time.RFC3339)
		}

		cs.cookies[key] = sessionCookie{
			cookie: storedCookie{
				Name:     name,
				Value:    val,
				Domain:   storedDomain,
				Path:     path,
				Expires:  expiresStr,
				Secure:   secure,
				HttpOnly: httpOnly,
			},
			hostOnly: hostOnly,
		}
		setKeys = append(setKeys, key)
	}
	return setKeys, deletedKeys
}

// exportCookies returns all valid, non-expired cookies held by this session in
// deterministic order, preserving Domain, Path, Expires, Secure, and HttpOnly
// attributes for persistence across Stage 4 checkout steps.
func (cs *cartSession) exportCookies() []storedCookie {
	return cs.exportCookiesForKeys(nil)
}

func (cs *cartSession) exportCookiesForKeys(allowed map[cookieKey]bool) []storedCookie {
	if len(cs.cookies) == 0 {
		return nil
	}

	now := cs.store.now()
	out := make([]storedCookie, 0, len(cs.cookies))
	for k, sc := range cs.cookies {
		if allowed != nil && !allowed[k] {
			continue
		}
		c := sc.cookie
		if !isValidCookieName(c.Name) || !isValidCookieValue(c.Value) {
			continue
		}
		if c.Expires != "" {
			if exp, err := parseCookieExpires(c.Expires); err == nil && !exp.After(now) {
				continue
			}
		}
		out = append(out, c)
	}
	if len(out) == 0 {
		return nil
	}

	sort.Slice(out, func(i, j int) bool {
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		if out[i].Domain != out[j].Domain {
			return out[i].Domain < out[j].Domain
		}
		return out[i].Path < out[j].Path
	})

	return out
}

func (cs *cartSession) cookieHeaderForURL(targetURL *url.URL) string {
	if len(cs.cookies) == 0 {
		return ""
	}

	now := cs.store.now()
	matched := make([]storedCookie, 0, len(cs.cookies))
	for _, sc := range cs.cookies {
		c := sc.cookie
		if !isValidCookieName(c.Name) || !isValidCookieValue(c.Value) {
			continue
		}
		if c.Expires != "" {
			if exp, err := parseCookieExpires(c.Expires); err == nil && !exp.After(now) {
				continue
			}
		}
		if !cookieMatchesURL(sc, targetURL) {
			continue
		}
		matched = append(matched, c)
	}

	if len(matched) == 0 {
		return ""
	}

	// Per RFC 6265 §5.4, cookies with longer paths precede shorter ones; break
	// ties deterministically by name, then domain length, then domain.
	sort.Slice(matched, func(i, j int) bool {
		if matched[i].Name != matched[j].Name {
			return matched[i].Name < matched[j].Name
		}
		if len(matched[i].Path) != len(matched[j].Path) {
			return len(matched[i].Path) > len(matched[j].Path)
		}
		if len(matched[i].Domain) != len(matched[j].Domain) {
			return len(matched[i].Domain) > len(matched[j].Domain)
		}
		return matched[i].Domain < matched[j].Domain
	})

	parts := make([]string, 0, len(matched))
	for _, c := range matched {
		parts = append(parts, c.Name+"="+c.Value)
	}

	return strings.Join(parts, "; ")
}

func isValidCookieName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		b := name[i]
		if b <= 0x20 || b >= 0x7f {
			return false
		}
		switch b {
		case '(', ')', '<', '>', '@', ',', ';', ':', '\\', '"', '/', '[', ']', '?', '=', '{', '}':
			return false
		}
	}

	return true
}

func isValidCookieValue(val string) bool {
	for i := 0; i < len(val); i++ {
		b := val[i]
		if b < 0x20 || b == 0x7f || b == ';' {
			return false
		}
	}

	return true
}

func normalizeCookieDomain(raw string) string {
	d := strings.ToLower(strings.TrimSpace(raw))
	d = strings.TrimPrefix(d, ".")
	d = strings.TrimSuffix(d, ".")
	if d == "" {
		return ""
	}
	for i := 0; i < len(d); i++ {
		b := d[i]
		if b <= 0x20 || b >= 0x7f {
			return ""
		}
	}

	return d
}

func normalizeCookiePath(raw string) string {
	p := strings.TrimSpace(raw)
	if !strings.HasPrefix(p, "/") {
		return "/"
	}

	return p
}

func defaultCookiePath(reqURL *url.URL) string {
	if reqURL == nil || !strings.HasPrefix(reqURL.Path, "/") {
		return "/"
	}
	idx := strings.LastIndexByte(reqURL.Path, '/')
	if idx <= 0 {
		return "/"
	}

	return reqURL.Path[:idx]
}

func isAcceptableCookieDomain(cookieDom string, reqURL *url.URL) bool {
	if cookieDom == "" {
		return false
	}
	if reqURL == nil {
		return true
	}
	reqHost := strings.ToLower(strings.TrimSuffix(reqURL.Hostname(), "."))
	if domainMatchesHost(cookieDom, reqHost) {
		return true
	}
	// Allow httptest.Server loopback hosts to simulate Rakuten domain cookies.
	if isLoopbackHost(reqHost) && (cookieDom == canonicalDomain || strings.HasSuffix(cookieDom, "."+canonicalDomain)) {
		return true
	}

	return false
}

func cookieMatchesURL(sc sessionCookie, targetURL *url.URL) bool {
	if targetURL == nil {
		return true
	}
	reqHost := strings.ToLower(strings.TrimSuffix(targetURL.Hostname(), "."))
	if sc.cookie.Secure && targetURL.Scheme == "http" && !isLoopbackHost(reqHost) {
		return false
	}

	cPath := normalizeCookiePath(sc.cookie.Path)
	if !cookiePathMatches(cPath, targetURL.Path) {
		return false
	}

	cDom := normalizeCookieDomain(sc.cookie.Domain)
	if cDom == "" {
		return true
	}
	if sc.hostOnly {
		return reqHost == cDom
	}
	if domainMatchesHost(cDom, reqHost) {
		return true
	}
	if isLoopbackHost(reqHost) && (cDom == canonicalDomain || strings.HasSuffix(cDom, "."+canonicalDomain)) {
		return true
	}

	return false
}

func domainMatchesHost(domain, host string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func cookiePathMatches(cookiePath, reqPath string) bool {
	if reqPath == "" {
		reqPath = "/"
	}
	if reqPath == cookiePath {
		return true
	}
	if !strings.HasPrefix(reqPath, cookiePath) {
		return false
	}

	return strings.HasSuffix(cookiePath, "/") || reqPath[len(cookiePath)] == '/'
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

func parseCookieExpires(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, fmt.Errorf("empty cookie expiry")
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	if t, err := http.ParseTime(raw); err == nil {
		return t, nil
	}
	for _, layout := range []string{
		"Mon, 02-Jan-2006 15:04:05 MST",
		"Mon, 2-Jan-2006 15:04:05 MST",
		"Mon, 02 Jan 2006 15:04:05 MST",
		"Mon, 2 Jan 2006 15:04:05 MST",
		"Mon, 02-Jan-06 15:04:05 MST",
		"Mon, 2-Jan-06 15:04:05 MST",
		"Monday, 02-Jan-06 15:04:05 MST",
		"Monday, 2-Jan-06 15:04:05 MST",
		"Mon Jan _2 15:04:05 2006",
		time.RFC1123Z,
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, nil
		}
	}

	return time.Time{}, fmt.Errorf("unrecognized cookie expiry %q", raw)
}

func isRedirectStatus(code int) bool {
	switch code {
	case http.StatusMovedPermanently,
		http.StatusFound,
		http.StatusSeeOther,
		http.StatusTemporaryRedirect,
		http.StatusPermanentRedirect:
		return true
	default:
		return false
	}
}

func isRakutenAuthRedirect(targetURL *url.URL, authBaseURL string, originURL *url.URL) bool {
	if targetURL == nil || targetURL.Host == "" {
		return false
	}
	if targetURL.Scheme != "https" && targetURL.Scheme != "http" {
		return false
	}

	host := strings.ToLower(strings.TrimSuffix(targetURL.Hostname(), "."))
	if host == "login.account.rakuten.com" || host == "id.rakuten.co.jp" || strings.HasSuffix(host, ".id.rakuten.co.jp") {
		return true
	}

	if authBaseURL != "" {
		if authURL, err := url.Parse(authBaseURL); err == nil && authURL.Host != "" {
			if originURL == nil || !strings.EqualFold(authURL.Host, originURL.Host) {
				if strings.EqualFold(targetURL.Host, authURL.Host) {
					return true
				}
			}
		}
	}

	return false
}

func (s *Store) allowedCheckoutBases() []*url.URL {
	var bases []*url.URL
	if u, err := url.Parse(s.endpoints.cartBaseURL); err == nil && u.Host != "" {
		bases = append(bases, u)
	}
	if u, err := url.Parse(s.endpoints.checkoutAPIBaseURL); err == nil && u.Host != "" {
		bases = append(bases, u)
	}
	return bases
}

func (cs *cartSession) isAllowedRedirect(originURL, targetURL *url.URL) bool {
	return isAllowedCartRedirect(originURL, targetURL, cs.store.allowedCheckoutBases()...)
}

func isAllowedCartRedirect(originURL, targetURL *url.URL, extraAllowed ...*url.URL) bool {
	if (originURL == nil && len(extraAllowed) == 0) || targetURL == nil || targetURL.Host == "" || targetURL.User != nil {
		return false
	}

	matchesBase := func(base *url.URL) bool {
		if base == nil || base.Host == "" {
			return false
		}
		if strings.EqualFold(targetURL.Host, base.Host) {
			if targetURL.Scheme == "https" {
				return true
			}
			return base.Scheme == "http" && targetURL.Scheme == "http"
		}
		return false
	}

	if matchesBase(originURL) {
		return true
	}
	for _, base := range extraAllowed {
		if matchesBase(base) {
			return true
		}
	}

	if targetURL.Scheme != "https" {
		return false
	}
	if port := targetURL.Port(); port != "" && port != "443" {
		return false
	}

	host := strings.ToLower(strings.TrimSuffix(targetURL.Hostname(), "."))
	return strings.HasSuffix(host, ".step.rakuten.co.jp") && !strings.HasPrefix(host, ".")
}

func originFromURL(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err == nil && u.Scheme != "" && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}

	return strings.TrimRight(rawURL, "/")
}

func mapCartPageHTTPStatusError(statusCode int, body []byte) *shop.Error {
	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return shop.Errorf(shop.ErrAuthExpired, "rakuten cart page auth expired (%d)", statusCode)
	case statusCode == http.StatusTooManyRequests:
		return shop.Errorf(shop.ErrRateLimited, "rakuten cart page rate limited (%d)", statusCode)
	case statusCode >= 500:
		return shop.Errorf(shop.ErrStoreError, "rakuten cart page server error (%d): %s", statusCode, truncateBody(body))
	default:
		return shop.Errorf(shop.ErrStoreError, "rakuten cart page unexpected status (%d): %s", statusCode, truncateBody(body))
	}
}

func mapUIAPIError(statusCode int, apiErr *uiAPIError) *shop.Error {
	errType := strings.TrimSpace(apiErr.ErrorType)
	errCode := strings.TrimSpace(apiErr.ErrorCode)
	errMsg := strings.TrimSpace(apiErr.ErrorMessage)

	var prefixParts []string
	if errType != "" {
		prefixParts = append(prefixParts, errType)
	}
	if errCode != "" {
		prefixParts = append(prefixParts, "code "+errCode)
	}
	prefix := strings.Join(prefixParts, ", ")

	detail := errMsg
	if prefix != "" {
		if detail != "" {
			detail = prefix + ": " + detail
		} else {
			detail = prefix
		}
	}
	if detail == "" {
		detail = "unknown error"
	}

	upperTypeCode := strings.ToUpper(errType + " " + errCode)
	lowerMsg := strings.ToLower(errMsg)

	isQtyLimit := containsAny(upperTypeCode,
		"QUANTITY", "MAX_QTY", "QTY_LIMIT", "PURCHASE_LIMIT", "ORDER_LIMIT",
		"CART_LIMIT", "ITEM_LIMIT", "BUY_LIMIT", "UPPER_LIMIT",
	) || containsAny(lowerMsg,
		"quantity limit", "purchase limit", "cart limit", "maximum quantity",
		"購入上限", "数量上限", "個数制限", "購入可能数",
	)

	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden ||
		containsAny(upperTypeCode, "AUTH", "UNAUTHORIZED", "SESSION_EXPIRED", "CSRF", "LOGIN"):
		return shop.Errorf(shop.ErrAuthExpired, "rakuten ui-api auth error (%d): %s", statusCode, detail)
	case statusCode == http.StatusNotFound || strings.Contains(upperTypeCode, "NOT_FOUND"):
		return shop.Errorf(shop.ErrNotFound, "rakuten ui-api not found (%d): %s", statusCode, detail)
	case statusCode == http.StatusTooManyRequests || containsAny(upperTypeCode, "RATE_LIMIT", "TOO_MANY"):
		return shop.Errorf(shop.ErrRateLimited, "rakuten ui-api rate limited (%d): %s", statusCode, detail)
	case statusCode == http.StatusConflict || containsAny(upperTypeCode, "CART_CHANGED", "CONFLICT"):
		return shop.Errorf(shop.ErrCartChanged, "rakuten ui-api cart changed (%d): %s", statusCode, detail)
	case isQtyLimit:
		return shop.Errorf(shop.ErrQuantityLimit, "rakuten ui-api quantity limit (%d): %s", statusCode, detail)
	case containsAny(upperTypeCode, "STOCK", "SOLD_OUT", "SOLDOUT") || containsAny(lowerMsg, "out of stock", "在庫"):
		return shop.Errorf(shop.ErrOutOfStock, "rakuten ui-api out of stock (%d): %s", statusCode, detail)
	case statusCode == http.StatusBadRequest || containsAny(upperTypeCode, "INVALID", "VALIDATION"):
		return shop.Errorf(shop.ErrInvalidInput, "rakuten ui-api invalid request (%d): %s", statusCode, detail)
	default:
		return shop.Errorf(shop.ErrStoreError, "rakuten ui-api error (%d): %s", statusCode, detail)
	}
}

func mapUIAPIHTTPStatusError(statusCode int, body []byte) *shop.Error {
	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden:
		return shop.Errorf(shop.ErrAuthExpired, "rakuten ui-api auth expired (%d)", statusCode)
	case statusCode == http.StatusNotFound:
		return shop.Errorf(shop.ErrNotFound, "rakuten ui-api not found (%d): %s", statusCode, truncateBody(body))
	case statusCode == http.StatusTooManyRequests:
		return shop.Errorf(shop.ErrRateLimited, "rakuten ui-api rate limited (%d)", statusCode)
	case statusCode == http.StatusConflict:
		return shop.Errorf(shop.ErrCartChanged, "rakuten ui-api cart changed (%d): %s", statusCode, truncateBody(body))
	case statusCode == http.StatusBadRequest:
		return shop.Errorf(shop.ErrInvalidInput, "rakuten ui-api bad request (%d): %s", statusCode, truncateBody(body))
	case statusCode >= 500:
		return shop.Errorf(shop.ErrStoreError, "rakuten ui-api server error (%d): %s", statusCode, truncateBody(body))
	default:
		return shop.Errorf(shop.ErrStoreError, "rakuten ui-api unexpected status (%d): %s", statusCode, truncateBody(body))
	}
}

// extractInlineScripts parses HTML with golang.org/x/net/html and returns the
// text bodies of executable inline <script> elements only, preventing spoofing
// from merchant product names or HTML attributes outside <script> tags.
func extractInlineScripts(htmlSrc string) []string {
	doc, err := html.Parse(strings.NewReader(htmlSrc))
	if err != nil {
		return nil
	}

	var scripts []string
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode && n.Data == "script" {
			if isExecutableInlineScript(n) {
				var sb strings.Builder
				for c := n.FirstChild; c != nil; c = c.NextSibling {
					if c.Type == html.TextNode {
						sb.WriteString(c.Data)
					}
				}
				if sb.Len() > 0 {
					scripts = append(scripts, sb.String())
				}
			}
			return
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)

	return scripts
}

func isExecutableInlineScript(n *html.Node) bool {
	for _, attr := range n.Attr {
		switch strings.ToLower(attr.Key) {
		case "src":
			if strings.TrimSpace(attr.Val) != "" {
				return false
			}
		case "type":
			mimeType := strings.ToLower(strings.TrimSpace(attr.Val))
			if idx := strings.IndexByte(mimeType, ';'); idx >= 0 {
				mimeType = strings.TrimSpace(mimeType[:idx])
			}
			switch mimeType {
			case "", "text/javascript", "application/javascript",
				"application/ecmascript", "text/ecmascript",
				"application/x-javascript", "text/x-javascript", "module":
			default:
				return false
			}
		}
	}

	return true
}

// extractJSObjectLiteral locates `<varName> = {...}` inside inline <script>
// bodies of htmlSrc and returns the validated JSON object literal bytes.
func extractJSObjectLiteral(htmlSrc, varName string) ([]byte, error) {
	if varName == "" {
		return nil, fmt.Errorf("variable name is required")
	}

	scripts := extractInlineScripts(htmlSrc)
	sawMalformed := false

	for _, script := range scripts {
		if raw, ok, malformed := findJSObjectLiteralInScript(script, varName); ok {
			return raw, nil
		} else if malformed {
			sawMalformed = true
		}
	}

	if sawMalformed {
		return nil, fmt.Errorf("%s has invalid or unterminated JSON object", varName)
	}

	return nil, fmt.Errorf("%s not found in page", varName)
}

func findJSObjectLiteralInScript(script, varName string) ([]byte, bool, bool) {
	sawMalformed := false

	for i := 0; i < len(script); {
		if next, skipped := skipJSCommentOrString(script, i); skipped {
			i = next
			continue
		}

		if strings.HasPrefix(script[i:], varName) {
			prevOK := i == 0 || (!isJSIdentChar(script[i-1]) && script[i-1] != '.')
			end := i + len(varName)
			nextOK := end == len(script) || !isJSIdentChar(script[end])

			if prevOK && nextOK {
				j := skipJSWhitespaceAndComments(script, end)
				if j < len(script) && script[j] == '=' && (j+1 >= len(script) || script[j+1] != '=') {
					j = skipJSWhitespaceAndComments(script, j+1)
					if j < len(script) && script[j] == '{' {
						if obj, ok := scanBalancedJSONObject(script, j); ok && json.Valid(obj) {
							return obj, true, false
						}
						sawMalformed = true
					}
				}
			}

			i = end
			continue
		}

		i++
	}

	return nil, false, sawMalformed
}

func scanBalancedJSONObject(src string, start int) ([]byte, bool) {
	if start >= len(src) || src[start] != '{' {
		return nil, false
	}

	depth := 0
	inString := false
	escaped := false

	for i := start; i < len(src); i++ {
		b := src[i]
		if inString {
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
			} else if b == '"' {
				inString = false
			}
			continue
		}

		switch b {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return []byte(src[start : i+1]), true
			}
		}
	}

	return nil, false
}

// extractJSStringLiteral locates `<varName> = "..."` or `<varName> = '...'`
// inside inline <script> bodies of htmlSrc and returns the decoded string.
func extractJSStringLiteral(htmlSrc, varName string) (string, bool) {
	if varName == "" {
		return "", false
	}

	for _, script := range extractInlineScripts(htmlSrc) {
		if val, ok := findJSStringLiteralInScript(script, varName); ok {
			return val, true
		}
	}

	return "", false
}

func findJSStringLiteralInScript(script, varName string) (string, bool) {
	for i := 0; i < len(script); {
		if next, skipped := skipJSCommentOrString(script, i); skipped {
			i = next
			continue
		}

		if strings.HasPrefix(script[i:], varName) {
			prevOK := i == 0 || (!isJSIdentChar(script[i-1]) && script[i-1] != '.')
			end := i + len(varName)
			nextOK := end == len(script) || !isJSIdentChar(script[end])

			if prevOK && nextOK {
				j := skipJSWhitespaceAndComments(script, end)
				if j < len(script) && script[j] == '=' && (j+1 >= len(script) || script[j+1] != '=') {
					j = skipJSWhitespaceAndComments(script, j+1)
					if j < len(script) && (script[j] == '"' || script[j] == '\'') {
						if decoded, _, ok := parseJSStringLiteral(script, j); ok {
							return decoded, true
						}
					}
				}
			}

			i = end
			continue
		}

		i++
	}

	return "", false
}

// parseJSStringLiteral parses a single- or double-quoted JavaScript string
// literal starting at src[start], decoding \', \", \/, \\, \b, \f, \n, \r, \t,
// \v, \0, \xXX, \uXXXX (including surrogate pairs), and \u{...}.
func parseJSStringLiteral(src string, start int) (string, int, bool) {
	if start >= len(src) || (src[start] != '"' && src[start] != '\'') {
		return "", start, false
	}

	quote := src[start]
	var sb strings.Builder
	i := start + 1

	for i < len(src) {
		b := src[i]
		if b == quote {
			return sb.String(), i + 1, true
		}
		if b == '\n' || b == '\r' {
			return "", start, false
		}
		if b != '\\' {
			sb.WriteByte(b)
			i++
			continue
		}

		i++
		if i >= len(src) {
			return "", start, false
		}

		switch src[i] {
		case '\'':
			sb.WriteByte('\'')
			i++
		case '"':
			sb.WriteByte('"')
			i++
		case '\\':
			sb.WriteByte('\\')
			i++
		case '/':
			sb.WriteByte('/')
			i++
		case 'b':
			sb.WriteByte('\b')
			i++
		case 'f':
			sb.WriteByte('\f')
			i++
		case 'n':
			sb.WriteByte('\n')
			i++
		case 'r':
			sb.WriteByte('\r')
			i++
		case 't':
			sb.WriteByte('\t')
			i++
		case 'v':
			sb.WriteByte('\v')
			i++
		case '0':
			sb.WriteByte(0)
			i++
		case '\n':
			i++
		case '\r':
			i++
			if i < len(src) && src[i] == '\n' {
				i++
			}
		case 'x':
			if i+3 > len(src) {
				return "", start, false
			}
			v, err := strconv.ParseUint(src[i+1:i+3], 16, 8)
			if err != nil {
				return "", start, false
			}
			sb.WriteRune(rune(v))
			i += 3
		case 'u':
			if i+1 < len(src) && src[i+1] == '{' {
				closeIdx := strings.IndexByte(src[i+2:], '}')
				if closeIdx <= 0 {
					return "", start, false
				}
				hexStr := src[i+2 : i+2+closeIdx]
				v, err := strconv.ParseUint(hexStr, 16, 32)
				if err != nil || v > unicode.MaxRune {
					return "", start, false
				}
				sb.WriteRune(rune(v))
				i = i + 2 + closeIdx + 1
				continue
			}
			if i+5 > len(src) {
				return "", start, false
			}
			v, err := strconv.ParseUint(src[i+1:i+5], 16, 16)
			if err != nil {
				return "", start, false
			}
			r1 := rune(v)
			i += 5
			if utf16.IsSurrogate(r1) && i+6 <= len(src) && src[i] == '\\' && src[i+1] == 'u' {
				if v2, err2 := strconv.ParseUint(src[i+2:i+6], 16, 16); err2 == nil {
					if decoded := utf16.DecodeRune(r1, rune(v2)); decoded != unicode.ReplacementChar {
						sb.WriteRune(decoded)
						i += 6
						continue
					}
				}
			}
			sb.WriteRune(r1)
		default:
			r, size := utf8.DecodeRuneInString(src[i:])
			sb.WriteRune(r)
			i += size
		}
	}

	return "", start, false
}

func skipJSCommentOrString(s string, i int) (int, bool) {
	if i >= len(s) {
		return i, false
	}

	if s[i] == '/' && i+1 < len(s) {
		if s[i+1] == '/' {
			i += 2
			for i < len(s) && s[i] != '\n' {
				i++
			}
			return i, true
		}
		if s[i+1] == '*' {
			i += 2
			for i+1 < len(s) {
				if s[i] == '*' && s[i+1] == '/' {
					return i + 2, true
				}
				i++
			}
			return len(s), true
		}
	}

	if s[i] == '"' || s[i] == '\'' || s[i] == '`' {
		quote := s[i]
		i++
		for i < len(s) {
			if s[i] == '\\' {
				i += 2
				continue
			}
			if s[i] == quote {
				return i + 1, true
			}
			if quote != '`' && (s[i] == '\n' || s[i] == '\r') {
				return i + 1, true
			}
			i++
		}
		return len(s), true
	}

	return i, false
}

func skipJSWhitespaceAndComments(s string, i int) int {
	for i < len(s) {
		i = skipASCIIWhitespace(s, i)
		if i+1 < len(s) && s[i] == '/' && (s[i+1] == '/' || s[i+1] == '*') {
			next, skipped := skipJSCommentOrString(s, i)
			if skipped {
				i = next
				continue
			}
		}
		break
	}

	return i
}

func skipASCIIWhitespace(s string, i int) int {
	for i < len(s) {
		switch s[i] {
		case ' ', '\t', '\r', '\n':
			i++
		default:
			return i
		}
	}

	return i
}

func isJSIdentChar(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') || b == '_' || b == '$'
}

// flexInt64 unmarshals JSON integers, whole floats, quoted numeric strings, or null.
type flexInt64 int64

func parseFlexFloat64(raw string) (flexInt64, error) {
	fl, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(fl) || math.IsInf(fl, 0) {
		return 0, fmt.Errorf("invalid flexInt64 %q", raw)
	}
	rounded := math.Round(fl)
	if rounded < minInt64Float || rounded >= maxInt64Float {
		return 0, fmt.Errorf("flexInt64 overflow %q", raw)
	}

	return flexInt64(rounded), nil
}

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = 0
		return nil
	}

	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		s = strings.ReplaceAll(strings.TrimSpace(s), ",", "")
		if s == "" {
			*f = 0
			return nil
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			*f = flexInt64(n)
			return nil
		}
		v, err := parseFlexFloat64(s)
		if err != nil {
			return err
		}
		*f = v
		return nil
	}

	if n, err := strconv.ParseInt(string(b), 10, 64); err == nil {
		*f = flexInt64(n)
		return nil
	}
	v, err := parseFlexFloat64(string(b))
	if err != nil {
		return err
	}
	*f = v
	return nil
}

// flexInt unmarshals JSON integers, whole floats, quoted numeric strings, or null.
type flexInt int

func (f *flexInt) UnmarshalJSON(data []byte) error {
	var v flexInt64
	if err := v.UnmarshalJSON(data); err != nil {
		return err
	}
	if int64(v) < math.MinInt || int64(v) > math.MaxInt {
		return fmt.Errorf("flexInt overflow %d", v)
	}
	*f = flexInt(v)
	return nil
}

// flexString unmarshals JSON strings, numbers, booleans, or null into a string.
type flexString string

func (f *flexString) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*f = flexString(s)
		return nil
	}

	*f = flexString(string(b))
	return nil
}
