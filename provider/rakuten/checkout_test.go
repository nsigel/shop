package rakuten

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/saucesteals/shop"
	"github.com/saucesteals/shop/internal/config"
)

func sampleActiveCartPayload(price int64, qty int) map[string]any {
	return map[string]any{
		"checkoutUser": map[string]any{"isLoggedIn": true},
		"uiControl":    map[string]any{"clientTabId": "tab-server-01"},
		"shopDisplayOrder": map[string]any{
			"cart": []string{"400231"},
		},
		"shops": map[string]any{
			"400231": map[string]any{
				"shopId":   400231,
				"shopName": "Matcha Direct",
				"shopUrl":  "https://www.rakuten.co.jp/matchadirect/",
			},
		},
		"shopItems": map[string]any{
			"400231": map[string]any{
				"itemDisplayOrder": []string{"OL-1", "OL-LATER"},
				"items": map[string]any{
					"OL-1": map[string]any{
						"orderLineId": "OL-1",
						"shopId":      400231,
						"itemId":      10000209,
						"itemName":    "Uji Matcha 100g",
						"itemUrl":     "https://item.rakuten.co.jp/matchadirect/10000209/?variantId=sku-100g",
						"imageUrl":    "https://tshop.r10s.jp/matchadirect/10000209.jpg",
						"price":       price,
						"quantity":    qty,
						"variantId":   "sku-100g",
					},
					"OL-LATER": map[string]any{
						"orderLineId": "OL-LATER",
						"shopId":      400231,
						"itemId":      99999999,
						"itemName":    "Saved For Later Item",
						"price":       5000,
						"quantity":    1,
						"isBuyLater":  true,
					},
				},
			},
		},
		"shopItemSubtotals": map[string]any{
			"SUM": map[string]any{
				"itemTotalPrice": price * int64(qty),
				"itemTotalCount": qty,
			},
			"400231": map[string]any{
				"itemTotalPrice": price * int64(qty),
				"itemTotalCount": qty,
			},
		},
	}
}

func sampleStep1Payload() map[string]any {
	return map[string]any{
		"checkoutUser": map[string]any{"isLoggedIn": true},
		"uiControl": map[string]any{
			"clientTabId":          "tab-step1-99",
			"requiredUserToDecide": []string{"deliveryDate"},
		},
		"shopDisplayOrder": map[string]any{"order": []string{"400231"}},
		"shops": map[string]any{
			"400231": map[string]any{
				"shopId":   400231,
				"shopName": "Matcha Direct",
				"shopUrl":  "https://www.rakuten.co.jp/matchadirect/",
			},
		},
		"shopItemSubtotals": map[string]any{
			"SUM": map[string]any{
				"itemCount":       2,
				"itemTotalPrice":  3960,
				"shippingFee":     550,
				"shippingFeeType": "PAID",
				"couponDiscount":  300,
				"pointDiscount":   100,
				"paymentAmount":   4110,
				"pointValue":      120,
			},
			"400231": map[string]any{
				"itemCount":       2,
				"itemTotalPrice":  3960,
				"shippingFee":     550,
				"shippingFeeType": "PAID",
				"couponDiscount":  300,
				"pointDiscount":   100,
				"paymentAmount":   4110,
				"pointValue":      120,
			},
		},
		"shopShippingMethods": map[string]any{
			"400231": map[string]any{
				"shippingMethodDetails": []map[string]any{
					{
						"methodId":          1,
						"carrierId":         1,
						"methodDisplayName": "Standard Courier (Yamato)",
						"fee":               550,
						"feeType":           "PAID",
					},
					{
						"methodId":          2,
						"carrierId":         5,
						"methodDisplayName": "Mail Bin (Free)",
						"fee":               0,
						"feeType":           "FREE",
					},
				},
				"selectedShippingMethod": map[string]any{
					"methodId":  1,
					"carrierId": 1,
				},
			},
		},
		"shippingInfo": map[string]any{
			"shippingAddressesDisplayOrder": []string{"addr-home", "addr-work"},
			"shippingAddresses": map[string]any{
				"addr-home": map[string]any{
					"lastName":       "Yamada",
					"firstName":      "Taro",
					"postalCode":     "150-0001",
					"prefectureId":   "13",
					"city":           "Shibuya-ku",
					"street":         "Jingumae 1-2-3",
					"countryCode":    "JP",
					"telFirst":       "090",
					"telSecond":      "1234",
					"telLast":        "5678",
					"defaultAddress": true,
					"selected":       true,
				},
				"addr-work": map[string]any{
					"lastName":       "Yamada",
					"firstName":      "Taro",
					"postalCode":     "530-0001",
					"prefectureId":   "27",
					"city":           "Osaka-shi Kita-ku",
					"street":         "Umeda 4-5-6",
					"countryCode":    "JP",
					"telFirst":       "06",
					"telSecond":      "5555",
					"telLast":        "9999",
					"defaultAddress": false,
					"selected":       false,
				},
			},
		},
		"paymentInfo": map[string]any{
			"shopPayments": map[string]any{
				"400231": map[string]any{
					"selectedPaymentMethod": map[string]any{
						"paymentId":     "1",
						"creditCardId":  "cc-100",
						"installmentId": "1",
					},
					"payments": map[string]any{
						"1":  map[string]any{"paymentName": "Credit Card"},
						"9":  map[string]any{"paymentName": "Bank Transfer"},
						"13": map[string]any{"paymentName": "7-Eleven"},
						"2":  map[string]any{"paymentName": "Cash on Delivery"},
						"17": map[string]any{"paymentName": "PayPal"},
						"19": map[string]any{"paymentName": "Pay-easy"},
					},
				},
			},
			"userCreditCards": map[string]any{
				"creditCardsDisplayOrder": []string{"cc-100", "cc-200"},
				"creditCards": map[string]any{
					"cc-100": map[string]any{
						"brandId":    1,
						"brandName":  "",
						"ownerName":  "TARO YAMADA",
						"last4digit": "4242",
						"expiry":     "08/28",
						"expired":    false,
					},
					"cc-200": map[string]any{
						"brandId":    3,
						"brandName":  "JCB Gold",
						"ownerName":  "TARO YAMADA",
						"last4digit": "1111",
						"expiry":     "2029-12",
						"expired":    false,
					},
				},
			},
		},
		"shopCoupons": map[string][]map[string]any{
			"400231": {
				{
					"couponCode":    "MATCHA300",
					"couponName":    "300 JPY Off Matcha",
					"discountPrice": 300,
					"selected":      true,
					"usable":        true,
					"alerts":        []string{"Coupon expires tonight"},
				},
			},
		},
		"pointsUsage": map[string]any{
			"remainingPoints": 2450,
			"usePoints":       100,
		},
		"checkoutMessages": []string{"Please confirm shipping date before placing order"},
	}
}

func TestCheckoutPreviewAndStatePersistence(t *testing.T) {
	ctx := context.Background()

	var (
		mu            sync.Mutex
		submitBodyRaw []byte
		submitTabID   string
		submitCSRF    string
		step1Fetched  bool
	)

	cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cart/":
			w.Header().Add("Set-Cookie", `cart-key="ck-1"; Path=/`)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 2), "csrf-cart-0")))
		case "/order-confirmation":
			mu.Lock()
			step1Fetched = true
			mu.Unlock()
			http.SetCookie(w, &http.Cookie{Name: "jichiba-checkout-context", Value: "ctx-step1-abc", Path: "/"})
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-step1-1")))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cartSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/cart/submit" {
			http.NotFound(w, r)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		submitBodyRaw = raw
		submitTabID = r.Header.Get("x-client-tab-id")
		submitCSRF = r.Header.Get("x-csrf-token")
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("x-csrf-token", "csrf-rotated-from-submit")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"navigatePath": "/order-confirmation",
		})
	}))
	defer apiSrv.Close()

	s := seedAuthedStore(t, cartSrv.Client(), nil)
	s.endpoints.cartBaseURL = cartSrv.URL
	s.endpoints.checkoutAPIBaseURL = apiSrv.URL

	res, err := s.Checkout(ctx, nil)
	if err != nil {
		t.Fatalf("Checkout() error: %v", err)
	}

	// Verify /cart/submit wire payload and critical invariants.
	var submitBody map[string]any
	if err := json.Unmarshal(submitBodyRaw, &submitBody); err != nil {
		t.Fatalf("unmarshal /cart/submit body: %v", err)
	}
	if _, hasPurchaseType := submitBody["purchaseType"]; hasPurchaseType {
		t.Fatalf("/cart/submit must NEVER include purchaseType: %s", string(submitBodyRaw))
	}
	if got := submitBody["orderMode"]; got != "single" {
		t.Errorf("orderMode = %v, want single", got)
	}
	if got := submitBody["shopName"]; got != "Matcha Direct" {
		t.Errorf("shopName = %v, want Matcha Direct", got)
	}
	if got := submitBody["canUseApplePay"]; got != false {
		t.Errorf("canUseApplePay = %v, want false", got)
	}
	if got := submitBody["clientWidth"]; got != float64(390) {
		t.Errorf("clientWidth = %v, want 390", got)
	}
	if got := submitBody["clientHeight"]; got != float64(844) {
		t.Errorf("clientHeight = %v, want 844", got)
	}
	if submitTabID != "tab-server-01" {
		t.Errorf("x-client-tab-id = %q, want tab-server-01", submitTabID)
	}
	if submitCSRF != "csrf-cart-0" {
		t.Errorf("x-csrf-token = %q, want csrf-cart-0", submitCSRF)
	}
	if !step1Fetched {
		t.Fatal("expected /order-confirmation page to be fetched")
	}

	// Verify CheckoutResult fields.
	if !strings.HasPrefix(res.CheckoutID, "rk_") || len(res.CheckoutID) != 27 {
		t.Errorf("CheckoutID = %q, want rk_ + 24 hex chars", res.CheckoutID)
	}
	if len(res.Items) != 1 || res.Items[0].Product.ID != "400231:10000209@sku-100g" || res.Items[0].Quantity != 2 {
		t.Errorf("Items = %+v, unexpected", res.Items)
	}
	if res.Subtotal != jpyMoney(3960) {
		t.Errorf("Subtotal = %+v, want 3960 JPY", res.Subtotal)
	}
	if res.Shipping != jpyMoney(550) {
		t.Errorf("Shipping = %+v, want 550 JPY", res.Shipping)
	}
	if res.Tax != jpyMoney(0) {
		t.Errorf("Tax = %+v, want 0 JPY", res.Tax)
	}
	if res.Discount != jpyMoney(400) {
		t.Errorf("Discount = %+v, want 400 JPY", res.Discount)
	}
	if res.Total != jpyMoney(4110) {
		t.Errorf("Total = %+v, want 4110 JPY", res.Total)
	}
	if res.ShippingAddress == nil || res.ShippingAddress.ID != "addr-home" || res.ShippingAddress.State != "Tokyo" || res.ShippingAddress.Phone != "090-1234-5678" {
		t.Errorf("ShippingAddress = %+v, unexpected", res.ShippingAddress)
	}
	if res.PaymentMethod == nil || res.PaymentMethod.ID != "card:cc-100" || res.PaymentMethod.Last4 != "4242" || res.PaymentMethod.ExpMonth != 8 || res.PaymentMethod.ExpYear != 2028 {
		t.Errorf("PaymentMethod = %+v, unexpected", res.PaymentMethod)
	}
	if len(res.ShippingOptions) != 2 {
		t.Fatalf("len(ShippingOptions) = %d, want 2", len(res.ShippingOptions))
	}
	if res.SelectedShipping == nil || res.SelectedShipping.ID != "1:1" || res.SelectedShipping.Price != jpyMoney(550) {
		t.Errorf("SelectedShipping = %+v, unexpected", res.SelectedShipping)
	}
	if len(res.Warnings) != 3 {
		t.Errorf("Warnings = %v, want 3 entries (checkoutMessages + requiredUserToDecide + coupon alert)", res.Warnings)
	}
	if res.Attributes["pointsEarned"] != int64(120) {
		t.Errorf("pointsEarned = %v, want 120", res.Attributes["pointsEarned"])
	}
	if res.Attributes["remainingPoints"] != int64(2450) {
		t.Errorf("remainingPoints = %v, want 2450", res.Attributes["remainingPoints"])
	}
	if coupons, ok := res.Attributes["availableCoupons"].([]map[string]any); !ok || len(coupons) != 1 {
		t.Errorf("availableCoupons = %#v, want 1 coupon", res.Attributes["availableCoupons"])
	}

	// Verify persisted checkout state file exists with 0600 permissions.
	statePath := filepath.Join(s.configDir, "state", s.handle, nsCheckouts, res.CheckoutID+".json")
	fi, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("stat persisted checkout state: %v", err)
	}
	if mode := fi.Mode().Perm(); mode != 0o600 {
		t.Errorf("checkout state file mode = %o, want 0600", mode)
	}

	saved, err := s.loadCheckout(res.CheckoutID)
	if err != nil {
		t.Fatalf("loadCheckout() error: %v", err)
	}
	if saved.CSRFToken != "csrf-step1-1" || saved.PrimaryShopID != "400231" || saved.TabID != "tab-step1-99" {
		t.Errorf("saved checkout state unexpected: %+v", saved)
	}
	if !strings.HasSuffix(saved.LastPageURL, "/order-confirmation") {
		t.Errorf("saved LastPageURL = %q, want /order-confirmation suffix", saved.LastPageURL)
	}
	foundCtxCookie := false
	for _, c := range saved.Cookies {
		if c.Name == "jichiba-checkout-context" && c.Value == "ctx-step1-abc" {
			foundCtxCookie = true
		}
	}
	if !foundCtxCookie {
		t.Errorf("persisted checkout cookies missing jichiba-checkout-context: %+v", saved.Cookies)
	}
}

func TestCheckoutWithAllOptsAndCSRFRotation(t *testing.T) {
	ctx := context.Background()

	type capturedCall struct {
		method string
		path   string
		csrf   string
		body   map[string]any
	}

	var (
		mu      sync.Mutex
		calls   []capturedCall
		navHits int
	)

	makeUpdatedConfirmState := func(selectedPayment map[string]any, shippingFee, couponDiscount, paymentAmount int64) map[string]any {
		st := sampleStep1Payload()
		st["shippingInfo"].(map[string]any)["shippingAddresses"].(map[string]any)["addr-home"].(map[string]any)["selected"] = false
		st["shippingInfo"].(map[string]any)["shippingAddresses"].(map[string]any)["addr-work"].(map[string]any)["selected"] = true
		st["shopShippingMethods"].(map[string]any)["400231"].(map[string]any)["selectedShippingMethod"] = map[string]any{"methodId": 2, "carrierId": 5}
		st["paymentInfo"].(map[string]any)["shopPayments"].(map[string]any)["400231"].(map[string]any)["selectedPaymentMethod"] = selectedPayment
		st["shopItemSubtotals"].(map[string]any)["SUM"] = map[string]any{
			"itemCount":      2,
			"itemTotalPrice": 3960,
			"shippingFee":    shippingFee,
			"couponDiscount": couponDiscount,
			"pointDiscount":  0,
			"paymentAmount":  paymentAmount,
			"pointValue":     80,
		}
		return st
	}

	var currentPaymentSelection map[string]any

	cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cart/":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 2), "csrf-0")))
		case "/shipping-address":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-1")))
		case "/order-confirmation":
			mu.Lock()
			navHits++
			sel := currentPaymentSelection
			mu.Unlock()
			_, _ = w.Write([]byte(renderCartHTML(t, makeUpdatedConfirmState(sel, 0, 500, 3460), "csrf-final-confirm")))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cartSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)

		mu.Lock()
		calls = append(calls, capturedCall{
			method: r.Method,
			path:   r.URL.Path,
			csrf:   r.Header.Get("x-csrf-token"),
			body:   decoded,
		})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cart/submit":
			w.Header().Set("x-csrf-token", "csrf-after-cart-submit")
			_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/shipping-address"})
		case "/shipping-address/submit":
			w.Header().Set("x-csrf-token", "csrf-2")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"shippingInfo": map[string]any{
					"shippingAddressesDisplayOrder": []string{"addr-home", "addr-work"},
					"shippingAddresses": map[string]any{
						"addr-home": map[string]any{"lastName": "Yamada", "firstName": "Taro", "prefectureId": "13", "city": "Shibuya-ku", "street": "Jingumae 1-2-3", "defaultAddress": true, "selected": false},
						"addr-work": map[string]any{"lastName": "Yamada", "firstName": "Taro", "prefectureId": "27", "city": "Osaka-shi Kita-ku", "street": "Umeda 4-5-6", "defaultAddress": false, "selected": true},
					},
				},
			})
		case "/shipping-method/submit":
			w.Header().Set("x-csrf-token", "csrf-3")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"shopShippingMethods": map[string]any{
					"400231": map[string]any{
						"shippingMethodDetails": []map[string]any{
							{"methodId": 1, "carrierId": 1, "methodDisplayName": "Standard Courier (Yamato)", "fee": 550},
							{"methodId": 2, "carrierId": 5, "methodDisplayName": "Mail Bin (Free)", "fee": 0},
						},
						"selectedShippingMethod": map[string]any{"methodId": 2, "carrierId": 5},
					},
				},
			})
		case "/payment/submit":
			w.Header().Set("x-csrf-token", "csrf-4")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"navigatePath": "/order-confirmation",
			})
		case "/coupon/select":
			w.Header().Set("x-csrf-token", "csrf-5")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"shopItemSubtotals": map[string]any{
					"SUM": map[string]any{
						"itemCount":      2,
						"itemTotalPrice": 3960,
						"shippingFee":    0,
						"couponDiscount": 500,
						"pointDiscount":  0,
						"paymentAmount":  3460,
						"pointValue":     80,
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	s := seedAuthedStore(t, cartSrv.Client(), nil)
	s.endpoints.cartBaseURL = cartSrv.URL
	s.endpoints.checkoutAPIBaseURL = apiSrv.URL

	// Case 1: Credit card payment ("card:cc-200") + all 4 opts.
	currentPaymentSelection = map[string]any{
		"paymentId":     "1",
		"creditCardId":  "cc-200",
		"installmentId": "1",
	}

	res1, err := s.Checkout(ctx, &shop.CheckoutOpts{
		AddressID:       "addr-work",
		ShippingOption:  "2:5",
		PaymentMethodID: "card:cc-200",
		CouponCode:      "SAVE500",
	})
	if err != nil {
		t.Fatalf("Checkout(card opts) error: %v", err)
	}

	if len(calls) != 5 {
		t.Fatalf("API calls = %d, want 5", len(calls))
	}
	if calls[1].method != http.MethodPut || calls[1].path != "/shipping-address/submit" || calls[1].csrf != "csrf-1" {
		t.Errorf("call[1] = %+v, want PUT /shipping-address/submit with csrf-1", calls[1])
	}
	addrMap := calls[1].body["selectedShippingAddresses"].(map[string]any)
	addrEntry := addrMap["addr-work"].(map[string]any)
	if addrEntry["selected"] != true || addrEntry["quantity"] != float64(1) {
		t.Errorf("unexpected address payload: %+v", addrMap)
	}

	// Wizard order: Address -> Payment -> ShippingMethod -> Coupon.
	if calls[2].method != http.MethodPut || calls[2].path != "/payment/submit" || calls[2].csrf != "csrf-2" {
		t.Errorf("call[2] = %+v, want PUT /payment/submit with csrf-2", calls[2])
	}
	pmCard := calls[2].body["selectedPaymentMethods"].(map[string]any)["400231"].(map[string]any)
	if pmCard["paymentId"] != "1" || pmCard["creditCardId"] != "cc-200" || pmCard["installmentId"] != "1" {
		t.Errorf("unexpected card payment payload: %+v", pmCard)
	}

	// After /payment/submit returned navigatePath="/order-confirmation", CSRF rotated to csrf-final-confirm!
	if calls[3].method != http.MethodPost || calls[3].path != "/shipping-method/submit" || calls[3].csrf != "csrf-final-confirm" {
		t.Errorf("call[3] = %+v, want POST /shipping-method/submit with csrf-final-confirm", calls[3])
	}
	smMap := calls[3].body["selectedShippingMethods"].(map[string]any)["400231"].(map[string]any)
	if smMap["methodId"] != float64(2) || smMap["carrierId"] != float64(5) {
		t.Errorf("unexpected shipping method payload: %+v", smMap)
	}

	if calls[4].method != http.MethodPost || calls[4].path != "/coupon/select" || calls[4].csrf != "csrf-3" {
		t.Errorf("call[4] = %+v, want POST /coupon/select with csrf-3", calls[4])
	}
	if calls[4].body["couponCode"] != "SAVE500" || calls[4].body["shopId"] != "400231" || calls[4].body["selected"] != true {
		t.Errorf("unexpected coupon payload: %+v", calls[4].body)
	}

	if navHits != 1 {
		t.Errorf("navHits = %d, want 1", navHits)
	}
	if res1.ShippingAddress == nil || res1.ShippingAddress.ID != "addr-work" || res1.ShippingAddress.State != "Osaka" {
		t.Errorf("ShippingAddress = %+v, want addr-work (Osaka)", res1.ShippingAddress)
	}
	if res1.PaymentMethod == nil || res1.PaymentMethod.ID != "card:cc-200" || res1.PaymentMethod.Last4 != "1111" {
		t.Errorf("PaymentMethod = %+v, want card:cc-200", res1.PaymentMethod)
	}
	if res1.SelectedShipping == nil || res1.SelectedShipping.ID != "2:5" || res1.Shipping != jpyMoney(0) {
		t.Errorf("SelectedShipping = %+v, Shipping = %+v", res1.SelectedShipping, res1.Shipping)
	}
	if res1.Discount != jpyMoney(500) || res1.Total != jpyMoney(3460) {
		t.Errorf("Discount = %+v, Total = %+v, want 500 / 3460", res1.Discount, res1.Total)
	}

	saved, err := s.loadCheckout(res1.CheckoutID)
	if err != nil {
		t.Fatalf("loadCheckout: %v", err)
	}
	if saved.CSRFToken != "csrf-5" {
		t.Errorf("saved.CSRFToken = %q, want csrf-5 (rotated by /coupon/select)", saved.CSRFToken)
	}

	// Case 2: Bank transfer payment ("method:9") + ShippingOption by methodId only ("2").
	calls = nil
	currentPaymentSelection = map[string]any{"paymentId": "9"}

	res2, err := s.Checkout(ctx, &shop.CheckoutOpts{
		ShippingOption:  "2",
		PaymentMethodID: "method:9",
	})
	if err != nil {
		t.Fatalf("Checkout(bank transfer opts) error: %v", err)
	}
	if len(calls) != 3 {
		t.Fatalf("bank transfer API calls = %d, want 3", len(calls))
	}
	if calls[1].path != "/payment/submit" || calls[2].path != "/shipping-method/submit" {
		t.Fatalf("bank transfer call order = [%s, %s], want [/payment/submit, /shipping-method/submit]", calls[1].path, calls[2].path)
	}
	pmBank := calls[1].body["selectedPaymentMethods"].(map[string]any)["400231"].(map[string]any)
	if pmBank["paymentId"] != "9" {
		t.Errorf("bank paymentId = %v, want 9", pmBank["paymentId"])
	}
	if _, hasCard := pmBank["creditCardId"]; hasCard {
		t.Errorf("bank transfer must omit creditCardId: %+v", pmBank)
	}
	if _, hasInst := pmBank["installmentId"]; hasInst {
		t.Errorf("bank transfer must omit installmentId: %+v", pmBank)
	}
	if res2.PaymentMethod == nil || res2.PaymentMethod.ID != "method:9" || res2.PaymentMethod.Type != "bank_transfer" || res2.PaymentMethod.Label != "Bank Transfer" {
		t.Errorf("res2.PaymentMethod = %+v, want method:9 bank_transfer", res2.PaymentMethod)
	}

	// Case 3: Validation errors for unknown AddressID, ShippingOption, and PaymentMethodID.
	if _, err := s.Checkout(ctx, &shop.CheckoutOpts{AddressID: "addr-missing"}); !shop.IsNotFound(err) {
		t.Errorf("unknown AddressID err = %v, want ErrNotFound", err)
	}
	if _, err := s.Checkout(ctx, &shop.CheckoutOpts{ShippingOption: "99:99"}); !shop.IsNotFound(err) {
		t.Errorf("unknown ShippingOption err = %v, want ErrNotFound", err)
	}
	if _, err := s.Checkout(ctx, &shop.CheckoutOpts{PaymentMethodID: "card:cc-missing"}); !shop.IsNotFound(err) {
		t.Errorf("unknown PaymentMethodID err = %v, want ErrNotFound", err)
	}
}

func TestCheckoutStepUpAuthFlow(t *testing.T) {
	ctx := context.Background()

	const stepUpAuthURL = "https://login.account.rakuten.com/sso/authorize?client_id=rakuten_ichiba_checkout&prompt=login"

	var (
		mu              sync.Mutex
		callbackHits    int
		submitCookies   []string
		cartPageCookies []string
	)

	var cartSrv, apiSrv *httptest.Server

	cartSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cartPageCookies = append(cartPageCookies, r.Header.Get("Cookie"))
		mu.Unlock()

		switch r.URL.Path {
		case "/cart/":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 1), "csrf-cart")))
		case "/stepup-done":
			// Final redirect landing after checkout_callback.
			w.Header().Add("Set-Cookie", `cart-key="stepup-ck"; Path=/`)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>ok</html>"))
		case "/order-confirmation":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-step1")))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cartSrv.Close()

	apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login":
			mu.Lock()
			callbackHits++
			mu.Unlock()
			if r.URL.Query().Get("code") != "stepup-code-77" {
				http.Error(w, "bad code", http.StatusUnauthorized)
				return
			}
			// Issue domain-scoped step-up cookies overriding Ra/Rb (with strictly
			// later expiry than RIAM's 2h TTL) and adding Rq + jichiba-checkout-context.
			http.SetCookie(w, &http.Cookie{Name: "Ra", Value: "ra-stepup-fresh", Domain: ".step.rakuten.co.jp", Path: "/", MaxAge: 4 * 3600})
			http.SetCookie(w, &http.Cookie{Name: "Rb", Value: "rb-stepup-fresh", Domain: ".step.rakuten.co.jp", Path: "/", MaxAge: 4 * 3600})
			http.SetCookie(w, &http.Cookie{Name: "Rq", Value: "rq-stepup-1", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "jichiba-checkout-context", Value: "ctx-stepup-9", Path: "/"})
			w.Header().Set("Location", cartSrv.URL+"/stepup-done")
			w.WriteHeader(http.StatusFound)
		case "/cart/submit":
			cookieHdr := r.Header.Get("Cookie")
			mu.Lock()
			submitCookies = append(submitCookies, cookieHdr)
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			if !strings.Contains(cookieHdr, "Ra=ra-stepup-fresh") || !strings.Contains(cookieHdr, "jichiba-checkout-context=ctx-stepup-9") {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"redirectUrl": stepUpAuthURL,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"navigatePath": "/order-confirmation",
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	// Unauthenticated store must reject checkout_callback with ErrAuthRequired.
	unauthed, err := New(t.TempDir(), cartSrv.Client())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	unauthed.endpoints.cartBaseURL = cartSrv.URL
	unauthed.endpoints.checkoutAPIBaseURL = apiSrv.URL
	if _, err := unauthed.Login(ctx, map[string]string{"checkout_callback": apiSrv.URL + "/login?code=x"}); !shop.IsAuthRequired(err) {
		t.Fatalf("unauthed Login(checkout_callback) = %v, want ErrAuthRequired", err)
	}

	s := seedAuthedStore(t, cartSrv.Client(), nil)
	s.endpoints.cartBaseURL = cartSrv.URL
	s.endpoints.checkoutAPIBaseURL = apiSrv.URL

	// Reject mixing checkout_callback with callback/code/state.
	if _, err := s.Login(ctx, map[string]string{
		"checkout_callback": apiSrv.URL + "/login?code=stepup-code-77",
		"code":              "other",
	}); err == nil || err.(*shop.Error).Code != shop.ErrInvalidInput {
		t.Fatalf("mixed creds err = %v, want ErrInvalidInput", err)
	}

	// Reject foreign host to prevent SSRF / cookie leakage.
	if _, err := s.Login(ctx, map[string]string{
		"checkout_callback": "https://evil.example.com/login?code=steal",
	}); err == nil || err.(*shop.Error).Code != shop.ErrInvalidInput {
		t.Fatalf("foreign host err = %v, want ErrInvalidInput", err)
	}

	// 1. Initial Checkout triggers step-up auth redirect -> ErrAuthExpired with checkoutAuthUrl.
	_, err = s.Checkout(ctx, nil)
	if !shop.IsAuthExpired(err) {
		t.Fatalf("initial Checkout() err = %v, want ErrAuthExpired", err)
	}
	se := err.(*shop.Error)
	if got := se.Details["checkoutAuthUrl"]; got != stepUpAuthURL {
		t.Fatalf("Details[checkoutAuthUrl] = %v, want %q", got, stepUpAuthURL)
	}

	// 2. Complete step-up auth via Login(checkout_callback=...).
	loginRes, err := s.Login(ctx, map[string]string{
		"checkout_callback": apiSrv.URL + "/login?code=stepup-code-77&state=st1",
	})
	if err != nil {
		t.Fatalf("Login(checkout_callback) error: %v", err)
	}
	if !loginRes.Authenticated || loginRes.Account == nil {
		t.Fatalf("Login(checkout_callback) result = %+v, want authenticated", loginRes)
	}
	if callbackHits != 1 {
		t.Fatalf("callbackHits = %d, want 1", callbackHits)
	}

	// Verify CheckoutCookies persisted in auth state.
	st, err := s.loadAuth()
	if err != nil {
		t.Fatalf("loadAuth: %v", err)
	}
	if len(st.CheckoutCookies) == 0 {
		t.Fatal("expected CheckoutCookies to be persisted after step-up Login")
	}

	// Simulate RIAM minting a fresher Rz later; verify newCartSession preserves
	// fresher RIAM Rz while keeping step-up Ra/Rb/Rq/jichiba-checkout-context.
	st.RzCookie = "rz-brand-new"
	st.RzExpiry = s.now().Add(12 * time.Hour).Format(time.RFC3339)
	if err := s.saveAuth(st); err != nil {
		t.Fatalf("saveAuth: %v", err)
	}

	// 3. Subsequent Checkout succeeds with step-up cookies AND fresher RIAM Rz!
	res, err := s.Checkout(ctx, nil)
	if err != nil {
		t.Fatalf("Checkout() after step-up error: %v", err)
	}
	if res == nil || res.CheckoutID == "" {
		t.Fatalf("unexpected CheckoutResult after step-up: %+v", res)
	}
	if len(submitCookies) != 2 {
		t.Fatalf("submitCookies len = %d, want 2", len(submitCookies))
	}
	secondSubmitCookies := submitCookies[1]
	for _, want := range []string{
		"Rz=rz-brand-new",
		"Ra=ra-stepup-fresh",
		"Rb=rb-stepup-fresh",
		"Rq=rq-stepup-1",
		"jichiba-checkout-context=ctx-stepup-9",
		`cart-key="stepup-ck"`,
	} {
		if !strings.Contains(secondSubmitCookies, want) {
			t.Errorf("second /cart/submit cookies missing %q: %q", want, secondSubmitCookies)
		}
	}
	if strings.Contains(secondSubmitCookies, "Ra=ra-val-1") {
		t.Errorf("stale RIAM Ra leaked alongside step-up Ra: %q", secondSubmitCookies)
	}

	// Verify isAllowedCartRedirect allows both cartBaseURL and checkoutAPIBaseURL + *.step.rakuten.co.jp.
	cartU, _ := url.Parse(cartSrv.URL)
	apiU, _ := url.Parse(apiSrv.URL)
	stepU, _ := url.Parse("https://ui-api.cart.step.rakuten.co.jp/login?code=1")
	evilU, _ := url.Parse("https://evil.example.com/login")
	if !isAllowedCartRedirect(cartU, apiU, s.allowedCheckoutBases()...) {
		t.Error("expected checkoutAPIBaseURL to be allowed")
	}
	if !isAllowedCartRedirect(apiU, cartU, s.allowedCheckoutBases()...) {
		t.Error("expected cartBaseURL to be allowed")
	}
	if !isAllowedCartRedirect(nil, stepU, s.allowedCheckoutBases()...) {
		t.Error("expected https://*.step.rakuten.co.jp to be allowed")
	}
	if isAllowedCartRedirect(cartU, evilU, s.allowedCheckoutBases()...) {
		t.Error("expected foreign host to be rejected")
	}
}

func TestAddressesAndPaymentMethods(t *testing.T) {
	ctx := context.Background()

	t.Run("47 prefecture mapping table", func(t *testing.T) {
		if len(jpPrefectures) != 47 {
			t.Fatalf("len(jpPrefectures) = %d, want 47", len(jpPrefectures))
		}
		cases := map[string]string{
			"01": "Hokkaido",
			"1":  "Hokkaido",
			"13": "Tokyo",
			"26": "Kyoto",
			"27": "Osaka",
			"40": "Fukuoka",
			"47": "Okinawa",
			"99": "99",
		}
		for in, want := range cases {
			if got := prefectureName(in); got != want {
				t.Errorf("prefectureName(%q) = %q, want %q", in, got, want)
			}
		}
	})

	t.Run("card expiry parsing formats", func(t *testing.T) {
		cases := []struct {
			in   string
			m, y int
		}{
			{"08/28", 8, 2028},
			{"08/2028", 8, 2028},
			{"2028/08", 8, 2028},
			{"2028-08", 8, 2028},
			{"08-28", 8, 2028},
			{"202808", 8, 2028},
			{"0828", 8, 2028},
			{"13/28", 0, 0},
			{"bad", 0, 0},
		}
		for _, tc := range cases {
			m, y := parseCardExpiry(tc.in)
			if m != tc.m || y != tc.y {
				t.Errorf("parseCardExpiry(%q) = (%d, %d), want (%d, %d)", tc.in, m, y, tc.m, tc.y)
			}
		}
	})

	t.Run("Addresses and PaymentMethods via inline Step 1 state", func(t *testing.T) {
		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 1), "csrf-c")))
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/cart/submit" {
				http.NotFound(w, r)
				return
			}
			// Return inline Step 1 state directly without redirect/navigatePath.
			st := sampleStep1Payload()
			// Add an extra address not in display order to verify sorted fallback.
			st["shippingInfo"].(map[string]any)["shippingAddresses"].(map[string]any)["addr-extra"] = map[string]any{
				"lastName":     "Sato",
				"firstName":    "Hanako",
				"postalCode":   "060-0001",
				"prefectureId": "01",
				"city":         "Sapporo",
				"street":       "Kita 1-jo",
				"telFirst":     "011",
				"telSecond":    "222",
				"telLast":      "3333",
			}
			// Add all 5 card brands to verify brandId fallback.
			cards := st["paymentInfo"].(map[string]any)["userCreditCards"].(map[string]any)["creditCards"].(map[string]any)
			cards["cc-amex"] = map[string]any{
				"brandId":    5,
				"last4digit": "9001",
				"expiry":     "05/2030",
				"expired":    true,
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(st)
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		addrs, err := s.Addresses(ctx)
		if err != nil {
			t.Fatalf("Addresses() error: %v", err)
		}
		if len(addrs) != 3 {
			t.Fatalf("len(Addresses) = %d, want 3", len(addrs))
		}
		if addrs[0].ID != "addr-home" || addrs[0].State != "Tokyo" || !addrs[0].IsDefault || addrs[0].Phone != "090-1234-5678" || addrs[0].Country != "JP" {
			t.Errorf("addrs[0] = %+v, unexpected", addrs[0])
		}
		if addrs[1].ID != "addr-work" || addrs[1].State != "Osaka" || addrs[1].IsDefault {
			t.Errorf("addrs[1] = %+v, unexpected", addrs[1])
		}
		if addrs[2].ID != "addr-extra" || addrs[2].State != "Hokkaido" || addrs[2].Name != "Sato Hanako" || addrs[2].Phone != "011-222-3333" {
			t.Errorf("addrs[2] = %+v, unexpected", addrs[2])
		}

		pms, err := s.PaymentMethods(ctx)
		if err != nil {
			t.Fatalf("PaymentMethods() error: %v", err)
		}
		// 3 saved cards + 5 non-card shop payment methods (method:1 skipped).
		if len(pms) != 8 {
			t.Fatalf("len(PaymentMethods) = %d, want 8: %+v", len(pms), pms)
		}
		if pms[0].ID != "card:cc-100" || pms[0].Type != "credit_card" || pms[0].Label != "Visa ending in 4242" || !pms[0].IsDefault || pms[0].ExpMonth != 8 || pms[0].ExpYear != 2028 {
			t.Errorf("pms[0] = %+v, unexpected", pms[0])
		}
		if pms[1].ID != "card:cc-200" || pms[1].Label != "JCB Gold ending in 1111" || pms[1].ExpMonth != 12 || pms[1].ExpYear != 2029 {
			t.Errorf("pms[1] = %+v, unexpected", pms[1])
		}
		if pms[2].ID != "card:cc-amex" || pms[2].Label != "American Express ending in 9001 (expired)" || pms[2].ExpMonth != 5 || pms[2].ExpYear != 2030 {
			t.Errorf("pms[2] = %+v, unexpected", pms[2])
		}

		byID := make(map[string]shop.PaymentMethod, len(pms))
		for _, pm := range pms {
			byID[pm.ID] = pm
		}
		if _, hasMethod1 := byID["method:1"]; hasMethod1 {
			t.Error("method:1 (Credit Card) should not be duplicated in non-card methods")
		}
		wantNonCard := map[string]string{
			"method:2":  "cash_on_delivery",
			"method:9":  "bank_transfer",
			"method:13": "convenience_store",
			"method:17": "paypal",
			"method:19": "pay_easy",
		}
		for id, wantType := range wantNonCard {
			pm, ok := byID[id]
			if !ok {
				t.Errorf("missing payment method %q", id)
				continue
			}
			if pm.Type != wantType {
				t.Errorf("%s Type = %q, want %q", id, pm.Type, wantType)
			}
		}
	})

	t.Run("empty cart returns ErrCartEmpty", func(t *testing.T) {
		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser":     map[string]any{"isLoggedIn": true},
				"shopDisplayOrder": map[string]any{"cart": []string{}},
				"shops":            map[string]any{},
				"shopItems":        map[string]any{},
			}, "csrf-empty")))
		}))
		defer cartSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL

		_, err := s.Addresses(ctx)
		if se, ok := err.(*shop.Error); !ok || se.Code != shop.ErrCartEmpty {
			t.Fatalf("Addresses(empty cart) = %v, want ErrCartEmpty", err)
		}
		_, err = s.PaymentMethods(ctx)
		if se, ok := err.(*shop.Error); !ok || se.Code != shop.ErrCartEmpty {
			t.Fatalf("PaymentMethods(empty cart) = %v, want ErrCartEmpty", err)
		}
	})

	t.Run("empty addresses and payment methods return non-nil empty slices", func(t *testing.T) {
		if addrs := mapStep1Addresses(nil); addrs == nil || len(addrs) != 0 {
			t.Fatalf("mapStep1Addresses(nil) = %#v, want non-nil empty slice", addrs)
		}
		if pms := mapStep1PaymentMethods(nil, "400231"); pms == nil || len(pms) != 0 {
			t.Fatalf("mapStep1PaymentMethods(nil) = %#v, want non-nil empty slice", pms)
		}
	})
}

func TestPlaceOrderFlows(t *testing.T) {
	ctx := context.Background()

	t.Run("input validation and missing checkout", func(t *testing.T) {
		s := seedAuthedStore(t, nil, nil)
		if _, err := s.PlaceOrder(ctx, ""); err == nil || err.(*shop.Error).Code != shop.ErrInvalidInput {
			t.Fatalf("PlaceOrder('') = %v, want ErrInvalidInput", err)
		}
		if _, err := s.PlaceOrder(ctx, "rk_does_not_exist"); !shop.IsNotFound(err) {
			t.Fatalf("PlaceOrder(unknown) = %v, want ErrNotFound", err)
		}
	})

	t.Run("ErrCartChanged when cart mutates after Checkout", func(t *testing.T) {
		var (
			mu         sync.Mutex
			cartQty    = 2
			commitHits int
		)

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/cart/":
				mu.Lock()
				q := cartQty
				mu.Unlock()
				_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, q), "csrf-c")))
			case "/order-confirmation":
				_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-confirm")))
			default:
				http.NotFound(w, r)
			}
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/cart/submit":
				_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
			case "/order/commit":
				mu.Lock()
				commitHits++
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/complete"})
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cr, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout() error: %v", err)
		}

		// Mutate cart quantity before PlaceOrder.
		mu.Lock()
		cartQty = 3
		mu.Unlock()

		_, err = s.PlaceOrder(ctx, cr.CheckoutID)
		if !shop.IsCartChanged(err) {
			t.Fatalf("PlaceOrder(mutated cart) = %v, want ErrCartChanged", err)
		}
		if commitHits != 0 {
			t.Fatalf("/order/commit must not be called when cart changed; got %d calls", commitHits)
		}
	})

	t.Run("ErrCartEmpty when cart cleared after Checkout", func(t *testing.T) {
		var (
			mu        sync.Mutex
			emptyCart bool
		)

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/cart/":
				mu.Lock()
				isEmpty := emptyCart
				mu.Unlock()
				if isEmpty {
					_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
						"checkoutUser":     map[string]any{"isLoggedIn": true},
						"shopDisplayOrder": map[string]any{"cart": []string{}},
						"shops":            map[string]any{},
						"shopItems":        map[string]any{},
					}, "csrf-c")))
					return
				}
				_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 1), "csrf-c")))
			case "/order-confirmation":
				_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-confirm")))
			}
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cr, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout() error: %v", err)
		}

		mu.Lock()
		emptyCart = true
		mu.Unlock()

		_, err = s.PlaceOrder(ctx, cr.CheckoutID)
		if se, ok := err.(*shop.Error); !ok || se.Code != shop.ErrCartEmpty {
			t.Fatalf("PlaceOrder(empty cart) = %v, want ErrCartEmpty", err)
		}
	})

	t.Run("happy path /order/commit places order, deletes checkout state, saves order state", func(t *testing.T) {
		var (
			mu            sync.Mutex
			commitBody    map[string]any
			commitCSRF    string
			commitTabID   string
			commitCookie  string
			commitReferer string
		)

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/cart/":
				_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 2), "csrf-c")))
			case "/order-confirmation":
				http.SetCookie(w, &http.Cookie{Name: "jichiba-checkout-context", Value: "ctx-commit-ok", Path: "/"})
				_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-commit-tok")))
			default:
				http.NotFound(w, r)
			}
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/cart/submit":
				_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
			case "/order/commit":
				raw, _ := io.ReadAll(r.Body)
				var decoded map[string]any
				_ = json.Unmarshal(raw, &decoded)
				mu.Lock()
				commitBody = decoded
				commitCSRF = r.Header.Get("x-csrf-token")
				commitTabID = r.Header.Get("x-client-tab-id")
				commitCookie = r.Header.Get("Cookie")
				commitReferer = r.Header.Get("Referer")
				mu.Unlock()

				_ = json.NewEncoder(w).Encode(map[string]any{
					"navigatePath": "/complete",
					"orderInfoList": []map[string]any{
						{"shopId": "400231", "shopName": "Matcha Direct", "orderNumber": "400231-20261224-000111"},
						{"shopId": "400232", "shopName": "Tea Tools", "orderNumber": "400232-20261224-000222"},
					},
				})
			default:
				http.NotFound(w, r)
			}
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cr, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout() error: %v", err)
		}

		order, err := s.PlaceOrder(ctx, cr.CheckoutID)
		if err != nil {
			t.Fatalf("PlaceOrder() error: %v", err)
		}

		// Verify /order/commit request details.
		if got := commitBody["registerNewCreditCard"]; got != false {
			t.Errorf("registerNewCreditCard = %v, want false", got)
		}
		if commitCSRF != "csrf-commit-tok" {
			t.Errorf("x-csrf-token = %q, want csrf-commit-tok", commitCSRF)
		}
		if commitTabID != "" {
			t.Errorf("x-client-tab-id must be omitted on /order/commit, got %q", commitTabID)
		}
		if !strings.Contains(commitCookie, "jichiba-checkout-context=ctx-commit-ok") {
			t.Errorf("commit Cookie missing jichiba-checkout-context: %q", commitCookie)
		}
		if !strings.HasSuffix(commitReferer, "/order-confirmation") {
			t.Errorf("commit Referer = %q, want /order-confirmation", commitReferer)
		}

		// Verify returned shop.Order.
		if order.OrderID != "400231-20261224-000111" {
			t.Errorf("OrderID = %q, want 400231-20261224-000111", order.OrderID)
		}
		if order.Status != "placed" {
			t.Errorf("Status = %q, want placed", order.Status)
		}
		if order.Total != jpyMoney(4110) {
			t.Errorf("Total = %+v, want 4110 JPY", order.Total)
		}
		if order.ShippingAddress == nil || order.ShippingAddress.ID != "addr-home" {
			t.Errorf("ShippingAddress = %+v, unexpected", order.ShippingAddress)
		}
		if order.PaymentMethod == nil || order.PaymentMethod.ID != "card:cc-100" {
			t.Errorf("PaymentMethod = %+v, unexpected", order.PaymentMethod)
		}
		if nums, ok := order.Attributes["orderNumbers"].([]string); !ok || len(nums) != 2 {
			t.Errorf("Attributes[orderNumbers] = %#v, want 2 order numbers", order.Attributes["orderNumbers"])
		}

		// Verify checkout state was deleted and order state was saved.
		if _, err := s.loadCheckout(cr.CheckoutID); !shop.IsNotFound(err) {
			t.Errorf("checkout state should be deleted after PlaceOrder, loadCheckout err = %v", err)
		}
		rawOrder, err := config.LoadState(s.configDir, s.handle, nsOrders, order.OrderID)
		if err != nil || rawOrder == nil {
			t.Fatalf("expected persisted order state, err=%v raw=%s", err, string(rawOrder))
		}
		var savedOrder orderState
		if err := json.Unmarshal(rawOrder, &savedOrder); err != nil {
			t.Fatalf("unmarshal orderState: %v", err)
		}
		if savedOrder.OrderID != order.OrderID || savedOrder.CheckoutID != cr.CheckoutID || len(savedOrder.OrderNumbers) != 2 {
			t.Errorf("savedOrder = %+v, unexpected", savedOrder)
		}
	})

	t.Run("3DS2 challenge redirectUrl returns ErrStoreError with details and preserves checkout state", func(t *testing.T) {
		const challengeURL = "https://3ds.cardissuer.example/complete-challenge?tx=abc"

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/cart/":
				_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 1), "csrf-c")))
			case "/order-confirmation":
				_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-3ds")))
			}
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/cart/submit":
				_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
			case "/order/commit":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"redirectUrl": challengeURL,
				})
			}
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cr, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout() error: %v", err)
		}

		_, err = s.PlaceOrder(ctx, cr.CheckoutID)
		se, ok := err.(*shop.Error)
		if !ok || se.Code != shop.ErrStoreError {
			t.Fatalf("PlaceOrder(3DS) = %v, want ErrStoreError", err)
		}
		if se.Details["redirectUrl"] != challengeURL {
			t.Errorf("Details[redirectUrl] = %v, want %q", se.Details["redirectUrl"], challengeURL)
		}
		if se.Details["requires3DS"] != true {
			t.Errorf("Details[requires3DS] = %v, want true", se.Details["requires3DS"])
		}

		// Checkout state MUST remain intact on disk!
		if saved, err := s.loadCheckout(cr.CheckoutID); err != nil || saved == nil {
			t.Fatalf("checkout state must remain intact after 3DS challenge, err=%v", err)
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestFollowCheckoutCallbackRedactsOAuthSecrets(t *testing.T) {
	ctx := context.Background()

	t.Run("network error unwraps url.Error and strips query/fragment", func(t *testing.T) {
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return nil, errors.New("dial tcp: connection refused")
			}),
		}
		s := seedAuthedStore(t, client, nil)
		_, err := s.Login(ctx, map[string]string{
			"checkout_callback": "https://ui-api.cart.step.rakuten.co.jp/login?code=SECRET_OAUTH_CODE_123&state=SECRET_STATE_999#fragsecret",
		})
		if err == nil {
			t.Fatal("expected network error, got nil")
		}
		msg := err.Error()
		for _, secret := range []string{"SECRET_OAUTH_CODE_123", "SECRET_STATE_999", "fragsecret", "code=", "state="} {
			if strings.Contains(msg, secret) {
				t.Errorf("error message leaked secret %q: %s", secret, msg)
			}
		}
		if !strings.Contains(msg, "https://ui-api.cart.step.rakuten.co.jp/login") {
			t.Errorf("error message missing sanitized URL: %s", msg)
		}
		if !strings.Contains(msg, "connection refused") {
			t.Errorf("error message missing inner error: %s", msg)
		}
	})

	t.Run("invalid redirect Location unwraps url.Error and omits redirect query secrets", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Invalid percent-escape in Location triggers currentURL.Parse error
			// whose *url.Error.URL contains the raw Location with secret params.
			w.Header().Set("Location", "https://sp.cart.step.rakuten.co.jp/%ZZ?code=LEAKED_LOC_CODE&state=LEAKED_LOC_STATE")
			w.WriteHeader(http.StatusFound)
		}))
		defer srv.Close()

		s := seedAuthedStore(t, srv.Client(), nil)
		s.endpoints.checkoutAPIBaseURL = srv.URL

		_, err := s.Login(ctx, map[string]string{
			"checkout_callback": srv.URL + "/login?code=INITIAL_SECRET&state=INITIAL_STATE",
		})
		if err == nil {
			t.Fatal("expected invalid redirect URL error, got nil")
		}
		msg := err.Error()
		for _, secret := range []string{"LEAKED_LOC_CODE", "LEAKED_LOC_STATE", "INITIAL_SECRET", "INITIAL_STATE"} {
			if strings.Contains(msg, secret) {
				t.Errorf("redirect parse error leaked secret %q: %s", secret, msg)
			}
		}
		if !strings.Contains(msg, srv.URL+"/login") {
			t.Errorf("redirect parse error missing sanitized origin URL: %s", msg)
		}
	})
}

func TestMultiShopPaymentAndCouponSelection(t *testing.T) {
	ctx := context.Background()

	sampleTwoShopCart := func() map[string]any {
		return map[string]any{
			"checkoutUser":     map[string]any{"isLoggedIn": true},
			"shopDisplayOrder": map[string]any{"cart": []string{"400231", "400232"}},
			"shops": map[string]any{
				"400231": map[string]any{"shopId": 400231, "shopName": "Shop One"},
				"400232": map[string]any{"shopId": 400232, "shopName": "Shop Two"},
			},
			"shopItems": map[string]any{
				"400231": map[string]any{
					"itemDisplayOrder": []string{"OL-1"},
					"items": map[string]any{
						"OL-1": map[string]any{"orderLineId": "OL-1", "shopId": 400231, "itemId": 1001, "itemName": "Item 1", "price": 1000, "quantity": 1},
					},
				},
				"400232": map[string]any{
					"itemDisplayOrder": []string{"OL-2"},
					"items": map[string]any{
						"OL-2": map[string]any{"orderLineId": "OL-2", "shopId": 400232, "itemId": 2002, "itemName": "Item 2", "price": 2000, "quantity": 1},
					},
				},
			},
			"shopItemSubtotals": map[string]any{
				"SUM": map[string]any{"itemTotalPrice": 3000, "itemTotalCount": 2},
			},
		}
	}

	sampleTwoShopStep1 := func() map[string]any {
		return map[string]any{
			"checkoutUser":     map[string]any{"isLoggedIn": true},
			"shopDisplayOrder": map[string]any{"order": []string{"400231", "400232"}},
			"shopItemSubtotals": map[string]any{
				"SUM": map[string]any{"itemTotalPrice": 3000, "shippingFee": 0, "paymentAmount": 3000},
			},
			"paymentInfo": map[string]any{
				"shopPayments": map[string]any{
					"400231": map[string]any{
						"payments": map[string]any{
							"1":  map[string]any{"paymentName": "Credit Card"},
							"9":  map[string]any{"paymentName": "Bank Transfer"},
							"13": map[string]any{"paymentName": "7-Eleven"},
						},
					},
					"400232": map[string]any{
						"payments": map[string]any{
							// Shop 2 supports Bank Transfer (9) only, NOT Credit Card (1) or 7-Eleven (13).
							"9": map[string]any{"paymentName": "Bank Transfer"},
						},
					},
				},
				"userCreditCards": map[string]any{
					"creditCardsDisplayOrder": []string{"cc-100"},
					"creditCards": map[string]any{
						"cc-100": map[string]any{"brandId": 1, "last4digit": "4242", "expiry": "08/28"},
					},
				},
			},
			"shopCoupons": map[string][]map[string]any{
				"400231": {
					{"couponCode": "SHOP1_OFF", "couponName": "Shop 1 Off", "usable": true},
				},
				"400232": {
					{"couponCode": "SHOP2_OFF", "couponName": "Shop 2 Off", "usable": true},
				},
			},
		}
	}

	var (
		mu          sync.Mutex
		paymentBody map[string]any
		couponBody  map[string]any
		paymentHits int
	)

	cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cart/":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleTwoShopCart(), "csrf-0")))
		case "/order-confirmation":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleTwoShopStep1(), "csrf-1")))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cartSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var decoded map[string]any
		_ = json.Unmarshal(raw, &decoded)

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cart/submit":
			_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
		case "/payment/submit":
			mu.Lock()
			paymentHits++
			paymentBody = decoded
			mu.Unlock()
			// Return empty body (no paymentInfo) to test multi-shop local fallback!
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case "/coupon/select":
			mu.Lock()
			couponBody = decoded
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	s := seedAuthedStore(t, cartSrv.Client(), nil)
	s.endpoints.cartBaseURL = cartSrv.URL
	s.endpoints.checkoutAPIBaseURL = apiSrv.URL

	// 1. Selecting method:9 (supported by both shops) + coupon owned by shop 400232.
	res, err := s.Checkout(ctx, &shop.CheckoutOpts{
		PaymentMethodID: "method:9",
		CouponCode:      "SHOP2_OFF",
	})
	if err != nil {
		t.Fatalf("multi-shop Checkout() error: %v", err)
	}
	selPayments := paymentBody["selectedPaymentMethods"].(map[string]any)
	for _, sid := range []string{"400231", "400232"} {
		entry, ok := selPayments[sid].(map[string]any)
		if !ok || entry["paymentId"] != "9" {
			t.Errorf("selectedPaymentMethods[%s] = %#v, want paymentId=9", sid, selPayments[sid])
		}
	}
	if couponBody["shopId"] != "400232" || couponBody["couponCode"] != "SHOP2_OFF" {
		t.Errorf("/coupon/select body = %#v, want shopId=400232 couponCode=SHOP2_OFF", couponBody)
	}
	if res.PaymentMethod == nil || res.PaymentMethod.ID != "method:9" {
		t.Errorf("res.PaymentMethod = %+v, want method:9 via local fallback", res.PaymentMethod)
	}

	// 2. Selecting method:13 (unsupported by shop 400232) fails cleanly BEFORE hitting /payment/submit.
	paymentHitsBefore := paymentHits
	if _, err := s.Checkout(ctx, &shop.CheckoutOpts{PaymentMethodID: "method:13"}); !shop.IsNotFound(err) {
		t.Fatalf("unsupported method:13 err = %v, want ErrNotFound", err)
	}
	if _, err := s.Checkout(ctx, &shop.CheckoutOpts{PaymentMethodID: "card:cc-100"}); !shop.IsNotFound(err) {
		t.Fatalf("unsupported card:cc-100 on shop 400232 err = %v, want ErrNotFound", err)
	}
	if paymentHits != paymentHitsBefore {
		t.Errorf("/payment/submit should not have been called when a shop rejects the payment method; hits delta=%d", paymentHits-paymentHitsBefore)
	}

	// 3. Unknown coupon code falls back to primaryShopID (400231).
	if _, err := s.Checkout(ctx, &shop.CheckoutOpts{CouponCode: "UNKNOWN_CODE"}); err != nil {
		t.Fatalf("Checkout(unknown coupon fallback) error: %v", err)
	}
	if couponBody["shopId"] != "400231" {
		t.Errorf("fallback coupon shopId = %v, want primaryShopID 400231", couponBody["shopId"])
	}
}

func TestCheckoutCookiesFreshnessDeletionAndHostOnlyScoping(t *testing.T) {
	ctx := context.Background()

	t.Run("callback persists only Set-Cookie headers and ignores deletion cookies", func(t *testing.T) {
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Send ONLY Rq, jichiba-checkout-context, and deletion cookies for Ra & Rb.
			// Do NOT send Rz at all!
			w.Header().Add("Set-Cookie", "Rq=rq-only-1; Domain=.step.rakuten.co.jp; Path=/")
			w.Header().Add("Set-Cookie", "jichiba-checkout-context=ctx-only-1; Path=/")
			w.Header().Add("Set-Cookie", "Ra=deleted; Domain=.step.rakuten.co.jp; Path=/; Max-Age=0")
			w.Header().Add("Set-Cookie", "Rb=deleted; Domain=.step.rakuten.co.jp; Path=/; Expires=Thu, 01 Jan 1970 00:00:00 GMT")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok"))
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, apiSrv.Client(), nil)
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		if _, err := s.Login(ctx, map[string]string{"checkout_callback": apiSrv.URL + "/login?code=abc"}); err != nil {
			t.Fatalf("Login(checkout_callback) error: %v", err)
		}

		st, err := s.loadAuth()
		if err != nil {
			t.Fatalf("loadAuth: %v", err)
		}
		got := make(map[string]string)
		for _, c := range st.CheckoutCookies {
			got[c.Name] = c.Value
		}
		if got["Rq"] != "rq-only-1" || got["jichiba-checkout-context"] != "ctx-only-1" {
			t.Errorf("CheckoutCookies missing received cookies: %+v", st.CheckoutCookies)
		}
		for _, forbidden := range []string{"Rz", "Ra", "Rb"} {
			if _, present := got[forbidden]; present {
				t.Errorf("seeded/deleted auth cookie %q must NOT be persisted in CheckoutCookies: %+v", forbidden, st.CheckoutCookies)
			}
		}
	})

	t.Run("Ra and Rb freshness comparison vs RIAM rotation", func(t *testing.T) {
		s := seedAuthedStore(t, nil, nil)
		fixedNow := s.now()

		// Persist older Ra (exp +1h < RIAM +2h), session-only Rb (no expiry), and fresher Rz (+6h > RIAM +2h).
		st, _ := s.loadAuth()
		st.CheckoutCookies = []storedCookie{
			{Name: "Ra", Value: "ra-stale-stepup", Domain: ".step.rakuten.co.jp", Path: "/", Expires: fixedNow.Add(1 * time.Hour).Format(time.RFC3339)},
			{Name: "Rb", Value: "rb-session-stepup", Domain: ".step.rakuten.co.jp", Path: "/"},
			{Name: "Rz", Value: "rz-fresher-stepup", Domain: ".step.rakuten.co.jp", Path: "/", Expires: fixedNow.Add(6 * time.Hour).Format(time.RFC3339)},
		}
		if err := s.saveAuth(st); err != nil {
			t.Fatalf("saveAuth: %v", err)
		}

		cs, err := s.newCartSession("rz-val-1", "ra-val-1", "rb-val-1", true)
		if err != nil {
			t.Fatalf("newCartSession: %v", err)
		}
		cartU, _ := url.Parse(s.endpoints.cartBaseURL + "/cart/")
		hdr := cs.cookieHeaderForURL(cartU)

		if !strings.Contains(hdr, "Ra=ra-val-1") || strings.Contains(hdr, "ra-stale-stepup") {
			t.Errorf("expected fresher RIAM Ra to win over older step-up Ra: %q", hdr)
		}
		if !strings.Contains(hdr, "Rb=rb-val-1") || strings.Contains(hdr, "rb-session-stepup") {
			t.Errorf("expected RIAM Rb to win over session-only step-up Rb: %q", hdr)
		}
		if !strings.Contains(hdr, "Rz=rz-fresher-stepup") || strings.Contains(hdr, "rz-val-1") {
			t.Errorf("expected strictly fresher domain-scoped step-up Rz to replace base RIAM Rz: %q", hdr)
		}

		// Now simulate RIAM rotating Rz to +12h -> fresh RIAM Rz must beat +6h step-up Rz!
		st.RzCookie = "rz-riam-rotated"
		st.RzExpiry = fixedNow.Add(12 * time.Hour).Format(time.RFC3339)
		_ = s.saveAuth(st)

		cs2, err := s.newCartSession("rz-riam-rotated", "ra-val-1", "rb-val-1", true)
		if err != nil {
			t.Fatalf("newCartSession(rotated): %v", err)
		}
		hdr2 := cs2.cookieHeaderForURL(cartU)
		if !strings.Contains(hdr2, "Rz=rz-riam-rotated") || strings.Contains(hdr2, "rz-fresher-stepup") {
			t.Errorf("expected rotated RIAM Rz (+12h) to beat persisted step-up Rz (+6h): %q", hdr2)
		}
	})

	t.Run("host-only and single-host step-up cookies do not delete base .rakuten.co.jp cookies", func(t *testing.T) {
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hdr := make(http.Header)
				// Host-only Ra on ui-api.cart.step.rakuten.co.jp with fresher expiry (+6h).
				hdr.Add("Set-Cookie", "Ra=ra-hostonly-ui; Path=/; Max-Age=21600")
				// Domain-scoped Rb on .ui-api.cart.step.rakuten.co.jp (does NOT cover sp.cart.step.rakuten.co.jp!).
				hdr.Add("Set-Cookie", "Rb=rb-singlehost-ui; Domain=.ui-api.cart.step.rakuten.co.jp; Path=/; Max-Age=21600")
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     hdr,
					Body:       io.NopCloser(strings.NewReader("ok")),
				}, nil
			}),
		}

		s := seedAuthedStore(t, client, nil)
		// Keep default production endpoints: sp.cart.step.rakuten.co.jp and ui-api.cart.step.rakuten.co.jp.
		if _, err := s.Login(ctx, map[string]string{
			"checkout_callback": "https://ui-api.cart.step.rakuten.co.jp/login?code=stepup",
		}); err != nil {
			t.Fatalf("Login(checkout_callback) error: %v", err)
		}

		cs, err := s.newCartSession("rz-val-1", "ra-val-1", "rb-val-1", true)
		if err != nil {
			t.Fatalf("newCartSession: %v", err)
		}

		spURL, _ := url.Parse("https://sp.cart.step.rakuten.co.jp/cart/")
		uiURL, _ := url.Parse("https://ui-api.cart.step.rakuten.co.jp/cart/submit")

		spHdr := cs.cookieHeaderForURL(spURL)
		if !strings.Contains(spHdr, "Ra=ra-val-1") {
			t.Errorf("sp.cart.step.rakuten.co.jp lost base .rakuten.co.jp Ra due to host-only ui-api cookie: %q", spHdr)
		}
		if !strings.Contains(spHdr, "Rb=rb-val-1") {
			t.Errorf("sp.cart.step.rakuten.co.jp lost base .rakuten.co.jp Rb due to single-host ui-api cookie: %q", spHdr)
		}
		if strings.Contains(spHdr, "ra-hostonly-ui") || strings.Contains(spHdr, "rb-singlehost-ui") {
			t.Errorf("ui-api-scoped cookies leaked to sp.cart.step.rakuten.co.jp: %q", spHdr)
		}

		uiHdr := cs.cookieHeaderForURL(uiURL)
		if !strings.Contains(uiHdr, "Ra=ra-hostonly-ui") || !strings.Contains(uiHdr, "Rb=rb-singlehost-ui") {
			t.Errorf("ui-api.cart.step.rakuten.co.jp missing host/single-host step-up cookies: %q", uiHdr)
		}
	})
}

func TestLogoutPurgesCheckoutsAndAccountKeyBinding(t *testing.T) {
	ctx := context.Background()

	cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cart/":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 1), "csrf-c")))
		case "/order-confirmation":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-confirm")))
		}
	}))
	defer cartSrv.Close()

	var commitHits int
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cart/submit":
			_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
		case "/order/commit":
			commitHits++
			_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/complete"})
		}
	}))
	defer apiSrv.Close()

	s := seedAuthedStore(t, cartSrv.Client(), nil)
	s.endpoints.cartBaseURL = cartSrv.URL
	s.endpoints.checkoutAPIBaseURL = apiSrv.URL
	s.endpoints.authBaseURL = apiSrv.URL

	// Bind auth state to Account A.
	st, _ := s.loadAuth()
	st.IDTokenSub = "rakuten-user-A"
	_ = s.saveAuth(st)

	cr1, err := s.Checkout(ctx, nil)
	if err != nil {
		t.Fatalf("Checkout 1 error: %v", err)
	}
	cr2, err := s.Checkout(ctx, nil)
	if err != nil {
		t.Fatalf("Checkout 2 error: %v", err)
	}

	// Verify key-aliasing rejection (sanitizeKey(".rk_...") == "rk_...").
	if _, err := s.loadCheckout("." + cr1.CheckoutID); !shop.IsNotFound(err) {
		t.Errorf("loadCheckout(.%s) = %v, want ErrNotFound", cr1.CheckoutID, err)
	}
	if _, err := s.PlaceOrder(ctx, ".."+cr1.CheckoutID); !shop.IsNotFound(err) {
		t.Errorf("PlaceOrder(..%s) = %v, want ErrNotFound", cr1.CheckoutID, err)
	}

	// Verify AccountID binding: switching to Account B rejects Account A's checkout.
	st, _ = s.loadAuth()
	st.IDTokenSub = "rakuten-user-B"
	_ = s.saveAuth(st)

	if _, err := s.PlaceOrder(ctx, cr1.CheckoutID); !shop.IsAuthExpired(err) {
		t.Errorf("PlaceOrder(different account) = %v, want ErrAuthExpired", err)
	}
	if commitHits != 0 {
		t.Fatalf("expected 0 /order/commit hits on account mismatch, got %d", commitHits)
	}

	// Verify Logout purges ALL persisted nsCheckouts entries.
	keysBefore, err := config.ListStates(s.configDir, s.handle, nsCheckouts)
	if err != nil || len(keysBefore) != 2 {
		t.Fatalf("ListStates before Logout = %v (err=%v), want 2 entries", keysBefore, err)
	}

	if err := s.Logout(ctx); err != nil {
		t.Fatalf("Logout() error: %v", err)
	}

	keysAfter, err := config.ListStates(s.configDir, s.handle, nsCheckouts)
	if err != nil {
		t.Fatalf("ListStates after Logout error: %v", err)
	}
	if len(keysAfter) != 0 {
		t.Errorf("nsCheckouts not purged by Logout: remaining=%v", keysAfter)
	}
	if _, err := s.loadCheckout(cr1.CheckoutID); !shop.IsNotFound(err) {
		t.Errorf("cr1 still loadable after Logout: %v", err)
	}
	if _, err := s.loadCheckout(cr2.CheckoutID); !shop.IsNotFound(err) {
		t.Errorf("cr2 still loadable after Logout: %v", err)
	}
}

func TestPlaceOrderRedirectsAnd3DSPersistence(t *testing.T) {
	ctx := context.Background()

	var (
		mu              sync.Mutex
		commitRedirect  string
		rotateCSRF      string
		commitSetCookie string
	)

	cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cart/":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 1), "csrf-c")))
		case "/order-confirmation":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-initial")))
		}
	}))
	defer cartSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cart/submit":
			_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
		case "/order/commit":
			mu.Lock()
			redir := commitRedirect
			csrf := rotateCSRF
			ck := commitSetCookie
			mu.Unlock()
			if csrf != "" {
				w.Header().Set("x-csrf-token", csrf)
			}
			if ck != "" {
				w.Header().Add("Set-Cookie", ck)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"redirectUrl": redir,
			})
		}
	}))
	defer apiSrv.Close()

	s := seedAuthedStore(t, cartSrv.Client(), nil)
	s.endpoints.cartBaseURL = cartSrv.URL
	s.endpoints.checkoutAPIBaseURL = apiSrv.URL

	t.Run("auth redirect returns ErrAuthExpired with checkoutAuthUrl before 3DS check", func(t *testing.T) {
		cr, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout: %v", err)
		}

		const authURL = "https://login.account.rakuten.com/sso/authorize?prompt=login"
		mu.Lock()
		commitRedirect = authURL
		rotateCSRF = ""
		commitSetCookie = ""
		mu.Unlock()

		_, err = s.PlaceOrder(ctx, cr.CheckoutID)
		if !shop.IsAuthExpired(err) {
			t.Fatalf("PlaceOrder(auth redirect) = %v, want ErrAuthExpired", err)
		}
		se := err.(*shop.Error)
		if se.Details["checkoutAuthUrl"] != authURL {
			t.Errorf("Details[checkoutAuthUrl] = %v, want %q", se.Details["checkoutAuthUrl"], authURL)
		}
		if _, has3DS := se.Details["requires3DS"]; has3DS {
			t.Errorf("auth redirect must not set requires3DS: %+v", se.Details)
		}
	})

	t.Run("checkout /error redirect returns ErrStoreError without requires3DS", func(t *testing.T) {
		cr, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout: %v", err)
		}

		errURL := cartSrv.URL + "/error?code=E_STOCK"
		mu.Lock()
		commitRedirect = errURL
		rotateCSRF = ""
		commitSetCookie = ""
		mu.Unlock()

		_, err = s.PlaceOrder(ctx, cr.CheckoutID)
		se, ok := err.(*shop.Error)
		if !ok || se.Code != shop.ErrStoreError {
			t.Fatalf("PlaceOrder(/error redirect) = %v, want ErrStoreError", err)
		}
		if _, has3DS := se.Details["requires3DS"]; has3DS {
			t.Errorf("/error redirect must NOT set requires3DS: %+v", se.Details)
		}
		if se.Details["redirectUrl"] != errURL {
			t.Errorf("Details[redirectUrl] = %v, want %q", se.Details["redirectUrl"], errURL)
		}
	})

	t.Run("3DS2 redirect persists rotated CSRF token and cookies", func(t *testing.T) {
		cr, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout: %v", err)
		}

		const tdsURL = "https://acs.cardissuer.example/3ds2/challenge"
		mu.Lock()
		commitRedirect = tdsURL
		rotateCSRF = "csrf-rotated-by-3ds"
		commitSetCookie = "tds-state=tx-888; Path=/"
		mu.Unlock()

		_, err = s.PlaceOrder(ctx, cr.CheckoutID)
		se, ok := err.(*shop.Error)
		if !ok || se.Code != shop.ErrStoreError || se.Details["requires3DS"] != true {
			t.Fatalf("PlaceOrder(3DS2) = %v, want ErrStoreError with requires3DS=true", err)
		}

		saved, err := s.loadCheckout(cr.CheckoutID)
		if err != nil {
			t.Fatalf("loadCheckout: %v", err)
		}
		if saved.CSRFToken != "csrf-rotated-by-3ds" {
			t.Errorf("saved.CSRFToken = %q, want csrf-rotated-by-3ds", saved.CSRFToken)
		}
		foundCookie := false
		for _, c := range saved.Cookies {
			if c.Name == "tds-state" && c.Value == "tx-888" {
				foundCookie = true
			}
		}
		if !foundCookie {
			t.Errorf("rotated 3DS cookie missing from persisted checkout state: %+v", saved.Cookies)
		}
	})
}

func TestMultiStepWizardStateMergeAndLocalFallbacks(t *testing.T) {
	ctx := context.Background()

	var (
		mu    sync.Mutex
		paths []string
	)

	cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/cart/":
			_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 2), "csrf-0")))
		case "/shipping-address":
			// Step 2: shipping addresses + top-level requiredUserToDecide + shipping options + payment categories.
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser":         map[string]any{"isLoggedIn": true},
				"requiredUserToDecide": []string{"paymentSelection"},
				"shippingInfo": map[string]any{
					"shippingAddressesDisplayOrder": []string{"addr-home", "addr-work"},
					"shippingAddresses": map[string]any{
						"addr-home": map[string]any{"lastName": "Yamada", "firstName": "Taro", "prefectureId": "13", "city": "Shibuya", "street": "1-1", "defaultAddress": true, "selected": true},
						"addr-work": map[string]any{"lastName": "Yamada", "firstName": "Taro", "prefectureId": "27", "city": "Osaka", "street": "2-2", "defaultAddress": false, "selected": false},
					},
				},
				"shopShippingMethods": map[string]any{
					"400231": map[string]any{
						"shippingMethodDetails": []map[string]any{
							{"methodId": 1, "carrierId": 1, "methodDisplayName": "Standard", "fee": 550},
							{"methodId": 2, "carrierId": 5, "methodDisplayName": "Mail Bin", "fee": 0},
						},
						"selectedShippingMethod": map[string]any{"methodId": 1, "carrierId": 1},
					},
				},
			}, "csrf-step2")))
		case "/payment":
			// Step 3: OMITS shippingInfo & shopShippingMethods completely!
			// Includes paymentCategories & payments, no selectedPaymentMethod yet.
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser": map[string]any{"isLoggedIn": true},
				"paymentInfo": map[string]any{
					"shopPayments": map[string]any{
						"400231": map[string]any{
							"payments": map[string]any{
								"1":  map[string]any{"paymentName": "クレジットカード"},
								"9":  map[string]any{"paymentName": "銀行振込"},
								"13": map[string]any{"paymentName": "セブンイレブン"},
							},
							"paymentCategories": []map[string]any{
								{"categoryId": "1", "categoryName": "クレジットカード", "paymentIds": []string{"1"}},
								{"categoryId": "8", "categoryName": "銀行振込", "paymentIds": []string{"9"}},
								{"categoryId": "12", "categoryName": "コンビニ", "paymentIds": []string{"13"}},
							},
						},
					},
				},
			}, "csrf-step3")))
		case "/shipping-method":
			// Step 4: OMITS shippingInfo and paymentInfo!
			// Sends partial shopShippingMethods with empty details & nil selectedShippingMethod (must preserve prior!).
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser": map[string]any{"isLoggedIn": true},
				"uiControl": map[string]any{
					"requiredUserToDecide": []string{"deliveryDate"},
				},
				"shopShippingMethods": map[string]any{
					"400231": map[string]any{},
				},
			}, "csrf-step4")))
		case "/order-confirmation":
			// Final page: omits shippingInfo & shopShippingMethods; sends partial paymentInfo without
			// selectedPaymentMethod or paymentCategories (mergeStep1State must preserve both!).
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser": map[string]any{"isLoggedIn": true},
				"paymentInfo": map[string]any{
					"shopPayments": map[string]any{
						"400231": map[string]any{},
					},
				},
				"shopItemSubtotals": map[string]any{
					"SUM": map[string]any{"itemTotalPrice": 3960, "shippingFee": 0, "paymentAmount": 3960},
				},
			}, "csrf-confirm")))
		default:
			http.NotFound(w, r)
		}
	}))
	defer cartSrv.Close()

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/cart/submit":
			_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/shipping-address"})
		case "/shipping-address/submit":
			_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/payment"})
		case "/payment/submit":
			_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/shipping-method"})
		case "/shipping-method/submit":
			_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
		case "/coupon/select":
			_ = json.NewEncoder(w).Encode(map[string]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer apiSrv.Close()

	s := seedAuthedStore(t, cartSrv.Client(), nil)
	s.endpoints.cartBaseURL = cartSrv.URL
	s.endpoints.checkoutAPIBaseURL = apiSrv.URL

	res, err := s.Checkout(ctx, &shop.CheckoutOpts{
		AddressID:       "addr-work",
		PaymentMethodID: "method:9",
		ShippingOption:  "2:5",
		CouponCode:      "WIZARD10",
	})
	if err != nil {
		t.Fatalf("multi-step wizard Checkout() error: %v", err)
	}

	// Verify wizard call order: Address -> Payment -> ShippingMethod -> Coupon.
	wantPaths := []string{
		"/cart/submit",
		"/shipping-address/submit",
		"/payment/submit",
		"/shipping-method/submit",
		"/coupon/select",
	}
	if len(paths) != len(wantPaths) {
		t.Fatalf("paths = %v, want %v", paths, wantPaths)
	}
	for i := range wantPaths {
		if paths[i] != wantPaths[i] {
			t.Errorf("paths[%d] = %q, want %q (all=%v)", i, paths[i], wantPaths[i], paths)
		}
	}

	// Local fallback MUST have updated address, payment, and shipping method even
	// though each mutation returned a navigatePath whose target page omitted the prior slice!
	if res.ShippingAddress == nil || res.ShippingAddress.ID != "addr-work" {
		t.Errorf("ShippingAddress = %+v, want addr-work", res.ShippingAddress)
	}
	if res.PaymentMethod == nil || res.PaymentMethod.ID != "method:9" || res.PaymentMethod.Label != "銀行振込" {
		t.Errorf("PaymentMethod = %+v, want method:9 (preserved across empty paymentInfo merge)", res.PaymentMethod)
	}
	if len(res.ShippingOptions) != 2 {
		t.Errorf("len(ShippingOptions) = %d, want 2 (preserved across empty shopShippingMethods merge)", len(res.ShippingOptions))
	}
	if res.SelectedShipping == nil || res.SelectedShipping.ID != "2:5" {
		t.Errorf("SelectedShipping = %+v, want 2:5", res.SelectedShipping)
	}

	// Warnings must combine BOTH top-level requiredUserToDecide and uiControl.requiredUserToDecide!
	wantWarn := map[string]bool{
		"action required: paymentSelection": false,
		"action required: deliveryDate":     false,
	}
	for _, w := range res.Warnings {
		if _, ok := wantWarn[w]; ok {
			wantWarn[w] = true
		}
	}
	for msg, found := range wantWarn {
		if !found {
			t.Errorf("missing expected warning %q in %v", msg, res.Warnings)
		}
	}
}

func TestFreeShippingZeroPreserved(t *testing.T) {
	ctx := context.Background()

	runCase := func(t *testing.T, subtotals map[string]any, wantShipping int64) {
		t.Helper()
		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(2500, 2), "csrf-0")))
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			st := sampleStep1Payload()
			st["shopItemSubtotals"] = subtotals
			// Selected shipping option carries a nominal fee of 550 JPY.
			st["shopShippingMethods"].(map[string]any)["400231"].(map[string]any)["selectedShippingMethod"] = map[string]any{"methodId": 1, "carrierId": 1}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(st)
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		res, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout: %v", err)
		}
		if res.Shipping != jpyMoney(wantShipping) {
			t.Errorf("Shipping = %+v, want %d JPY", res.Shipping, wantShipping)
		}
	}

	t.Run("explicit SUM shippingFee=0 is NOT overwritten by selectedShipping fee", func(t *testing.T) {
		runCase(t, map[string]any{
			"SUM": map[string]any{
				"itemTotalPrice":  5000,
				"shippingFee":     0,
				"shippingFeeType": "free",
				"paymentAmount":   5000,
			},
		}, 0)
	})

	t.Run("absent ShopItemSubtotals still falls back to selectedShipping fee", func(t *testing.T) {
		runCase(t, nil, 550)
	})
}

func TestPlaceOrderConcurrencyAndFreshRIAMCookies(t *testing.T) {
	ctx := context.Background()

	t.Run("concurrent PlaceOrder calls serialize and never double-commit", func(t *testing.T) {
		var commitHits atomic.Int32

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/cart/":
				_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 1), "csrf-c")))
			case "/order-confirmation":
				_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-confirm")))
			}
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/cart/submit":
				_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
			case "/order/commit":
				commitHits.Add(1)
				time.Sleep(60 * time.Millisecond)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"navigatePath": "/complete",
					"orderInfoList": []map[string]any{
						{"shopId": "400231", "orderNumber": "400231-20261224-000999"},
					},
				})
			}
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cr, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout: %v", err)
		}

		var (
			wg        sync.WaitGroup
			mu        sync.Mutex
			successes int
			notFounds int
		)
		for i := 0; i < 3; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				order, placeErr := s.PlaceOrder(ctx, cr.CheckoutID)
				mu.Lock()
				defer mu.Unlock()
				if placeErr == nil && order != nil {
					successes++
				} else if shop.IsNotFound(placeErr) {
					notFounds++
				} else {
					t.Errorf("unexpected PlaceOrder error: %v", placeErr)
				}
			}()
		}
		wg.Wait()

		if got := commitHits.Load(); got != 1 {
			t.Errorf("/order/commit called %d times, want exactly 1", got)
		}
		if successes != 1 || notFounds != 2 {
			t.Errorf("successes=%d notFounds=%d, want 1 and 2", successes, notFounds)
		}
	})

	t.Run("PlaceOrder overlays fresh RIAM cookies without clobbering checkout-specific or fresher step-up cookies", func(t *testing.T) {
		var (
			mu           sync.Mutex
			commitCookie string
		)

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/cart/":
				_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 1), "csrf-c")))
			case "/order-confirmation":
				http.SetCookie(w, &http.Cookie{Name: "jichiba-checkout-context", Value: "ctx-keep-1", Path: "/"})
				http.SetCookie(w, &http.Cookie{Name: "Rq", Value: "rq-keep-1", Path: "/"})
				http.SetCookie(w, &http.Cookie{Name: "Rp", Value: "rp-keep-1", Path: "/"})
				// Step-up Rb with +10h expiry (strictly fresher than RIAM's +2h expiry).
				http.SetCookie(w, &http.Cookie{Name: "Rb", Value: "rb-stepup-fresher", Domain: ".step.rakuten.co.jp", Path: "/", MaxAge: 10 * 3600})
				_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-confirm")))
			}
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/cart/submit":
				_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
			case "/order/commit":
				mu.Lock()
				commitCookie = r.Header.Get("Cookie")
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"navigatePath": "/complete",
					"orderInfoList": []map[string]any{
						{"shopId": "400231", "orderNumber": "400231-20261224-000555"},
					},
				})
			}
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cr, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout: %v", err)
		}

		// Simulate RIAM rotating Rz and Ra after Checkout was previewed.
		st, _ := s.loadAuth()
		st.RzCookie = "rz-fresh-after-checkout"
		st.RzExpiry = s.now().Add(12 * time.Hour).Format(time.RFC3339)
		st.RaCookie = "ra-fresh-after-checkout"
		st.RaExpiry = s.now().Add(12 * time.Hour).Format(time.RFC3339)
		_ = s.saveAuth(st)

		if _, err := s.PlaceOrder(ctx, cr.CheckoutID); err != nil {
			t.Fatalf("PlaceOrder: %v", err)
		}

		for _, want := range []string{
			"Rz=rz-fresh-after-checkout",
			"Ra=ra-fresh-after-checkout",
			"Rb=rb-stepup-fresher",
			"jichiba-checkout-context=ctx-keep-1",
			"Rq=rq-keep-1",
			"Rp=rp-keep-1",
		} {
			if !strings.Contains(commitCookie, want) {
				t.Errorf("/order/commit Cookie missing %q: %q", want, commitCookie)
			}
		}
		if strings.Contains(commitCookie, "rz-val-1") || strings.Contains(commitCookie, "ra-val-1") || strings.Contains(commitCookie, "rb-val-1") {
			t.Errorf("/order/commit Cookie leaked stale RIAM cookies: %q", commitCookie)
		}
	})
}

func TestCheckoutURLAndCompletePathHardening(t *testing.T) {
	ctx := context.Background()

	t.Run("resolveCheckoutNavigationURL rejects non-HTTP schemes and foreign hosts", func(t *testing.T) {
		s := seedAuthedStore(t, nil, nil)
		cs, _ := s.newCartSession("rz", "ra", "rb", false)

		for _, bad := range []string{
			"",
			"javascript:alert(1)",
			"ftp://sp.cart.step.rakuten.co.jp/order-confirmation",
			"data:text/html,<h1>pwn</h1>",
			"//evil.example.com/order-confirmation",
			"https://evil.example.com/order-confirmation",
		} {
			if got, err := s.resolveCheckoutNavigationURL(cs, bad); err == nil {
				t.Errorf("resolveCheckoutNavigationURL(%q) = %q, want error", bad, got)
			}
		}

		got, err := s.resolveCheckoutNavigationURL(cs, "/order-confirmation?step=1")
		if err != nil {
			t.Fatalf("resolveCheckoutNavigationURL(valid relative) error: %v", err)
		}
		if got != "https://sp.cart.step.rakuten.co.jp/order-confirmation?step=1" {
			t.Errorf("got = %q, want full cart URL", got)
		}
	})

	t.Run("isCompletePath matches exact /complete only and rejects /3ds/complete", func(t *testing.T) {
		for _, okPath := range []string{"/complete", "/complete/", "/COMPLETE?order=1", "/complete#done"} {
			if !isCompletePath(okPath) {
				t.Errorf("isCompletePath(%q) = false, want true", okPath)
			}
		}
		for _, badPath := range []string{"/3ds/complete", "/auth/complete", "/complete/step", "/order-confirmation", ""} {
			if isCompletePath(badPath) {
				t.Errorf("isCompletePath(%q) = true, want false", badPath)
			}
		}

		// End-to-end: /order/commit returning redirectUrl=/3ds/complete must NOT be treated as complete.
		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/cart/":
				_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 1), "csrf-c")))
			case "/order-confirmation":
				_, _ = w.Write([]byte(renderCartHTML(t, sampleStep1Payload(), "csrf-confirm")))
			}
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/cart/submit":
				_ = json.NewEncoder(w).Encode(map[string]any{"navigatePath": "/order-confirmation"})
			case "/order/commit":
				_ = json.NewEncoder(w).Encode(map[string]any{"redirectUrl": cartSrv.URL + "/3ds/complete"})
			}
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cr, err := s.Checkout(ctx, nil)
		if err != nil {
			t.Fatalf("Checkout: %v", err)
		}
		_, err = s.PlaceOrder(ctx, cr.CheckoutID)
		se, ok := err.(*shop.Error)
		if !ok || se.Code != shop.ErrStoreError || se.Details["requires3DS"] != true {
			t.Fatalf("PlaceOrder(/3ds/complete) = %v, want ErrStoreError with requires3DS=true", err)
		}
	})

	t.Run("cartEntryIdentity extracts variantId from Product.ID even when shopId and itemId are in Attributes", func(t *testing.T) {
		e1 := shop.CartEntry{
			Product: shop.Product{
				ID:    "400231:10000209@sku-red",
				Price: &shop.Money{Amount: 1000, Currency: "JPY"},
				Attributes: map[string]any{
					"shopId": "400231",
					"itemId": "10000209",
				},
			},
			Quantity: 1,
		}
		e2 := e1
		e2.Product.ID = "400231:10000209@sku-blue"

		s1, i1, v1 := cartEntryIdentity(e1)
		if s1 != "400231" || i1 != "10000209" || v1 != "sku-red" {
			t.Errorf("cartEntryIdentity(e1) = (%q, %q, %q), want (400231, 10000209, sku-red)", s1, i1, v1)
		}
		if computeCartHash([]shop.CartEntry{e1}) == computeCartHash([]shop.CartEntry{e2}) {
			t.Error("changing variant in Product.ID must change computeCartHash")
		}
	})
}

func TestLiveStep1PaymentCategoriesPointsAndNestedMessages(t *testing.T) {
	ctx := context.Background()

	cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(renderCartHTML(t, sampleActiveCartPayload(1980, 1), "csrf-c")))
	}))
	defer cartSrv.Close()

	liveStep1 := map[string]any{
		"checkoutUser": map[string]any{"isLoggedIn": true},
		"shopItemSubtotals": map[string]any{
			"SUM": map[string]any{"itemTotalPrice": 1980, "shippingFee": 0, "paymentAmount": 1980},
		},
		"paymentInfo": map[string]any{
			"shopPayments": map[string]any{
				"400231": map[string]any{
					// Live Rakuten Step 1 sends paymentCategories instead of paymentDisplayOrder!
					"paymentCategories": []map[string]any{
						{"categoryId": "1", "categoryName": "クレジットカード", "paymentIds": []string{"1"}},
						{"categoryId": "12", "categoryName": "コンビニ", "paymentIds": []string{"14", "13"}},
						{"categoryId": "8", "categoryName": "銀行振込", "paymentIds": []string{"9"}},
					},
					"payments": map[string]any{
						"1":  map[string]any{"paymentName": "クレジットカード"},
						"9":  map[string]any{"paymentName": "銀行振込"},
						"13": map[string]any{"paymentName": "セブンイレブン"},
						"14": map[string]any{"paymentName": "ローソン、郵便局ATM等"},
					},
				},
			},
		},
		"pointsUsage": map[string]any{
			"availablePoints":  1500,
			"usePointsAndCash": "500",
		},
		"checkoutMessages": map[string]any{
			"priorityHeaderMessages": []map[string]any{
				{"message": "Priority header notice", "type": "WARN", "code": "W1"},
			},
			"itemMessagesForChangeDetection": map[string]any{
				"400231": map[string]any{
					"OL-1": []map[string]any{
						{"text": "Item price changed since cart"},
					},
				},
			},
			"featureMessages": map[string]any{
				"delivery": map[string]any{
					"topMessages":  []string{"Delivery top note"},
					"cardMessages": []any{},
					"cardShopMessages": map[string]any{
						"400231": []map[string]any{
							{"description": "Shop card shipping note"},
						},
					},
				},
			},
		},
	}

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(liveStep1)
	}))
	defer apiSrv.Close()

	s := seedAuthedStore(t, cartSrv.Client(), nil)
	s.endpoints.cartBaseURL = cartSrv.URL
	s.endpoints.checkoutAPIBaseURL = apiSrv.URL

	// 1. Verify paymentCategories ordering (14, 13, 9; credit card 1 excluded from non-card list).
	pms, err := s.PaymentMethods(ctx)
	if err != nil {
		t.Fatalf("PaymentMethods: %v", err)
	}
	wantIDs := []string{"method:14", "method:13", "method:9"}
	if len(pms) != len(wantIDs) {
		t.Fatalf("PaymentMethods = %+v, want %v", pms, wantIDs)
	}
	for i, want := range wantIDs {
		if pms[i].ID != want {
			t.Errorf("pms[%d].ID = %q, want %q (all=%+v)", i, pms[i].ID, want, pms)
		}
	}

	// 2. Verify nested checkoutMessages extraction and metadata suppression.
	cr, err := s.Checkout(ctx, nil)
	if err != nil {
		t.Fatalf("Checkout: %v", err)
	}
	wantWarnings := map[string]bool{
		"Priority header notice":        false,
		"Item price changed since cart": false,
		"Delivery top note":             false,
		"Shop card shipping note":       false,
	}
	for _, w := range cr.Warnings {
		if w == "WARN" || w == "W1" {
			t.Errorf("metadata leaked into warnings: %v", cr.Warnings)
		}
		if _, ok := wantWarnings[w]; ok {
			wantWarnings[w] = true
		}
	}
	for msg, found := range wantWarnings {
		if !found {
			t.Errorf("missing expected nested warning %q in %v", msg, cr.Warnings)
		}
	}

	// 3. Verify step1PointsUsage.UsePointsAndCash unmarshals both number and string.
	var puNum, puStr step1PointsUsage
	if err := json.Unmarshal([]byte(`{"usePointsAndCash": 750}`), &puNum); err != nil || int64(puNum.UsePointsAndCash) != 750 {
		t.Errorf("UsePointsAndCash number = %d (err=%v), want 750", puNum.UsePointsAndCash, err)
	}
	if err := json.Unmarshal([]byte(`{"usePointsAndCash": "1250"}`), &puStr); err != nil || int64(puStr.UsePointsAndCash) != 1250 {
		t.Errorf("UsePointsAndCash string = %d (err=%v), want 1250", puStr.UsePointsAndCash, err)
	}

	// 4. Verify step1Messages handles flat string, flat array, empty nested object cleanly.
	var mStr, mArr, mEmpty step1Messages
	if err := json.Unmarshal([]byte(`"Single msg"`), &mStr); err != nil || len(mStr) != 1 || mStr[0] != "Single msg" {
		t.Errorf("step1Messages(string) = %v (err=%v)", mStr, err)
	}
	if err := json.Unmarshal([]byte(`["A", {"message":"B","code":"X"}, ""]`), &mArr); err != nil || len(mArr) != 2 || mArr[0] != "A" || mArr[1] != "B" {
		t.Errorf("step1Messages(array) = %v (err=%v)", mArr, err)
	}
	if err := json.Unmarshal([]byte(`{"priorityHeaderMessages":[],"itemMessagesForChangeDetection":{},"featureMessages":{"a":{"topMessages":[]}}}`), &mEmpty); err != nil || len(mEmpty) != 0 {
		t.Errorf("step1Messages(empty nested) = %v (err=%v), want empty", mEmpty, err)
	}
}
