package rakuten

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/saucesteals/shop"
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
// without mutating Store.client or leaking cookies to foreign domains.
type cartSession struct {
	store        *Store
	auth         *authState
	cookies      map[cookieKey]sessionCookie
	csrfToken    string
	tabID        string
	lastPageURL  string
	cartOrigin   *url.URL
	apiOrigin    *url.URL
	allowedBases []*url.URL
}

type cartStatePayload struct {
	CheckoutUser      *cartCheckoutUser               `json:"checkoutUser,omitempty"`
	User              *cartCheckoutUser               `json:"user,omitempty"`
	ShopDisplayOrder  *cartShopDisplayOrder           `json:"shopDisplayOrder,omitempty"`
	Shops             map[string]cartShop             `json:"shops,omitempty"`
	ShopItems         map[string]cartShopItems        `json:"shopItems,omitempty"`
	ShopItemSubtotals map[string]cartShopItemSubtotal `json:"shopItemSubtotals,omitempty"`
}

func (p *cartStatePayload) isLoggedIn() bool {
	if p == nil {
		return false
	}
	if p.CheckoutUser != nil {
		return p.CheckoutUser.IsLoggedIn
	}
	return p.User != nil && p.User.IsLoggedIn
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

type uiAPIMetaEnvelope struct {
	ClientTabID json.RawMessage `json:"clientTabId,omitempty"`
	UIControl   json.RawMessage `json:"uiControl,omitempty"`
	Error       json.RawMessage `json:"error,omitempty"`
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

type uiAPIError struct {
	ErrorType    string `json:"errorType,omitempty"`
	ErrorMessage string `json:"errorMessage,omitempty"`
	ErrorCode    string `json:"errorCode,omitempty"`
}

// bootstrapCartSession initializes an authenticated Rakuten cart/checkout web
// session via GET <cartBaseURL>/cart/, retrying once with freshly minted RIAM
// cookies (without persisted CheckoutCookies) if the session is unauthenticated.
func (s *Store) bootstrapCartSession(ctx context.Context) (*cartSession, *cartStatePayload, *authState, error) {
	auth, err := s.ensureCookies(ctx, false)
	if err != nil {
		return nil, nil, nil, err
	}

	cs := s.newCartSession(auth, true)
	state, err := cs.loadCartState(ctx)
	if err == nil && state.isLoggedIn() {
		return cs, state, auth, nil
	}
	if err != nil && !shop.IsAuthExpired(err) {
		return nil, nil, nil, err
	}

	auth, err = s.ensureCookies(ctx, true)
	if err != nil {
		return nil, nil, nil, err
	}

	cs = s.newCartSession(auth, false)
	state, err = cs.loadCartState(ctx)
	if err != nil {
		return nil, nil, nil, err
	}
	if !state.isLoggedIn() {
		return nil, nil, nil, shop.Errorf(shop.ErrAuthExpired, "rakuten cart session not authenticated; %s", s.reloginHint())
	}
	return cs, state, auth, nil
}

func (s *Store) initCartSession(tabID string) *cartSession {
	cartOrigin, _ := url.Parse(s.endpoints.cartBaseURL)
	apiOrigin, _ := url.Parse(s.endpoints.checkoutAPIBaseURL)
	var bases []*url.URL
	if cartOrigin != nil && cartOrigin.Host != "" {
		bases = append(bases, cartOrigin)
	}
	if apiOrigin != nil && apiOrigin.Host != "" {
		bases = append(bases, apiOrigin)
	}
	return &cartSession{
		store:        s,
		cookies:      make(map[cookieKey]sessionCookie),
		tabID:        tabID,
		cartOrigin:   cartOrigin,
		apiOrigin:    apiOrigin,
		allowedBases: bases,
	}
}

func (s *Store) newCartSession(auth *authState, includePersistedCheckoutCookies bool) *cartSession {
	cs := s.initCartSession(newUUIDv4())
	cs.auth = auth
	if includePersistedCheckoutCookies && auth != nil {
		now := s.now()
		for _, c := range auth.CheckoutCookies {
			if !isStoredCookieExpired(c.Expires, now) {
				cs.addStoredCookie(c)
			}
		}
	}
	cs.reconcileAuthCookies(auth)
	return cs
}

func (s *Store) restoreCartSession(saved *checkoutState) *cartSession {
	cs := s.initCartSession(saved.TabID)
	cs.csrfToken = saved.CSRFToken
	cs.lastPageURL = saved.LastPageURL

	now := s.now()
	for _, c := range saved.Cookies {
		if !isStoredCookieExpired(c.Expires, now) {
			cs.addStoredCookie(c)
		}
	}
	return cs
}

func (cs *cartSession) loadCartState(ctx context.Context) (*cartStatePayload, error) {
	var state cartStatePayload
	if err := cs.loadPageState(ctx, joinURL(cs.store.endpoints.cartBaseURL, cartBootstrapPath), &state); err != nil {
		return nil, err
	}
	return &state, nil
}

// doPageGet executes an authenticated GET request following up to
// maxCartRedirects allowed redirects, absorbing Set-Cookie and x-csrf-token
// headers on every hop, and enforcing host/auth-redirect safety.
func (cs *cartSession) doPageGet(ctx context.Context, startURL *url.URL, accept, label string, authErrCode shop.ErrorCode, trackReceived bool) ([]byte, map[cookieKey]bool, error) {
	currentURL := startURL
	triedSilentSSO := false
	var receivedKeys map[cookieKey]bool
	if trackReceived {
		receivedKeys = make(map[cookieKey]bool)
	}

	for redirects := 0; ; redirects++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL.String(), nil)
		if err != nil {
			return nil, nil, shop.Errorf(shop.ErrInternal, "build %s request (%s): %s", label, sanitizeURLForError(currentURL), sanitizeCallbackError(err))
		}
		req.Header.Set("User-Agent", webUserAgent)
		req.Header.Set("Accept-Language", "ja-JP")
		req.Header.Set("Accept", accept)
		if hdr := cs.cookieHeaderForURL(currentURL); hdr != "" {
			req.Header.Set("Cookie", hdr)
		}

		resp, err := cs.store.client.Do(req)
		if err != nil {
			return nil, nil, shop.Errorf(shop.ErrNetwork, "%s request (%s): %s", label, sanitizeURLForError(currentURL), sanitizeCallbackError(err))
		}

		setKeys, deletedKeys := cs.absorbResponseHeaders(currentURL, resp.Header)
		if receivedKeys != nil {
			for _, k := range deletedKeys {
				delete(receivedKeys, k)
			}
			for _, k := range setKeys {
				receivedKeys[k] = true
			}
		}

		if isRedirectStatus(resp.StatusCode) {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()

			if redirects >= maxCartRedirects {
				return nil, nil, shop.Errorf(shop.ErrStoreError, "%s exceeded %d redirects", label, maxCartRedirects)
			}
			loc := strings.TrimSpace(resp.Header.Get("Location"))
			if loc == "" {
				return nil, nil, shop.Errorf(shop.ErrStoreError, "%s redirect (%d) missing Location header", label, resp.StatusCode)
			}
			nextURL, parseErr := currentURL.Parse(loc)
			if parseErr != nil {
				return nil, nil, shop.Errorf(shop.ErrStoreError, "%s invalid redirect URL (%s): %s", label, sanitizeURLForError(currentURL), sanitizeCallbackError(parseErr))
			}
			if isRakutenAuthRedirect(nextURL, cs.store.endpoints.authBaseURL, startURL) {
				if authErrCode == shop.ErrAuthExpired && !triedSilentSSO && cs.auth != nil {
					triedSilentSSO = true
					ssoRes, ssoErr := cs.store.resolveSilentSSO(ctx, cs.auth, nextURL, cs)
					if ssoErr == nil {
						cs.store.persistSilentSSOCookies(cs.auth, ssoRes, cs)
						if cbURL, cbErr := url.Parse(ssoRes.callbackURL); cbErr == nil {
							currentURL = cbURL
							continue
						}
					} else if !errors.Is(ssoErr, errSilentSSOInteractive) {
						return nil, nil, ssoErr
					}
				}
				if authErrCode == shop.ErrAuthExpired {
					return nil, nil, shop.Errorf(shop.ErrAuthExpired, "%s redirected to auth host %q; session expired", label, nextURL.Host).
						WithDetails(map[string]any{"checkoutAuthUrl": nextURL.String()})
				}
				return nil, nil, shop.Errorf(authErrCode, "%s redirected to auth host %q; retry checkout login", label, nextURL.Host)
			}
			if !cs.isAllowedRedirect(startURL, nextURL) {
				return nil, nil, shop.Errorf(shop.ErrStoreError, "%s redirect to untrusted host %q", label, nextURL.Host)
			}
			currentURL = nextURL
			continue
		}

		body, readErr := readResponseBody(resp, label)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, nil, readErr
		}
		if authErrCode == shop.ErrAuthFailed && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			return nil, nil, shop.Errorf(shop.ErrAuthFailed, "%s rejected (%d)", label, resp.StatusCode)
		}
		if (authErrCode == shop.ErrAuthExpired && resp.StatusCode != http.StatusOK) || resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return nil, nil, mapHTTPStatusError(resp.StatusCode, label, truncateBody(body), true)
		}

		cs.lastPageURL = currentURL.String()
		return body, receivedKeys, nil
	}
}

func (cs *cartSession) absorbResponseHeaders(reqURL *url.URL, hdr http.Header) (setKeys, deletedKeys []cookieKey) {
	setKeys, deletedKeys = cs.absorbSetCookies(reqURL, hdr.Values("Set-Cookie"))
	if tok := strings.TrimSpace(hdr.Get("x-csrf-token")); tok != "" {
		cs.csrfToken = tok
	}
	return setKeys, deletedKeys
}

func (cs *cartSession) loadPageState(ctx context.Context, pageURL string, dest any) error {
	originURL, err := url.Parse(pageURL)
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "parse rakuten page URL: %v", err)
	}
	body, _, err := cs.doPageGet(ctx, originURL, "text/html,application/xhtml+xml", "rakuten cart", shop.ErrAuthExpired, false)
	if err != nil {
		return err
	}

	scripts := extractInlineScripts(string(body))
	if tok, ok := extractJSStringLiteralFromScripts(scripts, checkoutTokenVarName); ok && tok != "" {
		cs.csrfToken = tok
	}
	rawState, err := extractJSObjectLiteralFromScripts(scripts, initialStateVarName)
	if err != nil {
		return shop.Errorf(shop.ErrStoreError, "extract rakuten cart state: %v", err)
	}

	cs.absorbTabIDFromJSON(rawState)
	if dest != nil {
		if err := json.Unmarshal(rawState, dest); err != nil {
			return shop.Errorf(shop.ErrInternal, "parse rakuten cart initial state: %v", err)
		}
	}
	return nil
}

func (cs *cartSession) followCheckoutCallback(ctx context.Context, callbackURL *url.URL, auth *authState) ([]storedCookie, error) {
	_, receivedKeys, err := cs.doPageGet(ctx, callbackURL, "text/html,application/xhtml+xml,application/json", "rakuten checkout callback", shop.ErrAuthFailed, true)
	if err != nil {
		return nil, err
	}
	for _, baseKey := range cs.reconcileAuthCookies(auth) {
		delete(receivedKeys, baseKey)
	}
	return cs.exportCookiesForKeys(receivedKeys), nil
}

// doUIAPI sends a request to Rakuten's cart/checkout UI-API, carrying session
// cookies, x-csrf-token, optional x-client-tab-id, and rotating csrfToken,
// tabID, and cookies from every response (including non-2xx).
func (cs *cartSession) doUIAPI(ctx context.Context, method, path string, body any, useTabID bool, dest any) error {
	var bodyReader io.Reader
	if body != nil {
		payload, err := json.Marshal(body)
		if err != nil {
			return shop.Errorf(shop.ErrInternal, "marshal rakuten ui-api request: %v", err)
		}
		bodyReader = bytes.NewReader(payload)
	}

	reqURL, err := url.Parse(joinURL(cs.store.endpoints.checkoutAPIBaseURL, path))
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "parse rakuten ui-api URL: %v", err)
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL.String(), bodyReader)
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "build rakuten ui-api request: %v", err)
	}

	referer := cmp.Or(cs.lastPageURL, joinURL(cs.store.endpoints.cartBaseURL, cartBootstrapPath))
	if body != nil {
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-client-id", uiAPIClientID)
	req.Header.Set("x-co-request-id", newUUIDv4())
	req.Header.Set("Origin", originFromURL(referer))
	req.Header.Set("Referer", referer)
	req.Header.Set("User-Agent", webUserAgent)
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

	cs.absorbResponseHeaders(reqURL, resp.Header)

	trimmed := bytes.TrimSpace(respBody)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var meta uiAPIMetaEnvelope
		if json.Unmarshal(trimmed, &meta) == nil {
			cs.absorbTabIDFromMeta(&meta)
			if len(meta.Error) > 0 {
				var apiErr uiAPIError
				if json.Unmarshal(meta.Error, &apiErr) == nil && (strings.TrimSpace(apiErr.ErrorType) != "" ||
					strings.TrimSpace(apiErr.ErrorCode) != "" ||
					strings.TrimSpace(apiErr.ErrorMessage) != "") {
					return mapUIAPIError(resp.StatusCode, &apiErr)
				}
			}
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return mapHTTPStatusError(resp.StatusCode, "rakuten ui-api", truncateBody(respBody), true)
	}

	if dest != nil && len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, dest); err != nil {
			return shop.Errorf(shop.ErrInternal, "parse rakuten ui-api response: %v", err)
		}
	}
	return nil
}

func (cs *cartSession) absorbTabIDFromJSON(raw []byte) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '{' {
		var meta uiAPIMetaEnvelope
		if json.Unmarshal(trimmed, &meta) == nil {
			cs.absorbTabIDFromMeta(&meta)
		}
	}
}

func (cs *cartSession) absorbTabIDFromMeta(meta *uiAPIMetaEnvelope) {
	var topLevel string
	if len(meta.ClientTabID) > 0 {
		_ = json.Unmarshal(meta.ClientTabID, &topLevel)
	}
	var ctrl *cartUIControl
	if len(meta.UIControl) > 0 {
		var c cartUIControl
		if json.Unmarshal(meta.UIControl, &c) == nil {
			ctrl = &c
		}
	}
	if tid := extractClientTabID(topLevel, ctrl); tid != "" {
		cs.tabID = tid
	}
}

func extractClientTabID(topLevel string, uiControl *cartUIControl) string {
	var ctrlID, logID string
	if uiControl != nil {
		ctrlID = strings.TrimSpace(uiControl.ClientTabID)
		if uiControl.ActionLog != nil {
			logID = strings.TrimSpace(uiControl.ActionLog.TabID)
		}
	}
	return cmp.Or(ctrlID, logID, strings.TrimSpace(topLevel))
}

func sanitizeURLForError(u *url.URL) string {
	if u == nil {
		return ""
	}
	return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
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
	if strings.Contains(msg, "failed to parse Location header") {
		return "invalid redirect Location header"
	}
	if strings.Contains(msg, "malformed MIME header") {
		return "malformed HTTP response header"
	}
	return msg
}

func isRedirectStatus(code int) bool {
	return code == http.StatusMovedPermanently || code == http.StatusFound ||
		code == http.StatusSeeOther || code == http.StatusTemporaryRedirect ||
		code == http.StatusPermanentRedirect
}

func isRakutenAuthRedirect(targetURL *url.URL, authBaseURL string, originURL *url.URL) bool {
	if targetURL == nil || targetURL.Host == "" || (targetURL.Scheme != "https" && targetURL.Scheme != "http") {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(targetURL.Hostname(), "."))
	if host == "login.account.rakuten.com" || host == "id.rakuten.co.jp" || strings.HasSuffix(host, ".id.rakuten.co.jp") {
		return true
	}
	if authURL, err := url.Parse(authBaseURL); err == nil && authURL.Host != "" {
		return (originURL == nil || !strings.EqualFold(authURL.Host, originURL.Host)) && strings.EqualFold(targetURL.Host, authURL.Host)
	}
	return false
}

func (s *Store) allowedCheckoutBases() []*url.URL {
	var bases []*url.URL
	for _, raw := range []string{s.endpoints.cartBaseURL, s.endpoints.checkoutAPIBaseURL} {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			bases = append(bases, u)
		}
	}
	return bases
}

func (cs *cartSession) isAllowedRedirect(originURL, targetURL *url.URL) bool {
	return isAllowedCartRedirect(originURL, targetURL, cs.allowedBases...)
}

func isAllowedCartRedirect(originURL, targetURL *url.URL, extraAllowed ...*url.URL) bool {
	if (originURL == nil && len(extraAllowed) == 0) || targetURL == nil || targetURL.Host == "" || targetURL.User != nil {
		return false
	}
	matchesBase := func(base *url.URL) bool {
		return base != nil && base.Host != "" && strings.EqualFold(targetURL.Host, base.Host) &&
			(targetURL.Scheme == "https" || (base.Scheme == "http" && targetURL.Scheme == "http"))
	}
	if matchesBase(originURL) || slices.ContainsFunc(extraAllowed, matchesBase) {
		return true
	}
	if targetURL.Scheme != "https" || (targetURL.Port() != "" && targetURL.Port() != "443") {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(targetURL.Hostname(), "."))
	return strings.HasSuffix(host, ".step.rakuten.co.jp") && !strings.HasPrefix(host, ".")
}

func originFromURL(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Scheme != "" && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return strings.TrimRight(rawURL, "/")
}

func mapUIAPIError(statusCode int, apiErr *uiAPIError) *shop.Error {
	errType := strings.TrimSpace(apiErr.ErrorType)
	errCode := strings.TrimSpace(apiErr.ErrorCode)
	errMsg := strings.TrimSpace(apiErr.ErrorMessage)

	var parts []string
	if errType != "" {
		parts = append(parts, errType)
	}
	if errCode != "" {
		parts = append(parts, "code "+errCode)
	}
	prefix := strings.Join(parts, ", ")
	detail := errMsg
	if prefix != "" && detail != "" {
		detail = prefix + ": " + detail
	} else {
		detail = cmp.Or(prefix, detail, "unknown error")
	}

	upper := strings.ToUpper(errType + " " + errCode)
	lower := strings.ToLower(errMsg)

	isQtyLimit := containsAny(upper, "QUANTITY", "MAX_QTY", "QTY_LIMIT", "PURCHASE_LIMIT", "ORDER_LIMIT", "CART_LIMIT", "ITEM_LIMIT", "BUY_LIMIT", "UPPER_LIMIT") ||
		containsAny(lower, "quantity limit", "purchase limit", "cart limit", "maximum quantity", "購入上限", "数量上限", "個数制限", "購入可能数")

	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden ||
		containsAny(upper, "AUTH", "UNAUTHORIZED", "SESSION_EXPIRED", "CSRF", "LOGIN"):
		return shop.Errorf(shop.ErrAuthExpired, "rakuten ui-api auth error (%d): %s", statusCode, detail)
	case statusCode == http.StatusNotFound || strings.Contains(upper, "NOT_FOUND"):
		return shop.Errorf(shop.ErrNotFound, "rakuten ui-api not found (%d): %s", statusCode, detail)
	case statusCode == http.StatusTooManyRequests || containsAny(upper, "RATE_LIMIT", "TOO_MANY"):
		return shop.Errorf(shop.ErrRateLimited, "rakuten ui-api rate limited (%d): %s", statusCode, detail)
	case statusCode == http.StatusConflict || containsAny(upper, "CART_CHANGED", "CONFLICT"):
		return shop.Errorf(shop.ErrCartChanged, "rakuten ui-api cart changed (%d): %s", statusCode, detail)
	case isQtyLimit:
		return shop.Errorf(shop.ErrQuantityLimit, "rakuten ui-api quantity limit (%d): %s", statusCode, detail)
	case containsAny(upper, "STOCK", "SOLD_OUT", "SOLDOUT") || containsAny(lower, "out of stock", "在庫"):
		return shop.Errorf(shop.ErrOutOfStock, "rakuten ui-api out of stock (%d): %s", statusCode, detail)
	case statusCode == http.StatusBadRequest || containsAny(upper, "INVALID", "VALIDATION"):
		return shop.Errorf(shop.ErrInvalidInput, "rakuten ui-api invalid request (%d): %s", statusCode, detail)
	default:
		return shop.Errorf(shop.ErrStoreError, "rakuten ui-api error (%d): %s", statusCode, detail)
	}
}

// orderedMapKeys returns keys present in m following preferred order first
// (deduplicated), followed by remaining keys sorted by cmpExtra (or standard
// lexicographical order when cmpExtra is nil).
func orderedMapKeys[S ~string, V any](m map[string]V, preferred []S, cmpExtra func(a, b string) int) []string {
	seen := make(map[string]struct{}, len(m))
	order := make([]string, 0, len(m))
	for _, raw := range preferred {
		id := strings.TrimSpace(string(raw))
		if id == "" {
			continue
		}
		if _, exists := m[id]; !exists {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		order = append(order, id)
	}
	extra := make([]string, 0, len(m)-len(order))
	for id := range m {
		if _, ok := seen[id]; !ok {
			extra = append(extra, id)
		}
	}
	if cmpExtra != nil {
		slices.SortFunc(extra, cmpExtra)
	} else {
		slices.Sort(extra)
	}
	return append(order, extra...)
}

func cmpNumericKey(a, b string) int {
	if na, ea := strconv.Atoi(a); ea == nil {
		if nb, eb := strconv.Atoi(b); eb == nil {
			return cmp.Compare(na, nb)
		}
	}
	return cmp.Compare(a, b)
}

// flexInt64 unmarshals JSON integers, whole floats, quoted numeric strings, or null.
type flexInt64 int64

func (f *flexInt64) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*f = 0
		return nil
	}
	s := string(b)
	if b[0] == '"' {
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s = strings.ReplaceAll(strings.TrimSpace(s), ",", ""); s == "" {
			*f = 0
			return nil
		}
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		*f = flexInt64(n)
		return nil
	}
	fl, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(fl) || math.IsInf(fl, 0) {
		return fmt.Errorf("invalid flexInt64 %q", s)
	}
	if rounded := math.Round(fl); rounded < minInt64Float || rounded >= maxInt64Float {
		return fmt.Errorf("flexInt64 overflow %q", s)
	} else {
		*f = flexInt64(rounded)
	}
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
	*f = flexString(b)
	return nil
}
