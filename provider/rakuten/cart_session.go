package rakuten

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/saucesteals/shop"
)

const (
	cartBootstrapPath = "/cart/"
	maxCartRedirects  = 5
	uiAPIClientID     = "dui-sp"

	initialStateVarName  = "window.__INITIAL_STATE__"
	checkoutTokenVarName = "window.__CHECKOUT_TOKEN__"
)

// cartSession manages cookies, CSRF token rotation, and tab state across
// Rakuten's cart web page (cartBaseURL) and UI-API (checkoutAPIBaseURL)
// without ever mutating Store.client or leaking cookies to foreign domains.
type cartSession struct {
	store     *Store
	cookies   map[string]string
	csrfToken string
	tabID     string
}

type cartStatePayload struct {
	CheckoutUser      *cartCheckoutUser               `json:"checkoutUser,omitempty"`
	ShopDisplayOrder  *cartShopDisplayOrder           `json:"shopDisplayOrder,omitempty"`
	Shops             map[string]cartShop             `json:"shops,omitempty"`
	ShopItems         map[string]cartShopItems        `json:"shopItems,omitempty"`
	ShopItemSubtotals map[string]cartShopItemSubtotal `json:"shopItemSubtotals,omitempty"`
}

func (p *cartStatePayload) hasCartState() bool {
	return p != nil && p.ShopDisplayOrder != nil && p.ShopItems != nil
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
// checkoutUser.isLoggedIn == false (or returns 401/403), it forces a single
// RIAM cookie refresh and retries once.
func (s *Store) bootstrapCartSession(ctx context.Context) (*cartSession, *cartStatePayload, error) {
	rz, ra, rb, err := s.ensureCookies(ctx, false)
	if err != nil {
		return nil, nil, err
	}

	cs, err := s.newCartSession(rz, ra, rb)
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
	// so any guest cookies from the first attempt are discarded.
	rz, ra, rb, err = s.ensureCookies(ctx, true)
	if err != nil {
		return nil, nil, err
	}

	cs, err = s.newCartSession(rz, ra, rb)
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

func (s *Store) newCartSession(rz, ra, rb string) (*cartSession, error) {
	tabID, err := newUUIDv4()
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "generate cart tab id: %v", err)
	}

	cookies := make(map[string]string)

	// Load any persisted CheckoutCookies first so fresh RIAM Rz/Ra/Rb always
	// take precedence and never get overwritten by stale values.
	if state, loadErr := s.loadAuth(); loadErr == nil && state != nil {
		now := s.now()
		for _, c := range state.CheckoutCookies {
			name := strings.TrimSpace(c.Name)
			if name == "" {
				continue
			}
			if c.Expires != "" {
				if exp, parseErr := parseCookieExpires(c.Expires); parseErr == nil && !exp.After(now) {
					continue
				}
			}
			cookies[name] = c.Value
		}
	}

	if rz != "" {
		cookies["Rz"] = rz
	}
	if ra != "" {
		cookies["Ra"] = ra
	}
	if rb != "" {
		cookies["Rb"] = rb
	}

	return &cartSession{
		store:   s,
		cookies: cookies,
		tabID:   tabID,
	}, nil
}

// loadCartState fetches GET <cartBaseURL>/cart/, following up to 5 redirects
// strictly within the same host or *.rakuten.co.jp, accumulating Set-Cookie
// headers verbatim, and parsing window.__INITIAL_STATE__ and optional
// window.__CHECKOUT_TOKEN__.
func (cs *cartSession) loadCartState(ctx context.Context) (*cartStatePayload, error) {
	initialRaw := joinURL(cs.store.endpoints.cartBaseURL, cartBootstrapPath)
	originURL, err := url.Parse(initialRaw)
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "parse rakuten cart URL: %v", err)
	}

	currentURL := originURL
	for redirects := 0; ; redirects++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL.String(), nil)
		if err != nil {
			return nil, shop.Errorf(shop.ErrInternal, "build rakuten cart request: %v", err)
		}

		req.Header.Set("User-Agent", ichibaAppUserAgent)
		req.Header.Set("Accept-Language", "ja-JP")
		req.Header.Set("Accept", "text/html,application/xhtml+xml")
		if hdr := cs.cookieHeader(); hdr != "" {
			req.Header.Set("Cookie", hdr)
		}

		resp, err := cs.store.client.Do(req)
		if err != nil {
			return nil, shop.Errorf(shop.ErrNetwork, "rakuten cart request: %v", err)
		}

		cs.absorbSetCookies(resp.Header.Values("Set-Cookie"))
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
				return nil, shop.Errorf(shop.ErrStoreError, "rakuten cart invalid redirect URL: %v", parseErr)
			}
			if !isAllowedCartRedirect(originURL, nextURL) {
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

		htmlStr := string(body)
		if tok, ok := extractJSStringLiteral(htmlStr, checkoutTokenVarName); ok && tok != "" {
			cs.csrfToken = tok
		}

		rawState, err := extractJSObjectLiteral(htmlStr, initialStateVarName)
		if err != nil {
			return nil, shop.Errorf(shop.ErrStoreError, "extract rakuten cart state: %v", err)
		}

		var state cartStatePayload
		if err := json.Unmarshal(rawState, &state); err != nil {
			return nil, shop.Errorf(shop.ErrInternal, "parse rakuten cart initial state: %v", err)
		}

		return &state, nil
	}
}

// doUIAPI sends a JSON request to Rakuten's cart/checkout UI-API
// (<checkoutAPIBaseURL>/<path>), carrying accumulated session cookies,
// x-csrf-token, optional x-client-tab-id, and rotating csrfToken and cookies
// from every response.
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
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "build rakuten ui-api request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-client-id", uiAPIClientID)
	req.Header.Set("x-co-request-id", reqID)
	req.Header.Set("Origin", originFromURL(cs.store.endpoints.cartBaseURL))
	req.Header.Set("Referer", joinURL(cs.store.endpoints.cartBaseURL, cartBootstrapPath))
	req.Header.Set("User-Agent", ichibaAppUserAgent)
	req.Header.Set("Accept-Language", "ja-JP")
	if useTabID && cs.tabID != "" {
		req.Header.Set("x-client-tab-id", cs.tabID)
	}
	if cs.csrfToken != "" {
		req.Header.Set("x-csrf-token", cs.csrfToken)
	}
	if hdr := cs.cookieHeader(); hdr != "" {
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
	cs.absorbSetCookies(resp.Header.Values("Set-Cookie"))
	if tok := strings.TrimSpace(resp.Header.Get("x-csrf-token")); tok != "" {
		cs.csrfToken = tok
	}

	trimmed := bytes.TrimSpace(respBody)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var errEnv uiAPIErrorEnvelope
		if json.Unmarshal(trimmed, &errEnv) == nil && errEnv.Error != nil &&
			(strings.TrimSpace(errEnv.Error.ErrorType) != "" || strings.TrimSpace(errEnv.Error.ErrorMessage) != "") {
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

// absorbSetCookies parses raw Set-Cookie headers while preserving quoted
// cookie values (e.g. cart-key="...") verbatim.
func (cs *cartSession) absorbSetCookies(headers []string) {
	now := cs.store.now()
	for _, raw := range headers {
		nameVal, attrPart, _ := strings.Cut(raw, ";")
		name, val, hasEq := strings.Cut(nameVal, "=")
		name = strings.TrimSpace(name)
		val = strings.TrimSpace(val)
		if !hasEq || name == "" {
			continue
		}

		var (
			hasMaxAge bool
			maxAge    int
			hasExp    bool
			expTime   time.Time
		)

		for attrPart != "" {
			var attr string
			attr, attrPart, _ = strings.Cut(attrPart, ";")
			attr = strings.TrimSpace(attr)
			if attr == "" {
				continue
			}
			k, v, ok := strings.Cut(attr, "=")
			if !ok {
				continue
			}
			k = strings.ToLower(strings.TrimSpace(k))
			v = strings.TrimSpace(v)
			switch k {
			case "max-age":
				if n, err := strconv.Atoi(v); err == nil {
					hasMaxAge = true
					maxAge = n
				}
			case "expires":
				if t, err := parseCookieExpires(v); err == nil {
					hasExp = true
					expTime = t
				}
			}
		}

		// Per RFC 6265, Max-Age takes precedence over Expires.
		if hasMaxAge {
			if maxAge <= 0 {
				delete(cs.cookies, name)
				continue
			}
		} else if hasExp && !expTime.After(now) {
			delete(cs.cookies, name)
			continue
		}

		cs.cookies[name] = val
	}
}

func (cs *cartSession) cookieHeader() string {
	if len(cs.cookies) == 0 {
		return ""
	}

	names := make([]string, 0, len(cs.cookies))
	for name := range cs.cookies {
		names = append(names, name)
	}
	sort.Strings(names)

	parts := make([]string, 0, len(names))
	for _, name := range names {
		parts = append(parts, name+"="+cs.cookies[name])
	}

	return strings.Join(parts, "; ")
}

func parseCookieExpires(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t, nil
	}
	if t, err := http.ParseTime(raw); err == nil {
		return t, nil
	}
	for _, layout := range []string{
		"Mon, 02-Jan-2006 15:04:05 GMT",
		"Mon, 02-Jan-06 15:04:05 GMT",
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

func isAllowedCartRedirect(originURL, targetURL *url.URL) bool {
	if originURL == nil || targetURL == nil || targetURL.Host == "" || targetURL.User != nil {
		return false
	}
	if targetURL.Scheme != "https" && !(originURL.Scheme == "http" && targetURL.Scheme == "http") {
		return false
	}
	if strings.EqualFold(targetURL.Host, originURL.Host) {
		return true
	}

	host := strings.ToLower(targetURL.Hostname())
	return host == canonicalDomain || strings.HasSuffix(host, "."+canonicalDomain)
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
	errMsg := strings.TrimSpace(apiErr.ErrorMessage)

	detail := errMsg
	if errType != "" {
		if detail != "" {
			detail = errType + ": " + detail
		} else {
			detail = errType
		}
	}
	if detail == "" {
		detail = "unknown error"
	}

	upperType := strings.ToUpper(errType)
	lowerMsg := strings.ToLower(errMsg)

	switch {
	case statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden ||
		strings.Contains(upperType, "AUTH") || strings.Contains(upperType, "UNAUTHORIZED") ||
		strings.Contains(upperType, "SESSION_EXPIRED") || strings.Contains(upperType, "CSRF") ||
		strings.Contains(upperType, "LOGIN"):
		return shop.Errorf(shop.ErrAuthExpired, "rakuten ui-api auth error (%d): %s", statusCode, detail)
	case statusCode == http.StatusNotFound || strings.Contains(upperType, "NOT_FOUND"):
		return shop.Errorf(shop.ErrNotFound, "rakuten ui-api not found (%d): %s", statusCode, detail)
	case statusCode == http.StatusTooManyRequests || strings.Contains(upperType, "RATE_LIMIT") || strings.Contains(upperType, "TOO_MANY"):
		return shop.Errorf(shop.ErrRateLimited, "rakuten ui-api rate limited (%d): %s", statusCode, detail)
	case statusCode == http.StatusConflict || strings.Contains(upperType, "CART_CHANGED") || strings.Contains(upperType, "CONFLICT"):
		return shop.Errorf(shop.ErrCartChanged, "rakuten ui-api cart changed (%d): %s", statusCode, detail)
	case strings.Contains(upperType, "QUANTITY") || strings.Contains(upperType, "LIMIT"):
		return shop.Errorf(shop.ErrQuantityLimit, "rakuten ui-api quantity limit (%d): %s", statusCode, detail)
	case strings.Contains(upperType, "STOCK") || strings.Contains(lowerMsg, "out of stock"):
		return shop.Errorf(shop.ErrOutOfStock, "rakuten ui-api out of stock (%d): %s", statusCode, detail)
	case statusCode == http.StatusBadRequest || strings.Contains(upperType, "INVALID") || strings.Contains(upperType, "VALIDATION"):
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

// extractJSObjectLiteral locates `<varName> = {...}` in src and returns the
// balanced JSON object literal bytes, properly handling double-quoted JSON
// strings and backslash escapes (\" and \\).
func extractJSObjectLiteral(src, varName string) ([]byte, error) {
	if varName == "" {
		return nil, fmt.Errorf("variable name is required")
	}

	searchFrom := 0
	for searchFrom < len(src) {
		rel := strings.Index(src[searchFrom:], varName)
		if rel < 0 {
			return nil, fmt.Errorf("%s not found in page", varName)
		}
		idx := searchFrom + rel
		searchFrom = idx + len(varName)

		if idx > 0 && isJSIdentChar(src[idx-1]) {
			continue
		}

		i := skipASCIIWhitespace(src, idx+len(varName))
		if i >= len(src) || src[i] != '=' {
			continue
		}
		i = skipASCIIWhitespace(src, i+1)
		if i >= len(src) || src[i] != '{' {
			continue
		}

		start := i
		depth := 0
		inString := false
		escaped := false

		for ; i < len(src); i++ {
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
					return []byte(src[start : i+1]), nil
				}
			}
		}

		return nil, fmt.Errorf("%s has unterminated JSON object", varName)
	}

	return nil, fmt.Errorf("%s not found in page", varName)
}

// extractJSStringLiteral locates `<varName> = "..."` or `<varName> = '...'` in
// src and returns the decoded string value.
func extractJSStringLiteral(src, varName string) (string, bool) {
	if varName == "" {
		return "", false
	}

	searchFrom := 0
	for searchFrom < len(src) {
		rel := strings.Index(src[searchFrom:], varName)
		if rel < 0 {
			return "", false
		}
		idx := searchFrom + rel
		searchFrom = idx + len(varName)

		if idx > 0 && isJSIdentChar(src[idx-1]) {
			continue
		}

		i := skipASCIIWhitespace(src, idx+len(varName))
		if i >= len(src) || src[i] != '=' {
			continue
		}
		i = skipASCIIWhitespace(src, i+1)
		if i >= len(src) || (src[i] != '"' && src[i] != '\'') {
			continue
		}

		quote := src[i]
		start := i
		i++
		escaped := false
		for ; i < len(src); i++ {
			b := src[i]
			if escaped {
				escaped = false
				continue
			}
			if b == '\\' {
				escaped = true
				continue
			}
			if b == quote {
				if quote == '"' {
					var s string
					if err := json.Unmarshal([]byte(src[start:i+1]), &s); err == nil {
						return s, true
					}
				}
				raw := src[start+1 : i]
				raw = strings.ReplaceAll(raw, `\'`, `'`)
				raw = strings.ReplaceAll(raw, `\\`, `\`)
				return raw, true
			}
		}

		return "", false
	}

	return "", false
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
		fl, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(fl) || math.IsInf(fl, 0) {
			return fmt.Errorf("invalid flexInt64 %q", s)
		}
		*f = flexInt64(math.Round(fl))
		return nil
	}

	if n, err := strconv.ParseInt(string(b), 10, 64); err == nil {
		*f = flexInt64(n)
		return nil
	}
	fl, err := strconv.ParseFloat(string(b), 64)
	if err != nil || math.IsNaN(fl) || math.IsInf(fl, 0) {
		return fmt.Errorf("invalid flexInt64 %q", string(b))
	}
	*f = flexInt64(math.Round(fl))
	return nil
}

// flexInt unmarshals JSON integers, whole floats, quoted numeric strings, or null.
type flexInt int

func (f *flexInt) UnmarshalJSON(data []byte) error {
	var v flexInt64
	if err := v.UnmarshalJSON(data); err != nil {
		return err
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
