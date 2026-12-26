package rakuten

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/saucesteals/shop"
)

func newTestStore(t *testing.T, handler http.HandlerFunc) *Store {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	s, err := New(t.TempDir(), srv.Client())
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	s.endpoints.guestBFFBaseURL = srv.URL + "/mobile-bff/"
	return s
}

func staticStore(t *testing.T, code int, status, body string) *Store {
	t.Helper()
	return newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
		writeBFF(w, code, status, body)
	})
}

func assertShopErrorCode(t *testing.T, err error, want shop.ErrorCode) {
	t.Helper()
	var se *shop.Error
	if !errors.As(err, &se) || se.Code != want {
		t.Fatalf("err = %v, want shop.ErrorCode %q", err, want)
	}
}

func writeBFF(w http.ResponseWriter, code int, status, body string) {
	w.Header().Set("Content-Type", "application/json")
	if code != 0 {
		w.WriteHeader(code)
	}
	_, _ = fmt.Fprintf(w, `{"status":%q,"body":%s}`, status, body)
}

func decodeReq(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	return m
}

func featParams(req map[string]any, feature string) map[string]any {
	return req["features"].(map[string]any)[feature].(map[string]any)["params"].(map[string]any)
}

func jpy(yen int64) shop.Money { return shop.Money{Amount: yen, Currency: "JPY"} }
func ptr[T any](v T) *T        { return &v }

const sampleItemScreenBody = `{
	"shopInfo":{"data":{"shopId":384677,"shopName":"楽天モバイル公式 楽天市場店","shopURL":"https://www.rakuten.co.jp/rakutenmobile-store","is39Shop":true}},
	"shippingInfo":{"data":{}},
	"itemInfo":{"data":{
		"itemCode":"rakutenmobile-store:10001910","manageNumber":"iphone-17e","title":"Apple iPhone 17e SIMフリー",
		"itemUrl":"https://item.rakuten.co.jp/rakutenmobile-store/iphone-17e/",
		"productDescription":"<center><p><b>iPhone がおトクに!</b><br>キャンペーン開催中 &amp; 送料無料</p></center><script>alert(1)</script><p>新品・未開封</p>",
		"salesDescription":"<div>Fallback description</div>","inventoryType":2,
		"images":["https://tshop.r10s.jp/item/main.jpg","https://image.rakuten.co.jp/item/pink.jpg"],
		"displayPrice":{"standard":{"minimumPrice":133400.0}},
		"displayPoint":{"standard":{"minimumPointsCalculation":{"value":1212.0}}},
		"defaultShipping":{"standard":{"isFreeShipping":true}},
		"review":{"average":4.47,"count":51},
		"variantSelectors":[
			{"key":"Key0","label":"容量","values":[{"label":"256GB","value":"256GB"},{"label":"512GB","value":"512GB"}]},
			{"key":"カラー","label":"カラー","values":[{"label":"ソフトピンク","value":"ソフトピンク"},{"label":"ブラック","value":"ブラック"}]}
		],
		"variants":[
			{"skuId":"r-sku00000001","standardPrice":"133400","taxIncludedStandardPrice":133400.0,"quantity":0,"backOrderFlag":false,"images":["https://image.rakuten.co.jp/item/black.jpg"],"selectorValues":[{"key":"Key0","value":"256GB"},{"key":"カラー","value":"ブラック"}],"articleNumber":{"value":"4549995677485"},"attributes":[{"name":"ブランド名","values":["アップル"]}],"shipping":{"postageIncluded":true,"singleItemShipping":0},"deliveryCaption":"3日程度で商品を発送"},
			{"skuId":"r-sku00000003","standardPrice":"133400","taxIncludedStandardPrice":133400.0,"quantity":21,"backOrderFlag":false,"images":["https://image.rakuten.co.jp/item/pink.jpg"],"selectorValues":[{"key":"Key0","value":"256GB"},{"key":"カラー","value":"ソフトピンク"}],"articleNumber":{"value":"4549995677584"},"attributes":[{"name":"ブランド名","values":["アップル"]},{"name":"SIMフリー","values":["有"]}],"shipping":{"postageIncluded":true,"singleItemShipping":0},"deliveryCaption":"3日程度で商品を発送"},
			{"skuId":"r-sku00000006","standardPrice":"155600","quantity":0,"backOrderFlag":true,"images":["https://image.rakuten.co.jp/item/pink512.jpg"],"selectorValues":[{"key":"Key0","value":"512GB"},{"key":"カラー","value":"ソフトピンク"}],"articleNumber":{"value":"4549995677737"},"attributes":[{"name":"メーカー名","values":["Apple Japan"]}],"shipping":{"postageIncluded":true,"singleItemShipping":0},"deliveryCaption":"取り寄せ 1週間"}
		]
	}}
}`

func TestCatalogInputAndPaginationValidation(t *testing.T) {
	ctx := context.Background()
	s, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	for _, id := range []string{
		"", "12345", "12345:", ":12345", "0:100", "100:0", "-1:100", "100:-5",
		"+100:200", "abc:200", "100:xyz", "100:200:300", " 100:200", "100:200 ",
		"100:200@", "100:200@a b", "100:200@a\tb", "100:200@a\nb", "100:200@a\x00b",
		"9999999999999999999999999:1",
	} {
		_, err := s.Product(ctx, id)
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
	}

	for _, tc := range []struct {
		q    *shop.SearchQuery
		want shop.ErrorCode
	}{
		{nil, shop.ErrInvalidInput},
		{&shop.SearchQuery{}, shop.ErrInvalidInput},
		{&shop.SearchQuery{Query: "   "}, shop.ErrInvalidInput},
		{&shop.SearchQuery{Query: "iphone", Cursor: "abc"}, shop.ErrNotSupported},
		{&shop.SearchQuery{Query: "iphone", Sort: "invalid"}, shop.ErrInvalidInput},
		{&shop.SearchQuery{Query: "iphone", MinPrice: ptr(int64(-1))}, shop.ErrInvalidInput},
		{&shop.SearchQuery{Query: "iphone", MinPrice: ptr(int64(5000)), MaxPrice: ptr(int64(1000))}, shop.ErrInvalidInput},
		{&shop.SearchQuery{Query: "iphone", MinRating: ptr(5.5)}, shop.ErrInvalidInput},
		{&shop.SearchQuery{Query: "iphone", MinRating: ptr(math.NaN())}, shop.ErrInvalidInput},
		{&shop.SearchQuery{Query: "iphone", MinRating: ptr(math.Inf(1))}, shop.ErrInvalidInput},
		{&shop.SearchQuery{Query: "iphone", Page: -1}, shop.ErrInvalidInput},
		{&shop.SearchQuery{Query: "iphone", Page: 1001}, shop.ErrInvalidInput},
		{&shop.SearchQuery{Query: "iphone", PageSize: -5}, shop.ErrInvalidInput},
	} {
		_, err := s.Search(ctx, tc.q)
		assertShopErrorCode(t, err, tc.want)
	}

	for _, q := range []*shop.ReviewsQuery{
		{Rating: ptr(0)}, {Rating: ptr(6)}, {Sort: "bogus"}, {Page: -1}, {Page: 101}, {PageSize: -1},
	} {
		_, err := s.Reviews(ctx, "384677:10001910", q)
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
	}

	for _, q := range []*shop.OffersQuery{
		{Condition: "mint"}, {Page: -1}, {Page: 1001}, {PageSize: -1},
	} {
		_, err := s.Offers(ctx, "384677:10001910", q)
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
	}
}

func TestSearchBehavior(t *testing.T) {
	ctx := context.Background()

	t.Run("params facets filters and item mapping", func(t *testing.T) {
		var gotParams map[string]any
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/mobile-bff/dynamic/search/v1" {
				t.Errorf("path = %s", r.URL.Path)
			}
			gotParams = featParams(decodeReq(t, r), "dynamicSearchInfo")
			writeBFF(w, 0, "SUCCESS", `{"dynamicSearchInfo":{"data":{"modules":[
				{"id":"ichiba_filters_recommended","type":"ichiba_filters","data":{"title":"おすすめ","filters":[{"id":"rec","options":[{"param":"brand_tags","title":"Rec","value":"9999"}]}]}},
				{"id":"ichiba_filters_shipping_fee","type":"ichiba_filters","data":{"title":"送料","filters":[{"id":"ship","title":"送料","options":[{"title":"すべて"},{"param":"filters","title":"送料無料","value":"free_shipping"},{"param":"filters","title":"送料無料ライン","value":"fs_fsl"}]}]}},
				{"id":"brand_filter","type":"brand_filter","data":{"brandName":"apple","brandTags":["1002851"],"labels":{"banner.filter.title":"ブランド公式"}}},
				{"id":"ichiba_filters_brand_dup","type":"ichiba_filters","data":{"title":"ブランド","filters":[{"id":"dup","options":[{"param":"brand_tags","title":"Dup","value":"1002851"}]}]}},
				{"id":"genre_tree","type":"genre_tree","data":{"parentCategory":{"children":[{"id":564500,"name":"スマホ","count":100},{"id":100026,"name":"PC","count":50}]}}},
				{"id":"ichiba_search","type":"ichiba_search","data":{"pagination":{"numFound":150},"items":[
					{"code":"10001910","name":"Apple iPhone 17e","price":133400,"originalItemUrl":"https://item.rakuten.co.jp/rm/iphone-17e/","url":"https://ad.rakuten.co.jp/rpp","productUrl":"https://product.rakuten.co.jp/p/","rancode":"1001","variantId":"v1","images":[{"url":"https://img.r10s.jp/a.jpg"}],"review":{"score":4.47,"numReviews":51},"point":{"count":1212},"shipping":{"price":0},"shop":{"id":384677,"name":"楽天モバイル公式"},"itemOptions":{"shop39":true,"superDeal":true,"cpc":{"type":"rpp"}}},
					{"code":"10011663","name":"iPhone 15 Preorder","price":68000,"url":"https://item.rakuten.co.jp/mywit/15/","images":[{"resizableUrl":"https://img.r10s.jp/15.jpg?_ex=${width}x${height}"}],"shipping":{"price":550},"shop":{"id":383792,"name":"MyWiT"},"itemOptions":{"preOrder":true}},
					{"code":"10099999","name":"Beyond pageSize","price":10000,"shop":{"id":999}}
				]}}
			]}}}`)
		})

		res, err := s.Search(ctx, &shop.SearchQuery{
			Query: "iphone", Page: 2, PageSize: 2, Sort: shop.SortPriceLow,
			MinPrice: ptr(int64(50000)), MaxPrice: ptr(int64(200000)), MinRating: ptr(4.0), Category: "564500",
			Filters: map[string]string{
				"filters": "fs_fsl, free_shipping", "free_shipping": "true",
				"superDeal": "1", "out_of_stock": "0", "shop_id": "384677",
				"shop_code": "rm", "region": "13", "condition": "0", "excluded_keyword": "ケース", "tags": "102",
			},
		})
		if err != nil {
			t.Fatalf("Search() error: %v", err)
		}
		for k, want := range map[string]any{
			"query": "iphone", "offset": float64(2), "items": float64(2), "sort": "price_low_to_high",
			"priceMin": float64(50000), "priceMax": float64(200000), "review": "4", "category": "564500",
			"filters": "fs_fsl,free_shipping,super_deal", "shopId": "384677", "shopCode": "rm",
			"region": "13", "condition": "0", "excludedKeyword": "ケース", "tags": "102",
		} {
			if !reflect.DeepEqual(gotParams[k], want) {
				t.Errorf("param %q = %#v, want %#v", k, gotParams[k], want)
			}
		}
		if res.Page != 2 || res.Count != 150 || !res.HasMore || len(res.Products) != 2 {
			t.Fatalf("result summary = (page=%d count=%d hasMore=%v len=%d)", res.Page, res.Count, res.HasMore, len(res.Products))
		}
		p0, p1 := res.Products[0], res.Products[1]
		if p0.ID != "384677:10001910" || p0.URL != "https://item.rakuten.co.jp/rm/iphone-17e/" ||
			!p0.Sponsored || p0.Badge != "Super DEAL" || *p0.Price != jpy(133400) || p0.Attributes["points"] != int64(1212) {
			t.Errorf("p0 = %+v", p0)
		}
		if p1.ImageURL != "https://img.r10s.jp/15.jpg?_ex=400x400" || p1.Availability.Status != shop.AvailabilityPreorder ||
			p1.Attributes["shippingFee"] != int64(550) {
			t.Errorf("p1 = %+v", p1)
		}
		if len(res.Filters) != 3 || res.Filters[0].Key != "filters" || len(res.Filters[0].Options) != 2 ||
			res.Filters[1].Key != "brand_tags" || res.Filters[2].Key != "category" {
			t.Errorf("Filters = %+v", res.Filters)
		}
	})

	t.Run("sorts pageSize clamp disabled flags and subset cap", func(t *testing.T) {
		var gotParams map[string]any
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			gotParams = featParams(decodeReq(t, r), "dynamicSearchInfo")
			writeBFF(w, 0, "SUCCESS", `{"dynamicSearchInfo":{"data":{"modules":[{"id":"ichiba_search","data":{"pagination":{"numFound":5000,"subset":1},"items":[{"code":"100","name":"SoldOut","price":1000,"isSoldOut":true,"shop":{"id":10}}]}}]}}}`)
		})

		for in, want := range map[shop.SearchSort]string{
			"": "relevancy", shop.SortRelevance: "relevancy", shop.SortPriceLow: "price_low_to_high",
			shop.SortPriceHigh: "price_high_to_low", shop.SortRating: "review_score",
			shop.SortNewest: "newest", shop.SortBestSeller: "review_count",
		} {
			res, err := s.Search(ctx, &shop.SearchQuery{
				Category: "564500", PageSize: 120, Sort: in,
				Filters: map[string]string{"free_shipping": "false", "super_deal": "0"},
			})
			if err != nil {
				t.Fatalf("sort %q: %v", in, err)
			}
			if gotParams["sort"] != want || gotParams["items"] != float64(60) || gotParams["filters"] != nil {
				t.Errorf("params = %#v, want sort=%q items=60 no filters", gotParams, want)
			}
			if res.HasMore || res.Products[0].Availability.Status != shop.AvailabilityOutOfStock {
				t.Errorf("subset/soldOut mismatch: hasMore=%v avail=%+v", res.HasMore, res.Products[0].Availability)
			}
		}
	})

	t.Run("ichiba_search module error and unmarshal error", func(t *testing.T) {
		for _, tc := range []struct {
			body string
			want shop.ErrorCode
		}{
			{`{"dynamicSearchInfo":{"data":{"modules":[{"id":"ichiba_search","error":{"message":"backend failed"}}]}}}`, shop.ErrStoreError},
			{`{"dynamicSearchInfo":{"data":{"modules":[{"id":"ichiba_search","data":{"items":"not-an-array"}}]}}}`, shop.ErrInternal},
		} {
			_, err := staticStore(t, 0, "SUCCESS", tc.body).Search(ctx, &shop.SearchQuery{Query: "test"})
			assertShopErrorCode(t, err, tc.want)
		}
	})
}

func TestProductBehavior(t *testing.T) {
	ctx := context.Background()

	t.Run("full mapping default and explicit variant", func(t *testing.T) {
		s := staticStore(t, 0, "SUCCESS", sampleItemScreenBody)

		p, err := s.Product(ctx, "384677:10001910")
		if err != nil {
			t.Fatalf("Product() error: %v", err)
		}
		if p.ID != "384677:10001910" || p.Brand != "アップル" || *p.Price != jpy(133400) ||
			p.Availability.Status != shop.AvailabilityInStock || p.Seller == nil || p.Seller.ID != "384677" ||
			p.Attributes["variantId"] != "r-sku00000003" || p.Attributes["jan"] != "4549995677584" ||
			p.Attributes["points"] != int64(1212) || p.Attributes["freeShipping"] != true {
			t.Errorf("unexpected product: %+v", p)
		}
		if strings.Contains(p.Description, "<") || strings.Contains(p.Description, "alert(1)") ||
			!strings.Contains(p.Description, "キャンペーン開催中 & 送料無料") || !strings.Contains(p.Description, "新品・未開封") {
			t.Errorf("unexpected stripped Description: %q", p.Description)
		}
		wantImgs := []shop.Image{{URL: "https://image.rakuten.co.jp/item/pink.jpg"}, {URL: "https://tshop.r10s.jp/item/main.jpg"}}
		if !reflect.DeepEqual(p.Images, wantImgs) || p.VariantInfo == nil ||
			p.VariantInfo.Selected["容量"] != "256GB" || p.VariantInfo.Selected["カラー"] != "ソフトピンク" {
			t.Errorf("Images=%+v VariantInfo=%+v", p.Images, p.VariantInfo)
		}

		p2, err := s.Product(ctx, "384677:10001910@r-sku00000006")
		if err != nil || p2.ID != "384677:10001910@r-sku00000006" || *p2.Price != jpy(155600) ||
			p2.Brand != "Apple Japan" || p2.Availability.Status != shop.AvailabilityPreorder {
			t.Errorf("p2 = %+v, err=%v", p2, err)
		}

		_, err = s.Product(ctx, "384677:10001910@does-not-exist")
		assertShopErrorCode(t, err, shop.ErrNotFound)
	})

	t.Run("207 partial failure", func(t *testing.T) {
		s := staticStore(t, http.StatusMultiStatus, "PARTIAL_SUCCESS", `{
			"shopInfo":{"error":{"code":500,"message":"down"}},
			"shippingInfo":{"error":{"code":412,"message":"fail"}},
			"itemInfo":{"data":{"title":"宇治抹茶","salesDescription":"<p>京都産一番茶</p>","displayPrice":{"standard":{"minimumPrice":1980.0}}}}
		}`)
		p, err := s.Product(ctx, "400231:10000209")
		if err != nil || p.Description != "京都産一番茶" || *p.Price != jpy(1980) || p.Seller != nil {
			t.Errorf("207 product = %+v, err=%v", p, err)
		}
	})

	t.Run("availability 0/1/2/3 inventoryType 0 and NaN price fallback", func(t *testing.T) {
		for _, tc := range []struct {
			name, body, id string
			wantAvail      shop.AvailabilityStatus
			wantPrice      shop.Money
			wantCat        string
		}{
			{"avail=1", `{"itemInfo":{"data":{"title":"A","availability":1,"inventoryType":2,"rCategoryId":"560202","variants":[{"skuId":"a","standardPrice":"4980","quantity":12}]}}}`, "100:200", shop.AvailabilityInStock, jpy(4980), "560202"},
			{"avail=0", `{"itemInfo":{"data":{"title":"A","availability":0,"inventoryType":2,"variants":[{"skuId":"a","standardPrice":"1000","quantity":50}]}}}`, "100:200", shop.AvailabilityUnavailable, jpy(1000), ""},
			{"avail=2", `{"itemInfo":{"data":{"title":"A","availability":2,"inventoryType":2,"variants":[{"skuId":"a","standardPrice":"1000","quantity":50}]}}}`, "100:200", shop.AvailabilityOutOfStock, jpy(1000), ""},
			{"avail=3", `{"itemInfo":{"data":{"title":"A","availability":3,"inventoryType":2,"variants":[{"skuId":"a","standardPrice":"1000","quantity":50}]}}}`, "100:200", shop.AvailabilityOutOfStock, jpy(1000), ""},
			{"inventoryType=0", `{"itemInfo":{"data":{"title":"A","availability":1,"inventoryType":0,"variants":[{"skuId":"SKU_A/1.0","standardPrice":"1500","quantity":0}]}}}`, "100:200@SKU_A/1.0", shop.AvailabilityInStock, jpy(1500), ""},
			{"nil qty NaN price", `{"itemInfo":{"data":{"title":"A","availability":1,"inventoryType":2,"variants":[{"skuId":"a","standardPrice":"NaN"}],"displayPrice":{"standard":{"minimumPrice":2200}}}}}`, "100:200", shop.AvailabilityInStock, jpy(2200), ""},
		} {
			p, err := staticStore(t, 0, "SUCCESS", tc.body).Product(ctx, tc.id)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if p.Availability.Status != tc.wantAvail || p.Price == nil || *p.Price != tc.wantPrice {
				t.Errorf("%s: avail=%q price=%+v", tc.name, p.Availability.Status, p.Price)
			}
			if tc.wantCat != "" && p.Attributes["categoryId"] != tc.wantCat {
				t.Errorf("%s: categoryId=%#v", tc.name, p.Attributes["categoryId"])
			}
		}
	})
}

func TestVariantsBehavior(t *testing.T) {
	ctx := context.Background()

	vr, err := staticStore(t, 0, "SUCCESS", sampleItemScreenBody).Variants(ctx, "384677:10001910@r-sku00000003")
	if err != nil || vr.ParentID != "384677:10001910" || len(vr.Dimensions) != 2 || len(vr.Combinations) != 3 {
		t.Fatalf("multi-axis Variants = %+v, err=%v", vr, err)
	}
	if cap0 := vr.Dimensions[0].Options[0]; !cap0.Available || cap0.ProductID != "384677:10001910@r-sku00000003" || cap0.ImageURL != "https://image.rakuten.co.jp/item/pink.jpg" {
		t.Errorf("256GB opt = %+v", cap0)
	}
	if col := vr.Dimensions[1].Options; !col[0].Available || col[1].Available || col[1].ProductID != "384677:10001910@r-sku00000001" {
		t.Errorf("color opts = %+v", col)
	}

	// First available variant without image falls back to next available variant's image.
	vrImg, err := staticStore(t, 0, "SUCCESS", `{"itemInfo":{"data":{
		"inventoryType":2,"variantSelectors":[{"key":"size","label":"Size","values":[{"value":"M"}]}],
		"variants":[
			{"skuId":"v-unavail","quantity":0,"images":["https://img/unavail.jpg"],"selectorValues":[{"key":"size","value":"M"}]},
			{"skuId":"v-avail-noimg","quantity":5,"selectorValues":[{"key":"size","value":"M"}]},
			{"skuId":"v-avail-img","quantity":3,"images":["https://img/avail.jpg"],"selectorValues":[{"key":"size","value":"M"}]}
		]
	}}}`).Variants(ctx, "10:20")
	if err != nil {
		t.Fatalf("Variants(img fallback) error: %v", err)
	}
	if opt := vrImg.Dimensions[0].Options[0]; !opt.Available || opt.ProductID != "10:20@v-avail-noimg" || opt.ImageURL != "https://img/avail.jpg" {
		t.Errorf("image fallback opt = %+v", opt)
	}

	// Single-SKU with availability=0 and inventoryType=0 unlimited stock.
	vrSingle, err := staticStore(t, 0, "SUCCESS", `{"itemInfo":{"data":{"availability":0,"variants":[{"skuId":"single","standardPrice":"2500","quantity":10}]}}}`).Variants(ctx, "400231:10000209")
	if err != nil || vrSingle.Dimensions == nil || len(vrSingle.Dimensions) != 0 || len(vrSingle.Combinations) != 1 || vrSingle.Combinations[0].Available {
		t.Errorf("single-SKU = %+v, err=%v", vrSingle, err)
	}
	vrUnlim, err := staticStore(t, 0, "SUCCESS", `{"itemInfo":{"data":{"availability":1,"inventoryType":0,"variants":[{"skuId":"z","quantity":0},{"skuId":"n"}]}}}`).Variants(ctx, "100:200")
	if err != nil || len(vrUnlim.Combinations) != 2 || !vrUnlim.Combinations[0].Available || !vrUnlim.Combinations[1].Available {
		t.Errorf("unlimited = %+v, err=%v", vrUnlim, err)
	}
}

func TestReviewsBehavior(t *testing.T) {
	ctx := context.Background()

	var captured map[string]any
	s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		captured = decodeReq(t, r)
		writeBFF(w, 0, "SUCCESS", `{"reviewListInfo":{"data":{
			"summary":{"total":10,"pageCount":2,"evaluationTotals":[{"evaluationNumber":5,"count":6},{"evaluationNumber":4,"count":2},{"evaluationNumber":3,"count":1},{"evaluationNumber":1,"count":1}]},
			"reviews":[
				{"nickname":"tanaka","theme":"大満足","body":"早い","userEvaluation":"5.0","regTime":"2026-12-24","buyFlag":1,"judgementOkCount":7,"images":[{"url":"https://r/1.jpg","title":"写真"},{"thumbnailUrl":"https://r/2.jpg"}],"variantInfo":"256GB","shopReply":"感謝","ageDisplay":"30代"},
				{"body":"普通","userEvaluation":3,"buyFlag":0}
			]
		}}}`)
	})
	res, err := s.Reviews(ctx, "384677:10001910", &shop.ReviewsQuery{Page: 1, PageSize: 100, Sort: shop.ReviewSortHelpful, Rating: ptr(5)})
	if err != nil {
		t.Fatalf("Reviews() error: %v", err)
	}
	common := captured["common"].(map[string]any)["params"].(map[string]any)
	if common["sort"] != "-judgment" || common["minEvaluation"] != float64(5) || featParams(captured, "reviewListInfo")["hits"] != float64(30) {
		t.Fatalf("unexpected params: %#v", captured)
	}
	if res.Rating.Count != 10 || res.Rating.Average != 4.2 || res.Rating.Stars == nil || res.Rating.Stars.Five != 60 || !res.HasMore {
		t.Errorf("summary = %+v hasMore=%v", res.Rating, res.HasMore)
	}
	if len(res.Reviews) != 2 || res.Reviews[0].Rating != 5 || !res.Reviews[0].Verified || len(res.Reviews[0].Images) != 2 ||
		res.Reviews[0].Images[1].URL != "https://r/2.jpg" || res.Reviews[0].Attributes["shopReply"] != "感謝" ||
		res.Reviews[1].Rating != 3 || res.Reviews[1].Attributes != nil {
		t.Errorf("reviews = %+v", res.Reviews)
	}

	// Empty page must not set HasMore=true; Rating.Count falls back to evalTotal.
	resEmpty, err := staticStore(t, 0, "SUCCESS", `{"reviewListInfo":{"data":{"summary":{"total":0,"pageCount":5,"evaluationTotals":[{"evaluationNumber":5,"count":4},{"evaluationNumber":4,"count":1}]},"reviews":null}}}`).
		Reviews(ctx, "384677:10001910", &shop.ReviewsQuery{Page: 2, Sort: shop.ReviewSortRating})
	if err != nil || resEmpty.Reviews == nil || len(resEmpty.Reviews) != 0 || resEmpty.HasMore || resEmpty.Rating.Count != 5 {
		t.Errorf("empty page = %+v, err=%v", resEmpty, err)
	}

	// pageCount=0 falls back to total; userEvaluation clamps and guards NaN/Inf.
	resClamp, err := staticStore(t, 0, "SUCCESS", `{"reviewListInfo":{"data":{"summary":{"total":10,"pageCount":0},"reviews":[{"body":"nan","userEvaluation":"NaN"},{"body":"inf","userEvaluation":"Inf"},{"body":"hi","userEvaluation":"9"},{"body":"lo","userEvaluation":"-3"}]}}}`).
		Reviews(ctx, "384677:10001910", &shop.ReviewsQuery{Page: 1, PageSize: 4})
	if err != nil || !resClamp.HasMore {
		t.Fatalf("clamp Reviews = %+v, err=%v", resClamp, err)
	}
	for i, want := range []int{0, 0, 5, 0} {
		if resClamp.Reviews[i].Rating != want {
			t.Errorf("Reviews[%d].Rating = %d, want %d", i, resClamp.Reviews[i].Rating, want)
		}
	}
}

func TestOffersBehavior(t *testing.T) {
	ctx := context.Background()

	t.Run("JAN discovery dedup single BuyBox and condition filtering", func(t *testing.T) {
		var searchParams map[string]any
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/mobile-bff/itemscreen/get/v16" {
				writeBFF(w, 0, "SUCCESS", sampleItemScreenBody)
				return
			}
			searchParams = featParams(decodeReq(t, r), "dynamicSearchInfo")
			writeBFF(w, 0, "SUCCESS", `{"dynamicSearchInfo":{"data":{"modules":[{"id":"ichiba_search","data":{"pagination":{"numFound":50},"items":[
				{"code":"10001910","price":133400,"url":"https://ad/rpp","variantId":"r-sku00000003","shop":{"id":384677,"name":"Sponsored","urlCode":"rm"},"itemOptions":{"cpc":{"type":"rpp"}}},
				{"code":"10001910","price":133400,"originalItemUrl":"https://item.rakuten.co.jp/rm/17e/","variantId":"r-sku00000001","shop":{"id":384677,"name":"OtherVar"},"itemOptions":{"preOrder":true}},
				{"code":"10001910","price":133400,"originalItemUrl":"https://item.rakuten.co.jp/rm/17e/","variantId":"r-sku00000003","shipping":{"price":0,"estimateDeliveryDay":"3日"},"shop":{"id":384677,"name":"Organic"},"itemOptions":{"shop39":true}},
				{"code":"99999999","price":0,"shop":{"id":555,"name":"ZeroPrice"}},
				{"code":"30007777","price":98000,"shop":{"id":777222,"name":"中古店"},"itemOptions":{"used":true,"usedCondition":"中古品-良い"}}
			]}}]}}}`)
		})

		res, err := s.Offers(ctx, "384677:10001910", nil)
		if err != nil {
			t.Fatalf("Offers() error: %v", err)
		}
		if searchParams["query"] != "4549995677584" || searchParams["sort"] != offersSortPricePlusShipping || len(res.Offers) != 3 {
			t.Fatalf("searchParams=%#v offers=%+v", searchParams, res.Offers)
		}
		if !res.Offers[0].IsBuyBox || res.Offers[0].Seller.Name != "Organic" || res.Offers[0].Shipping.Price.Amount != 0 {
			t.Errorf("Offers[0] = %+v", res.Offers[0])
		}
		if res.Offers[1].IsBuyBox || res.Offers[1].Availability.Status != shop.AvailabilityPreorder || res.Offers[2].Condition != shop.ConditionUsedGood {
			t.Errorf("Offers[1..2] = %+v", res.Offers[1:])
		}

		fairRes, err := s.Offers(ctx, "384677:10001910", &shop.OffersQuery{Condition: shop.ConditionUsedFair, Page: 1, PageSize: 2})
		if err != nil || searchParams["condition"] != "used" || len(fairRes.Offers) != 0 || !fairRes.HasMore {
			t.Errorf("used_fair = (err=%v cond=%v len=%d hasMore=%v)", err, searchParams["condition"], len(fairRes.Offers), fairRes.HasMore)
		}
	})

	t.Run("no-JAN fallback zero-search fallback and shipping rules", func(t *testing.T) {
		searchCalled := false
		sNoJAN := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			searchCalled = searchCalled || r.URL.Path == "/mobile-bff/dynamic/search/v1"
			writeBFF(w, 0, "SUCCESS", `{
				"shopInfo":{"data":{"shopId":400231,"shopName":"京都宇治茶園","is39Shop":true}},
				"shippingInfo":{"data":{"standard":{"postageIncluded":false,"fee":"770","deliveryCaption":"2日以内"}}},
				"itemInfo":{"data":{"title":"抹茶","availability":1,"variants":[
					{"skuId":"s1","standardPrice":"3000","quantity":5,"shipping":{"postageIncluded":false,"singleItemShipping":1}},
					{"skuId":"s2","standardPrice":"3000","quantity":5,"shipping":{"postageIncluded":false,"singleItemShipping":1,"fee":"1,100"}}
				]}}
			}`)
		})
		r1, err := sNoJAN.Offers(ctx, "400231:10000209@s1", nil)
		if err != nil || searchCalled || len(r1.Offers) != 1 || !r1.Offers[0].IsBuyBox || *r1.Offers[0].Shipping.Price != jpy(770) {
			t.Fatalf("no-JAN s1: err=%v searchCalled=%v res=%+v", err, searchCalled, r1)
		}
		r2, err := sNoJAN.Offers(ctx, "400231:10000209@s2", nil)
		if err != nil || *r2.Offers[0].Shipping.Price != jpy(1100) {
			t.Fatalf("no-JAN s2: err=%v res=%+v", err, r2)
		}

		// singleItemShipping flag without fee yields nil price; shippingInfo.base postageIncluded yields 0 JPY.
		rFlag, err := staticStore(t, 0, "SUCCESS", `{"itemInfo":{"data":{"availability":1,"variants":[{"skuId":"s","standardPrice":"3000","quantity":1,"deliveryCaption":"3日","shipping":{"postageIncluded":false,"singleItemShipping":1}}]}}}`).Offers(ctx, "100:200", nil)
		if err != nil || rFlag.Offers[0].Shipping == nil || rFlag.Offers[0].Shipping.Price != nil || rFlag.Offers[0].Shipping.Description != "3日" {
			t.Fatalf("singleItemShipping flag: err=%v res=%+v", err, rFlag)
		}
		rFree, err := staticStore(t, 0, "SUCCESS", `{"shippingInfo":{"data":{"base":{"postageIncluded":true,"deliveryCaption":"送料無料"}}},"itemInfo":{"data":{"availability":1,"variants":[{"skuId":"s","standardPrice":"4000","quantity":2}]}}}`).Offers(ctx, "100:200", nil)
		if err != nil || rFree.Offers[0].Shipping == nil || *rFree.Offers[0].Shipping.Price != jpy(0) {
			t.Fatalf("base free shipping: err=%v res=%+v", err, rFree)
		}

		// Zero-result JAN search falls back to primary shop offer.
		sZero := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/mobile-bff/itemscreen/get/v16" {
				writeBFF(w, 0, "SUCCESS", sampleItemScreenBody)
				return
			}
			writeBFF(w, 0, "SUCCESS", `{"dynamicSearchInfo":{"data":{"modules":[{"id":"ichiba_search","data":{"pagination":{"numFound":0},"items":[]}}]}}}`)
		})
		rZero, err := sZero.Offers(ctx, "384677:10001910", nil)
		if err != nil || len(rZero.Offers) != 1 || !rZero.Offers[0].IsBuyBox || rZero.Offers[0].ID != "384677:10001910@r-sku00000003" {
			t.Fatalf("zero-search fallback: err=%v res=%+v", err, rZero)
		}
	})
}

func TestLiveCatalogSmoke(t *testing.T) {
	if os.Getenv("SHOP_RAKUTEN_LIVE") != "1" {
		t.Skip("set SHOP_RAKUTEN_LIVE=1 to run live Rakuten catalog smoke test")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()

	s, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}

	sr, err := s.Search(ctx, &shop.SearchQuery{
		Query:    "ソニー WH-1000XM5",
		Sort:     shop.SortBestSeller,
		PageSize: 5,
	})
	if err != nil {
		t.Fatalf("Search() error: %v", err)
	}
	if len(sr.Products) == 0 {
		t.Fatal("Search() returned 0 products")
	}

	target := sr.Products[0]
	for _, p := range sr.Products {
		if !p.Sponsored && p.Rating != nil && p.Rating.Count > 0 {
			target = p
			break
		}
	}
	if target.ID == "" || target.Title == "" {
		t.Fatalf("Search()[0] incomplete: %+v", target)
	}
	t.Logf("selected product %s: %s", target.ID, target.Title)

	prod, err := s.Product(ctx, target.ID)
	if err != nil {
		t.Fatalf("Product(%s) error: %v", target.ID, err)
	}
	if prod.ID != target.ID || prod.Title == "" || prod.Price == nil || prod.Price.Amount <= 0 || prod.Price.Currency != currencyJPY || len(prod.Images) == 0 {
		t.Fatalf("Product(%s) incomplete: id=%q title=%q price=%+v imgs=%d", target.ID, prod.ID, prod.Title, prod.Price, len(prod.Images))
	}

	vr, err := s.Variants(ctx, target.ID)
	if err != nil {
		t.Fatalf("Variants(%s) error: %v", target.ID, err)
	}
	if vr.ParentID != target.ID || len(vr.Combinations) == 0 {
		t.Fatalf("Variants(%s) = (parent=%q combos=%d)", target.ID, vr.ParentID, len(vr.Combinations))
	}

	revs, err := s.Reviews(ctx, target.ID, &shop.ReviewsQuery{Page: 1, PageSize: 5})
	if err != nil {
		t.Fatalf("Reviews(%s) error: %v", target.ID, err)
	}
	if len(revs.Reviews) == 0 || revs.Rating.Count == 0 {
		t.Fatalf("Reviews(%s) empty: count=%d len=%d", target.ID, revs.Rating.Count, len(revs.Reviews))
	}
	if revs.Reviews[0].ID == "" || revs.Reviews[0].Rating < 1 || revs.Reviews[0].Rating > 5 {
		t.Fatalf("Reviews(%s)[0] invalid: %+v", target.ID, revs.Reviews[0])
	}

	offers, err := s.Offers(ctx, target.ID, &shop.OffersQuery{Page: 1, PageSize: 10})
	if err != nil {
		t.Fatalf("Offers(%s) error: %v", target.ID, err)
	}
	if len(offers.Offers) == 0 {
		t.Fatalf("Offers(%s) returned 0 offers", target.ID)
	}
	if o0 := offers.Offers[0]; o0.ID == "" || o0.Price.Amount <= 0 || o0.Price.Currency != currencyJPY || o0.Seller.ID == "" {
		t.Fatalf("Offers(%s)[0] invalid: %+v", target.ID, o0)
	}
	t.Logf("live smoke passed: product=%s price=¥%d combos=%d reviews=%d offers=%d",
		prod.ID, prod.Price.Amount, len(vr.Combinations), len(revs.Reviews), len(offers.Offers))
}
