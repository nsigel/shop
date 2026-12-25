package rakuten

import (
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/saucesteals/shop"
)

const minimalSearchBody = `{"dynamicSearchInfo":{"data":{"modules":[{"id":"ichiba_search","type":"ichiba_search","data":{"pagination":{"numFound":1},"items":[{"code":"10000209","name":"Matcha","price":1980,"shop":{"id":400231,"name":"Matcha Shop"}}]}}]}}}`

func TestProviderMetaAndDetect(t *testing.T) {
	ctx := context.Background()
	p := &Provider{}

	if p.Name() != "rakuten" || p.DetectCost() != shop.DetectCostFree {
		t.Fatalf("Name=%q DetectCost=%v", p.Name(), p.DetectCost())
	}

	wantInfo := shop.StoreInfo{
		Name: "Rakuten Ichiba", Domain: "rakuten.co.jp",
		Provider: "rakuten", Country: "JP", Currency: "JPY",
	}
	valid := []string{
		"rakuten", "RAKUTEN", "  rakuten.co.jp  ", "rakuten.co.jp", "www.rakuten.co.jp",
		"ichiba.rakuten.co.jp", "item.rakuten.co.jp", "search.rakuten.co.jp",
		"sp.cart.step.rakuten.co.jp", "cart.step.rakuten.co.jp",
		"https://rakuten.co.jp", "http://www.rakuten.co.jp/category/",
		"https://item.rakuten.co.jp/shopname/item123/?s-id=test",
	}
	for _, h := range valid {
		if info, err := p.Detect(ctx, h); err != nil || info == nil || *info != wantInfo {
			t.Errorf("Detect(%q) = (%+v, %v), want %+v", h, info, err, wantInfo)
		}
	}

	invalid := []string{
		"", "   ", "amazon.co.jp", "rakuten.com", "evilrakuten.co.jp",
		"rakuten.co.jp.evil.com", "books.rakuten.co.jp",
		"https://rakuten.co.jp:443", "https://rakuten.co.jp:8080/path",
		"https://user@rakuten.co.jp", "https://user:pass@www.rakuten.co.jp",
		"ftp://rakuten.co.jp", "javascript://rakuten.co.jp",
	}
	for _, h := range invalid {
		if info, err := p.Detect(ctx, h); err != nil || info != nil {
			t.Errorf("Detect(%q) = (%+v, %v), want (nil, nil)", h, info, err)
		}
	}
}

func TestProviderStoreAndClientIsolation(t *testing.T) {
	ctx := context.Background()
	p := &Provider{}

	_, err := p.Store(ctx, "amazon.co.jp", t.TempDir())
	assertShopErrorCode(t, err, shop.ErrStoreNotFound)

	st, err := p.Store(ctx, "item.rakuten.co.jp", t.TempDir())
	if err != nil {
		t.Fatalf("Store(valid) error: %v", err)
	}
	wantInfo := shop.StoreInfo{
		Name: "Rakuten Ichiba", Domain: "rakuten.co.jp",
		Provider: "rakuten", Country: "JP", Currency: "JPY",
	}
	if st.Info() != wantInfo {
		t.Fatalf("Info() = %+v, want %+v", st.Info(), wantInfo)
	}
	wantCaps := shop.Capabilities{
		Search: true, Reviews: true, Offers: true, Variants: true, Cart: true,
		Checkout: true, Addresses: true, PaymentMethods: true, ShippingOptions: true, Coupons: true,
	}
	if st.Capabilities() != wantCaps {
		t.Fatalf("Capabilities() = %+v, want %+v", st.Capabilities(), wantCaps)
	}

	redirectFollowed := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirected" {
			redirectFollowed = true
			return
		}
		w.Header().Add("Set-Cookie", "sid=secret; Path=/")
		w.Header().Set("Location", "/redirected")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()

	jar, _ := cookiejar.New(nil)
	caller := &http.Client{Transport: srv.Client().Transport, Timeout: 0, Jar: jar}
	s, err := New(t.TempDir(), caller)
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	s.endpoints.guestBFFBaseURL = srv.URL + "/mobile-bff/"

	_, err = s.Search(ctx, &shop.SearchQuery{Query: "matcha"})
	assertShopErrorCode(t, err, shop.ErrStoreError)

	srvURL, _ := url.Parse(srv.URL)
	if caller.Timeout != 0 || caller.Jar != jar || caller.CheckRedirect != nil {
		t.Fatalf("New mutated caller http.Client: %+v", caller)
	}
	if redirectFollowed || len(jar.Cookies(srvURL)) != 0 {
		t.Fatalf("redirectFollowed=%v jarCookies=%v", redirectFollowed, jar.Cookies(srvURL))
	}
}

func TestGuestBFFTransport(t *testing.T) {
	ctx := context.Background()

	t.Run("207 multi-status and guest headers", func(t *testing.T) {
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/mobile-bff/dynamic/search/v1" ||
				r.Header.Get("x-clientid") != clientID || r.Header.Get("Accept-Language") != "ja-JP" ||
				r.Header.Get("User-Agent") != ichibaAppUserAgent || r.Header.Get("Authorization") != "" {
				t.Errorf("unexpected request %s %s headers=%v", r.Method, r.URL.Path, r.Header)
			}
			writeBFF(w, http.StatusMultiStatus, "partial", minimalSearchBody)
		})
		res, err := s.Search(ctx, &shop.SearchQuery{Query: "matcha"})
		if err != nil || len(res.Products) != 1 || res.Products[0].Title != "Matcha" {
			t.Fatalf("Search() = (%+v, %v)", res, err)
		}
	})

	t.Run("gzip response with DisableCompression transport", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = fmt.Fprintf(gz, `{"status":"SUCCESS","body":%s}`, minimalSearchBody)
			_ = gz.Close()
		}))
		defer srv.Close()

		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.DisableCompression = true
		s, err := New(t.TempDir(), &http.Client{Transport: tr})
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		s.endpoints.guestBFFBaseURL = srv.URL + "/mobile-bff/"

		res, err := s.Search(ctx, &shop.SearchQuery{Query: "matcha"})
		if err != nil || len(res.Products) != 1 || res.Products[0].Title != "Matcha" {
			t.Fatalf("Search() gzip = (%+v, %v)", res, err)
		}
	})

	t.Run("guest HTTP and feature error mapping", func(t *testing.T) {
		for _, tc := range []struct {
			httpStatus, featCode int
			want                 shop.ErrorCode
		}{
			{http.StatusUnauthorized, 0, shop.ErrAuthRequired},
			{http.StatusForbidden, 0, shop.ErrStoreError},
			{http.StatusTooManyRequests, 0, shop.ErrRateLimited},
			{http.StatusInternalServerError, 0, shop.ErrStoreError},
			{http.StatusMultiStatus, 401, shop.ErrAuthRequired},
			{http.StatusMultiStatus, 403, shop.ErrStoreError},
			{http.StatusMultiStatus, 404, shop.ErrNotFound},
			{http.StatusMultiStatus, 429, shop.ErrRateLimited},
			{http.StatusMultiStatus, 400, shop.ErrInvalidInput},
			{http.StatusMultiStatus, 503, shop.ErrStoreError},
		} {
			s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
				if tc.featCode == 0 {
					w.WriteHeader(tc.httpStatus)
					return
				}
				writeBFF(w, tc.httpStatus, "error", fmt.Sprintf(`{"dynamicSearchInfo":{"error":{"code":%d,"message":"boom"}}}`, tc.featCode))
			})
			_, err := s.Search(ctx, &shop.SearchQuery{Query: "matcha"})
			assertShopErrorCode(t, err, tc.want)
		}
	})
}
