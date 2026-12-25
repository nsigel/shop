package rakuten

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/saucesteals/shop"
)

func seedAuthedStore(t *testing.T, client *http.Client, extraCheckoutCookies []storedCookie) *Store {
	t.Helper()
	seed, _ := generateKeyPair()
	s, err := New(t.TempDir(), client)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	fixedNow := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return fixedNow }
	exp := fixedNow.Add(2 * time.Hour).Format(time.RFC3339)
	if err := s.saveAuth(&authState{
		State: stateAuthenticated, KeySeed: base64.RawURLEncoding.EncodeToString(seed),
		RefreshToken: "rt-initial", AccessToken: "at-valid-1", AccessTokenExpiry: exp,
		RzCookie: "rz-val-1", RzExpiry: exp, RaCookie: "ra-val-1", RaExpiry: exp,
		RbCookie: "rb-val-1", RbExpiry: exp, CheckoutCookies: extraCheckoutCookies,
		AuthenticatedAt: fixedNow.Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("saveAuth: %v", err)
	}
	return s
}

func renderCartHTML(t *testing.T, state any, csrfToken string) string {
	t.Helper()
	var raw []byte
	switch v := state.(type) {
	case string:
		raw = []byte(v)
	default:
		var err error
		if raw, err = json.Marshal(state); err != nil {
			t.Fatalf("marshal cart state: %v", err)
		}
	}
	var tokenScript string
	if csrfToken != "" {
		tokJSON, _ := json.Marshal(csrfToken)
		tokenScript = fmt.Sprintf("<script>window.__CHECKOUT_TOKEN__ = %s;</script>\n", string(tokJSON))
	}
	return fmt.Sprintf("<!doctype html><html><head><title>Cart</title></head><body>\n%s<script>window.__INITIAL_STATE__ = %s;</script>\n</body></html>", tokenScript, string(raw))
}

const (
	emptyCartJSON = `{"checkoutUser":{"isLoggedIn":true},"shopDisplayOrder":{"cart":[]},"shops":{},"shopItems":{}}`

	multiItemCartJSON = `{"checkoutUser":{"isLoggedIn":true},"shopDisplayOrder":{"cart":["400231"]},` +
		`"shops":{"400231":{"shopId":400231,"shopName":"Test Shop","shopUrl":"https://www.rakuten.co.jp/test/"}},` +
		`"shopItems":{"400231":{"itemDisplayOrder":["OL-1","OL-2","OL-3"],"items":{` +
		`"OL-1":{"orderLineId":"OL-1","itemId":10000209,"itemName":"Item Red","itemUrl":"https://item.rakuten.co.jp/test/item/?variantId=v-red","price":1000,"quantity":1},` +
		`"OL-2":{"orderLineId":"OL-2","itemId":10000209,"itemName":"Item Blue","itemUrl":"https://item.rakuten.co.jp/test/item/?variantId=v-blue","price":1500,"quantity":1},` +
		`"OL-3":{"orderLineId":"OL-3","itemId":99999999,"itemName":"Saved","itemUrl":"https://item.rakuten.co.jp/test/saved/","price":500,"quantity":1,"isBuyLater":true}}}},` +
		`"shopItemSubtotals":{"400231":{"itemTotalPrice":2500},"SUM":{"itemTotalPrice":2500}}}`

	multiShopCartJSON = `{"uiControl":{"clientTabId":"T-multi-shop"},"checkoutUser":{"isLoggedIn":true},` +
		`"shopDisplayOrder":{"cart":["200","100"]},` +
		`"shops":{"200":{"shopId":200,"shopName":"Shop 200"},"100":{"shopId":100,"shopName":"Shop 100"}},` +
		`"shopItems":{` +
		`"200":{"itemDisplayOrder":["OL-200"],"items":{"OL-200":{"orderLineId":"OL-200","itemId":20,"itemName":"Two","price":2000,"quantity":1}}},` +
		`"100":{"itemDisplayOrder":["OL-100"],"items":{"OL-100":{"orderLineId":"OL-100","itemId":10,"itemName":"One","price":1000,"quantity":1}}}},` +
		`"shopItemSubtotals":{"200":{"itemTotalPrice":2000,"itemTotalCount":1},"100":{"itemTotalPrice":1000,"itemTotalCount":1},"SUM":{"itemTotalPrice":3000,"itemTotalCount":2}}}`

	shop100OnlyJSON = `{"checkoutUser":{"isLoggedIn":true},"shopDisplayOrder":{"cart":["100"]},` +
		`"shops":{"100":{"shopId":100,"shopName":"Shop 100"}},` +
		`"shopItems":{"100":{"itemDisplayOrder":["OL-100"],"items":{"OL-100":{"orderLineId":"OL-100","itemId":10,"itemName":"One","price":1000,"quantity":1}}}},` +
		`"shopItemSubtotals":{"100":{"itemTotalPrice":1000,"itemTotalCount":1}}}`

	directCartAddOKBody = `{"addItemMessage":true,"cartURL":null,"dialogTitle":"","resultCode":"0","resultMessage":"現在買い物かごには以下の商品が入っています"}`
)

type mockCartEnv struct {
	t     *testing.T
	srv   *httptest.Server
	store *Store

	mu                                          sync.Mutex
	guestCalls, addCalls, cartGets, deleteCalls int
	tokenCalls                                  int

	onGuest  func(w http.ResponseWriter, r *http.Request)
	onAdd    func(w http.ResponseWriter, r *http.Request)
	onCart   func(w http.ResponseWriter, r *http.Request, call int)
	onDelete func(w http.ResponseWriter, r *http.Request, call int)
}

func newMockCartEnv(t *testing.T, extraCookies ...storedCookie) *mockCartEnv {
	t.Helper()
	e := &mockCartEnv{t: t}
	e.srv = httptest.NewServer(http.HandlerFunc(e.serveHTTP))
	t.Cleanup(e.srv.Close)

	s := seedAuthedStore(t, e.srv.Client(), extraCookies)
	s.endpoints.authBaseURL = e.srv.URL
	s.endpoints.guestBFFBaseURL = e.srv.URL + "/guest/mobile-bff/"
	s.endpoints.authedBFFBaseURL = e.srv.URL + "/authed/mobile-bff/"
	s.endpoints.cartBaseURL = e.srv.URL
	s.endpoints.cartAddURL = e.srv.URL + "/rms/mall/cartAdd/"
	s.endpoints.checkoutAPIBaseURL = e.srv.URL
	e.store = s
	return e
}

func (e *mockCartEnv) serveHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.URL.Path == "/sso/token":
		_ = r.ParseForm()
		e.mu.Lock()
		e.tokenCalls++
		e.mu.Unlock()
		val := map[string]string{cookieTokenTypeRz: "rz-fresh", cookieTokenTypeRa: "ra-fresh", cookieTokenTypeRb: "rb-fresh"}[r.Form.Get("requested_token_type")]
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": val, "refresh_token": "rt-rotated", "expires_in": 3600})

	case strings.HasPrefix(r.URL.Path, "/guest/mobile-bff/"):
		e.mu.Lock()
		e.guestCalls++
		fn := e.onGuest
		e.mu.Unlock()
		if fn != nil {
			fn(w, r)
			return
		}
		http.Error(w, "unexpected guest BFF call", http.StatusInternalServerError)

	case r.URL.Path == "/rms/mall/cartAdd/":
		e.mu.Lock()
		e.addCalls++
		fn := e.onAdd
		e.mu.Unlock()
		if fn != nil {
			fn(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json;charset=UTF-8")
		_, _ = w.Write([]byte(directCartAddOKBody))

	case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/cart/shops/"):
		e.mu.Lock()
		e.deleteCalls++
		call := e.deleteCalls
		fn := e.onDelete
		e.mu.Unlock()
		if fn != nil {
			fn(w, r, call)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))

	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/cart"):
		e.mu.Lock()
		e.cartGets++
		call := e.cartGets
		fn := e.onCart
		e.mu.Unlock()
		if fn != nil {
			fn(w, r, call)
			return
		}
		_, _ = w.Write([]byte(renderCartHTML(e.t, emptyCartJSON, "csrf-0")))

	default:
		http.NotFound(w, r)
	}
}

func TestCartAdd(t *testing.T) {
	ctx := context.Background()

	t.Run("explicit variant trims whitespace, sends web directCartAdd form with cookies, returns Cart.View", func(t *testing.T) {
		env := newMockCartEnv(t)
		var gotCookie string
		var gotForm map[string]string
		env.onAdd = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/rms/mall/cartAdd/" {
				t.Errorf("unexpected add path: %s", r.URL.Path)
			}
			_ = r.ParseForm()
			gotCookie = r.Header.Get("Cookie")
			gotForm = map[string]string{
				"device":          r.Form.Get("device"),
				"shopid":          r.Form.Get("shopid"),
				"itemid":          r.Form.Get("itemid"),
				"units":           r.Form.Get("units"),
				"variant_id":      r.Form.Get("variant_id"),
				"response_encode": r.Form.Get("response_encode"),
			}
			w.Header().Set("Content-Type", "application/json;charset=UTF-8")
			_, _ = w.Write([]byte(directCartAddOKBody))
		}
		env.onCart = func(w http.ResponseWriter, _ *http.Request, _ int) {
			_, _ = w.Write([]byte(renderCartHTML(t, `{"checkoutUser":{"isLoggedIn":true},"shopDisplayOrder":{"cart":["400231"]},"shops":{"400231":{"shopId":400231,"shopName":"Matcha Shop"}},"shopItems":{"400231":{"itemDisplayOrder":["OL-1"],"items":{"OL-1":{"orderLineId":"OL-1","itemId":10000209,"itemName":"宇治抹茶","itemUrl":"https://item.rakuten.co.jp/matcha/uji/?variantId=20478","price":1980,"quantity":2}}}},"shopItemSubtotals":{"SUM":{"itemTotalPrice":3960}}}`, "tok-1")))
		}

		contents, err := env.store.Cart().Add(ctx, "  400231:10000209@20478  ", 2, nil)
		if err != nil {
			t.Fatalf("Cart.Add() error: %v", err)
		}
		if env.guestCalls != 0 || env.addCalls != 1 || !strings.Contains(gotCookie, "Rz=rz-val-1") ||
			gotForm["device"] != "sp" || gotForm["shopid"] != "400231" || gotForm["itemid"] != "10000209" ||
			gotForm["variant_id"] != "20478" || gotForm["units"] != "2" || gotForm["response_encode"] != "utf8" {
			t.Fatalf("wire mismatch: guest=%d add=%d cookie=%q form=%+v", env.guestCalls, env.addCalls, gotCookie, gotForm)
		}
		if len(contents.Items) != 1 || contents.Items[0].Product.ID != "400231:10000209@20478" || contents.Subtotal != jpy(3960) {
			t.Fatalf("unexpected cart: %+v", contents)
		}
	})

	t.Run("auto-resolves default variant, omits variant_id for single-SKU normal items, retries P0301, and ErrOutOfStock", func(t *testing.T) {
		env := newMockCartEnv(t)
		var sentVariants []string
		env.onGuest = func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/guest/mobile-bff/itemscreen/get/v16" {
				t.Errorf("unexpected guest path: %s", r.URL.Path)
			}
			writeBFF(w, 0, "SUCCESS", `{"itemInfo":{"data":{"title":"Jacket","availability":1,"inventoryType":2,"variants":[{"skuId":"sku-oos","quantity":0,"backOrderFlag":false},{"skuId":"sku-backorder","quantity":0,"backOrderFlag":true},{"skuId":"sku-instock","quantity":3,"backOrderFlag":false}]}}}`)
		}
		env.onAdd = func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			sentVariants = append(sentVariants, r.Form.Get("variant_id"))
			w.Header().Set("Content-Type", "application/json;charset=UTF-8")
			_, _ = w.Write([]byte(directCartAddOKBody))
		}

		if _, err := env.store.Cart().Add(ctx, "400231:10000209", 1, nil); err != nil || len(sentVariants) != 1 || sentVariants[0] != "sku-instock" {
			t.Fatalf("Add auto-variant = %v, variants=%v, want [sku-instock]", err, sentVariants)
		}

		// Single-SKU normal inventory omits variant_id.
		sentVariants = nil
		env.onGuest = func(w http.ResponseWriter, _ *http.Request) {
			writeBFF(w, 0, "SUCCESS", `{"itemInfo":{"data":{"title":"Pen","availability":1,"inventoryType":1,"variants":[{"skuId":"x89608","quantity":5}]}}}`)
		}
		if _, err := env.store.Cart().Add(ctx, "322832:10091731", 1, nil); err != nil || len(sentVariants) != 1 || sentVariants[0] != "" {
			t.Fatalf("Add single-SKU = %v, variants=%v, want [\"\"]", err, sentVariants)
		}

		// Explicit @variantId on single-SKU normal item retries without variant_id on P0301.
		sentVariants = nil
		env.onAdd = func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			v := r.Form.Get("variant_id")
			sentVariants = append(sentVariants, v)
			w.Header().Set("Content-Type", "application/json;charset=UTF-8")
			if v != "" {
				_, _ = w.Write([]byte(`{"resultCode":"P0301","resultMessage":"ショップにて商品情報が変更されたため"}`))
				return
			}
			_, _ = w.Write([]byte(directCartAddOKBody))
		}
		if _, err := env.store.Cart().Add(ctx, "322832:10091731@x89608", 1, nil); err != nil || len(sentVariants) != 2 || sentVariants[0] != "x89608" || sentVariants[1] != "" {
			t.Fatalf("Add single-SKU explicit retry = %v, variants=%v, want [x89608 \"\"]", err, sentVariants)
		}

		env.onGuest = func(w http.ResponseWriter, _ *http.Request) {
			writeBFF(w, 0, "SUCCESS", `{"itemInfo":{"data":{"title":"Sold Out","availability":1,"inventoryType":2,"variants":[{"skuId":"sku-1","quantity":0,"backOrderFlag":false}]}}}`)
		}
		_, err := env.store.Cart().Add(ctx, "400231:10000209", 1, nil)
		assertShopErrorCode(t, err, shop.ErrOutOfStock)

		// Empty variants list must NOT match an explicit @variantId on P0301.
		sentVariants = nil
		env.onGuest = func(w http.ResponseWriter, _ *http.Request) {
			writeBFF(w, 0, "SUCCESS", `{"itemInfo":{"data":{"title":"Empty Variants","availability":1,"inventoryType":1,"variants":[]}}}`)
		}
		env.onAdd = func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			sentVariants = append(sentVariants, r.Form.Get("variant_id"))
			w.Header().Set("Content-Type", "application/json;charset=UTF-8")
			_, _ = w.Write([]byte(`{"resultCode":"P0301","resultMessage":"variant mismatch"}`))
		}
		_, err = env.store.Cart().Add(ctx, "322832:10091731@wrong-sku", 1, nil)
		assertShopErrorCode(t, err, shop.ErrStoreError)
		if len(sentVariants) != 1 {
			t.Fatalf("expected 1 add attempt when variants empty, got %d (%v)", len(sentVariants), sentVariants)
		}

		// After resultCode=="0", an expired cart read must refresh and retry ONLY the read (never replay POST cartAdd).
		var addCount, cartReadCount int
		env.onAdd = func(w http.ResponseWriter, _ *http.Request) {
			addCount++
			w.Header().Set("Content-Type", "application/json;charset=UTF-8")
			_, _ = w.Write([]byte(directCartAddOKBody))
		}
		origCart := env.onCart
		env.onCart = func(w http.ResponseWriter, r *http.Request, call int) {
			cartReadCount++
			if cartReadCount == 1 {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte(`<html><script>window.__INITIAL_STATE__ = {"checkoutUser":{"isLoggedIn":false}};</script></html>`))
				return
			}
			if origCart != nil {
				origCart(w, r, call)
				return
			}
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(`<html><script>window.__INITIAL_STATE__ = {"checkoutUser":{"isLoggedIn":true},"shopDisplayOrder":{"cart":[]},"shops":{},"shopItems":{},"shopItemSubtotals":{}};</script></html>`))
		}
		if _, err := env.store.Cart().Add(ctx, "400231:10000209@20478", 1, nil); err != nil {
			t.Fatalf("Add with post-add cart read refresh failed: %v", err)
		}
		if addCount != 1 || cartReadCount != 2 {
			t.Fatalf("addCount=%d cartReadCount=%d, want 1 add and 2 cart reads", addCount, cartReadCount)
		}
	})

	t.Run("OfferID override and error mapping", func(t *testing.T) {
		unauthed, _ := New(t.TempDir(), nil)
		_, err := unauthed.Cart().Add(ctx, "400231:10000209@20478", 1, nil)
		assertShopErrorCode(t, err, shop.ErrAuthRequired)

		env := newMockCartEnv(t)
		var gotShop, gotItem, gotVariant string
		env.onAdd = func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			gotShop, gotItem, gotVariant = r.Form.Get("shopid"), r.Form.Get("itemid"), r.Form.Get("variant_id")
			w.Header().Set("Content-Type", "application/json;charset=UTF-8")
			_, _ = w.Write([]byte(directCartAddOKBody))
		}
		if _, err := env.store.Cart().Add(ctx, "400231:10000209@20478", 1, &shop.CartAddOptions{OfferID: "555555:666666@offer-sku"}); err != nil {
			t.Fatalf("Add(OfferID) error: %v", err)
		}
		if gotShop != "555555" || gotItem != "666666" || gotVariant != "offer-sku" {
			t.Fatalf("OfferID wire form = (%q, %q, %q)", gotShop, gotItem, gotVariant)
		}

		_, err = env.store.Cart().Add(ctx, "400231:10000209@20478", 0, nil)
		assertShopErrorCode(t, err, shop.ErrInvalidInput)

		for _, tc := range []struct {
			code, msg string
			want      shop.ErrorCode
		}{
			{"1001", "在庫が不足しています", shop.ErrOutOfStock},
			{"2001", "お一人様あたりの購入上限を超えています", shop.ErrQuantityLimit},
			{"401", "認証エラーが発生しました", shop.ErrAuthExpired},
			{"401", "セッションが切れました", shop.ErrAuthExpired},
			{"9999", "システムエラー", shop.ErrStoreError},
		} {
			env.onAdd = func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json;charset=UTF-8")
				_, _ = fmt.Fprintf(w, `{"resultCode":%q,"resultMessage":%q}`, tc.code, tc.msg)
			}
			_, err := env.store.Cart().Add(ctx, "400231:10000209@20478", 1, nil)
			assertShopErrorCode(t, err, tc.want)
		}
	})
}

func TestCartView(t *testing.T) {
	ctx := context.Background()

	t.Run("multi-shop mapping, isBuyLater subtotal accuracy, quoted cookie and scoped deletion roundtrip", func(t *testing.T) {
		env := newMockCartEnv(t,
			storedCookie{Name: "Rz", Value: "stale-rz"},
			storedCookie{Name: "duisurf", Value: "surf-persisted"},
		)
		var seenCookies []string
		env.onCart = func(w http.ResponseWriter, r *http.Request, call int) {
			seenCookies = append(seenCookies, r.Header.Get("Cookie"))
			switch call {
			case 1:
				w.Header().Add("Set-Cookie", `cart-key="quoted=val123"; Domain=.rakuten.co.jp; Path=/; HttpOnly`)
				w.Header().Add("Set-Cookie", `legacy=keep; Domain=.rakuten.co.jp; Path=/`)
				w.Header().Add("Set-Cookie", `legacy_exp=old; Domain=.rakuten.co.jp; Path=/`)
				w.Header().Add("Set-Cookie", `temp=drop; Path=/`)
				w.Header().Set("Location", "/cart/step2")
				w.WriteHeader(http.StatusFound)
			case 2:
				// Non-matching scoped deletions must not clobber legacy; Max-Age=0 and single-digit Expires must delete matching cookies.
				w.Header().Add("Set-Cookie", `legacy=; Expires=Thu, 1-Jan-1970 00:00:00 GMT; Domain=.rakuten.co.jp; Path=/other`)
				w.Header().Add("Set-Cookie", `legacy=; Max-Age=0; Domain=.step.rakuten.co.jp; Path=/`)
				w.Header().Add("Set-Cookie", `legacy_exp=deleted; Expires=Thu, 1-Jan-1970 00:00:00 GMT; Domain=.rakuten.co.jp; Path=/`)
				w.Header().Add("Set-Cookie", `temp=deleted; Max-Age=0; Path=/`)
				w.Header().Set("Location", "/cart/ready")
				w.WriteHeader(http.StatusFound)
			default:
				// SUM & shop 200002 subtotals are skewed by isBuyLater; shop 100001 subtotal is absent; empty item key ignored.
				_, _ = w.Write([]byte(renderCartHTML(t, `{"checkoutUser":{"isLoggedIn":true},"shopDisplayOrder":{"cart":["200002","100001"]},`+
					`"shops":{"100001":{"shopId":100001,"shopName":"Shop One"},"200002":{"shopId":200002,"shopName":"Shop Two"}},`+
					`"shopItems":{`+
					`"200002":{"itemDisplayOrder":["OL-202","OL-201"],"items":{`+
					`"OL-201":{"orderLineId":"OL-201","itemId":5001,"itemName":"Later","price":9999,"quantity":1,"isBuyLater":true},`+
					`"OL-202":{"orderLineId":"OL-202","itemId":5002,"itemName":"T-Shirt","itemUrl":"https://item.rakuten.co.jp/shop2/tshirt/?variantId=v-blk-m","imageUrl":"https://tshop.r10s.jp/shop2/tshirt.jpg","price":2500,"quantity":2,"quantityLimit":10,"shippingFeeType":"FREE","skus":[{"axisName":"カラー","axisChoiceName":"ブラック"},{"axisName":"サイズ","axisChoiceName":"M"}]}}},`+
					`"100001":{"itemDisplayOrder":["OL-101"],"items":{"":{"itemId":999,"price":999,"quantity":1},"OL-101":{"orderLineId":"OL-101","itemId":3001,"itemName":"Green Tea","price":1200,"quantity":1}}}},`+
					`"shopItemSubtotals":{"200002":{"itemTotalPrice":14999},"SUM":{"itemTotalPrice":16199,"itemTotalCount":4}}}`, "csrf-initial")))
			}
		}

		cart, err := env.store.Cart().View(ctx)
		if err != nil {
			t.Fatalf("Cart.View() error: %v", err)
		}
		if len(seenCookies) != 3 || !strings.Contains(seenCookies[0], "Rz=rz-val-1") || strings.Contains(seenCookies[0], "stale-rz") || !strings.Contains(seenCookies[0], "duisurf=surf-persisted") {
			t.Fatalf("hop 1 cookies = %v", seenCookies)
		}
		if final := seenCookies[2]; !strings.Contains(final, `cart-key="quoted=val123"`) || !strings.Contains(final, "legacy=keep") || strings.Contains(final, "temp=") || strings.Contains(final, "legacy_exp=") {
			t.Fatalf("hop 3 Cookie = %q", final)
		}
		if len(cart.Items) != 2 || cart.Subtotal != jpy(6200) {
			t.Fatalf("cart = %+v, want 2 items and 6200 JPY", cart)
		}
		if first := cart.Items[0]; first.Product.ID != "200002:5002@v-blk-m" || first.Quantity != 2 ||
			first.Product.Seller.Name != "Shop Two" || first.Product.VariantInfo.Selected["カラー"] != "ブラック" ||
			first.Product.Attributes["quantityLimit"] != 10 || first.Product.Attributes["shippingFeeType"] != "FREE" {
			t.Fatalf("unexpected first item: %+v", first)
		}
		if second := cart.Items[1]; second.Product.ID != "100001:3001" || second.Product.VariantInfo != nil {
			t.Fatalf("unexpected second item: %+v", second)
		}
	})

	t.Run("HTML body spoof resilience and single-quoted JS CSRF escape decoding", func(t *testing.T) {
		env := newMockCartEnv(t)
		env.onCart = func(w http.ResponseWriter, _ *http.Request, _ int) {
			_, _ = fmt.Fprintf(w, `<!doctype html><html><head><title>window.__INITIAL_STATE__ = {"spoof":1}</title></head><body>
<div data-x='window.__INITIAL_STATE__ = {"spoof":2}'>window.__INITIAL_STATE__ = {"spoof":3};</div>
<script type="application/ld+json">window.__INITIAL_STATE__ = {"spoof":4};</script>
<script>
// window.__INITIAL_STATE__ = {"spoof":5};
/* window.__INITIAL_STATE__ = {"spoof":6}; */
var note = "window.__INITIAL_STATE__ = {\"spoof\":7};";
window.__INITIAL_STATE__ = { not: valid json };
window.__INITIAL_STATE__ = %s;
window.__CHECKOUT_TOKEN__ = 'tok\'\"\/\\\x41\u3042';
</script></body></html>`, multiItemCartJSON)
		}
		var gotCSRF string
		env.onDelete = func(w http.ResponseWriter, r *http.Request, _ int) {
			gotCSRF = r.Header.Get("x-csrf-token")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(emptyCartJSON))
		}
		if _, err := env.store.Cart().Remove(ctx, "OL-1"); err != nil || gotCSRF != "tok'\"/\\Aあ" {
			t.Fatalf("Remove with spoofed HTML: err=%v csrf=%q", err, gotCSRF)
		}
	})

	t.Run("login-host redirect and isLoggedIn=false trigger cookie refresh retry-once", func(t *testing.T) {
		env := newMockCartEnv(t, storedCookie{Name: "stale_checkout", Value: "old-session"})
		var seen []string
		env.onCart = func(w http.ResponseWriter, r *http.Request, _ int) {
			c := r.Header.Get("Cookie")
			seen = append(seen, c)
			if !strings.Contains(c, "Rz=rz-fresh") {
				w.Header().Set("Location", "https://grp01.id.rakuten.co.jp/rms/nid/login?service_id=i117")
				w.WriteHeader(http.StatusFound)
				return
			}
			_, _ = w.Write([]byte(renderCartHTML(t, emptyCartJSON, "tok-ok")))
		}
		cart, err := env.store.Cart().View(ctx)
		if err != nil || len(seen) != 2 || env.tokenCalls != 3 ||
			!strings.Contains(seen[0], "stale_checkout=old-session") || strings.Contains(seen[1], "stale_checkout=old-session") ||
			cart.Items == nil || len(cart.Items) != 0 || cart.Subtotal != jpy(0) {
			t.Fatalf("retry state wrong: err=%v tokens=%d seen=%v cart=%+v", err, env.tokenCalls, seen, cart)
		}

		env2 := newMockCartEnv(t)
		env2.onCart = func(w http.ResponseWriter, _ *http.Request, _ int) {
			_, _ = w.Write([]byte(renderCartHTML(t, `{"checkoutUser":{"isLoggedIn":false}}`, "")))
		}
		_, err = env2.store.Cart().View(ctx)
		assertShopErrorCode(t, err, shop.ErrAuthExpired)
	})

	t.Run("untrusted redirect host rejected without contact and redirect loop capped", func(t *testing.T) {
		foreignHit := false
		foreignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { foreignHit = true }))
		defer foreignSrv.Close()

		env := newMockCartEnv(t)
		env.onCart = func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Location", foreignSrv.URL+"/steal")
			w.WriteHeader(http.StatusFound)
		}
		_, err := env.store.Cart().View(ctx)
		assertShopErrorCode(t, err, shop.ErrStoreError)
		if foreignHit {
			t.Fatal("foreign host must never be contacted")
		}

		loopEnv := newMockCartEnv(t)
		loopEnv.onCart = func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Location", "/cart/loop")
			w.WriteHeader(http.StatusFound)
		}
		_, err = loopEnv.store.Cart().View(ctx)
		assertShopErrorCode(t, err, shop.ErrStoreError)
		if loopEnv.cartGets != maxCartRedirects+1 {
			t.Fatalf("cartGets = %d, want %d", loopEnv.cartGets, maxCartRedirects+1)
		}
	})
}

func TestCartRemoveAndTabIDPropagation(t *testing.T) {
	ctx := context.Background()

	t.Run("single-item remove sends UI-API headers, actionLog.tabId fallback, and skips refresh", func(t *testing.T) {
		env := newMockCartEnv(t)
		withTab := strings.Replace(multiItemCartJSON, "{", `{"uiControl":{"actionLog":{"tabId":"T-actionlog-tab"}},`, 1)
		env.onCart = func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Add("Set-Cookie", `cart-key="ck=abc"; Path=/`)
			_, _ = w.Write([]byte(renderCartHTML(t, withTab, "csrf-0")))
		}
		var gotPath string
		env.onDelete = func(w http.ResponseWriter, r *http.Request, _ int) {
			gotPath = r.URL.Path
			if r.Header.Get("x-client-id") != "dui-sp" || !uuidV4Re.MatchString(r.Header.Get("x-co-request-id")) ||
				r.Header.Get("x-client-tab-id") != "T-actionlog-tab" || r.Header.Get("x-csrf-token") != "csrf-0" ||
				r.Header.Get("Origin") != env.srv.URL || r.Header.Get("Referer") != env.srv.URL+"/cart/" ||
				!strings.Contains(r.Header.Get("Cookie"), `cart-key="ck=abc"`) {
				t.Errorf("unexpected UI-API headers: %v", r.Header)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"shopDisplayOrder":{"cart":["400231"]},"shops":{"400231":{"shopName":"Test Shop"}},"shopItems":{"400231":{"itemDisplayOrder":["OL-1"],"items":{"OL-1":{"orderLineId":"OL-1","itemId":10000209,"itemName":"Item Red","itemUrl":"https://item.rakuten.co.jp/test/item/?variantId=v-red","price":1000,"quantity":1}}}},"shopItemSubtotals":{"400231":{"itemTotalPrice":1000}}}`))
		}

		cart, err := env.store.Cart().Remove(ctx, "400231:10000209@v-blue")
		if err != nil || gotPath != "/cart/shops/400231/items/OL-2" || env.cartGets != 1 ||
			len(cart.Items) != 1 || cart.Items[0].Product.ID != "400231:10000209@v-red" || cart.Subtotal != jpy(1000) {
			t.Fatalf("single remove: err=%v path=%q gets=%d cart=%+v", err, gotPath, env.cartGets, cart)
		}
	})

	t.Run("multi-shop remove aggregatedShops completeness vs refresh fallback", func(t *testing.T) {
		env := newMockCartEnv(t)
		var aggShops []string
		env.onCart = func(w http.ResponseWriter, _ *http.Request, call int) {
			if call == 1 {
				_, _ = w.Write([]byte(renderCartHTML(t, multiShopCartJSON, "csrf-0")))
				return
			}
			_, _ = w.Write([]byte(renderCartHTML(t, shop100OnlyJSON, "csrf-1")))
		}
		env.onDelete = func(w http.ResponseWriter, r *http.Request, _ int) {
			var body deleteCartItemRequest
			_ = json.NewDecoder(r.Body).Decode(&body)
			aggShops = body.AggregatedShops
			w.Header().Set("Content-Type", "application/json")
			// Incomplete response (omits shops and shopItemSubtotals) -> triggers GET /cart/ refresh.
			_, _ = w.Write([]byte(`{"shopDisplayOrder":{"cart":["100"]},"shopItems":{"100":{"itemDisplayOrder":["OL-100"],"items":{"OL-100":{"orderLineId":"OL-100","itemId":10,"itemName":"One","price":1000,"quantity":1}}}}}`))
		}
		cart, err := env.store.Cart().Remove(ctx, "OL-200")
		if err != nil || strings.Join(aggShops, ",") != "200,100" || env.cartGets != 2 || len(cart.Items) != 1 || cart.Items[0].Product.Seller.Name != "Shop 100" {
			t.Fatalf("incomplete remove: err=%v agg=%v gets=%d cart=%+v", err, aggShops, env.cartGets, cart)
		}

		// Complete DELETE response skips refresh.
		env2 := newMockCartEnv(t)
		env2.onCart = func(w http.ResponseWriter, _ *http.Request, _ int) {
			_, _ = w.Write([]byte(renderCartHTML(t, multiShopCartJSON, "csrf-0")))
		}
		env2.onDelete = func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(shop100OnlyJSON))
		}
		cart2, err := env2.store.Cart().Remove(ctx, "OL-200")
		if err != nil || env2.cartGets != 1 || len(cart2.Items) != 1 || cart2.Subtotal != jpy(1000) {
			t.Fatalf("complete remove: err=%v gets=%d cart=%+v", err, env2.cartGets, cart2)
		}
	})

	t.Run("partial-delete details, CSRF/tabID rotation, ErrNotFound, and UI-API error mapping", func(t *testing.T) {
		env := newMockCartEnv(t)
		withTab := strings.Replace(multiItemCartJSON, "{", `{"uiControl":{"clientTabId":"T-initial","actionLog":{"tabId":"T-ignored"}},`, 1)
		env.onCart = func(w http.ResponseWriter, _ *http.Request, _ int) {
			_, _ = w.Write([]byte(renderCartHTML(t, withTab, "csrf-a")))
		}
		var seenCSRFs, seenTabs []string
		env.onDelete = func(w http.ResponseWriter, r *http.Request, call int) {
			seenCSRFs = append(seenCSRFs, r.Header.Get("x-csrf-token"))
			seenTabs = append(seenTabs, r.Header.Get("x-client-tab-id"))
			w.Header().Set("Content-Type", "application/json")
			if call == 1 {
				w.Header().Set("x-csrf-token", "csrf-rot-1")
				_, _ = w.Write([]byte(`{"clientTabId":"T-rotated"}`))
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"errorType":"SYSTEM_ERROR","errorCode":"E500","errorMessage":"boom"}}`))
		}

		_, err := env.store.Cart().Remove(ctx, "400231:10000209")
		var se *shop.Error
		if !errors.As(err, &se) || se.Code != shop.ErrStoreError || !strings.Contains(se.Message, "E500") ||
			se.Details["removedCount"] != 1 || se.Details["totalMatched"] != 2 || se.Details["failedOrderLineId"] != "OL-2" ||
			strings.Join(seenCSRFs, ",") != "csrf-a,csrf-rot-1" || strings.Join(seenTabs, ",") != "T-initial,T-rotated" {
			t.Fatalf("partial delete: err=%+v csrf=%v tabs=%v", err, seenCSRFs, seenTabs)
		}

		_, err = env.store.Cart().Remove(ctx, "   ")
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
		for _, missing := range []string{"OL-MISSING", "400231:10000209@v-green", "400231:99999999", "OL-3"} {
			_, err = env.store.Cart().Remove(ctx, missing)
			assertShopErrorCode(t, err, shop.ErrNotFound)
		}

		env.onDelete = func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":{"errorCode":"PURCHASE_LIMIT_EXCEEDED","errorMessage":"too many"}}`))
		}
		_, err = env.store.Cart().Remove(ctx, "OL-1")
		assertShopErrorCode(t, err, shop.ErrQuantityLimit)

		// Non-quantity limit errors (e.g. CARD_LIMIT_EXCEEDED) must stay ErrStoreError.
		env.onDelete = func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = w.Write([]byte(`{"error":{"errorType":"CARD_LIMIT_EXCEEDED","errorMessage":"card limit"}}`))
		}
		_, err = env.store.Cart().Remove(ctx, "OL-1")
		assertShopErrorCode(t, err, shop.ErrStoreError)

		// Post-delete refresh with nil checkoutUser must fail with ErrAuthExpired.
		env.onCart = func(w http.ResponseWriter, _ *http.Request, call int) {
			if call == 1 {
				_, _ = w.Write([]byte(renderCartHTML(t, `{"checkoutUser":{"isLoggedIn":true},"uiControl":{"clientTabId":"T-1"},"shopDisplayOrder":{"cart":["400231"]},"shops":{"400231":{"shopId":400231}},"shopItems":{"400231":{"itemDisplayOrder":["OL-1"],"items":{"OL-1":{"orderLineId":"OL-1","itemId":10000209,"price":100,"quantity":1}}}}}`, "csrf-1")))
				return
			}
			_, _ = w.Write([]byte(renderCartHTML(t, `{"shopDisplayOrder":{"cart":[]},"shopItems":{}}`, "csrf-2")))
		}
		env.onDelete = func(w http.ResponseWriter, _ *http.Request, _ int) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"error":false}`)) // non-object error must not break parsing
		}
		_, err = env.store.Cart().Remove(ctx, "OL-1")
		assertShopErrorCode(t, err, shop.ErrAuthExpired)
	})

	t.Run("cookie security: rejects foreign domain, CRLF, and path-mismatched cookies", func(t *testing.T) {
		env := newMockCartEnv(t)
		// Also seed a corrupted persisted CheckoutCookie containing CRLF to ensure it is never sent.
		auth, err := env.store.loadAuth()
		if err != nil {
			t.Fatalf("loadAuth: %v", err)
		}
		auth.CheckoutCookies = []storedCookie{
			{Name: "badctl", Value: "abc\r\nX-Injected: 1", Domain: ".rakuten.co.jp", Path: "/"},
		}
		if err := env.store.saveAuth(auth); err != nil {
			t.Fatalf("saveAuth: %v", err)
		}
		env.onCart = func(w http.ResponseWriter, r *http.Request, _ int) {
			w.Header().Add("Set-Cookie", "evil=1; Domain=evil.example.com; Path=/")
			w.Header().Add("Set-Cookie", "bad name=1; Path=/")
			w.Header().Add("Set-Cookie", "scoped=only-other; Path=/other")
			w.Header().Add("Set-Cookie", "ok=good; Path=/")
			_, _ = w.Write([]byte(renderCartHTML(t, `{"checkoutUser":{"isLoggedIn":true},"error":false,"uiControl":{"clientTabId":"T-cookie-sec"},"shopDisplayOrder":{"cart":["400231"]},"shops":{"400231":{"shopId":400231}},"shopItems":{"400231":{"itemDisplayOrder":["OL-1"],"items":{"OL-1":{"orderLineId":"OL-1","itemId":10000209,"price":100,"quantity":1}}}}}`, "csrf-sec")))
		}
		var seenCookie, seenTab string
		env.onDelete = func(w http.ResponseWriter, r *http.Request, _ int) {
			seenCookie = r.Header.Get("Cookie")
			seenTab = r.Header.Get("x-client-tab-id")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"shopDisplayOrder":{"cart":[]},"shopItems":{}}`))
		}
		if _, err := env.store.Cart().Remove(ctx, "OL-1"); err != nil {
			t.Fatalf("Remove: %v", err)
		}
		if !strings.Contains(seenCookie, "ok=good") || strings.Contains(seenCookie, "evil=") ||
			strings.Contains(seenCookie, "bad") || strings.Contains(seenCookie, "scoped=") || seenTab != "T-cookie-sec" {
			t.Fatalf("cookie/tab leak or drop: cookie=%q tab=%q", seenCookie, seenTab)
		}
	})
}

func TestCartClear(t *testing.T) {
	ctx := context.Background()

	t.Run("multi-shop clear skips buy-later and tolerates idempotent 404", func(t *testing.T) {
		env := newMockCartEnv(t)
		env.onCart = func(w http.ResponseWriter, _ *http.Request, call int) {
			if call == 1 {
				_, _ = w.Write([]byte(renderCartHTML(t, `{"checkoutUser":{"isLoggedIn":true},"shopDisplayOrder":{"cart":["200","100"]},"shops":{"100":{"shopId":100},"200":{"shopId":200}},"shopItems":{"200":{"itemDisplayOrder":["OL-B2","OL-B1"],"items":{"OL-B1":{"orderLineId":"OL-B1","itemId":21,"price":100,"quantity":1},"OL-B2":{"orderLineId":"OL-B2","itemId":22,"price":200,"quantity":1}}},"100":{"itemDisplayOrder":["OL-A1","OL-LATER"],"items":{"OL-A1":{"orderLineId":"OL-A1","itemId":11,"price":300,"quantity":1},"OL-LATER":{"orderLineId":"OL-LATER","itemId":12,"price":400,"quantity":1,"isBuyLater":true}}}}}`, "csrf-start")))
				return
			}
			_, _ = w.Write([]byte(renderCartHTML(t, emptyCartJSON, "csrf-end")))
		}
		var paths, csrfs []string
		env.onDelete = func(w http.ResponseWriter, r *http.Request, call int) {
			paths = append(paths, r.URL.Path)
			csrfs = append(csrfs, r.Header.Get("x-csrf-token"))
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("x-csrf-token", fmt.Sprintf("csrf-%d", call))
			if strings.HasSuffix(r.URL.Path, "/OL-B1") {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":{"errorType":"ITEM_NOT_FOUND","errorMessage":"already deleted"}}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
		}

		cart, err := env.store.Cart().Clear(ctx)
		if err != nil || strings.Join(paths, ",") != "/cart/shops/200/items/OL-B2,/cart/shops/200/items/OL-B1,/cart/shops/100/items/OL-A1" ||
			strings.Join(csrfs, ",") != "csrf-start,csrf-1,csrf-2" || cart.Items == nil || len(cart.Items) != 0 || cart.Subtotal != jpy(0) {
			t.Fatalf("Clear: err=%v paths=%v csrfs=%v cart=%+v", err, paths, csrfs, cart)
		}
	})

	t.Run("empty cart is a no-op", func(t *testing.T) {
		env := newMockCartEnv(t)
		cart, err := env.store.Cart().Clear(ctx)
		if err != nil || env.deleteCalls != 0 || cart.Items == nil || len(cart.Items) != 0 || cart.Subtotal != jpy(0) {
			t.Fatalf("Clear(empty) = (%+v, %v), deleteCalls=%d", cart, err, env.deleteCalls)
		}
	})
}
