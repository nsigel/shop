package rakuten

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/saucesteals/shop"
	"github.com/saucesteals/shop/internal/config"
)

type obj = map[string]any

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type recordedCall struct {
	method, path, csrf, tabID, cookie, referer string
	body                                       obj
}

type mockPage struct {
	state         obj
	csrf, rawHTML string
	cookies       []string
}

// mockCheckoutEnv is a single configurable harness backing Rakuten cart/checkout
// pages, UI-API mutations, step-up /login, and RIAM /sso/token.
type mockCheckoutEnv struct {
	t           *testing.T
	store       *Store
	baseURL     string
	virtualHost bool

	mu           sync.Mutex
	fixedNow     time.Time
	cartPayload  obj
	cartCookies  []string
	pages        map[string]mockPage
	apiHandlers  map[string]func(http.ResponseWriter, *http.Request, obj)
	loginHandler func(http.ResponseWriter, *http.Request)
	apiCalls     []recordedCall
	pageCookies  map[string][]string
}

func newMockCheckoutEnv(t *testing.T, opts ...func(*mockCheckoutEnv)) *mockCheckoutEnv {
	t.Helper()
	e := &mockCheckoutEnv{
		t: t, fixedNow: time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC),
		cartPayload: fixtureCart(1980, 2, "sku-100g"), cartCookies: []string{`cart-key="ck-1"; Path=/`},
		pages:       map[string]mockPage{"/order-confirmation": {state: fixtureStep1(), csrf: "csrf-step1-1", cookies: []string{"jichiba-checkout-context=ctx-step1-abc; Path=/"}}},
		apiHandlers: make(map[string]func(http.ResponseWriter, *http.Request, obj)),
		pageCookies: make(map[string][]string),
	}
	for _, opt := range opts {
		opt(e)
	}

	var client *http.Client
	if e.virtualHost {
		client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			return rec.Result(), nil
		})}
	} else {
		srv := httptest.NewServer(e)
		t.Cleanup(srv.Close)
		e.baseURL, client = srv.URL, srv.Client()
	}

	s, err := New(t.TempDir(), client)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	s.now = func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.fixedNow }
	if !e.virtualHost {
		s.endpoints.cartBaseURL, s.endpoints.checkoutAPIBaseURL, s.endpoints.authBaseURL = e.baseURL, e.baseURL, e.baseURL
	}

	seed, _ := generateKeyPair()
	exp := e.fixedNow.Add(2 * time.Hour).Format(time.RFC3339)
	if err := s.saveAuth(&authState{
		State: stateAuthenticated, KeySeed: base64.RawURLEncoding.EncodeToString(seed),
		RefreshToken: "rt-initial", AccessToken: "at-valid-1", AccessTokenExpiry: exp, IDTokenSub: "rakuten-user-A",
		RzCookie: "rz-val-1", RzExpiry: exp, RaCookie: "ra-val-1", RaExpiry: exp, RbCookie: "rb-val-1", RbExpiry: exp,
		AuthenticatedAt: e.fixedNow.Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("saveAuth: %v", err)
	}
	e.store = s
	return e
}

func (e *mockCheckoutEnv) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/login":
		e.mu.Lock()
		h := e.loginHandler
		e.mu.Unlock()
		if h != nil {
			h(w, r)
			return
		}
		http.NotFound(w, r)
		return
	case "/sso/token":
		_ = r.ParseForm()
		tok := cmp.Or(map[string]string{cookieTokenTypeRa: "ra-riam-rotated", cookieTokenTypeRb: "rb-riam-rotated"}[r.Form.Get("requested_token_type")], "rz-riam-rotated")
		writeJSONResp(w, obj{"access_token": tok, "expires_in": 43200})
		return
	case "/sso/revoke":
		w.WriteHeader(http.StatusOK)
		return
	}

	if r.Method == http.MethodGet {
		e.mu.Lock()
		e.pageCookies[r.URL.Path] = append(e.pageCookies[r.URL.Path], r.Header.Get("Cookie"))
		pg, ok := e.pages[r.URL.Path]
		if r.URL.Path == "/cart/" {
			pg, ok = mockPage{state: e.cartPayload, csrf: "csrf-cart-0", cookies: slices.Clone(e.cartCookies)}, true
		}
		e.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		for _, ck := range pg.cookies {
			w.Header().Add("Set-Cookie", ck)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if pg.rawHTML != "" {
			_, _ = w.Write([]byte(pg.rawHTML))
			return
		}
		raw, _ := json.Marshal(pg.state)
		tok, _ := json.Marshal(pg.csrf)
		_, _ = fmt.Fprintf(w, "<!doctype html><html><body><script>window.__CHECKOUT_TOKEN__ = %s;</script><script>window.__INITIAL_STATE__ = %s;</script></body></html>", tok, raw)
		return
	}

	var body obj
	_ = json.NewDecoder(r.Body).Decode(&body)
	e.mu.Lock()
	e.apiCalls = append(e.apiCalls, recordedCall{
		method: r.Method, path: r.URL.Path, csrf: r.Header.Get("x-csrf-token"),
		tabID: r.Header.Get("x-client-tab-id"), cookie: r.Header.Get("Cookie"), referer: r.Header.Get("Referer"), body: body,
	})
	h := e.apiHandlers[r.URL.Path]
	e.mu.Unlock()
	if h != nil {
		h(w, r, body)
		return
	}
	switch r.URL.Path {
	case "/cart/submit":
		w.Header().Set("x-csrf-token", "csrf-rotated-submit")
		writeJSONResp(w, obj{"navigatePath": "/order-confirmation"})
	case "/shipping-address/submit", "/payment/submit", "/shipping-method/submit", "/coupon/select":
		writeJSONResp(w, obj{})
	case "/order/commit":
		writeJSONResp(w, obj{
			"navigatePath":  "/complete",
			"orderInfoList": []obj{{"shopId": "400231", "shopName": "Matcha Direct", "orderNumber": "400231-20261224-000111"}, {"shopId": "400232", "shopName": "Tea Tools", "orderNumber": "400232-20261224-000222"}},
		})
	default:
		http.NotFound(w, r)
	}
}

func (e *mockCheckoutEnv) update(fn func(*mockCheckoutEnv)) { e.mu.Lock(); fn(e); e.mu.Unlock() }

func (e *mockCheckoutEnv) on(path string, fn func(http.ResponseWriter, *http.Request, obj)) {
	e.update(func(e *mockCheckoutEnv) { e.apiHandlers[path] = fn })
}

func (e *mockCheckoutEnv) onJSON(path string, resp any) {
	e.on(path, func(w http.ResponseWriter, _ *http.Request, _ obj) { writeJSONResp(w, resp) })
}

func (e *mockCheckoutEnv) calls(path string) []recordedCall {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []recordedCall
	for _, c := range e.apiCalls {
		if path == "" || c.path == path {
			out = append(out, c)
		}
	}
	return out
}

func (e *mockCheckoutEnv) checkout(opts *shop.CheckoutOpts) *shop.CheckoutResult {
	e.t.Helper()
	res, err := e.store.Checkout(context.Background(), opts)
	if err != nil {
		e.t.Fatalf("Checkout: %v", err)
	}
	return res
}

func (e *mockCheckoutEnv) placeOrder(id string) *shop.Order {
	e.t.Helper()
	order, err := e.store.PlaceOrder(context.Background(), id)
	if err != nil {
		e.t.Fatalf("PlaceOrder: %v", err)
	}
	return order
}

func writeJSONResp(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func assertErrCode(t *testing.T, err error, want shop.ErrorCode) *shop.Error {
	t.Helper()
	var se *shop.Error
	if !errors.As(err, &se) || se.Code != want {
		t.Fatalf("err = %v, want code %s", err, want)
	}
	return se
}

func assertSubstrings(t *testing.T, got string, wantPresent bool, items ...string) {
	t.Helper()
	for _, s := range items {
		if strings.Contains(got, s) != wantPresent {
			t.Errorf("contains(%q) = %v, want %v in %q", s, !wantPresent, wantPresent, got)
		}
	}
}

func fixtureEmptyCart() obj {
	return obj{"checkoutUser": obj{"isLoggedIn": true}, "shopDisplayOrder": obj{"cart": []string{}}, "shops": obj{}, "shopItems": obj{}}
}

func fixtureCart(price int64, qty int, variantID string) obj {
	return obj{
		"checkoutUser": obj{"isLoggedIn": true}, "uiControl": obj{"clientTabId": "tab-server-01"},
		"shopDisplayOrder": obj{"cart": []string{"400231"}}, "shops": obj{"400231": obj{"shopId": 400231, "shopName": "Matcha Direct"}},
		"shopItems": obj{"400231": obj{
			"itemDisplayOrder": []string{"OL-1", "OL-LATER"},
			"items": obj{
				"OL-1":     obj{"orderLineId": "OL-1", "shopId": 400231, "itemId": 10000209, "itemName": "Uji Matcha 100g", "price": price, "quantity": qty, "variantId": variantID},
				"OL-LATER": obj{"orderLineId": "OL-LATER", "shopId": 400231, "itemId": 99999999, "itemName": "Saved For Later", "price": 5000, "quantity": 1, "isBuyLater": true},
			},
		}},
		"shopItemSubtotals": obj{"SUM": obj{"itemTotalPrice": price * int64(qty), "itemTotalCount": qty}},
	}
}

func fixtureStep1() obj {
	return obj{
		"checkoutUser":      obj{"isLoggedIn": true},
		"uiControl":         obj{"clientTabId": "tab-step1-99", "requiredUserToDecide": []string{"deliveryDate"}},
		"shopDisplayOrder":  obj{"order": []string{"400231"}},
		"shopItemSubtotals": obj{"SUM": obj{"itemCount": 2, "itemTotalPrice": 3960, "shippingFee": 550, "couponDiscount": 300, "pointDiscount": 100, "paymentAmount": 4110, "pointValue": 120}},
		"shopShippingMethods": obj{"400231": obj{
			"shippingMethodDetails":  []obj{{"methodId": 1, "carrierId": 1, "methodDisplayName": "Standard Courier (Yamato)", "fee": 550}, {"methodId": 2, "carrierId": 5, "methodDisplayName": "Mail Bin (Free)", "fee": 0}},
			"selectedShippingMethod": obj{"methodId": 1, "carrierId": 1},
		}},
		"shippingInfo": obj{
			"shippingAddressesDisplayOrder": []string{"addr-home", "addr-work"},
			"shippingAddresses": obj{
				"addr-home": obj{"lastName": "Yamada", "firstName": "Taro", "postalCode": "150-0001", "prefectureId": "13", "city": "Shibuya-ku", "street": "Jingumae 1-2-3", "countryCode": "JP", "telFirst": "090", "telSecond": "1234", "telLast": "5678", "defaultAddress": true, "selected": true},
				"addr-work": obj{"lastName": "Yamada", "firstName": "Taro", "postalCode": "530-0001", "prefectureId": "27", "city": "Osaka-shi Kita-ku", "street": "Umeda 4-5-6", "telFirst": "06", "telSecond": "5555", "telLast": "9999"},
			},
		},
		"paymentInfo": obj{
			"shopPayments": obj{"400231": obj{
				"selectedPaymentMethod": obj{"paymentId": "1", "creditCardId": "cc-100", "installmentId": "1"},
				"payments":              obj{"1": obj{"paymentName": "Credit Card"}, "9": obj{"paymentName": "Bank Transfer"}, "13": obj{"paymentName": "7-Eleven"}, "2": obj{"paymentName": "Cash on Delivery"}, "17": obj{"paymentName": "PayPal"}, "19": obj{"paymentName": "Pay-easy"}},
			}},
			"userCreditCards": obj{
				"creditCardsDisplayOrder": []string{"cc-100", "cc-200"},
				"creditCards":             obj{"cc-100": obj{"brandId": 1, "last4digit": "4242", "expiry": "08/28"}, "cc-200": obj{"brandId": 3, "brandName": "JCB Gold", "last4digit": "1111", "expiry": "2029-12"}},
			},
		},
		"shopCoupons":      obj{"400231": []obj{{"couponCode": "MATCHA300", "couponName": "300 JPY Off Matcha", "discountPrice": 300, "selected": true, "usable": true, "alerts": []string{"Coupon expires tonight"}}}},
		"pointsUsage":      obj{"remainingPoints": 2450, "usePoints": 100},
		"checkoutMessages": []string{"Please confirm shipping date before placing order"},
	}
}

func TestAddresses(t *testing.T) {
	ctx := context.Background()
	env := newMockCheckoutEnv(t)

	cases := [][3]string{
		{"a-tokyo", "13", "Tokyo"}, {"a-hok01", "01", "Hokkaido"}, {"a-hok1", "1", "Hokkaido"},
		{"a-shiz", "22", "Shizuoka"}, {"a-okinawa", "47", "Okinawa"}, {"a-unk", "99", "99"},
	}
	order := make([]string, len(cases))
	addrMap := obj{
		"a-tokyo": obj{"lastName": "Yamada", "firstName": "Taro", "postalCode": "150-0001", "prefectureId": "13", "city": "Shibuya-ku", "street": "1-2-3", "telFirst": "090", "telSecond": "1234", "telLast": "5678", "defaultAddress": true, "selected": true},
		"a-extra": obj{"lastName": "Sato", "firstName": "A", "prefectureId": "27", "city": "Osaka", "street": "1-1"},
	}
	for i, c := range cases {
		order[i] = c[0]
		if c[0] != "a-tokyo" {
			addrMap[c[0]] = obj{"lastName": "Sato", "firstName": "A", "prefectureId": c[1], "city": c[2], "street": "1-1"}
		}
	}
	st := fixtureStep1()
	st["shippingInfo"] = obj{"shippingAddressesDisplayOrder": order, "shippingAddresses": addrMap}
	env.onJSON("/cart/submit", st)

	addrs, err := env.store.Addresses(ctx)
	if err != nil || len(addrs) != len(cases)+1 {
		t.Fatalf("Addresses() = (len %d, %v), want %d", len(addrs), err, len(cases)+1)
	}
	for i, want := range append(cases, [3]string{"a-extra", "27", "Osaka"}) {
		if addrs[i].ID != want[0] || addrs[i].State != want[2] || addrs[i].Country != "JP" {
			t.Errorf("addrs[%d] = %+v, want id=%s state=%s", i, addrs[i], want[0], want[2])
		}
	}
	if !addrs[0].IsDefault || addrs[0].Phone != "090-1234-5678" || addrs[0].Name != "Yamada Taro" {
		t.Errorf("addrs[0] = %+v", addrs[0])
	}

	env.onJSON("/cart/submit", obj{"checkoutUser": obj{"isLoggedIn": true}, "shopItemSubtotals": obj{"SUM": obj{"itemTotalPrice": 1980}}})
	if empty, err := env.store.Addresses(ctx); err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("Addresses(empty) = (%#v, %v), want non-nil empty slice", empty, err)
	}
	env.update(func(e *mockCheckoutEnv) { e.cartPayload = fixtureEmptyCart() })
	_, err = env.store.Addresses(ctx)
	assertErrCode(t, err, shop.ErrCartEmpty)
}

func TestPaymentMethods(t *testing.T) {
	ctx := context.Background()

	t.Run("all 5 card brands, expiry parsing, expired flag, and numeric fallback sort", func(t *testing.T) {
		env := newMockCheckoutEnv(t)
		st := fixtureStep1()
		st["paymentInfo"].(obj)["userCreditCards"] = obj{
			"creditCardsDisplayOrder": []string{"c1", "c2", "c3", "c4", "c5", "c6"},
			"creditCards": obj{
				"c1": obj{"brandId": 1, "last4digit": "1111", "expiry": "08/28"},
				"c2": obj{"brandId": 2, "last4digit": "2222", "expiry": "05/2030"},
				"c3": obj{"brandId": 3, "brandName": "JCB Gold", "last4digit": "3333", "expiry": "2029-12"},
				"c4": obj{"brandId": 4, "last4digit": "4444", "expiry": "202808"},
				"c5": obj{"brandId": 5, "last4digit": "5555", "expiry": "08-28", "expired": true},
				"c6": obj{"brandId": 99, "last4digit": "6666", "expiry": "13/28"},
			},
		}
		st["paymentInfo"].(obj)["shopPayments"].(obj)["400231"].(obj)["selectedPaymentMethod"] = obj{"paymentId": "1", "creditCardId": "c1"}
		env.onJSON("/cart/submit", st)

		pms, err := env.store.PaymentMethods(ctx)
		if err != nil || len(pms) != 11 {
			t.Fatalf("PaymentMethods() = (len %d, %v), want 11", len(pms), err)
		}
		wantCards := []shop.PaymentMethod{
			{ID: "card:c1", Type: "credit_card", Label: "Visa ending in 1111", Last4: "1111", ExpMonth: 8, ExpYear: 2028, IsDefault: true},
			{ID: "card:c2", Type: "credit_card", Label: "Mastercard ending in 2222", Last4: "2222", ExpMonth: 5, ExpYear: 2030},
			{ID: "card:c3", Type: "credit_card", Label: "JCB Gold ending in 3333", Last4: "3333", ExpMonth: 12, ExpYear: 2029},
			{ID: "card:c4", Type: "credit_card", Label: "Diners Club ending in 4444", Last4: "4444", ExpMonth: 8, ExpYear: 2028},
			{ID: "card:c5", Type: "credit_card", Label: "American Express ending in 5555 (expired)", Last4: "5555", ExpMonth: 8, ExpYear: 2028},
			{ID: "card:c6", Type: "credit_card", Label: "Card ending in 6666", Last4: "6666"},
		}
		for i, w := range wantCards {
			if pms[i] != w {
				t.Errorf("pms[%d] = %+v, want %+v", i, pms[i], w)
			}
		}
		for i, w := range [][2]string{{"method:2", "cash_on_delivery"}, {"method:9", "bank_transfer"}, {"method:13", "convenience_store"}, {"method:17", "paypal"}, {"method:19", "pay_easy"}} {
			if got := pms[6+i]; got.ID != w[0] || got.Type != w[1] {
				t.Errorf("non-card[%d] = %+v, want %v", i, got, w)
			}
		}
		_, err = env.store.Checkout(ctx, &shop.CheckoutOpts{PaymentMethodID: "card:c5"})
		assertErrCode(t, err, shop.ErrInvalidInput)
	})

	t.Run("paymentCategories, paymentDisplayOrder, empty list, and empty cart", func(t *testing.T) {
		env := newMockCheckoutEnv(t)
		payments := obj{"1": obj{"paymentName": "Card"}, "9": obj{"paymentName": "Bank"}, "13": obj{"paymentName": "7-Eleven"}, "14": obj{"paymentName": "Lawson"}}
		for _, tc := range []struct {
			shopPay obj
			wantIDs []string
		}{
			{obj{"payments": payments, "paymentCategories": []obj{{"paymentIds": []string{"1"}}, {"paymentIds": []string{"14", "13"}}, {"paymentIds": []string{"9"}}}}, []string{"method:14", "method:13", "method:9"}},
			{obj{"payments": payments, "paymentDisplayOrder": []string{"1", "13", "9", "14"}}, []string{"method:13", "method:9", "method:14"}},
		} {
			env.onJSON("/cart/submit", obj{"checkoutUser": obj{"isLoggedIn": true}, "paymentInfo": obj{"shopPayments": obj{"400231": tc.shopPay}}})
			pms, err := env.store.PaymentMethods(ctx)
			if err != nil || len(pms) != len(tc.wantIDs) {
				t.Fatalf("PaymentMethods() = (%+v, %v), want %v", pms, err, tc.wantIDs)
			}
			for i, id := range tc.wantIDs {
				if pms[i].ID != id {
					t.Errorf("pms[%d].ID = %q, want %q", i, pms[i].ID, id)
				}
			}
		}
		env.onJSON("/cart/submit", obj{"checkoutUser": obj{"isLoggedIn": true}, "shopItemSubtotals": obj{"SUM": obj{"itemTotalPrice": 1980}}})
		if pms, err := env.store.PaymentMethods(ctx); err != nil || pms == nil || len(pms) != 0 {
			t.Fatalf("PaymentMethods(empty) = (%#v, %v)", pms, err)
		}
		env.update(func(e *mockCheckoutEnv) { e.cartPayload = fixtureEmptyCart() })
		_, err := env.store.PaymentMethods(ctx)
		assertErrCode(t, err, shop.ErrCartEmpty)
	})
}

func TestCheckoutPreviewFreeShippingWarningsAndNavGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("preview totals, /cart/submit invariants, and 0600 persisted state", func(t *testing.T) {
		env := newMockCheckoutEnv(t)
		res := env.checkout(nil)

		sub := env.calls("/cart/submit")[0]
		if _, hasPT := sub.body["purchaseType"]; hasPT {
			t.Fatalf("/cart/submit must not include purchaseType: %+v", sub.body)
		}
		if sub.body["orderMode"] != "single" || sub.body["shopName"] != "Matcha Direct" ||
			sub.body["canUseApplePay"] != false || sub.body["clientWidth"] != float64(390) ||
			sub.body["clientHeight"] != float64(844) || sub.tabID != "tab-server-01" || sub.csrf != "csrf-cart-0" {
			t.Errorf("unexpected /cart/submit: %+v", sub)
		}
		if !strings.HasPrefix(res.CheckoutID, "rk_") || len(res.CheckoutID) != 27 ||
			len(res.Items) != 1 || res.Items[0].Product.ID != "400231:10000209@sku-100g" || res.Items[0].Quantity != 2 ||
			res.Subtotal != jpyMoney(3960) || res.Shipping != jpyMoney(550) || res.Tax != jpyMoney(0) ||
			res.Discount != jpyMoney(400) || res.Total != jpyMoney(4110) ||
			res.ShippingAddress == nil || res.ShippingAddress.ID != "addr-home" ||
			res.PaymentMethod == nil || res.PaymentMethod.ID != "card:cc-100" ||
			len(res.ShippingOptions) != 2 || res.SelectedShipping == nil || res.SelectedShipping.ID != "1:1" ||
			len(res.Warnings) != 3 || res.Attributes["pointsEarned"] != int64(120) || res.Attributes["remainingPoints"] != int64(2450) {
			t.Errorf("unexpected preview CheckoutResult: %+v", res)
		}
		fi, err := os.Stat(filepath.Join(env.store.configDir, "state", env.store.handle, nsCheckouts, res.CheckoutID+".json"))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("checkout state stat = (%v, %v), want mode 0600", fi, err)
		}
	})

	t.Run("free shipping=0 vs absent SUM fallback, nested warnings, and nav scheme guard", func(t *testing.T) {
		env := newMockCheckoutEnv(t)
		for _, tc := range []struct {
			subtotals obj
			wantShip  int64
		}{
			{obj{"SUM": obj{"itemTotalPrice": 5000, "shippingFee": 0, "paymentAmount": 5000}}, 0},
			{nil, 550},
		} {
			st := fixtureStep1()
			st["shopItemSubtotals"] = tc.subtotals
			env.onJSON("/cart/submit", st)
			if res := env.checkout(nil); res.Shipping != jpyMoney(tc.wantShip) {
				t.Errorf("Shipping = %+v, want %d JPY", res.Shipping, tc.wantShip)
			}
		}

		st := fixtureStep1()
		st["requiredUserToDecide"] = []string{"paymentSelection"}
		st["pointsUsage"] = obj{"remainingPoints": "1250"}
		st["checkoutMessages"] = obj{
			"priorityHeaderMessages":         []obj{{"message": "Priority header notice", "type": "WARN", "code": "W1"}},
			"itemMessagesForChangeDetection": obj{"400231": obj{"OL-1": []obj{{"text": "Item price changed"}}}},
			"featureMessages":                obj{"delivery": obj{"topMessages": []string{"Delivery top note"}, "cardShopMessages": obj{"400231": []obj{{"description": "Shop card shipping note"}}}}},
		}
		env.onJSON("/cart/submit", st)

		res := env.checkout(nil)
		if res.Attributes["remainingPoints"] != int64(1250) {
			t.Errorf("remainingPoints = %v, want 1250", res.Attributes["remainingPoints"])
		}
		for _, bad := range []string{"WARN", "W1"} {
			if slices.Contains(res.Warnings, bad) {
				t.Errorf("metadata %q leaked into Warnings: %v", bad, res.Warnings)
			}
		}
		for _, want := range []string{"Priority header notice", "Item price changed", "Delivery top note", "Shop card shipping note", "action required: paymentSelection", "action required: deliveryDate"} {
			if !slices.Contains(res.Warnings, want) {
				t.Errorf("Warnings missing %q: %v", want, res.Warnings)
			}
		}

		for _, bad := range []string{"javascript:alert(1)", "ftp://sp.cart.step.rakuten.co.jp/x", "data:text/html,<h1>x</h1>", "//evil.example.com/x", "https://evil.example.com/x"} {
			env.onJSON("/cart/submit", obj{"navigatePath": bad})
			_, err := env.store.Checkout(ctx, nil)
			assertErrCode(t, err, shop.ErrStoreError)
		}
	})
}

func TestCheckoutWizardMutationsAndMultiShop(t *testing.T) {
	ctx := context.Background()

	t.Run("Address->Payment->ShippingMethod->Coupon order, CSRF rotation, card vs non-card, and validation", func(t *testing.T) {
		var curPay obj
		env := newMockCheckoutEnv(t, func(e *mockCheckoutEnv) {
			e.pages["/shipping-address"] = mockPage{state: fixtureStep1(), csrf: "csrf-1"}
			e.onJSON("/cart/submit", obj{"navigatePath": "/shipping-address"})
			onCSRF := func(path, csrf string, resp obj) {
				e.on(path, func(w http.ResponseWriter, _ *http.Request, _ obj) {
					w.Header().Set("x-csrf-token", csrf)
					writeJSONResp(w, resp)
				})
			}
			onCSRF("/shipping-address/submit", "csrf-2", obj{})
			onCSRF("/shipping-method/submit", "csrf-3", obj{})
			onCSRF("/coupon/select", "csrf-5", obj{"shopItemSubtotals": obj{"SUM": obj{"itemCount": 2, "itemTotalPrice": 3960, "shippingFee": 0, "couponDiscount": 500, "paymentAmount": 3460}}})
			e.on("/payment/submit", func(w http.ResponseWriter, _ *http.Request, _ obj) {
				st := fixtureStep1()
				addrs := st["shippingInfo"].(obj)["shippingAddresses"].(obj)
				addrs["addr-home"].(obj)["selected"], addrs["addr-work"].(obj)["selected"] = false, true
				st["paymentInfo"].(obj)["shopPayments"].(obj)["400231"].(obj)["selectedPaymentMethod"] = curPay
				e.update(func(e *mockCheckoutEnv) { e.pages["/order-confirmation"] = mockPage{state: st, csrf: "csrf-confirm"} })
				writeJSONResp(w, obj{"navigatePath": "/order-confirmation"})
			})
		})

		curPay = obj{"paymentId": "1", "creditCardId": "cc-200", "installmentId": "1"}
		res := env.checkout(&shop.CheckoutOpts{AddressID: "addr-work", PaymentMethodID: "card:cc-200", ShippingOption: "2:5", CouponCode: "SAVE500"})

		calls := env.calls("")
		wantSteps := [][3]string{
			{http.MethodPost, "/cart/submit", "csrf-cart-0"}, {http.MethodPut, "/shipping-address/submit", "csrf-1"},
			{http.MethodPut, "/payment/submit", "csrf-2"}, {http.MethodPost, "/shipping-method/submit", "csrf-confirm"},
			{http.MethodPost, "/coupon/select", "csrf-3"},
		}
		if len(calls) != len(wantSteps) {
			t.Fatalf("calls = %d, want %d", len(calls), len(wantSteps))
		}
		for i, w := range wantSteps {
			if calls[i].method != w[0] || calls[i].path != w[1] || calls[i].csrf != w[2] {
				t.Errorf("call[%d] = (%s %s %s), want %v", i, calls[i].method, calls[i].path, calls[i].csrf, w)
			}
		}
		if res.ShippingAddress.ID != "addr-work" || res.PaymentMethod.ID != "card:cc-200" ||
			res.SelectedShipping.ID != "2:5" || res.Discount != jpyMoney(500) || res.Total != jpyMoney(3460) {
			t.Errorf("unexpected CheckoutResult: %+v", res)
		}
		_ = env.placeOrder(res.CheckoutID)
		if got := env.calls("/order/commit")[0].csrf; got != "csrf-5" {
			t.Errorf("/order/commit csrf = %q, want csrf-5", got)
		}

		env.update(func(e *mockCheckoutEnv) { e.apiCalls = nil })
		curPay = obj{"paymentId": "9"}
		res2 := env.checkout(&shop.CheckoutOpts{ShippingOption: "2", PaymentMethodID: "method:9"})
		pmBank := env.calls("/payment/submit")[0].body["selectedPaymentMethods"].(obj)["400231"].(obj)
		if pmBank["paymentId"] != "9" || pmBank["creditCardId"] != nil || pmBank["installmentId"] != nil ||
			res2.PaymentMethod == nil || res2.PaymentMethod.ID != "method:9" || res2.PaymentMethod.Type != "bank_transfer" {
			t.Errorf("non-card mismatch: body=%+v pm=%+v", pmBank, res2.PaymentMethod)
		}
		for _, bad := range []*shop.CheckoutOpts{{AddressID: "addr-missing"}, {ShippingOption: "99:99"}, {PaymentMethodID: "card:cc-missing"}} {
			_, err := env.store.Checkout(ctx, bad)
			assertErrCode(t, err, shop.ErrNotFound)
		}
	})

	t.Run("multi-step wizard omitting prior slices preserves state via merge and local fallback", func(t *testing.T) {
		env := newMockCheckoutEnv(t, func(e *mockCheckoutEnv) {
			e.pages = map[string]mockPage{
				"/shipping-address":   {csrf: "c2", state: obj{"checkoutUser": obj{"isLoggedIn": true}, "requiredUserToDecide": []string{"paymentSelection"}, "shippingInfo": fixtureStep1()["shippingInfo"], "shopShippingMethods": fixtureStep1()["shopShippingMethods"]}},
				"/payment":            {csrf: "c3", state: obj{"checkoutUser": obj{"isLoggedIn": true}, "paymentInfo": obj{"shopPayments": obj{"400231": obj{"payments": obj{"1": obj{"paymentName": "Card"}, "9": obj{"paymentName": "銀行振込"}}}}}}},
				"/shipping-method":    {csrf: "c4", state: obj{"checkoutUser": obj{"isLoggedIn": true}, "uiControl": obj{"requiredUserToDecide": []string{"deliveryDate"}}, "shopShippingMethods": obj{"400231": obj{}}}},
				"/order-confirmation": {csrf: "c5", state: obj{"checkoutUser": obj{"isLoggedIn": true}, "paymentInfo": obj{"shopPayments": obj{"400231": obj{}}}, "shopItemSubtotals": obj{"SUM": obj{"itemTotalPrice": 3960, "shippingFee": 0, "paymentAmount": 3960}}}},
			}
			for path, next := range map[string]string{"/cart/submit": "/shipping-address", "/shipping-address/submit": "/payment", "/payment/submit": "/shipping-method", "/shipping-method/submit": "/order-confirmation"} {
				e.onJSON(path, obj{"navigatePath": next})
			}
		})
		res := env.checkout(&shop.CheckoutOpts{AddressID: "addr-work", PaymentMethodID: "method:9", ShippingOption: "2:5", CouponCode: "WIZARD10"})
		if res.ShippingAddress == nil || res.ShippingAddress.ID != "addr-work" ||
			res.PaymentMethod == nil || res.PaymentMethod.ID != "method:9" || res.PaymentMethod.Label != "銀行振込" ||
			len(res.ShippingOptions) != 2 || res.SelectedShipping == nil || res.SelectedShipping.ID != "2:5" ||
			!slices.Contains(res.Warnings, "action required: paymentSelection") || !slices.Contains(res.Warnings, "action required: deliveryDate") {
			t.Errorf("multi-step state/warnings lost: %+v", res)
		}
	})

	t.Run("multi-shop PaymentMethodID and CouponCode targeting", func(t *testing.T) {
		env := newMockCheckoutEnv(t, func(e *mockCheckoutEnv) {
			e.cartPayload = obj{
				"checkoutUser": obj{"isLoggedIn": true}, "shopDisplayOrder": obj{"cart": []string{"400231", "400232"}},
				"shops": obj{"400231": obj{"shopId": 400231, "shopName": "S1"}, "400232": obj{"shopId": 400232, "shopName": "S2"}},
				"shopItems": obj{
					"400231": obj{"itemDisplayOrder": []string{"OL-1"}, "items": obj{"OL-1": obj{"orderLineId": "OL-1", "shopId": 400231, "itemId": 1001, "itemName": "A", "price": 1000, "quantity": 1}}},
					"400232": obj{"itemDisplayOrder": []string{"OL-2"}, "items": obj{"OL-2": obj{"orderLineId": "OL-2", "shopId": 400232, "itemId": 2002, "itemName": "B", "price": 2000, "quantity": 1}}},
				},
			}
			e.pages["/order-confirmation"] = mockPage{csrf: "csrf-multi", state: obj{
				"checkoutUser": obj{"isLoggedIn": true}, "shopDisplayOrder": obj{"order": []string{"400231", "400232"}},
				"shopItemSubtotals": obj{"SUM": obj{"itemTotalPrice": 3000, "shippingFee": 0, "paymentAmount": 3000}},
				"paymentInfo": obj{
					"shopPayments":    obj{"400231": obj{"payments": obj{"1": obj{"paymentName": "Card"}, "9": obj{"paymentName": "Bank"}, "13": obj{"paymentName": "7-Eleven"}}}, "400232": obj{"payments": obj{"9": obj{"paymentName": "Bank"}}}},
					"userCreditCards": obj{"creditCardsDisplayOrder": []string{"cc-100"}, "creditCards": obj{"cc-100": obj{"brandId": 1, "last4digit": "4242", "expiry": "08/28"}}},
				},
				"shopShippingMethods": obj{
					"400231": obj{"shippingMethodDetails": []obj{{"methodId": 1, "carrierId": 1, "methodDisplayName": "S1 Standard", "fee": 500}}, "selectedShippingMethod": obj{"methodId": 1, "carrierId": 1}},
					"400232": obj{"shippingMethodDetails": []obj{{"methodId": 1, "carrierId": 1, "methodDisplayName": "S2 Standard", "fee": 500}, {"methodId": 2, "carrierId": 5, "methodDisplayName": "S2 Mail", "fee": 0}}, "selectedShippingMethod": obj{"methodId": 1, "carrierId": 1}},
				},
				"shopCoupons": obj{"400231": []obj{{"couponCode": "SHOP1_OFF", "usable": true}}, "400232": []obj{{"couponCode": "SHOP2_OFF", "usable": true}}},
			}}
		})

		res := env.checkout(&shop.CheckoutOpts{PaymentMethodID: "method:9", ShippingOption: "400232:2:5", CouponCode: "SHOP2_OFF"})
		selPay := env.calls("/payment/submit")[0].body["selectedPaymentMethods"].(obj)
		selShip := env.calls("/shipping-method/submit")[0].body["selectedShippingMethods"].(obj)
		if selPay["400231"].(obj)["paymentId"] != "9" || selPay["400232"].(obj)["paymentId"] != "9" ||
			selShip["400232"].(obj)["methodId"] != float64(2) || selShip["400232"].(obj)["carrierId"] != float64(5) ||
			env.calls("/coupon/select")[0].body["shopId"] != "400232" || res.PaymentMethod == nil || res.PaymentMethod.ID != "method:9" {
			t.Errorf("multi-shop mismatch: pay=%+v ship=%+v coupon=%+v pm=%+v", selPay, selShip, env.calls("/coupon/select")[0].body, res.PaymentMethod)
		}
		perShopOpts, ok := res.Attributes["shopShippingOptions"].(map[string][]shop.ShippingOption)
		if !ok || len(perShopOpts["400232"]) != 2 || perShopOpts["400232"][1].ID != "400232:2:5" || !perShopOpts["400232"][1].IsDefault {
			t.Errorf("shopShippingOptions = %#v", res.Attributes["shopShippingOptions"])
		}

		_, err := env.store.Checkout(ctx, &shop.CheckoutOpts{ShippingOption: "999999:2:5"})
		assertErrCode(t, err, shop.ErrNotFound)

		payHits := len(env.calls("/payment/submit"))
		for _, unsupported := range []string{"method:13", "card:cc-100"} {
			_, err := env.store.Checkout(ctx, &shop.CheckoutOpts{PaymentMethodID: unsupported})
			assertErrCode(t, err, shop.ErrNotFound)
		}
		if len(env.calls("/payment/submit")) != payHits {
			t.Errorf("/payment/submit called despite unsupported shop")
		}
		_ = env.checkout(&shop.CheckoutOpts{CouponCode: "UNKNOWN"})
		if cc := env.calls("/coupon/select"); cc[len(cc)-1].body["shopId"] != "400231" {
			t.Errorf("fallback coupon shopId = %v, want 400231", cc[len(cc)-1].body["shopId"])
		}
	})
}

func TestCheckoutStepUpAuthAndCookieIsolation(t *testing.T) {
	ctx := context.Background()

	t.Run("step-up redirect, callback cookie filtering, and RIAM Ra/Rb/Rz rotation freshness", func(t *testing.T) {
		const authURL = "https://login.account.rakuten.com/sso/authorize?client_id=rakuten_ichiba_checkout&prompt=login"
		env := newMockCheckoutEnv(t, func(e *mockCheckoutEnv) {
			e.cartCookies = nil
			e.pages["/stepup-done"] = mockPage{rawHTML: "<html>ok</html>", cookies: []string{`cart-key="stepup-ck"; Path=/`}}
		})
		env.loginHandler = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("code") != "stepup-77" {
				http.Error(w, "bad code", http.StatusUnauthorized)
				return
			}
			for _, ck := range []string{
				"Ra=ra-stepup-stale; Domain=.step.rakuten.co.jp; Path=/; Max-Age=3600",
				"Rb=rb-stepup-session; Domain=.step.rakuten.co.jp; Path=/",
				"Rz=rz-stepup-fresh; Domain=.step.rakuten.co.jp; Path=/; Max-Age=21600",
				"Rq=rq-stepup-1; Domain=.step.rakuten.co.jp; Path=/", "jichiba-checkout-context=ctx-stepup-9; Path=/",
				"del-me=gone; Domain=.step.rakuten.co.jp; Path=/; Max-Age=0",
				"del-epoch=gone; Domain=.step.rakuten.co.jp; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT",
			} {
				w.Header().Add("Set-Cookie", ck)
			}
			w.Header().Set("Location", env.baseURL+"/stepup-done")
			w.WriteHeader(http.StatusFound)
		}
		env.on("/cart/submit", func(w http.ResponseWriter, r *http.Request, _ obj) {
			if !strings.Contains(r.Header.Get("Cookie"), "jichiba-checkout-context=ctx-stepup-9") {
				writeJSONResp(w, obj{"redirectUrl": authURL})
			} else {
				writeJSONResp(w, obj{"navigatePath": "/order-confirmation"})
			}
		})

		unauthed, _ := New(t.TempDir(), env.store.client)
		unauthed.endpoints = env.store.endpoints
		_, err := unauthed.Login(ctx, map[string]string{"checkout_callback": env.baseURL + "/login?code=x"})
		assertErrCode(t, err, shop.ErrAuthRequired)
		for _, bad := range []map[string]string{{"checkout_callback": env.baseURL + "/login?code=stepup-77", "code": "x"}, {"checkout_callback": "https://evil.example.com/login?code=x"}} {
			_, err := env.store.Login(ctx, bad)
			assertErrCode(t, err, shop.ErrInvalidInput)
		}

		_, err = env.store.Checkout(ctx, nil)
		if se := assertErrCode(t, err, shop.ErrAuthExpired); se.Details["checkoutAuthUrl"] != authURL {
			t.Fatalf("checkoutAuthUrl = %v, want %q", se.Details["checkoutAuthUrl"], authURL)
		}
		if res, err := env.store.Login(ctx, map[string]string{"checkout_callback": env.baseURL + "/login?code=stepup-77&state=st1"}); err != nil || !res.Authenticated || res.Account == nil {
			t.Fatalf("Login(checkout_callback) = (%+v, %v)", res, err)
		}

		_ = env.checkout(nil)
		sub2 := env.calls("/cart/submit")[1].cookie
		assertSubstrings(t, sub2, true, "Rz=rz-stepup-fresh", "Ra=ra-val-1", "Rb=rb-val-1", "Rq=rq-stepup-1", "jichiba-checkout-context=ctx-stepup-9", `cart-key="stepup-ck"`)
		assertSubstrings(t, sub2, false, "ra-stepup-stale", "rb-stepup-session", "del-me", "del-epoch")

		// Advance clock past RIAM expiry (+2h) -> /sso/token rotates RIAM cookies (+12h), beating +6h step-up Rz.
		env.update(func(e *mockCheckoutEnv) { e.fixedNow = e.fixedNow.Add(2 * time.Hour) })
		_ = env.checkout(nil)
		sub3 := env.calls("/cart/submit")[2].cookie
		assertSubstrings(t, sub3, true, "Rz=rz-riam-rotated", "Ra=ra-riam-rotated", "Rb=rb-riam-rotated")
		assertSubstrings(t, sub3, false, "rz-stepup-fresh")
	})

	t.Run("host-only/single-host cookie isolation and OAuth query-secret redaction", func(t *testing.T) {
		env := newMockCheckoutEnv(t, func(e *mockCheckoutEnv) {
			e.virtualHost = true
			e.loginHandler = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Add("Set-Cookie", "Ra=ra-hostonly-ui; Path=/; Max-Age=21600")
				w.Header().Add("Set-Cookie", "Rb=rb-singlehost-ui; Domain=.ui-api.cart.step.rakuten.co.jp; Path=/; Max-Age=21600")
				w.WriteHeader(http.StatusOK)
			}
		})
		if _, err := env.store.Login(ctx, map[string]string{"checkout_callback": "https://ui-api.cart.step.rakuten.co.jp/login?code=stepup"}); err != nil {
			t.Fatalf("Login(checkout_callback): %v", err)
		}
		_ = env.checkout(nil)
		var cartCookie string
		env.update(func(e *mockCheckoutEnv) { cartCookie = e.pageCookies["/cart/"][0] })
		assertSubstrings(t, cartCookie, true, "Ra=ra-val-1", "Rb=rb-val-1")
		assertSubstrings(t, cartCookie, false, "ra-hostonly-ui", "rb-singlehost-ui")
		assertSubstrings(t, env.calls("/cart/submit")[0].cookie, true, "Ra=ra-hostonly-ui", "Rb=rb-singlehost-ui")

		env.loginHandler = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", "https://sp.cart.step.rakuten.co.jp/%ZZ?code=LOC_SECRET&state=LOC_STATE")
			w.WriteHeader(http.StatusFound)
		}
		_, err := env.store.Login(ctx, map[string]string{"checkout_callback": "https://ui-api.cart.step.rakuten.co.jp/login?code=INIT_SECRET&state=INIT_STATE"})
		assertSubstrings(t, assertErrCode(t, err, shop.ErrNetwork).Error(), false, "LOC_SECRET", "LOC_STATE", "INIT_SECRET", "INIT_STATE")

		env.store.client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("connection refused") })}
		_, err = env.store.Login(ctx, map[string]string{"checkout_callback": "https://ui-api.cart.step.rakuten.co.jp/login?code=NET_SECRET&state=NET_STATE#fragsecret"})
		assertSubstrings(t, assertErrCode(t, err, shop.ErrNetwork).Error(), false, "NET_SECRET", "NET_STATE", "fragsecret", "code=", "state=")
	})
}

func TestPlaceOrderAndSecurityGuards(t *testing.T) {
	ctx := context.Background()

	t.Run("happy path overlays fresh RIAM cookies, deletes checkout state, and saves order", func(t *testing.T) {
		env := newMockCheckoutEnv(t, func(e *mockCheckoutEnv) {
			pg := e.pages["/order-confirmation"]
			pg.cookies = []string{"jichiba-checkout-context=ctx-commit-ok; Path=/", "Rq=rq-keep-1; Path=/", "Rp=rp-keep-1; Path=/", "Rb=rb-stepup-24h; Domain=.step.rakuten.co.jp; Path=/; Max-Age=86400"}
			e.pages["/order-confirmation"] = pg
		})
		for id, want := range map[string]shop.ErrorCode{"": shop.ErrInvalidInput, "rk_missing": shop.ErrNotFound} {
			_, err := env.store.PlaceOrder(ctx, id)
			assertErrCode(t, err, want)
		}
		cr := env.checkout(nil)
		env.update(func(e *mockCheckoutEnv) { e.fixedNow = e.fixedNow.Add(2 * time.Hour) })
		order := env.placeOrder(cr.CheckoutID)

		commit := env.calls("/order/commit")[0]
		if commit.body["registerNewCreditCard"] != false || commit.csrf != "csrf-step1-1" || commit.tabID != "" || !strings.HasSuffix(commit.referer, "/order-confirmation") {
			t.Errorf("unexpected /order/commit: %+v", commit)
		}
		assertSubstrings(t, commit.cookie, true, "Rz=rz-riam-rotated", "Ra=ra-riam-rotated", "Rb=rb-stepup-24h", "jichiba-checkout-context=ctx-commit-ok", "Rq=rq-keep-1", "Rp=rp-keep-1")
		assertSubstrings(t, commit.cookie, false, "rz-val-1", "ra-val-1", "rb-val-1")

		if order.OrderID != "400231-20261224-000111" || order.Status != "placed" || order.Total != jpyMoney(4110) ||
			order.ShippingAddress.ID != "addr-home" || order.PaymentMethod.ID != "card:cc-100" {
			t.Errorf("unexpected Order: %+v", order)
		}
		if nums, ok := order.Attributes["orderNumbers"].([]string); !ok || len(nums) != 2 {
			t.Errorf("orderNumbers = %#v", order.Attributes["orderNumbers"])
		}
		_, err := env.store.PlaceOrder(ctx, cr.CheckoutID)
		assertErrCode(t, err, shop.ErrNotFound)
		if raw, err := config.LoadState(env.store.configDir, env.store.handle, nsOrders, order.OrderID); err != nil || len(raw) == 0 {
			t.Fatalf("expected persisted order record, err=%v", err)
		}
	})

	t.Run("live cart guards, sanitizeKey aliasing, account mismatch, and Logout purge", func(t *testing.T) {
		env := newMockCheckoutEnv(t)
		cr1 := env.checkout(nil)
		_ = env.checkout(nil)

		for _, tc := range []struct {
			cart obj
			want shop.ErrorCode
		}{
			{fixtureCart(1980, 3, "sku-100g"), shop.ErrCartChanged},
			{fixtureCart(1980, 2, "sku-200g"), shop.ErrCartChanged},
			{fixtureEmptyCart(), shop.ErrCartEmpty},
		} {
			env.update(func(e *mockCheckoutEnv) { e.cartPayload = tc.cart })
			_, err := env.store.PlaceOrder(ctx, cr1.CheckoutID)
			assertErrCode(t, err, tc.want)
		}
		env.update(func(e *mockCheckoutEnv) { e.cartPayload = fixtureCart(1980, 2, "sku-100g") })

		for _, aliased := range []string{"." + cr1.CheckoutID, ".." + cr1.CheckoutID} {
			_, err := env.store.PlaceOrder(ctx, aliased)
			assertErrCode(t, err, shop.ErrNotFound)
		}
		st, _ := env.store.loadAuth()
		st.IDTokenSub = "rakuten-user-B"
		_ = env.store.saveAuth(st)
		_, err := env.store.PlaceOrder(ctx, cr1.CheckoutID)
		assertErrCode(t, err, shop.ErrAuthExpired)
		if len(env.calls("/order/commit")) != 0 {
			t.Fatal("expected 0 commits on cart/key/account guards")
		}
		if err := env.store.Logout(ctx); err != nil {
			t.Fatalf("Logout(): %v", err)
		}
		if keys, err := config.ListStates(env.store.configDir, env.store.handle, nsCheckouts); err != nil || len(keys) != 0 {
			t.Errorf("checkouts remaining after Logout: %v (err=%v)", keys, err)
		}
	})

	t.Run("concurrent PlaceOrder serializes under -race with exactly 1 commit", func(t *testing.T) {
		var hits, okCount, nfCount atomic.Int32
		env := newMockCheckoutEnv(t, func(e *mockCheckoutEnv) {
			e.on("/order/commit", func(w http.ResponseWriter, _ *http.Request, _ obj) {
				hits.Add(1)
				time.Sleep(40 * time.Millisecond)
				writeJSONResp(w, obj{"navigatePath": "/complete", "orderInfoList": []obj{{"shopId": "400231", "orderNumber": "400231-20261224-000999"}}})
			})
		})
		cr := env.checkout(nil)
		var wg sync.WaitGroup
		for range 3 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				switch order, err := env.store.PlaceOrder(ctx, cr.CheckoutID); {
				case err == nil && order != nil:
					okCount.Add(1)
				case shop.IsNotFound(err):
					nfCount.Add(1)
				default:
					t.Errorf("unexpected PlaceOrder error: %v", err)
				}
			}()
		}
		wg.Wait()
		if hits.Load() != 1 || okCount.Load() != 1 || nfCount.Load() != 2 {
			t.Errorf("hits=%d ok=%d notFound=%d, want 1, 1, 2", hits.Load(), okCount.Load(), nfCount.Load())
		}
	})

	t.Run("auth redirect, /error redirect, /3ds/complete rejection, and 3DS2 state persistence", func(t *testing.T) {
		env := newMockCheckoutEnv(t)
		cr := env.checkout(nil)

		for _, tc := range []struct {
			redirect, detailKey, csrf, cook string
			wantCode                        shop.ErrorCode
			want3DS                         bool
		}{
			{"https://login.account.rakuten.com/sso/authorize?prompt=login", "checkoutAuthUrl", "", "", shop.ErrAuthExpired, false},
			{env.baseURL + "/error?code=E_STOCK", "redirectUrl", "", "", shop.ErrStoreError, false},
			{env.baseURL + "/3ds/complete", "redirectUrl", "", "", shop.ErrStoreError, true},
			{"https://acs.cardissuer.example/3ds2/challenge", "redirectUrl", "csrf-rotated-3ds", "tds-state=tx-888; Path=/", shop.ErrStoreError, true},
		} {
			env.on("/order/commit", func(w http.ResponseWriter, _ *http.Request, _ obj) {
				if tc.csrf != "" {
					w.Header().Set("x-csrf-token", tc.csrf)
				}
				if tc.cook != "" {
					w.Header().Add("Set-Cookie", tc.cook)
				}
				writeJSONResp(w, obj{"redirectUrl": tc.redirect})
			})
			_, err := env.store.PlaceOrder(ctx, cr.CheckoutID)
			se := assertErrCode(t, err, tc.wantCode)
			if se.Details[tc.detailKey] != tc.redirect || (se.Details["requires3DS"] == true) != tc.want3DS {
				t.Fatalf("redirect %q details = %+v", tc.redirect, se.Details)
			}
		}

		// Retry PlaceOrder -> confirms rotated CSRF & cookie persisted and sent on next /order/commit.
		env.onJSON("/order/commit", obj{"navigatePath": "/complete", "orderInfoList": []obj{{"shopId": "400231", "orderNumber": "400231-20261224-3DSOK"}}})
		if order := env.placeOrder(cr.CheckoutID); order.OrderID != "400231-20261224-3DSOK" {
			t.Fatalf("OrderID = %q", order.OrderID)
		}
		commits := env.calls("/order/commit")
		if last := commits[len(commits)-1]; last.csrf != "csrf-rotated-3ds" || !strings.Contains(last.cookie, "tds-state=tx-888") {
			t.Errorf("retry /order/commit missing persisted 3DS CSRF/cookie: csrf=%q cookie=%q", last.csrf, last.cookie)
		}

		// If state save fails during 3DS2 redirect, redirectUrl and stateSaveError are both surfaced.
		cr2 := env.checkout(nil)
		checkoutsDir := filepath.Join(env.store.configDir, "state", "rakuten.co.jp", "checkouts")
		_ = os.Chmod(checkoutsDir, 0o500)
		defer func() { _ = os.Chmod(checkoutsDir, 0o700) }()
		env.onJSON("/order/commit", obj{"redirectUrl": "https://acs.cardissuer.example/3ds2/ro"})
		_, err := env.store.PlaceOrder(ctx, cr2.CheckoutID)
		se := assertErrCode(t, err, shop.ErrStoreError)
		if se.Details["redirectUrl"] != "https://acs.cardissuer.example/3ds2/ro" || se.Details["requires3DS"] != true || se.Details["stateSaveError"] == "" {
			t.Fatalf("read-only 3DS details = %+v", se.Details)
		}
	})

	t.Run("Step 1 fee subtotal, feature message filtering, and ordererContactInfo profile persistence", func(t *testing.T) {
		env := newMockCheckoutEnv(t, func(e *mockCheckoutEnv) {
			st := fixtureStep1()
			st["shopItemSubtotals"] = obj{
				"SUM": obj{
					"itemTotalPrice": 111,
					"fee":            590,
					"paymentAmount":  701,
					"pointValue":     1,
				},
			}
			st["checkoutMessages"] = obj{
				"featureMessages": obj{
					"shopDeliveryDate": obj{
						"cardShopMessages": obj{
							"400231": []obj{{
								"ellipsis": false,
								"level":    "info",
								"messages": []string{
									`Delivery available from 2026/12/27<Rat rat-data-value="warn_date_pay" />`,
									"Shop Notice<br/><t bold='true'>Important</t> " + strings.Repeat("x", 300),
								},
							}},
						},
					},
				},
			}
			st["ordererContactInfo"] = obj{
				"emailAddress": "orderer@example.jp",
				"billingAddress": obj{
					"lastName":  "Tanaka",
					"firstName": "Taro",
				},
			}
			e.pages["/order-confirmation"] = mockPage{state: st, csrf: "csrf-step1-1"}
		})
		// Clear stored profile to verify ordererContactInfo enriches auth state.
		auth, _ := env.store.loadAuth()
		auth.AccountName, auth.Email = "", ""
		_ = env.store.saveAuth(auth)

		cr := env.checkout(nil)
		if cr.Subtotal != jpyMoney(111) || cr.Shipping != jpyMoney(590) || cr.Total != jpyMoney(701) {
			t.Fatalf("money = sub:%+v ship:%+v total:%+v", cr.Subtotal, cr.Shipping, cr.Total)
		}
		if !slices.Contains(cr.Warnings, "Delivery available from 2026/12/27") || slices.Contains(cr.Warnings, "info") {
			t.Fatalf("Warnings = %#v, want sanitized delivery message without 'info' or <Rat/> tags", cr.Warnings)
		}
		for _, w := range cr.Warnings {
			if strings.Contains(w, "<Rat") || strings.Contains(w, "<br") || len([]rune(w)) > maxWarningRunes {
				t.Fatalf("unsanitized or overlong warning: %q", w)
			}
		}
		updatedAuth, _ := env.store.loadAuth()
		if updatedAuth.AccountName != "Tanaka Taro" || updatedAuth.Email != "orderer@example.jp" {
			t.Fatalf("persisted profile = (%q, %q), want (Tanaka Taro, orderer@example.jp)", updatedAuth.AccountName, updatedAuth.Email)
		}

		// SessionID ownership binding: changing SessionID even when AccountID is empty blocks PlaceOrder.
		auth, _ = env.store.loadAuth()
		auth.IDTokenSub = ""
		auth.SessionID = "sess-login-1"
		_ = env.store.saveAuth(auth)
		crWeb := env.checkout(nil)
		auth.SessionID = "sess-login-2"
		_ = env.store.saveAuth(auth)
		_, err := env.store.PlaceOrder(ctx, crWeb.CheckoutID)
		assertErrCode(t, err, shop.ErrAuthExpired)
	})
}
