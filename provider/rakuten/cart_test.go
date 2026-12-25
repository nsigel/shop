package rakuten

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/saucesteals/shop"
)

func seedAuthedStore(t *testing.T, client *http.Client, extraCheckoutCookies []storedCookie) *Store {
	t.Helper()

	seed, _, err := generateKeyPair()
	if err != nil {
		t.Fatalf("generateKeyPair: %v", err)
	}

	s, err := New(t.TempDir(), client)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	fixedNow := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return fixedNow }

	exp := fixedNow.Add(2 * time.Hour).Format(time.RFC3339)
	st := &authState{
		State:             stateAuthenticated,
		KeySeed:           base64.RawURLEncoding.EncodeToString(seed),
		RefreshToken:      "rt-initial",
		AccessToken:       "at-valid-1",
		AccessTokenExpiry: exp,
		RzCookie:          "rz-val-1",
		RzExpiry:          exp,
		RaCookie:          "ra-val-1",
		RaExpiry:          exp,
		RbCookie:          "rb-val-1",
		RbExpiry:          exp,
		CheckoutCookies:   extraCheckoutCookies,
		AuthenticatedAt:   fixedNow.Format(time.RFC3339),
	}
	if err := s.saveAuth(st); err != nil {
		t.Fatalf("saveAuth: %v", err)
	}

	return s
}

func renderCartHTML(t *testing.T, state any, csrfToken string) string {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal cart state: %v", err)
	}
	var tokenScript string
	if csrfToken != "" {
		tokJSON, _ := json.Marshal(csrfToken)
		tokenScript = fmt.Sprintf("<script>window.__CHECKOUT_TOKEN__ = %s;</script>\n", string(tokJSON))
	}
	return fmt.Sprintf(`<!doctype html><html><head><title>Cart</title></head><body>
%s<script>window.__INITIAL_STATE__ = %s;</script>
</body></html>`, tokenScript, string(raw))
}

func TestExtractJSObjectLiteral(t *testing.T) {
	t.Run("nested braces, escaped quotes, braces in strings, Japanese UTF-8", func(t *testing.T) {
		payload := `{"checkoutUser":{"isLoggedIn":true},"shops":{"400231":{"shopName":"抹茶\"特選\" {限定} \\ ストア"}},"nested":{"arr":[1,{"k":"a } \" \\\" b { c \\"}]}}`
		html := `<html><script>/* window.__INITIAL_STATE__ note */
var other = 1;
window.__INITIAL_STATE__ = ` + payload + `;
window.__CHECKOUT_TOKEN__ = "csrf-tok-\"123\"";
</script></html>`

		got, err := extractJSObjectLiteral(html, initialStateVarName)
		if err != nil {
			t.Fatalf("extractJSObjectLiteral() error: %v", err)
		}
		if string(got) != payload {
			t.Fatalf("extractJSObjectLiteral() =\n%s\nwant:\n%s", string(got), payload)
		}

		var parsed map[string]any
		if err := json.Unmarshal(got, &parsed); err != nil {
			t.Fatalf("extracted JSON is invalid: %v", err)
		}

		tok, ok := extractJSStringLiteral(html, checkoutTokenVarName)
		if !ok {
			t.Fatal("extractJSStringLiteral() returned ok=false, want true")
		}
		if tok != `csrf-tok-"123"` {
			t.Fatalf("extractJSStringLiteral() = %q, want %q", tok, `csrf-tok-"123"`)
		}
	})

	t.Run("single-quoted checkout token", func(t *testing.T) {
		html := `<script>window.__CHECKOUT_TOKEN__='single-tok-99';</script>`
		tok, ok := extractJSStringLiteral(html, checkoutTokenVarName)
		if !ok || tok != "single-tok-99" {
			t.Fatalf("got (%q, %v), want (%q, true)", tok, ok, "single-tok-99")
		}
	})

	t.Run("missing variable", func(t *testing.T) {
		if _, err := extractJSObjectLiteral(`<html><body>no state here</body></html>`, initialStateVarName); err == nil {
			t.Fatal("expected error for missing variable, got nil")
		}
		if tok, ok := extractJSStringLiteral(`<html></html>`, checkoutTokenVarName); ok || tok != "" {
			t.Fatalf("expected missing string literal, got (%q, %v)", tok, ok)
		}
	})

	t.Run("unterminated object", func(t *testing.T) {
		if _, err := extractJSObjectLiteral(`<script>window.__INITIAL_STATE__ = {"a":{"b":1};</script>`, initialStateVarName); err == nil {
			t.Fatal("expected error for unterminated JSON object, got nil")
		}
	})
}

func TestCartAdd(t *testing.T) {
	ctx := context.Background()

	t.Run("explicit variantId sends exact wire envelope and returns Cart.View", func(t *testing.T) {
		var (
			mu             sync.Mutex
			guestCalls     int
			authedCalls    int
			capturedReqRaw []byte
			capturedAuth   string
		)

		guestSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			guestCalls++
			mu.Unlock()
			http.Error(w, "unexpected guest call", http.StatusInternalServerError)
		}))
		defer guestSrv.Close()

		authedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			authedCalls++
			capturedAuth = r.Header.Get("Authorization")
			mu.Unlock()

			if r.URL.Path != "/mobile-bff/direct/basketwrapper/add/v2" {
				t.Errorf("unexpected authed BFF path: %s", r.URL.Path)
			}

			var raw map[string]any
			if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
				t.Errorf("decode add request: %v", err)
			}
			b, _ := json.Marshal(raw)
			mu.Lock()
			capturedReqRaw = b
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"basketWrapperInfo": {
						"data": {
							"actionResults": [
								{"service":"addItem","response":{"resultCode":"0","manageId":"m-1","resultMessage":"処理は正常終了しました"}},
								{"service":"createCartSessionKey","response":{"resultCode":"0","sessionKey":"sk-1","resultMessage":"ok"}}
							]
						}
					}
				}
			}`))
		}))
		defer authedSrv.Close()

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser":     map[string]any{"isLoggedIn": true},
				"shopDisplayOrder": map[string]any{"cart": []string{"400231"}},
				"shops": map[string]any{
					"400231": map[string]any{"shopId": 400231, "shopName": "Matcha Shop", "shopUrl": "https://www.rakuten.co.jp/matcha/"},
				},
				"shopItems": map[string]any{
					"400231": map[string]any{
						"itemDisplayOrder": []string{"OL-1"},
						"items": map[string]any{
							"OL-1": map[string]any{
								"orderLineId": "OL-1",
								"itemId":      10000209,
								"itemName":    "宇治抹茶",
								"itemUrl":     "https://item.rakuten.co.jp/matcha/uji/?variantId=20478",
								"imageUrl":    "https://tshop.r10s.jp/matcha/uji.jpg",
								"price":       1980,
								"quantity":    2,
							},
						},
					},
				},
				"shopItemSubtotals": map[string]any{
					"SUM": map[string]any{"itemTotalPrice": 3960},
				},
			}, "tok-1")))
		}))
		defer cartSrv.Close()

		s := seedAuthedStore(t, authedSrv.Client(), nil)
		s.endpoints.guestBFFBaseURL = guestSrv.URL + "/mobile-bff/"
		s.endpoints.authedBFFBaseURL = authedSrv.URL + "/mobile-bff/"
		s.endpoints.cartBaseURL = cartSrv.URL

		contents, err := s.Cart().Add(ctx, "400231:10000209@20478", 2, nil)
		if err != nil {
			t.Fatalf("Cart.Add() error: %v", err)
		}

		if guestCalls != 0 {
			t.Fatalf("expected 0 guest itemscreen calls for explicit variantId, got %d", guestCalls)
		}
		if authedCalls != 1 {
			t.Fatalf("expected 1 authed BFF call, got %d", authedCalls)
		}
		if capturedAuth != "Bearer at-valid-1" {
			t.Fatalf("Authorization = %q, want Bearer at-valid-1", capturedAuth)
		}

		var env struct {
			Common struct {
				Params map[string]any `json:"params"`
			} `json:"common"`
			Features struct {
				BasketWrapperInfo struct {
					Params struct {
						ClientCode     int    `json:"clientCode"`
						CartSessionKey string `json:"cartSessionKey"`
						Actions        []struct {
							Service string         `json:"service"`
							Request map[string]any `json:"request"`
						} `json:"actions"`
					} `json:"params"`
				} `json:"basketWrapperInfo"`
			} `json:"features"`
		}
		if err := json.Unmarshal(capturedReqRaw, &env); err != nil {
			t.Fatalf("unmarshal captured request: %v", err)
		}
		if env.Common.Params == nil {
			t.Fatal("common.params must be present as {}")
		}
		p := env.Features.BasketWrapperInfo.Params
		if p.ClientCode != 105 || p.CartSessionKey != "" || len(p.Actions) != 2 {
			t.Fatalf("unexpected basketWrapperInfo params: %+v", p)
		}
		if p.Actions[0].Service != "addItem" || p.Actions[1].Service != "createCartSessionKey" {
			t.Fatalf("unexpected actions: %+v", p.Actions)
		}
		req := p.Actions[0].Request
		if req["shopId"] != float64(400231) || req["itemId"] != float64(10000209) ||
			req["variantId"] != "20478" || req["units"] != float64(2) ||
			req["socialGift"] != false || req["inventoryId"] != float64(0) {
			t.Fatalf("unexpected addItem request: %+v", req)
		}
		if _, hasChoice := req["choiceList"]; !hasChoice {
			t.Fatal("missing choiceList in addItem request")
		}
		if _, hasInfo := req["infoMap"]; !hasInfo {
			t.Fatal("missing infoMap in addItem request")
		}

		if len(contents.Items) != 1 || contents.Items[0].Product.ID != "400231:10000209@20478" || contents.Items[0].Quantity != 2 {
			t.Fatalf("unexpected cart contents: %+v", contents)
		}
		if contents.Subtotal != jpyMoney(3960) {
			t.Fatalf("Subtotal = %+v, want 3960 JPY", contents.Subtotal)
		}
	})

	t.Run("auto-resolves first available variant via itemscreen/get/v16", func(t *testing.T) {
		var sentVariantID string

		guestSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mobile-bff/itemscreen/get/v16" {
				t.Errorf("unexpected guest path: %s", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"itemInfo": {
						"data": {
							"title": "Sneakers",
							"availability": 1,
							"inventoryType": 2,
							"variants": [
								{"skuId": "sku-oos", "quantity": 0, "backOrderFlag": false},
								{"skuId": "sku-avail", "quantity": 5, "backOrderFlag": false}
							]
						}
					}
				}
			}`))
		}))
		defer guestSrv.Close()

		authedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Features struct {
					BasketWrapperInfo struct {
						Params struct {
							Actions []struct {
								Request struct {
									VariantID string `json:"variantId"`
								} `json:"request"`
							} `json:"actions"`
						} `json:"params"`
					} `json:"basketWrapperInfo"`
				} `json:"features"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			sentVariantID = body.Features.BasketWrapperInfo.Params.Actions[0].Request.VariantID

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"SUCCESS","body":{"basketWrapperInfo":{"data":{"actionResults":[{"service":"addItem","response":{"resultCode":"0"}}]}}}}`))
		}))
		defer authedSrv.Close()

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser": map[string]any{"isLoggedIn": true},
			}, "")))
		}))
		defer cartSrv.Close()

		s := seedAuthedStore(t, authedSrv.Client(), nil)
		s.endpoints.guestBFFBaseURL = guestSrv.URL + "/mobile-bff/"
		s.endpoints.authedBFFBaseURL = authedSrv.URL + "/mobile-bff/"
		s.endpoints.cartBaseURL = cartSrv.URL

		if _, err := s.Cart().Add(ctx, "400231:10000209", 1, nil); err != nil {
			t.Fatalf("Cart.Add() error: %v", err)
		}
		if sentVariantID != "sku-avail" {
			t.Fatalf("sentVariantID = %q, want sku-avail", sentVariantID)
		}
	})

	t.Run("all variants out of stock returns ErrOutOfStock", func(t *testing.T) {
		guestSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"itemInfo": {
						"data": {
							"title": "Sold Out",
							"availability": 1,
							"inventoryType": 2,
							"variants": [
								{"skuId": "sku-1", "quantity": 0, "backOrderFlag": false}
							]
						}
					}
				}
			}`))
		}))
		defer guestSrv.Close()

		s := seedAuthedStore(t, guestSrv.Client(), nil)
		s.endpoints.guestBFFBaseURL = guestSrv.URL + "/mobile-bff/"

		_, err := s.Cart().Add(ctx, "400231:10000209", 1, nil)
		se, ok := err.(*shop.Error)
		if !ok || se.Code != shop.ErrOutOfStock {
			t.Fatalf("err = %v, want ErrOutOfStock", err)
		}
	})

	t.Run("offer override takes precedence over id", func(t *testing.T) {
		var gotShopID, gotItemID int64
		var gotVariantID string

		authedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Features struct {
					BasketWrapperInfo struct {
						Params struct {
							Actions []struct {
								Request struct {
									ShopID    int64  `json:"shopId"`
									ItemID    int64  `json:"itemId"`
									VariantID string `json:"variantId"`
								} `json:"request"`
							} `json:"actions"`
						} `json:"params"`
					} `json:"basketWrapperInfo"`
				} `json:"features"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			req := body.Features.BasketWrapperInfo.Params.Actions[0].Request
			gotShopID, gotItemID, gotVariantID = req.ShopID, req.ItemID, req.VariantID

			_, _ = w.Write([]byte(`{"status":"SUCCESS","body":{"basketWrapperInfo":{"data":{"actionResults":[{"service":"addItem","response":{"resultCode":"0"}}]}}}}`))
		}))
		defer authedSrv.Close()

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser": map[string]any{"isLoggedIn": true},
			}, "")))
		}))
		defer cartSrv.Close()

		s := seedAuthedStore(t, authedSrv.Client(), nil)
		s.endpoints.authedBFFBaseURL = authedSrv.URL + "/mobile-bff/"
		s.endpoints.cartBaseURL = cartSrv.URL

		_, err := s.Cart().Add(ctx, "400231:10000209@20478", 1, &shop.CartAddOptions{OfferID: "555555:666666@offer-sku"})
		if err != nil {
			t.Fatalf("Cart.Add(offer) error: %v", err)
		}
		if gotShopID != 555555 || gotItemID != 666666 || gotVariantID != "offer-sku" {
			t.Fatalf("got (%d, %d, %q), want (555555, 666666, offer-sku)", gotShopID, gotItemID, gotVariantID)
		}
	})

	t.Run("quantity < 1 returns ErrInvalidInput", func(t *testing.T) {
		s := seedAuthedStore(t, nil, nil)
		_, err := s.Cart().Add(ctx, "400231:10000209@20478", 0, nil)
		se, ok := err.(*shop.Error)
		if !ok || se.Code != shop.ErrInvalidInput {
			t.Fatalf("err = %v, want ErrInvalidInput", err)
		}
	})

	t.Run("non-zero resultCode maps to ErrOutOfStock, ErrQuantityLimit, ErrStoreError", func(t *testing.T) {
		cases := []struct {
			name     string
			code     string
			msg      string
			wantCode shop.ErrorCode
		}{
			{"out of stock jp", "1001", "在庫が不足しています", shop.ErrOutOfStock},
			{"sold out en", "1002", "Item is out of stock", shop.ErrOutOfStock},
			{"qty limit jp", "2001", "お一人様あたりの購入上限を超えています", shop.ErrQuantityLimit},
			{"qty limit en", "2002", "Maximum quantity limit exceeded", shop.ErrQuantityLimit},
			{"generic store error", "9999", "システムエラーが発生しました", shop.ErrStoreError},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{
						"status": "SUCCESS",
						"body": map[string]any{
							"basketWrapperInfo": map[string]any{
								"data": map[string]any{
									"actionResults": []map[string]any{
										{
											"service": "addItem",
											"response": map[string]any{
												"resultCode":    tc.code,
												"resultMessage": tc.msg,
											},
										},
									},
								},
							},
						},
					})
				}))
				defer srv.Close()

				s := seedAuthedStore(t, srv.Client(), nil)
				s.endpoints.authedBFFBaseURL = srv.URL + "/mobile-bff/"

				_, err := s.Cart().Add(ctx, "400231:10000209@20478", 1, nil)
				se, ok := err.(*shop.Error)
				if !ok || se.Code != tc.wantCode {
					t.Fatalf("got err=%v, want code %s", err, tc.wantCode)
				}
			})
		}
	})

	t.Run("unauthenticated returns ErrAuthRequired", func(t *testing.T) {
		s, err := New(t.TempDir(), nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		_, err = s.Cart().Add(ctx, "400231:10000209", 1, nil)
		if !shop.IsAuthRequired(err) {
			t.Fatalf("err = %v, want ErrAuthRequired", err)
		}
	})
}

func TestCartView(t *testing.T) {
	ctx := context.Background()

	t.Run("multi-shop cart, skips isBuyLater, parses variantId and skus, preserves quoted cart-key across redirect", func(t *testing.T) {
		var (
			mu          sync.Mutex
			seenCookies []string
			reqCount    int
		)

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			reqCount++
			call := reqCount
			seenCookies = append(seenCookies, r.Header.Get("Cookie"))
			mu.Unlock()

			if r.Header.Get("User-Agent") != ichibaAppUserAgent {
				t.Errorf("User-Agent = %q, want %q", r.Header.Get("User-Agent"), ichibaAppUserAgent)
			}
			if r.Header.Get("Accept-Language") != "ja-JP" {
				t.Errorf("Accept-Language = %q, want ja-JP", r.Header.Get("Accept-Language"))
			}

			if call == 1 {
				w.Header().Add("Set-Cookie", `cart-key="quoted=val123"; Path=/; Domain=.rakuten.co.jp; HttpOnly`)
				w.Header().Add("Set-Cookie", `apv=apv-1; Path=/`)
				w.Header().Set("Location", "/cart/ready")
				w.WriteHeader(http.StatusFound)
				return
			}

			w.Header().Add("Set-Cookie", `jichiba-checkout-context=ctx-42; Path=/; Secure`)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser": map[string]any{"isLoggedIn": true},
				"shopDisplayOrder": map[string]any{
					"cart": []string{"200002", "100001"},
				},
				"shops": map[string]any{
					"100001": map[string]any{"shopId": 100001, "shopName": "Shop One", "shopUrl": "https://www.rakuten.co.jp/shop1/"},
					"200002": map[string]any{"shopId": 200002, "shopName": "Shop Two", "shopUrl": "https://www.rakuten.co.jp/shop2/"},
				},
				"shopItems": map[string]any{
					"200002": map[string]any{
						"itemDisplayOrder": []string{"OL-202", "OL-201"},
						"items": map[string]any{
							"OL-201": map[string]any{
								"orderLineId":     "OL-201",
								"itemId":          5001,
								"itemName":        "Saved For Later",
								"itemUrl":         "https://item.rakuten.co.jp/shop2/later/",
								"price":           9999,
								"quantity":        1,
								"isBuyLater":      true,
								"shippingFeeType": "POSTAGE_INCLUDED",
							},
							"OL-202": map[string]any{
								"orderLineId":     "OL-202",
								"itemId":          5002,
								"itemName":        "T-Shirt",
								"itemUrl":         "https://item.rakuten.co.jp/shop2/tshirt/?s-id=cart&variantId=v-blk-m",
								"imageUrl":        "https://tshop.r10s.jp/shop2/tshirt.jpg",
								"price":           2500,
								"quantity":        2,
								"quantityLimit":   10,
								"shippingFeeType": "FREE",
								"isBuyLater":      false,
								"skus": []map[string]any{
									{"axisName": "カラー", "axisChoiceName": "ブラック"},
									{"axisName": "サイズ", "axisChoiceName": "M"},
								},
							},
						},
					},
					"100001": map[string]any{
						"itemDisplayOrder": []string{"OL-101"},
						"items": map[string]any{
							"OL-101": map[string]any{
								"orderLineId": "OL-101",
								"itemId":      3001,
								"itemName":    "Green Tea",
								"itemUrl":     "https://item.rakuten.co.jp/shop1/tea/",
								"price":       1200,
								"quantity":    1,
								"isBuyLater":  false,
							},
						},
					},
				},
				"shopItemSubtotals": map[string]any{
					"200002": map[string]any{"itemTotalPrice": 5000},
					"100001": map[string]any{"itemTotalPrice": 1200},
					"SUM":    map[string]any{"itemTotalPrice": 6200},
				},
			}, "csrf-initial")))
		}))
		defer cartSrv.Close()

		// Persist a stale Rz plus a valid extra checkout cookie; fresh RIAM Rz must win.
		s := seedAuthedStore(t, cartSrv.Client(), []storedCookie{
			{Name: "Rz", Value: "stale-rz"},
			{Name: "duisurf", Value: "surf-persisted"},
		})
		s.endpoints.cartBaseURL = cartSrv.URL

		cart, err := s.Cart().View(ctx)
		if err != nil {
			t.Fatalf("Cart.View() error: %v", err)
		}

		if s.client.Jar != nil {
			t.Fatal("Store.client.Jar must remain nil")
		}

		if len(seenCookies) != 2 {
			t.Fatalf("expected 2 requests (1 redirect + final), got %d", len(seenCookies))
		}
		if !strings.Contains(seenCookies[0], "Rz=rz-val-1") || strings.Contains(seenCookies[0], "stale-rz") {
			t.Fatalf("first request Cookie = %q, expected fresh Rz=rz-val-1 without stale-rz", seenCookies[0])
		}
		if !strings.Contains(seenCookies[0], "duisurf=surf-persisted") {
			t.Fatalf("first request Cookie = %q, expected persisted duisurf", seenCookies[0])
		}
		if !strings.Contains(seenCookies[1], `cart-key="quoted=val123"`) {
			t.Fatalf("second request Cookie = %q, expected verbatim quoted cart-key", seenCookies[1])
		}
		if !strings.Contains(seenCookies[1], "apv=apv-1") {
			t.Fatalf("second request Cookie = %q, expected apv=apv-1", seenCookies[1])
		}

		if len(cart.Items) != 2 {
			t.Fatalf("len(cart.Items) = %d, want 2 (buyLater skipped)", len(cart.Items))
		}
		if cart.Subtotal != jpyMoney(6200) {
			t.Fatalf("Subtotal = %+v, want 6200 JPY", cart.Subtotal)
		}

		first := cart.Items[0]
		if first.Product.ID != "200002:5002@v-blk-m" || first.Quantity != 2 {
			t.Fatalf("first item = %+v", first)
		}
		if first.Product.Seller == nil || first.Product.Seller.ID != "200002" || first.Product.Seller.Name != "Shop Two" {
			t.Fatalf("first seller = %+v", first.Product.Seller)
		}
		if first.Product.Price == nil || *first.Product.Price != jpyMoney(2500) {
			t.Fatalf("first price = %+v", first.Product.Price)
		}
		if len(first.Product.Images) != 1 || first.Product.Images[0].URL != "https://tshop.r10s.jp/shop2/tshirt.jpg" {
			t.Fatalf("first images = %+v", first.Product.Images)
		}
		if first.Product.VariantInfo == nil || first.Product.VariantInfo.ParentID != "200002:5002" ||
			first.Product.VariantInfo.Selected["カラー"] != "ブラック" || first.Product.VariantInfo.Selected["サイズ"] != "M" {
			t.Fatalf("first VariantInfo = %+v", first.Product.VariantInfo)
		}
		if first.Product.Attributes["orderLineId"] != "OL-202" ||
			first.Product.Attributes["variantId"] != "v-blk-m" ||
			first.Product.Attributes["quantityLimit"] != 10 ||
			first.Product.Attributes["shippingFeeType"] != "FREE" {
			t.Fatalf("first Attributes = %+v", first.Product.Attributes)
		}

		second := cart.Items[1]
		if second.Product.ID != "100001:3001" || second.Quantity != 1 {
			t.Fatalf("second item = %+v", second)
		}
		if second.Product.VariantInfo != nil {
			t.Fatalf("second VariantInfo = %+v, want nil", second.Product.VariantInfo)
		}
		if _, hasVariantAttr := second.Product.Attributes["variantId"]; hasVariantAttr {
			t.Fatalf("empty variantId should be omitted from Attributes: %+v", second.Product.Attributes)
		}
		if _, hasShipAttr := second.Product.Attributes["shippingFeeType"]; hasShipAttr {
			t.Fatalf("empty shippingFeeType should be omitted from Attributes: %+v", second.Product.Attributes)
		}
	})

	t.Run("retries once on isLoggedIn=false with forced cookie refresh", func(t *testing.T) {
		var (
			mu           sync.Mutex
			tokenCalls   int
			cartRequests []string
		)

		authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			mu.Lock()
			tokenCalls++
			reqType := r.Form.Get("requested_token_type")
			mu.Unlock()

			val := "fresh-cookie"
			switch reqType {
			case cookieTokenTypeRz:
				val = "rz-refreshed"
			case cookieTokenTypeRa:
				val = "ra-refreshed"
			case cookieTokenTypeRb:
				val = "rb-refreshed"
			}

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  val,
				"refresh_token": "rt-rotated",
				"expires_in":    3600,
			})
		}))
		defer authSrv.Close()

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cookie := r.Header.Get("Cookie")
			mu.Lock()
			cartRequests = append(cartRequests, cookie)
			mu.Unlock()

			loggedIn := strings.Contains(cookie, "Rz=rz-refreshed")
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser": map[string]any{"isLoggedIn": loggedIn},
			}, "tok-retry")))
		}))
		defer cartSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.authBaseURL = authSrv.URL
		s.endpoints.cartBaseURL = cartSrv.URL

		cart, err := s.Cart().View(ctx)
		if err != nil {
			t.Fatalf("Cart.View() after retry error: %v", err)
		}
		if len(cartRequests) != 2 {
			t.Fatalf("expected 2 cart requests (initial + 1 retry), got %d", len(cartRequests))
		}
		if tokenCalls != 3 {
			t.Fatalf("expected 3 RIAM cookie refresh calls (Rz, Ra, Rb), got %d", tokenCalls)
		}
		if cart.Items == nil || len(cart.Items) != 0 || cart.Subtotal != jpyMoney(0) {
			t.Fatalf("empty cart = %+v, want non-nil empty Items and 0 JPY", cart)
		}
	})

	t.Run("returns ErrAuthExpired if still not logged in after retry", func(t *testing.T) {
		authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "still-bad",
				"refresh_token": "rt-2",
				"expires_in":    3600,
			})
		}))
		defer authSrv.Close()

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser": map[string]any{"isLoggedIn": false},
			}, "")))
		}))
		defer cartSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.authBaseURL = authSrv.URL
		s.endpoints.cartBaseURL = cartSrv.URL

		_, err := s.Cart().View(ctx)
		if !shop.IsAuthExpired(err) {
			t.Fatalf("err = %v, want ErrAuthExpired", err)
		}
	})

	t.Run("rejects redirect to foreign domain without leaking cookies", func(t *testing.T) {
		foreignHit := false
		foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			foreignHit = true
			w.WriteHeader(http.StatusOK)
		}))
		defer foreignSrv.Close()

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", foreignSrv.URL+"/steal")
			w.WriteHeader(http.StatusFound)
		}))
		defer cartSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL

		_, err := s.Cart().View(ctx)
		se, ok := err.(*shop.Error)
		if !ok || se.Code != shop.ErrStoreError {
			t.Fatalf("err = %v, want ErrStoreError", err)
		}
		if foreignHit {
			t.Fatal("foreign server must never be contacted on cart redirect")
		}
	})

	t.Run("empty cart returns non-nil Items slice", func(t *testing.T) {
		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser":     map[string]any{"isLoggedIn": true},
				"shopDisplayOrder": map[string]any{"cart": []string{}},
				"shops":            map[string]any{},
				"shopItems":        map[string]any{},
			}, "")))
		}))
		defer cartSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL

		cart, err := s.Cart().View(ctx)
		if err != nil {
			t.Fatalf("Cart.View() error: %v", err)
		}
		if cart.Items == nil || len(cart.Items) != 0 {
			t.Fatalf("cart.Items = %#v, want non-nil empty slice", cart.Items)
		}
		if cart.Subtotal != jpyMoney(0) {
			t.Fatalf("Subtotal = %+v, want 0 JPY", cart.Subtotal)
		}
	})

	t.Run("enforces max 5 redirects and handles Max-Age=0 cookie deletion", func(t *testing.T) {
		var reqs int
		loopSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			reqs++
			w.Header().Set("Location", "/cart/loop")
			w.WriteHeader(http.StatusFound)
		}))
		defer loopSrv.Close()

		s := seedAuthedStore(t, loopSrv.Client(), nil)
		s.endpoints.cartBaseURL = loopSrv.URL

		_, err := s.Cart().View(ctx)
		se, ok := err.(*shop.Error)
		if !ok || se.Code != shop.ErrStoreError {
			t.Fatalf("err = %v, want ErrStoreError", err)
		}
		if reqs != maxCartRedirects+1 {
			t.Fatalf("reqs = %d, want %d", reqs, maxCartRedirects+1)
		}

		// Verify Max-Age=0 removes a previously absorbed cookie.
		cs, err := s.newCartSession("rz-1", "ra-1", "rb-1")
		if err != nil {
			t.Fatalf("newCartSession: %v", err)
		}
		cs.absorbSetCookies([]string{`cart-key="keep=1"; Path=/`, `temp=abc; Path=/`})
		if cs.cookies["temp"] != "abc" || cs.cookies["cart-key"] != `"keep=1"` {
			t.Fatalf("unexpected cookies after set: %+v", cs.cookies)
		}
		cs.absorbSetCookies([]string{`temp=deleted; Max-Age=0; Path=/`})
		if _, exists := cs.cookies["temp"]; exists {
			t.Fatalf("temp cookie should have been deleted on Max-Age=0: %+v", cs.cookies)
		}
		if cs.cookies["cart-key"] != `"keep=1"` {
			t.Fatalf("cart-key lost quoted value: %q", cs.cookies["cart-key"])
		}
	})
}

func TestCartRemove(t *testing.T) {
	ctx := context.Background()
	uuidv4Re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

	sampleState := func() map[string]any {
		return map[string]any{
			"checkoutUser":     map[string]any{"isLoggedIn": true},
			"shopDisplayOrder": map[string]any{"cart": []string{"400231"}},
			"shops": map[string]any{
				"400231": map[string]any{"shopId": 400231, "shopName": "Test Shop", "shopUrl": "https://www.rakuten.co.jp/test/"},
			},
			"shopItems": map[string]any{
				"400231": map[string]any{
					"itemDisplayOrder": []string{"OL-1", "OL-2", "OL-3"},
					"items": map[string]any{
						"OL-1": map[string]any{
							"orderLineId": "OL-1",
							"itemId":      10000209,
							"itemName":    "Item Red",
							"itemUrl":     "https://item.rakuten.co.jp/test/item/?variantId=v-red",
							"price":       1000,
							"quantity":    1,
						},
						"OL-2": map[string]any{
							"orderLineId": "OL-2",
							"itemId":      10000209,
							"itemName":    "Item Blue",
							"itemUrl":     "https://item.rakuten.co.jp/test/item/?variantId=v-blue",
							"price":       1500,
							"quantity":    1,
						},
						"OL-3": map[string]any{
							"orderLineId": "OL-3",
							"itemId":      99999999,
							"itemName":    "Saved Item",
							"itemUrl":     "https://item.rakuten.co.jp/test/saved/",
							"price":       500,
							"quantity":    1,
							"isBuyLater":  true,
						},
					},
				},
			},
			"shopItemSubtotals": map[string]any{
				"400231": map[string]any{"itemTotalPrice": 2500},
				"SUM":    map[string]any{"itemTotalPrice": 2500},
			},
		}
	}

	t.Run("empty id returns ErrInvalidInput", func(t *testing.T) {
		s := seedAuthedStore(t, nil, nil)
		_, err := s.Cart().Remove(ctx, "   ")
		se, ok := err.(*shop.Error)
		if !ok || se.Code != shop.ErrInvalidInput {
			t.Fatalf("err = %v, want ErrInvalidInput", err)
		}
	})

	t.Run("match by orderLineId maps DELETE response directly and sends UI-API headers", func(t *testing.T) {
		var cartSrvURL string
		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Add("Set-Cookie", `cart-key="ck=abc"; Path=/`)
			_, _ = w.Write([]byte(renderCartHTML(t, sampleState(), "csrf-0")))
		}))
		defer cartSrv.Close()
		cartSrvURL = cartSrv.URL

		var deletedPath string
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			deletedPath = r.URL.Path
			if r.Method != http.MethodDelete {
				t.Errorf("method = %s, want DELETE", r.Method)
			}
			if got := r.Header.Get("x-client-id"); got != "dui-sp" {
				t.Errorf("x-client-id = %q, want dui-sp", got)
			}
			if got := r.Header.Get("x-co-request-id"); !uuidv4Re.MatchString(got) {
				t.Errorf("x-co-request-id = %q, not UUIDv4", got)
			}
			if got := r.Header.Get("x-client-tab-id"); !uuidv4Re.MatchString(got) {
				t.Errorf("x-client-tab-id = %q, not UUIDv4", got)
			}
			if got := r.Header.Get("x-csrf-token"); got != "csrf-0" {
				t.Errorf("x-csrf-token = %q, want csrf-0", got)
			}
			if got := r.Header.Get("Origin"); got != cartSrvURL {
				t.Errorf("Origin = %q, want %q", got, cartSrvURL)
			}
			if got := r.Header.Get("Referer"); got != cartSrvURL+"/cart/" {
				t.Errorf("Referer = %q, want %q", got, cartSrvURL+"/cart/")
			}
			if got := r.Header.Get("Cookie"); !strings.Contains(got, `cart-key="ck=abc"`) {
				t.Errorf("Cookie = %q, missing verbatim quoted cart-key", got)
			}

			var reqBody deleteCartItemRequest
			if err := json.NewDecoder(r.Body).Decode(&reqBody); err != nil {
				t.Errorf("decode DELETE body: %v", err)
			}
			if len(reqBody.AggregatedShops) != 1 || reqBody.AggregatedShops[0] != "400231" {
				t.Errorf("aggregatedShops = %+v, want [400231]", reqBody.AggregatedShops)
			}

			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-csrf-token", "csrf-1")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"shopDisplayOrder": map[string]any{"cart": []string{"400231"}},
				"shops": map[string]any{
					"400231": map[string]any{"shopId": 400231, "shopName": "Test Shop", "shopUrl": "https://www.rakuten.co.jp/test/"},
				},
				"shopItems": map[string]any{
					"400231": map[string]any{
						"itemDisplayOrder": []string{"OL-2"},
						"items": map[string]any{
							"OL-2": map[string]any{
								"orderLineId": "OL-2",
								"itemId":      10000209,
								"itemName":    "Item Blue",
								"itemUrl":     "https://item.rakuten.co.jp/test/item/?variantId=v-blue",
								"price":       1500,
								"quantity":    1,
							},
						},
					},
				},
				"shopItemSubtotals": map[string]any{
					"400231": map[string]any{"itemTotalPrice": 1500},
				},
			})
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, apiSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cart, err := s.Cart().Remove(ctx, "OL-1")
		if err != nil {
			t.Fatalf("Cart.Remove(OL-1) error: %v", err)
		}
		if deletedPath != "/cart/shops/400231/items/OL-1" {
			t.Fatalf("deletedPath = %q, want /cart/shops/400231/items/OL-1", deletedPath)
		}
		if len(cart.Items) != 1 || cart.Items[0].Product.ID != "400231:10000209@v-blue" || cart.Subtotal != jpyMoney(1500) {
			t.Fatalf("unexpected cart after remove: %+v", cart)
		}
	})

	t.Run("match by shopId:itemId@variantId removes only matching variant", func(t *testing.T) {
		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, sampleState(), "csrf-0")))
		}))
		defer cartSrv.Close()

		var deletedPaths []string
		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			deletedPaths = append(deletedPaths, r.URL.Path)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"shopDisplayOrder":{"cart":["400231"]},"shops":{"400231":{"shopName":"Test Shop"}},"shopItems":{"400231":{"itemDisplayOrder":["OL-1"],"items":{"OL-1":{"orderLineId":"OL-1","itemId":10000209,"itemName":"Item Red","itemUrl":"https://item.rakuten.co.jp/test/item/?variantId=v-red","price":1000,"quantity":1}}}}}`))
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, apiSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cart, err := s.Cart().Remove(ctx, "400231:10000209@v-blue")
		if err != nil {
			t.Fatalf("Cart.Remove(variant) error: %v", err)
		}
		if len(deletedPaths) != 1 || deletedPaths[0] != "/cart/shops/400231/items/OL-2" {
			t.Fatalf("deletedPaths = %v, want [/cart/shops/400231/items/OL-2]", deletedPaths)
		}
		if len(cart.Items) != 1 || cart.Items[0].Product.ID != "400231:10000209@v-red" || cart.Subtotal != jpyMoney(1000) {
			t.Fatalf("unexpected cart: %+v", cart)
		}
	})

	t.Run("match by shopId:itemId removes all matching lines, rotates CSRF token, and refreshes via loadCartState", func(t *testing.T) {
		var (
			mu          sync.Mutex
			cartGets    int
			deletePaths []string
			seenCSRFs   []string
			seenTabIDs  []string
		)

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			cartGets++
			call := cartGets
			mu.Unlock()

			if call == 1 {
				_, _ = w.Write([]byte(renderCartHTML(t, sampleState(), "csrf-a")))
				return
			}
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser":     map[string]any{"isLoggedIn": true},
				"shopDisplayOrder": map[string]any{"cart": []string{}},
				"shops":            map[string]any{},
				"shopItems":        map[string]any{},
			}, "csrf-final")))
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			deletePaths = append(deletePaths, r.URL.Path)
			seenCSRFs = append(seenCSRFs, r.Header.Get("x-csrf-token"))
			seenTabIDs = append(seenTabIDs, r.Header.Get("x-client-tab-id"))
			idx := len(deletePaths)
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-csrf-token", fmt.Sprintf("csrf-rot-%d", idx))
			_, _ = w.Write([]byte(`{}`))
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, apiSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cart, err := s.Cart().Remove(ctx, "400231:10000209")
		if err != nil {
			t.Fatalf("Cart.Remove(base) error: %v", err)
		}
		if len(deletePaths) != 2 || deletePaths[0] != "/cart/shops/400231/items/OL-1" || deletePaths[1] != "/cart/shops/400231/items/OL-2" {
			t.Fatalf("deletePaths = %v", deletePaths)
		}
		if len(seenCSRFs) != 2 || seenCSRFs[0] != "csrf-a" || seenCSRFs[1] != "csrf-rot-1" {
			t.Fatalf("CSRF rotation failed: seenCSRFs = %v, want [csrf-a csrf-rot-1]", seenCSRFs)
		}
		if seenTabIDs[0] == "" || seenTabIDs[0] != seenTabIDs[1] {
			t.Fatalf("tabID should remain constant across session: %v", seenTabIDs)
		}
		if cartGets != 2 {
			t.Fatalf("expected 2 GET /cart/ calls (bootstrap + refresh after multi-delete), got %d", cartGets)
		}
		if len(cart.Items) != 0 || cart.Subtotal != jpyMoney(0) {
			t.Fatalf("unexpected refreshed cart: %+v", cart)
		}
	})

	t.Run("not found and buy-later item return ErrNotFound", func(t *testing.T) {
		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, sampleState(), "csrf-0")))
		}))
		defer cartSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL

		for _, id := range []string{"OL-MISSING", "400231:10000209@v-green", "400231:99999999", "OL-3"} {
			_, err := s.Cart().Remove(ctx, id)
			if !shop.IsNotFound(err) {
				t.Errorf("Remove(%q) err = %v, want ErrNotFound", id, err)
			}
		}
	})

	t.Run("UI-API error envelope maps cleanly to shop.Error", func(t *testing.T) {
		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, sampleState(), "csrf-0")))
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"errorType":"INVALID_PARAMETER","errorMessage":"bad line item"}}`))
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, apiSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		_, err := s.Cart().Remove(ctx, "OL-1")
		se, ok := err.(*shop.Error)
		if !ok || se.Code != shop.ErrInvalidInput {
			t.Fatalf("err = %v, want ErrInvalidInput", err)
		}
	})
}

func TestCartClear(t *testing.T) {
	ctx := context.Background()

	t.Run("multi-shop multi-item removal in deterministic order", func(t *testing.T) {
		var (
			mu          sync.Mutex
			cartGets    int
			deletePaths []string
			seenCSRFs   []string
		)

		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			cartGets++
			call := cartGets
			mu.Unlock()

			if call == 1 {
				_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
					"checkoutUser":     map[string]any{"isLoggedIn": true},
					"shopDisplayOrder": map[string]any{"cart": []string{"200", "100"}},
					"shops": map[string]any{
						"100": map[string]any{"shopId": 100, "shopName": "S1"},
						"200": map[string]any{"shopId": 200, "shopName": "S2"},
					},
					"shopItems": map[string]any{
						"200": map[string]any{
							"itemDisplayOrder": []string{"OL-B2", "OL-B1"},
							"items": map[string]any{
								"OL-B1": map[string]any{"orderLineId": "OL-B1", "itemId": 21, "itemName": "B1", "price": 100, "quantity": 1},
								"OL-B2": map[string]any{"orderLineId": "OL-B2", "itemId": 22, "itemName": "B2", "price": 200, "quantity": 1},
							},
						},
						"100": map[string]any{
							"itemDisplayOrder": []string{"OL-A1", "OL-A-LATER"},
							"items": map[string]any{
								"OL-A1":      map[string]any{"orderLineId": "OL-A1", "itemId": 11, "itemName": "A1", "price": 300, "quantity": 1},
								"OL-A-LATER": map[string]any{"orderLineId": "OL-A-LATER", "itemId": 12, "itemName": "Later", "price": 400, "quantity": 1, "isBuyLater": true},
							},
						},
					},
				}, "csrf-start")))
				return
			}

			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser":     map[string]any{"isLoggedIn": true},
				"shopDisplayOrder": map[string]any{"cart": []string{}},
				"shops":            map[string]any{},
				"shopItems":        map[string]any{},
			}, "csrf-end")))
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			deletePaths = append(deletePaths, r.URL.Path)
			seenCSRFs = append(seenCSRFs, r.Header.Get("x-csrf-token"))
			n := len(deletePaths)
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-csrf-token", fmt.Sprintf("csrf-%d", n))
			_, _ = w.Write([]byte(`{}`))
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, apiSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cart, err := s.Cart().Clear(ctx)
		if err != nil {
			t.Fatalf("Cart.Clear() error: %v", err)
		}

		wantPaths := []string{
			"/cart/shops/200/items/OL-B2",
			"/cart/shops/200/items/OL-B1",
			"/cart/shops/100/items/OL-A1",
		}
		if len(deletePaths) != len(wantPaths) {
			t.Fatalf("deletePaths = %v, want %v", deletePaths, wantPaths)
		}
		for i := range wantPaths {
			if deletePaths[i] != wantPaths[i] {
				t.Errorf("deletePaths[%d] = %q, want %q", i, deletePaths[i], wantPaths[i])
			}
		}

		wantCSRFs := []string{"csrf-start", "csrf-1", "csrf-2"}
		for i := range wantCSRFs {
			if seenCSRFs[i] != wantCSRFs[i] {
				t.Errorf("seenCSRFs[%d] = %q, want %q", i, seenCSRFs[i], wantCSRFs[i])
			}
		}

		if cart.Items == nil || len(cart.Items) != 0 || cart.Subtotal != jpyMoney(0) {
			t.Fatalf("cleared cart = %+v, want non-nil empty Items and 0 JPY", cart)
		}
	})

	t.Run("empty cart is a no-op", func(t *testing.T) {
		deleteCalls := 0
		cartSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(renderCartHTML(t, map[string]any{
				"checkoutUser":     map[string]any{"isLoggedIn": true},
				"shopDisplayOrder": map[string]any{"cart": []string{}},
				"shops":            map[string]any{},
				"shopItems":        map[string]any{},
			}, "")))
		}))
		defer cartSrv.Close()

		apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			deleteCalls++
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer apiSrv.Close()

		s := seedAuthedStore(t, cartSrv.Client(), nil)
		s.endpoints.cartBaseURL = cartSrv.URL
		s.endpoints.checkoutAPIBaseURL = apiSrv.URL

		cart, err := s.Cart().Clear(ctx)
		if err != nil {
			t.Fatalf("Cart.Clear(empty) error: %v", err)
		}
		if deleteCalls != 0 {
			t.Fatalf("expected 0 DELETE calls on empty cart, got %d", deleteCalls)
		}
		if cart.Items == nil || len(cart.Items) != 0 || cart.Subtotal != jpyMoney(0) {
			t.Fatalf("cart = %+v, want non-nil empty Items and 0 JPY", cart)
		}
	})
}
