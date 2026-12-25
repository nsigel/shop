package rakuten

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

	if calls[2].method != http.MethodPost || calls[2].path != "/shipping-method/submit" || calls[2].csrf != "csrf-2" {
		t.Errorf("call[2] = %+v, want POST /shipping-method/submit with csrf-2", calls[2])
	}
	smMap := calls[2].body["selectedShippingMethods"].(map[string]any)["400231"].(map[string]any)
	if smMap["methodId"] != float64(2) || smMap["carrierId"] != float64(5) {
		t.Errorf("unexpected shipping method payload: %+v", smMap)
	}

	if calls[3].method != http.MethodPut || calls[3].path != "/payment/submit" || calls[3].csrf != "csrf-3" {
		t.Errorf("call[3] = %+v, want PUT /payment/submit with csrf-3", calls[3])
	}
	pmCard := calls[3].body["selectedPaymentMethods"].(map[string]any)["400231"].(map[string]any)
	if pmCard["paymentId"] != "1" || pmCard["creditCardId"] != "cc-200" || pmCard["installmentId"] != "1" {
		t.Errorf("unexpected card payment payload: %+v", pmCard)
	}

	// After /payment/submit returned navigatePath="/order-confirmation", CSRF rotated to csrf-final-confirm!
	if calls[4].method != http.MethodPost || calls[4].path != "/coupon/select" || calls[4].csrf != "csrf-final-confirm" {
		t.Errorf("call[4] = %+v, want POST /coupon/select with csrf-final-confirm", calls[4])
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
	pmBank := calls[2].body["selectedPaymentMethods"].(map[string]any)["400231"].(map[string]any)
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
			// Issue step-up cookies overriding Ra/Rb and adding Rq + jichiba-checkout-context.
			http.SetCookie(w, &http.Cookie{Name: "Ra", Value: "ra-stepup-fresh", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "Rb", Value: "rb-stepup-fresh", Path: "/"})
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
