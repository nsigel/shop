package rakuten_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/saucesteals/shop"
	"github.com/saucesteals/shop/provider/rakuten"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestProviderDetect(t *testing.T) {
	p := &rakuten.Provider{}
	ctx := context.Background()

	for _, handle := range []string{"rakuten", "rakuten.co.jp", "https://item.rakuten.co.jp/shop/item/"} {
		info, err := p.Detect(ctx, handle)
		if err != nil || info == nil || info.Domain != "rakuten.co.jp" || info.Currency != "JPY" {
			t.Fatalf("Detect(%q) = (%+v, %v)", handle, info, err)
		}
	}
	for _, handle := range []string{"amazon.co.jp", "evil-rakuten.co.jp", ""} {
		info, err := p.Detect(ctx, handle)
		if err != nil || info != nil {
			t.Fatalf("Detect(%q) = (%+v, %v), want nil", handle, info, err)
		}
	}
}

func TestRakutenAdapter(t *testing.T) {
	ctx := context.Background()
	hc := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body string
			switch r.URL.Path {
			case "/mobile-bff/dynamic/search/v1":
				body = `{"body":{"dynamicSearchInfo":{"data":{"modules":[{"id":"ichiba_search","data":{"pagination":{"numFound":2,"subset":2},"items":[{"code":"100001","name":"Uji Matcha","price":1980,"shop":{"id":200001,"name":"Kyoto Tea"}},{"code":"100002","name":"Uji Matcha","price":1850,"shop":{"id":200002,"name":"Osaka Tea"}}]}}]}}}}`
			case "/mobile-bff/itemscreen/get/v16":
				body = `{"body":{"itemInfo":{"data":{"title":"Uji Matcha","inventoryType":2,"variantSelectors":[{"key":"size","label":"Size","values":[{"value":"30g","label":"30g"}]}],"variants":[{"skuId":"tin-30g","taxIncludedStandardPrice":1980,"quantity":5,"selectorValues":[{"key":"size","value":"30g"}],"articleNumber":{"value":"4901234567890"}}]}},"shopInfo":{"data":{"shopId":200001,"shopName":"Kyoto Tea"}}}}`
			case "/mobile-bff/review/list/v3":
				body = `{"body":{"reviewListInfo":{"data":{"summary":{"total":1,"pageCount":1,"evaluationTotals":[{"evaluationNumber":5,"count":1}]},"reviews":[{"nickname":"hanako","theme":"Great","body":"Smooth","userEvaluation":5,"regTime":"2026-04-01","buyFlag":1}]}}}}`
			default:
				return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
			return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}),
	}

	store, err := rakuten.New(t.TempDir(), hc)
	if err != nil {
		t.Fatal(err)
	}

	sr, err := store.Search(ctx, &shop.SearchQuery{Query: "Matcha"})
	if err != nil || len(sr.Products) != 2 {
		t.Fatalf("Search: %+v, %v", sr, err)
	}

	prod, err := store.Product(ctx, "200001:100001")
	if err != nil || prod.Price == nil || prod.Price.Amount != 1980 || prod.Price.Currency != "JPY" {
		t.Fatalf("Product: %+v, %v", prod, err)
	}

	vars, err := store.Variants(ctx, "200001:100001")
	if err != nil || len(vars.Dimensions) != 1 || len(vars.Combinations) != 1 {
		t.Fatalf("Variants: %+v, %v", vars, err)
	}

	revs, err := store.Reviews(ctx, "200001:100001", nil)
	if err != nil || len(revs.Reviews) != 1 || revs.Rating.Stars == nil {
		t.Fatalf("Reviews: %+v, %v", revs, err)
	}

	offers, err := store.Offers(ctx, "200001:100001", nil)
	if err != nil || len(offers.Offers) != 2 {
		t.Fatalf("Offers: %+v, %v", offers, err)
	}

	_, err = store.WhoAmI(ctx)
	var se *shop.Error
	if !errors.As(err, &se) || se.Code != shop.ErrAuthRequired {
		t.Fatalf("unauthenticated WhoAmI err = %v, want ErrAuthRequired", err)
	}
}
