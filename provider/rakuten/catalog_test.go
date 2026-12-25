package rakuten

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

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

func assertShopErrorCode(t *testing.T, err error, want shop.ErrorCode) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %q, got nil", want)
	}
	var se *shop.Error
	if !errors.As(err, &se) {
		t.Fatalf("expected *shop.Error, got %T (%v)", err, err)
	}
	if se.Code != want {
		t.Fatalf("error code = %q (msg=%q), want %q", se.Code, se.Message, want)
	}
}

func TestParseAndFormatItemID(t *testing.T) {
	validCases := []struct {
		raw       string
		want      itemRef
		formatted string
	}{
		{
			raw:       "400231:10000209",
			want:      itemRef{ShopID: 400231, ItemID: 10000209},
			formatted: "400231:10000209",
		},
		{
			raw:       "384677:10001910@r-sku00000003",
			want:      itemRef{ShopID: 384677, ItemID: 10001910, VariantID: "r-sku00000003"},
			formatted: "384677:10001910@r-sku00000003",
		},
		{
			raw:       "1:2@SKU_A/1.0",
			want:      itemRef{ShopID: 1, ItemID: 2, VariantID: "SKU_A/1.0"},
			formatted: "1:2@SKU_A/1.0",
		},
	}

	for _, tc := range validCases {
		got, err := parseItemID(tc.raw)
		if err != nil {
			t.Errorf("parseItemID(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("parseItemID(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
		if f := formatItemID(got.ShopID, got.ItemID, got.VariantID); f != tc.formatted {
			t.Errorf("formatItemID(%+v) = %q, want %q", got, f, tc.formatted)
		}
	}

	invalidCases := []string{
		"",
		"12345",
		"12345:",
		":12345",
		"0:10000209",
		"400231:0",
		"-1:10000209",
		"400231:-5",
		"+400231:10000209",
		"abc:10000209",
		"400231:xyz",
		"400231:10000209:999",
		" 400231:10000209",
		"400231:10000209 ",
		"400231:10000209@",
		"400231:10000209@sku with space",
		"400231:10000209@sku\ttab",
		"400231:10000209@sku\nnewline",
		"400231:10000209@sku\x00nul",
		"9999999999999999999999999:1",
	}

	for _, raw := range invalidCases {
		_, err := parseItemID(raw)
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
	}

	m := jpyMoney(133400)
	if m.Amount != 133400 || m.Currency != "JPY" {
		t.Fatalf("jpyMoney(133400) = %+v, want {133400 JPY}", m)
	}
}

func TestSearchValidation(t *testing.T) {
	s, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	ctx := context.Background()

	_, err = s.Search(ctx, nil)
	assertShopErrorCode(t, err, shop.ErrInvalidInput)

	_, err = s.Search(ctx, &shop.SearchQuery{})
	assertShopErrorCode(t, err, shop.ErrInvalidInput)

	_, err = s.Search(ctx, &shop.SearchQuery{Query: "   "})
	assertShopErrorCode(t, err, shop.ErrInvalidInput)

	_, err = s.Search(ctx, &shop.SearchQuery{Query: "iphone", Cursor: "abc"})
	assertShopErrorCode(t, err, shop.ErrNotSupported)

	_, err = s.Search(ctx, &shop.SearchQuery{Query: "iphone", Sort: shop.SearchSort("invalid")})
	assertShopErrorCode(t, err, shop.ErrInvalidInput)

	minP, maxP := int64(5000), int64(1000)
	_, err = s.Search(ctx, &shop.SearchQuery{Query: "iphone", MinPrice: &minP, MaxPrice: &maxP})
	assertShopErrorCode(t, err, shop.ErrInvalidInput)

	badRating := 5.5
	_, err = s.Search(ctx, &shop.SearchQuery{Query: "iphone", MinRating: &badRating})
	assertShopErrorCode(t, err, shop.ErrInvalidInput)
}

func TestSearchParamsFacetsAndMapping(t *testing.T) {
	var capturedBody map[string]any

	s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mobile-bff/dynamic/search/v1" {
			t.Errorf("path = %s, want /mobile-bff/dynamic/search/v1", r.URL.Path)
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		if err := json.Unmarshal(raw, &capturedBody); err != nil {
			t.Fatalf("unmarshal request: %v", err)
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"status": "SUCCESS",
			"body": {
				"dynamicSearchInfo": {
					"data": {
						"modules": [
							{
								"id": "ichiba_filters_shipping_fee",
								"type": "ichiba_filters",
								"data": {
									"title": "送料",
									"filters": [
										{
											"id": "shipping-fee-filter",
											"title": "送料",
											"options": [
												{"title": "すべて", "selected": true},
												{"param": "filters", "title": "送料無料", "value": "free_shipping", "selected": false},
												{"param": "filters", "title": "送料無料ライン", "value": "fs_fsl", "selected": false}
											]
										}
									]
								}
							},
							{
								"id": "brand_filter",
								"type": "brand_filter",
								"data": {
									"brandName": "apple",
									"brandTags": ["1002851"],
									"brandId": "brand_filter_329",
									"labels": {"banner.filter.title": "ブランド公式・公認ショップ"}
								}
							},
							{
								"id": "genre_tree",
								"type": "genre_tree",
								"data": {
									"parentCategory": {
										"children": [
											{"id": 564500, "name": "スマートフォン・タブレット", "count": 8745105},
											{"id": 100026, "name": "パソコン・周辺機器", "count": 105068}
										]
									}
								}
							},
							{
								"id": "ichiba_search",
								"type": "ichiba_search",
								"data": {
									"pagination": {"numFound": 150, "start": 2, "pageSize": 2},
									"items": [
										{
											"code": "10001910",
											"name": "Apple iPhone 17e",
											"price": 133400,
											"originalItemUrl": "https://item.rakuten.co.jp/rakutenmobile-store/iphone-17e/",
											"url": "https://grp07.ias.rakuten.co.jp/redirect_rpp/?s=ad",
											"productUrl": "https://product.rakuten.co.jp/product/-/abc/",
											"rancode": "10010004549995677485",
											"variantId": "r-sku00000001",
											"isSoldOut": false,
											"images": [{"url": "https://thumbnail.image.rakuten.co.jp/iphone17e.jpg"}],
											"review": {"score": 4.47, "numReviews": 51},
											"point": {"count": 1212},
											"shipping": {"price": 0, "estimateDeliveryDay": "3日程度で商品を発送"},
											"shop": {"id": 384677, "code": "384677", "name": "楽天モバイル公式 楽天市場店", "url": "https://www.rakuten.co.jp/rakutenmobile-store/"},
											"itemOptions": {"shop39": true, "superDeal": true, "cpc": {"type": "grp07rpp"}}
										},
										{
											"code": "10011663",
											"name": "iPhone 15 中古",
											"price": 68000,
											"url": "https://item.rakuten.co.jp/mywit/iphone15/",
											"variantId": "ET9976",
											"isSoldOut": true,
											"images": [{"resizableUrl": "https://thumbnail.image.rakuten.co.jp/iphone15.jpg"}],
											"review": {"score": 4.2, "numReviews": 12},
											"shipping": {"price": 550},
											"shop": {"id": 383792, "name": "MyWiT"},
											"itemOptions": {"shop39": false, "used": true}
										},
										{
											"code": "10099999",
											"name": "Extra item beyond pageSize",
											"price": 10000,
											"url": "https://item.rakuten.co.jp/extra/item/",
											"shop": {"id": 999, "name": "Extra Shop"}
										}
									]
								}
							}
						]
					}
				}
			}
		}`))
	})

	minPrice := int64(50000)
	maxPrice := int64(200000)
	minRating := 4.0
	res, err := s.Search(context.Background(), &shop.SearchQuery{
		Query:     "iphone",
		Page:      2,
		PageSize:  2,
		Sort:      shop.SortPriceLow,
		MinPrice:  &minPrice,
		MaxPrice:  &maxPrice,
		MinRating: &minRating,
		Category:  "564500",
		Filters: map[string]string{
			"free_shipping":    "true",
			"shop_id":          "384677",
			"shop_code":        "rakutenmobile-store",
			"region":           "13",
			"out_of_stock":     "false",
			"super_deal":       "1",
			"condition":        "0",
			"excluded_keyword": "ケース",
			"tags":             "1021164",
		},
	})
	if err != nil {
		t.Fatalf("Search() error: %v", err)
	}

	// Verify BFF request payload params.
	features := capturedBody["features"].(map[string]any)
	dsi := features["dynamicSearchInfo"].(map[string]any)
	params := dsi["params"].(map[string]any)

	wantParams := map[string]any{
		"config":          "ichiba_search_android",
		"lang":            "ja",
		"v":               float64(4),
		"query":           "iphone",
		"offset":          float64(2),
		"items":           float64(2),
		"sort":            "price_low_to_high",
		"priceMin":        float64(50000),
		"priceMax":        float64(200000),
		"review":          "4",
		"category":        "564500",
		"filters":         "free_shipping,super_deal",
		"shopId":          "384677",
		"shopCode":        "rakutenmobile-store",
		"region":          "13",
		"condition":       "0",
		"excludedKeyword": "ケース",
		"tags":            "1021164",
	}
	for k, want := range wantParams {
		if got := params[k]; !reflect.DeepEqual(got, want) {
			t.Errorf("param %q = %#v, want %#v", k, got, want)
		}
	}
	for _, forbidden := range []string{"freeShipping", "outOfStock", "superDeal"} {
		if _, exists := params[forbidden]; exists {
			t.Errorf("unexpected top-level boolean param %q in %#v", forbidden, params)
		}
	}

	// Verify pagination & capping.
	if res.Page != 2 || res.Count != 150 || !res.HasMore {
		t.Fatalf("pagination = (page=%d, count=%d, hasMore=%v), want (2, 150, true)", res.Page, res.Count, res.HasMore)
	}
	if len(res.Products) != 2 {
		t.Fatalf("len(Products) = %d, want 2 (capped to pageSize)", len(res.Products))
	}

	// Item 0 checks: originalItemUrl preference, sponsored, attributes.
	p0 := res.Products[0]
	if p0.ID != "384677:10001910" {
		t.Errorf("p0.ID = %q, want 384677:10001910", p0.ID)
	}
	if p0.URL != "https://item.rakuten.co.jp/rakutenmobile-store/iphone-17e/" {
		t.Errorf("p0.URL = %q, want originalItemUrl", p0.URL)
	}
	if p0.Price == nil || *p0.Price != jpyMoney(133400) {
		t.Errorf("p0.Price = %+v, want 133400 JPY", p0.Price)
	}
	if p0.Rating == nil || p0.Rating.Average != 4.47 || p0.Rating.Count != 51 {
		t.Errorf("p0.Rating = %+v, want {4.47 51}", p0.Rating)
	}
	if p0.Availability.Status != shop.AvailabilityInStock {
		t.Errorf("p0.Availability = %+v, want in_stock", p0.Availability)
	}
	if !p0.Sponsored || p0.Badge != "Super DEAL" {
		t.Errorf("p0 Sponsored=%v Badge=%q, want true / Super DEAL", p0.Sponsored, p0.Badge)
	}
	if p0.Attributes["shopName"] != "楽天モバイル公式 楽天市場店" ||
		p0.Attributes["variantId"] != "r-sku00000001" ||
		p0.Attributes["points"] != int64(1212) ||
		p0.Attributes["shippingFee"] != int64(0) ||
		p0.Attributes["shop39"] != true ||
		p0.Attributes["rancode"] != "10010004549995677485" ||
		p0.Attributes["productUrl"] != "https://product.rakuten.co.jp/product/-/abc/" {
		t.Errorf("p0.Attributes = %#v, missing expected fields", p0.Attributes)
	}

	// Item 1 checks: sold out, fallback URL & resizable image, shippingFee=550.
	p1 := res.Products[1]
	if p1.Availability.Status != shop.AvailabilityOutOfStock {
		t.Errorf("p1.Availability = %+v, want out_of_stock", p1.Availability)
	}
	if p1.URL != "https://item.rakuten.co.jp/mywit/iphone15/" {
		t.Errorf("p1.URL = %q, want fallback url", p1.URL)
	}
	if p1.ImageURL != "https://thumbnail.image.rakuten.co.jp/iphone15.jpg" {
		t.Errorf("p1.ImageURL = %q, want resizableUrl fallback", p1.ImageURL)
	}
	if p1.Attributes["shippingFee"] != int64(550) {
		t.Errorf("p1 shippingFee = %#v, want 550", p1.Attributes["shippingFee"])
	}

	// Verify facets parsed from ichiba_filters, brand_filter, and genre_tree.
	if len(res.Filters) != 3 {
		t.Fatalf("len(Filters) = %d, want 3 (%+v)", len(res.Filters), res.Filters)
	}
	if res.Filters[0].Key != "filters" || len(res.Filters[0].Options) != 2 {
		t.Errorf("Filters[0] = %+v, want shipping filter with 2 non-clear options", res.Filters[0])
	}
	if res.Filters[1].Key != "brand_tags" || res.Filters[1].Options[0].Value != "1002851" {
		t.Errorf("Filters[1] = %+v, want brand_filter", res.Filters[1])
	}
	if res.Filters[2].Key != "category" || len(res.Filters[2].Options) != 2 || res.Filters[2].Options[0].Value != "564500" {
		t.Errorf("Filters[2] = %+v, want genre_tree category facet", res.Filters[2])
	}
}

func TestSearchSortsClampAndCategoryOnly(t *testing.T) {
	sortCases := map[shop.SearchSort]string{
		"":                  "relevancy",
		shop.SortRelevance:  "relevancy",
		shop.SortPriceLow:   "price_low_to_high",
		shop.SortPriceHigh:  "price_high_to_low",
		shop.SortRating:     "review_score",
		shop.SortNewest:     "newest",
		shop.SortBestSeller: "review_count",
	}

	for sortIn, wantSort := range sortCases {
		var gotSort string
		var gotItems float64
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			params := req["features"].(map[string]any)["dynamicSearchInfo"].(map[string]any)["params"].(map[string]any)
			gotSort = params["sort"].(string)
			gotItems = params["items"].(float64)

			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"SUCCESS","body":{"dynamicSearchInfo":{"data":{"modules":[{"id":"ichiba_search","data":{"pagination":{"numFound":0},"items":[]}}]}}}}`))
		})

		res, err := s.Search(context.Background(), &shop.SearchQuery{
			Category: "564500",
			PageSize: 120,
			Sort:     sortIn,
		})
		if err != nil {
			t.Fatalf("sort %q: Search() error: %v", sortIn, err)
		}
		if gotSort != wantSort {
			t.Errorf("sort %q -> %q, want %q", sortIn, gotSort, wantSort)
		}
		if gotItems != 60 {
			t.Errorf("pageSize 120 clamped to %v, want 60", gotItems)
		}
		if res.Products == nil || len(res.Products) != 0 || res.HasMore {
			t.Errorf("expected empty non-nil products and hasMore=false, got %+v", res)
		}
	}
}

const sampleItemScreenJSON = `{
	"status": "SUCCESS",
	"body": {
		"shopInfo": {
			"data": {
				"shopId": 384677,
				"shopCode": "rakutenmobile-store",
				"shopName": "楽天モバイル公式 楽天市場店",
				"shopURL": "https://www.rakuten.co.jp/rakutenmobile-store",
				"is39Shop": true,
				"status": 1
			}
		},
		"shippingInfo": {
			"data": {}
		},
		"itemInfo": {
			"data": {
				"itemId": 10001910,
				"itemCode": "rakutenmobile-store:10001910",
				"manageNumber": "iphone-17e",
				"title": "Apple iPhone 17e SIMフリー",
				"itemUrl": "https://item.rakuten.co.jp/rakutenmobile-store/iphone-17e/",
				"productDescription": "<center><p><b>iPhone がおトクに!</b><br>キャンペーン開催中 &amp; 送料無料</p></center><script>alert(1)</script><p>新品・未開封</p>",
				"salesDescription": "<div>Fallback description</div>",
				"isAvailableForSale": true,
				"inventoryType": 2,
				"images": [
					"https://tshop.r10s.jp/item/main.jpg",
					"https://image.rakuten.co.jp/item/pink.jpg"
				],
				"displayPrice": {
					"standard": {"minimumPrice": 133400.0, "maximumPrice": 155600.0}
				},
				"displayPoint": {
					"standard": {"minimumPointsCalculation": {"rate": 1.0, "value": 1212.0}}
				},
				"defaultShipping": {
					"standard": {"isFreeShipping": true}
				},
				"review": {"average": 4.47, "count": 51},
				"variantSelectors": [
					{
						"key": "Key0",
						"label": "容量",
						"values": [
							{"label": "256GB", "value": "256GB"},
							{"label": "512GB", "value": "512GB"}
						]
					},
					{
						"key": "カラー",
						"label": "カラー",
						"values": [
							{"label": "ソフトピンク", "value": "ソフトピンク"},
							{"label": "ブラック", "value": "ブラック"}
						]
					}
				],
				"variants": [
					{
						"skuId": "r-sku00000001",
						"standardPrice": "133400",
						"taxIncludedStandardPrice": 133400.0,
						"quantity": 0,
						"backOrderFlag": false,
						"images": ["https://image.rakuten.co.jp/item/black.jpg"],
						"selectorValues": [
							{"key": "Key0", "value": "256GB"},
							{"key": "カラー", "value": "ブラック"}
						],
						"articleNumber": {"value": "4549995677485"},
						"attributes": [
							{"id": 1, "name": "ブランド名", "values": ["アップル"]},
							{"id": 5, "name": "メーカー型番", "values": ["MHRN4J/A"]}
						],
						"shipping": {"postageIncluded": true, "singleItemShipping": 0},
						"deliveryCaption": "3日程度で商品を発送"
					},
					{
						"skuId": "r-sku00000003",
						"standardPrice": "133400",
						"taxIncludedStandardPrice": 133400.0,
						"quantity": 21,
						"backOrderFlag": false,
						"images": ["https://image.rakuten.co.jp/item/pink.jpg"],
						"selectorValues": [
							{"key": "Key0", "value": "256GB"},
							{"key": "カラー", "value": "ソフトピンク"}
						],
						"articleNumber": {"value": "4549995677584"},
						"attributes": [
							{"id": 1, "name": "ブランド名", "values": ["アップル"]},
							{"id": 5, "name": "メーカー型番", "values": ["MHRQ4J/A"]},
							{"id": 1451, "name": "SIMフリー", "values": ["有"]}
						],
						"shipping": {"postageIncluded": true, "singleItemShipping": 0},
						"deliveryCaption": "3日程度で商品を発送"
					},
					{
						"skuId": "r-sku00000006",
						"standardPrice": "155600",
						"quantity": 0,
						"backOrderFlag": true,
						"images": ["https://image.rakuten.co.jp/item/pink512.jpg"],
						"selectorValues": [
							{"key": "Key0", "value": "512GB"},
							{"key": "カラー", "value": "ソフトピンク"}
						],
						"articleNumber": {"value": "4549995677737"},
						"attributes": [
							{"id": 1, "name": "メーカー名", "values": ["Apple Japan"]}
						],
						"shipping": {"postageIncluded": true, "singleItemShipping": 0},
						"deliveryCaption": "取り寄せ 1週間"
					}
				]
			}
		}
	}
}`

func TestProductFullMappingAndVariantSelection(t *testing.T) {
	var capturedReq map[string]any
	s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mobile-bff/itemscreen/get/v16" {
			t.Errorf("path = %s, want /mobile-bff/itemscreen/get/v16", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&capturedReq)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(sampleItemScreenJSON))
	})

	// Default selection picks first available variant (r-sku00000003, skipping out-of-stock r-sku00000001).
	p, err := s.Product(context.Background(), "384677:10001910")
	if err != nil {
		t.Fatalf("Product() error: %v", err)
	}

	commonParams := capturedReq["common"].(map[string]any)["params"].(map[string]any)
	if commonParams["shopId"] != float64(384677) || commonParams["itemId"] != float64(10001910) ||
		commonParams["locale"] != "ja-JP" || commonParams["deviceType"] != "sp" {
		t.Fatalf("unexpected common.params: %#v", commonParams)
	}

	if p.ID != "384677:10001910" {
		t.Errorf("ID = %q, want 384677:10001910", p.ID)
	}
	if p.Title != "Apple iPhone 17e SIMフリー" {
		t.Errorf("Title = %q", p.Title)
	}
	if p.Brand != "アップル" {
		t.Errorf("Brand = %q, want アップル", p.Brand)
	}
	if strings.Contains(p.Description, "<") || strings.Contains(p.Description, "alert(1)") ||
		!strings.Contains(p.Description, "キャンペーン開催中 & 送料無料") || !strings.Contains(p.Description, "新品・未開封") {
		t.Errorf("unexpected stripped Description: %q", p.Description)
	}
	if p.Price == nil || *p.Price != jpyMoney(133400) {
		t.Errorf("Price = %+v, want 133400 JPY", p.Price)
	}
	if p.Rating == nil || p.Rating.Average != 4.47 || p.Rating.Count != 51 {
		t.Errorf("Rating = %+v", p.Rating)
	}
	if p.Availability.Status != shop.AvailabilityInStock {
		t.Errorf("Availability = %+v, want in_stock", p.Availability)
	}
	if p.Seller == nil || p.Seller.ID != "384677" || p.Seller.Name != "楽天モバイル公式 楽天市場店" {
		t.Errorf("Seller = %+v", p.Seller)
	}
	// Images should be deduplicated with selected variant's image first.
	wantImgs := []shop.Image{
		{URL: "https://image.rakuten.co.jp/item/pink.jpg"},
		{URL: "https://tshop.r10s.jp/item/main.jpg"},
	}
	if !reflect.DeepEqual(p.Images, wantImgs) {
		t.Errorf("Images = %+v, want %+v", p.Images, wantImgs)
	}
	if p.VariantInfo == nil || p.VariantInfo.ParentID != "384677:10001910" ||
		p.VariantInfo.Selected["容量"] != "256GB" || p.VariantInfo.Selected["カラー"] != "ソフトピンク" {
		t.Errorf("VariantInfo = %+v", p.VariantInfo)
	}
	if p.Attributes["variantId"] != "r-sku00000003" || p.Attributes["jan"] != "4549995677584" ||
		p.Attributes["is39Shop"] != true || p.Attributes["freeShipping"] != true ||
		p.Attributes["points"] != int64(1212) || p.Attributes["inventoryType"] != 2 {
		t.Errorf("Attributes = %#v", p.Attributes)
	}
	var foundJAN bool
	for _, sp := range p.Specs {
		if sp.Name == "JAN" && sp.Value == "4549995677584" {
			foundJAN = true
		}
	}
	if !foundJAN {
		t.Errorf("Specs missing JAN entry: %+v", p.Specs)
	}

	// Explicit @variantId selects backorder variant with standardPrice string fallback and メーカー名 brand fallback.
	p2, err := s.Product(context.Background(), "384677:10001910@r-sku00000006")
	if err != nil {
		t.Fatalf("Product(@variant) error: %v", err)
	}
	if p2.ID != "384677:10001910@r-sku00000006" {
		t.Errorf("p2.ID = %q", p2.ID)
	}
	if p2.Price == nil || *p2.Price != jpyMoney(155600) {
		t.Errorf("p2.Price = %+v, want 155600 JPY", p2.Price)
	}
	if p2.Brand != "Apple Japan" {
		t.Errorf("p2.Brand = %q, want Apple Japan", p2.Brand)
	}
	if p2.Availability.Status != shop.AvailabilityPreorder {
		t.Errorf("p2.Availability = %+v, want preorder", p2.Availability)
	}

	// Missing explicit variant returns ErrNotFound.
	_, err = s.Product(context.Background(), "384677:10001910@does-not-exist")
	assertShopErrorCode(t, err, shop.ErrNotFound)

	// Invalid ID returns ErrInvalidInput.
	_, err = s.Product(context.Background(), "not-an-id")
	assertShopErrorCode(t, err, shop.ErrInvalidInput)
}

func TestProductPartial207Failure(t *testing.T) {
	s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = w.Write([]byte(`{
			"status": "PARTIAL_SUCCESS",
			"body": {
				"shopInfo": {"error": {"code": 500, "message": "shop backend down"}},
				"shippingInfo": {"error": {"code": 412, "message": "precondition failed"}},
				"itemInfo": {
					"data": {
						"itemId": 10000209,
						"title": "宇治抹茶パウダー",
						"salesDescription": "<p>京都産一番茶</p>",
						"itemUrl": "https://item.rakuten.co.jp/tea/matcha/",
						"isAvailableForSale": true,
						"displayPrice": {"standard": {"minimumPrice": 1980.0}},
						"images": ["https://tshop.r10s.jp/tea/matcha.jpg"]
					}
				}
			}
		}`))
	})

	p, err := s.Product(context.Background(), "400231:10000209")
	if err != nil {
		t.Fatalf("Product() on 207 partial failure error: %v", err)
	}
	if p.Title != "宇治抹茶パウダー" || p.Description != "京都産一番茶" {
		t.Errorf("unexpected product: %+v", p)
	}
	if p.Price == nil || *p.Price != jpyMoney(1980) {
		t.Errorf("Price = %+v, want 1980 JPY", p.Price)
	}
	if p.Seller != nil {
		t.Errorf("expected nil Seller when shopInfo failed, got %+v", p.Seller)
	}
}

func TestVariantsMultiAxisAndSingleSKU(t *testing.T) {
	t.Run("multi-axis selectors", func(t *testing.T) {
		s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(sampleItemScreenJSON))
		})

		vr, err := s.Variants(context.Background(), "384677:10001910@r-sku00000003")
		if err != nil {
			t.Fatalf("Variants() error: %v", err)
		}
		if vr.ParentID != "384677:10001910" {
			t.Fatalf("ParentID = %q, want 384677:10001910", vr.ParentID)
		}
		if len(vr.Dimensions) != 2 {
			t.Fatalf("len(Dimensions) = %d, want 2", len(vr.Dimensions))
		}
		// Capacity dimension: 256GB available (via pink), 512GB available (via backorder).
		capDim := vr.Dimensions[0]
		if capDim.Name != "容量" || len(capDim.Options) != 2 {
			t.Fatalf("capDim = %+v", capDim)
		}
		if !capDim.Options[0].Available || capDim.Options[0].ProductID != "384677:10001910@r-sku00000003" ||
			capDim.Options[0].ImageURL != "https://image.rakuten.co.jp/item/pink.jpg" {
			t.Errorf("256GB option = %+v, want available r-sku00000003", capDim.Options[0])
		}
		if !capDim.Options[1].Available || capDim.Options[1].ProductID != "384677:10001910@r-sku00000006" {
			t.Errorf("512GB option = %+v, want available via backorder r-sku00000006", capDim.Options[1])
		}

		// Color dimension: ソフトピンク available, ブラック unavailable (quantity=0, backOrderFlag=false).
		colDim := vr.Dimensions[1]
		if colDim.Name != "カラー" || !colDim.Options[0].Available || colDim.Options[1].Available {
			t.Errorf("colDim = %+v", colDim)
		}
		if colDim.Options[1].ProductID != "384677:10001910@r-sku00000001" {
			t.Errorf("black fallback ProductID = %q, want r-sku00000001", colDim.Options[1].ProductID)
		}

		if len(vr.Combinations) != 3 {
			t.Fatalf("len(Combinations) = %d, want 3", len(vr.Combinations))
		}
		if vr.Combinations[0].Available || vr.Combinations[0].ProductID != "384677:10001910@r-sku00000001" {
			t.Errorf("combo[0] = %+v, want unavailable r-sku00000001", vr.Combinations[0])
		}
		if !vr.Combinations[1].Available || vr.Combinations[1].Values["容量"] != "256GB" || vr.Combinations[1].Values["カラー"] != "ソフトピンク" {
			t.Errorf("combo[1] = %+v", vr.Combinations[1])
		}
		if !vr.Combinations[2].Available || *vr.Combinations[2].Price != jpyMoney(155600) {
			t.Errorf("combo[2] = %+v, want backorder available 155600 JPY", vr.Combinations[2])
		}
	})

	t.Run("single-SKU item without selectors", func(t *testing.T) {
		s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"itemInfo": {
						"data": {
							"itemId": 10000209,
							"title": "Single SKU Item",
							"availability": 0,
							"variants": [
								{"skuId": "single-sku", "standardPrice": "2500", "quantity": 10}
							]
						}
					}
				}
			}`))
		})

		vr, err := s.Variants(context.Background(), "400231:10000209")
		if err != nil {
			t.Fatalf("Variants() error: %v", err)
		}
		if vr.ParentID != "400231:10000209" {
			t.Errorf("ParentID = %q", vr.ParentID)
		}
		if vr.Dimensions == nil || len(vr.Dimensions) != 0 {
			t.Errorf("Dimensions = %#v, want empty non-nil slice", vr.Dimensions)
		}
		if len(vr.Combinations) != 1 || vr.Combinations[0].Available {
			t.Errorf("Combinations = %+v, want 1 unavailable combo when availability=0", vr.Combinations)
		}
	})
}

func TestReviewsMappingSortAndValidation(t *testing.T) {
	var capturedReq map[string]any
	s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mobile-bff/review/list/v3" {
			t.Errorf("path = %s, want /mobile-bff/review/list/v3", r.URL.Path)
		}
		_ = json.NewDecoder(r.Body).Decode(&capturedReq)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"status": "SUCCESS",
			"body": {
				"reviewListInfo": {
					"data": {
						"summary": {
							"total": 10,
							"page": 1,
							"hits": 20,
							"pageCount": 2,
							"evaluationTotals": [
								{"evaluationNumber": 5, "count": 6},
								{"evaluationNumber": 4, "count": 2},
								{"evaluationNumber": 3, "count": 1},
								{"evaluationNumber": 2, "count": 0},
								{"evaluationNumber": 1, "count": 1}
							]
						},
						"reviews": [
							{
								"nickname": "tanaka",
								"theme": "大満足",
								"body": "発送が早くて助かりました。",
								"userEvaluation": "5.0",
								"regTime": "2026-12-24T21:00:04+09:00",
								"buyFlag": 1,
								"judgementOkCount": 7,
								"images": [
									{"url": "https://review.r10s.jp/img1.jpg", "title": "実物写真"},
									{"thumbnailUrl": "https://review.r10s.jp/thumb2.jpg"}
								],
								"variantInfo": "容量:256GB | カラー:ソフトピンク",
								"shopReply": "ご購入ありがとうございます。",
								"ageDisplay": "30代"
							},
							{
								"nickname": "",
								"body": "普通です。",
								"userEvaluation": 3,
								"regTime": "2026-12-20T10:00:00+09:00",
								"buyFlag": 0,
								"judgementOkCount": 0
							}
						]
					}
				}
			}
		}`))
	})

	star := 5
	res, err := s.Reviews(context.Background(), "384677:10001910", &shop.ReviewsQuery{
		Page:     1,
		PageSize: 100, // clamped to 30
		Sort:     shop.ReviewSortHelpful,
		Rating:   &star,
	})
	if err != nil {
		t.Fatalf("Reviews() error: %v", err)
	}

	commonParams := capturedReq["common"].(map[string]any)["params"].(map[string]any)
	if commonParams["shopId"] != float64(384677) || commonParams["itemId"] != float64(10001910) ||
		commonParams["sort"] != "-judgment" || commonParams["checkDisplayCondition"] != true ||
		commonParams["minEvaluation"] != float64(5) || commonParams["maxEvaluation"] != float64(5) {
		t.Fatalf("unexpected common.params: %#v", commonParams)
	}
	featParams := capturedReq["features"].(map[string]any)["reviewListInfo"].(map[string]any)["params"].(map[string]any)
	if featParams["page"] != float64(1) || featParams["hits"] != float64(30) || featParams["imageFlag"] != float64(0) {
		t.Fatalf("unexpected reviewListInfo.params: %#v", featParams)
	}

	// Weighted avg: (5*6 + 4*2 + 3*1 + 1*1) / 10 = 42 / 10 = 4.2.
	if res.Rating.Count != 10 || res.Rating.Average != 4.2 {
		t.Errorf("Rating = %+v, want avg=4.2 count=10", res.Rating)
	}
	if res.Rating.Stars == nil || res.Rating.Stars.Five != 60 || res.Rating.Stars.Four != 20 ||
		res.Rating.Stars.Three != 10 || res.Rating.Stars.Two != 0 || res.Rating.Stars.One != 10 {
		t.Errorf("Stars = %+v, want 60/20/10/0/10", res.Rating.Stars)
	}
	if !res.HasMore || res.Page != 1 {
		t.Errorf("HasMore=%v Page=%d, want true / 1", res.HasMore, res.Page)
	}
	if len(res.Reviews) != 2 {
		t.Fatalf("len(Reviews) = %d, want 2", len(res.Reviews))
	}
	r0 := res.Reviews[0]
	if r0.Author != "tanaka" || r0.Title != "大満足" || r0.Rating != 5 || !r0.Verified || r0.Helpful != 7 {
		t.Errorf("r0 = %+v", r0)
	}
	if len(r0.Images) != 2 || r0.Images[0].URL != "https://review.r10s.jp/img1.jpg" || r0.Images[1].URL != "https://review.r10s.jp/thumb2.jpg" {
		t.Errorf("r0.Images = %+v", r0.Images)
	}
	if r0.Attributes["variantInfo"] != "容量:256GB | カラー:ソフトピンク" ||
		r0.Attributes["shopReply"] != "ご購入ありがとうございます。" ||
		r0.Attributes["ageDisplay"] != "30代" {
		t.Errorf("r0.Attributes = %#v", r0.Attributes)
	}
	r1 := res.Reviews[1]
	if r1.Rating != 3 || r1.Verified || r1.Attributes != nil {
		t.Errorf("r1 = %+v, want rating=3 verified=false nil attrs", r1)
	}

	// Out-of-range rating & invalid sort validation.
	for _, bad := range []int{0, 6, -1} {
		b := bad
		_, err = s.Reviews(context.Background(), "384677:10001910", &shop.ReviewsQuery{Rating: &b})
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
	}
	_, err = s.Reviews(context.Background(), "384677:10001910", &shop.ReviewsQuery{Sort: shop.ReviewSort("bogus")})
	assertShopErrorCode(t, err, shop.ErrInvalidInput)

	// Empty reviews slice must be non-nil.
	sEmpty := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"SUCCESS","body":{"reviewListInfo":{"data":{"summary":{"total":0,"page":1,"pageCount":0},"reviews":null}}}}`))
	})
	emptyRes, err := sEmpty.Reviews(context.Background(), "384677:10001910", &shop.ReviewsQuery{Sort: shop.ReviewSortRating})
	if err != nil {
		t.Fatalf("empty Reviews() error: %v", err)
	}
	if emptyRes.Reviews == nil || len(emptyRes.Reviews) != 0 || emptyRes.HasMore {
		t.Fatalf("expected empty non-nil reviews and hasMore=false, got %+v", emptyRes)
	}
}

func TestOffersJANDiscoveryConditionFilterAndFallback(t *testing.T) {
	t.Run("multi-shop JAN discovery and condition filter", func(t *testing.T) {
		var searchParams map[string]any
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/mobile-bff/itemscreen/get/v16":
				_, _ = w.Write([]byte(sampleItemScreenJSON))
			case "/mobile-bff/dynamic/search/v1":
				var req map[string]any
				_ = json.NewDecoder(r.Body).Decode(&req)
				searchParams = req["features"].(map[string]any)["dynamicSearchInfo"].(map[string]any)["params"].(map[string]any)
				_, _ = w.Write([]byte(`{
					"status": "SUCCESS",
					"body": {
						"dynamicSearchInfo": {
							"data": {
								"modules": [{
									"id": "ichiba_search",
									"data": {
										"pagination": {"numFound": 3, "start": 0, "pageSize": 30},
										"items": [
											{
												"code": "10001910",
												"name": "Apple iPhone 17e",
												"price": 133400,
												"originalItemUrl": "https://item.rakuten.co.jp/rakutenmobile-store/iphone-17e/",
												"variantId": "r-sku00000003",
												"isSoldOut": false,
												"point": {"count": 1212},
												"shipping": {"price": 0, "estimateDeliveryDay": "3日程度で発送"},
												"shop": {"id": 384677, "name": "楽天モバイル公式", "url": "https://www.rakuten.co.jp/rakutenmobile-store/"},
												"itemOptions": {"shop39": true, "used": false}
											},
											{
												"code": "20005555",
												"name": "iPhone 17e 新品",
												"price": 135000,
												"url": "https://item.rakuten.co.jp/other-shop/iphone-17e/",
												"variantId": "sku-99",
												"isSoldOut": false,
												"point": {"count": 1350},
												"shipping": {"price": 600, "estimateDeliveryDay": "翌日発送"},
												"shop": {"id": 999111, "name": "別ショップ", "url": "https://www.rakuten.co.jp/other-shop/"},
												"itemOptions": {"shop39": false, "used": false}
											},
											{
												"code": "30007777",
												"name": "iPhone 17e 中古",
												"price": 98000,
												"url": "https://item.rakuten.co.jp/used-shop/iphone-17e/",
												"variantId": "used-1",
												"isSoldOut": false,
												"shipping": {"price": 0},
												"shop": {"id": 777222, "name": "中古ショップ"},
												"itemOptions": {"shop39": true, "used": true, "usedCondition": "中古品-良い"}
											}
										]
									}
								}]
							}
						}
					}
				}`))
			default:
				t.Errorf("unexpected path %s", r.URL.Path)
			}
		})

		// All conditions.
		res, err := s.Offers(context.Background(), "384677:10001910", nil)
		if err != nil {
			t.Fatalf("Offers() error: %v", err)
		}
		if searchParams["query"] != "4549995677584" || searchParams["sort"] != "price_plus_shippingfee_low_to_high_all" {
			t.Fatalf("unexpected search params for offers: %#v", searchParams)
		}
		if len(res.Offers) != 3 {
			t.Fatalf("len(Offers) = %d, want 3", len(res.Offers))
		}
		if !res.Offers[0].IsBuyBox || res.Offers[0].ID != "384677:10001910@r-sku00000003" ||
			res.Offers[0].Price != jpyMoney(133400) || res.Offers[0].Shipping.Price.Amount != 0 ||
			res.Offers[0].Shipping.Description != "3日程度で発送" ||
			res.Offers[0].Attributes["jan"] != "4549995677584" {
			t.Errorf("Offers[0] = %+v", res.Offers[0])
		}
		if res.Offers[1].IsBuyBox || res.Offers[1].ID != "999111:20005555@sku-99" ||
			res.Offers[1].Shipping.Price.Amount != 600 {
			t.Errorf("Offers[1] = %+v", res.Offers[1])
		}
		if res.Offers[2].Condition != shop.ConditionUsedGood {
			t.Errorf("Offers[2].Condition = %q, want used_good", res.Offers[2].Condition)
		}

		// ConditionNew excludes used items.
		newRes, err := s.Offers(context.Background(), "384677:10001910", &shop.OffersQuery{Condition: shop.ConditionNew})
		if err != nil {
			t.Fatalf("Offers(new) error: %v", err)
		}
		if len(newRes.Offers) != 2 {
			t.Fatalf("Offers(new) len = %d, want 2", len(newRes.Offers))
		}

		// ConditionUsed* requires used items.
		usedRes, err := s.Offers(context.Background(), "384677:10001910", &shop.OffersQuery{Condition: shop.ConditionUsedGood})
		if err != nil {
			t.Fatalf("Offers(used) error: %v", err)
		}
		if len(usedRes.Offers) != 1 || usedRes.Offers[0].Seller.ID != "777222" {
			t.Fatalf("Offers(used) = %+v, want 1 used offer from 777222", usedRes.Offers)
		}

		// Invalid condition returns ErrInvalidInput.
		_, err = s.Offers(context.Background(), "384677:10001910", &shop.OffersQuery{Condition: shop.OfferCondition("mint")})
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
	})

	t.Run("no-JAN fallback returns primary shop offer", func(t *testing.T) {
		searchCalled := false
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/mobile-bff/dynamic/search/v1" {
				searchCalled = true
			}
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"shopInfo": {"data": {"shopId": 400231, "shopName": "京都宇治茶園", "shopURL": "https://www.rakuten.co.jp/tea/", "is39Shop": true}},
					"itemInfo": {
						"data": {
							"itemId": 10000209,
							"title": "オリジナル抹茶",
							"itemUrl": "https://item.rakuten.co.jp/tea/matcha/",
							"isAvailableForSale": true,
							"defaultShipping": {"standard": {"isFreeShipping": true}},
							"displayPoint": {"standard": {"minimumPointsCalculation": {"value": 30.0}}},
							"variants": [
								{"skuId": "matcha-100g", "standardPrice": "3000", "quantity": 5, "deliveryCaption": "2営業日以内発送"}
							]
						}
					}
				}
			}`))
		})

		res, err := s.Offers(context.Background(), "400231:10000209", nil)
		if err != nil {
			t.Fatalf("Offers(no-JAN) error: %v", err)
		}
		if searchCalled {
			t.Fatal("dynamic/search/v1 should not be called when item has no JAN")
		}
		if len(res.Offers) != 1 {
			t.Fatalf("len(Offers) = %d, want 1", len(res.Offers))
		}
		o := res.Offers[0]
		if !o.IsBuyBox || o.ID != "400231:10000209@matcha-100g" || o.Price != jpyMoney(3000) ||
			o.Seller.Name != "京都宇治茶園" || o.Shipping == nil || o.Shipping.Price.Amount != 0 ||
			o.Attributes["points"] != int64(30) || o.Attributes["shop39"] != true {
			t.Errorf("fallback offer = %+v", o)
		}
	})

	t.Run("zero-result JAN search falls back to primary shop offer", func(t *testing.T) {
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/mobile-bff/itemscreen/get/v16":
				_, _ = w.Write([]byte(sampleItemScreenJSON))
			case "/mobile-bff/dynamic/search/v1":
				_, _ = w.Write([]byte(`{"status":"SUCCESS","body":{"dynamicSearchInfo":{"data":{"modules":[{"id":"ichiba_search","data":{"pagination":{"numFound":0},"items":[]}}]}}}}`))
			}
		})

		res, err := s.Offers(context.Background(), "384677:10001910", nil)
		if err != nil {
			t.Fatalf("Offers(zero-search) error: %v", err)
		}
		if len(res.Offers) != 1 || !res.Offers[0].IsBuyBox || res.Offers[0].ID != "384677:10001910@r-sku00000003" {
			t.Fatalf("expected primary shop fallback offer, got %+v", res.Offers)
		}
	})
}

func TestProductAndVariantsAvailabilityAndInventoryTypes(t *testing.T) {
	t.Run("real guest availability=1 with isAvailableForSale=false and rCategoryId", func(t *testing.T) {
		s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"itemInfo": {
						"data": {
							"title": "Real Guest Item",
							"isAvailableForSale": false,
							"availability": 1,
							"inventoryType": 2,
							"rCategoryId": "560202",
							"variants": [
								{"skuId": "sku-a", "standardPrice": "4980", "quantity": 12, "deliveryCaption": "翌日発送"}
							]
						}
					}
				}
			}`))
		})

		p, err := s.Product(context.Background(), "100:200")
		if err != nil {
			t.Fatalf("Product() error: %v", err)
		}
		if p.Availability.Status != shop.AvailabilityInStock || p.Availability.Message != "翌日発送" {
			t.Errorf("Availability = %+v, want in_stock / 翌日発送", p.Availability)
		}
		if p.Attributes["categoryId"] != "560202" {
			t.Errorf("Attributes[categoryId] = %#v, want 560202", p.Attributes["categoryId"])
		}

		vr, err := s.Variants(context.Background(), "100:200")
		if err != nil {
			t.Fatalf("Variants() error: %v", err)
		}
		if len(vr.Combinations) != 1 || !vr.Combinations[0].Available {
			t.Errorf("Variants combinations = %+v, want Available=true", vr.Combinations)
		}
	})

	t.Run("availability 0/2/3 override variant stock", func(t *testing.T) {
		cases := []struct {
			avail int
			want  shop.AvailabilityStatus
		}{
			{0, shop.AvailabilityUnavailable},
			{2, shop.AvailabilityOutOfStock},
			{3, shop.AvailabilityOutOfStock},
		}
		for _, tc := range cases {
			avail := tc.avail
			s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "SUCCESS",
					"body": map[string]any{
						"itemInfo": map[string]any{
							"data": map[string]any{
								"title":         "Blocked Item",
								"availability":  avail,
								"inventoryType": 2,
								"variants": []map[string]any{
									{"skuId": "sku-1", "standardPrice": "1000", "quantity": 50},
								},
							},
						},
					},
				})
			})

			p, err := s.Product(context.Background(), "100:200")
			if err != nil {
				t.Fatalf("avail=%d Product() error: %v", avail, err)
			}
			if p.Availability.Status != tc.want {
				t.Errorf("avail=%d Product.Availability = %+v, want %q", avail, p.Availability, tc.want)
			}

			vr, err := s.Variants(context.Background(), "100:200")
			if err != nil {
				t.Fatalf("avail=%d Variants() error: %v", avail, err)
			}
			if len(vr.Combinations) != 1 || vr.Combinations[0].Available {
				t.Errorf("avail=%d Variants combinations = %+v, want Available=false", avail, vr.Combinations)
			}
		}
	})

	t.Run("inventoryType=0 Unlimited with quantity=0 and nil quantity", func(t *testing.T) {
		s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"itemInfo": {
						"data": {
							"title": "Unlimited Stock Item",
							"isAvailableForSale": false,
							"availability": 1,
							"inventoryType": 0,
							"variants": [
								{"skuId": "sku-zero", "standardPrice": "1500", "quantity": 0, "backOrderFlag": false, "deliveryCaption": "通常発送"},
								{"skuId": "sku-nil", "standardPrice": "1800", "backOrderFlag": false}
							]
						}
					}
				}
			}`))
		})

		p, err := s.Product(context.Background(), "100:200")
		if err != nil {
			t.Fatalf("Product() error: %v", err)
		}
		if p.Availability.Status != shop.AvailabilityInStock {
			t.Errorf("Availability = %+v, want in_stock for inventoryType=0", p.Availability)
		}
		if p.Attributes["variantId"] != "sku-zero" {
			t.Errorf("selected variantId = %#v, want sku-zero", p.Attributes["variantId"])
		}

		vr, err := s.Variants(context.Background(), "100:200")
		if err != nil {
			t.Fatalf("Variants() error: %v", err)
		}
		if len(vr.Combinations) != 2 || !vr.Combinations[0].Available || !vr.Combinations[1].Available {
			t.Errorf("Combinations = %+v, want both Available=true", vr.Combinations)
		}
	})

	t.Run("nil quantity treated as in-stock even when inventoryType!=0", func(t *testing.T) {
		s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"itemInfo": {
						"data": {
							"title": "No Quantity Field Item",
							"availability": 1,
							"inventoryType": 2,
							"variants": [
								{"skuId": "sku-no-qty", "standardPrice": "NaN"},
								{"skuId": "sku-inf", "standardPrice": "Inf"}
							],
							"displayPrice": {"standard": {"minimumPrice": 2200}}
						}
					}
				}
			}`))
		})

		p, err := s.Product(context.Background(), "100:200")
		if err != nil {
			t.Fatalf("Product() error: %v", err)
		}
		if p.Availability.Status != shop.AvailabilityInStock {
			t.Errorf("Availability = %+v, want in_stock for nil quantity", p.Availability)
		}
		if p.Price == nil || *p.Price != jpyMoney(2200) {
			t.Errorf("Price = %+v, want fallback 2200 JPY (ignoring NaN standardPrice)", p.Price)
		}

		pInf, err := s.Product(context.Background(), "100:200@sku-inf")
		if err != nil {
			t.Fatalf("Product(@sku-inf) error: %v", err)
		}
		if pInf.Price == nil || *pInf.Price != jpyMoney(2200) {
			t.Errorf("pInf.Price = %+v, want fallback 2200 JPY (ignoring Inf standardPrice)", pInf.Price)
		}
	})
}

func TestShippingInfoAndSingleItemShippingFlag(t *testing.T) {
	t.Run("singleItemShipping 0 and 1 are never treated as yen", func(t *testing.T) {
		for _, flagVal := range []int{0, 1} {
			s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{
					"status": "SUCCESS",
					"body": map[string]any{
						"itemInfo": map[string]any{
							"data": map[string]any{
								"title":        "Paid Shipping Item",
								"availability": 1,
								"variants": []map[string]any{
									{
										"skuId":           "sku-1",
										"standardPrice":   "3000",
										"quantity":        5,
										"deliveryCaption": "3営業日以内に発送",
										"shipping": map[string]any{
											"postageIncluded":    false,
											"singleItemShipping": flagVal,
										},
									},
								},
							},
						},
					},
				})
			})

			res, err := s.Offers(context.Background(), "100:200", nil)
			if err != nil {
				t.Fatalf("flag=%d Offers() error: %v", flagVal, err)
			}
			if len(res.Offers) != 1 {
				t.Fatalf("flag=%d len(Offers)=%d, want 1", flagVal, len(res.Offers))
			}
			ship := res.Offers[0].Shipping
			if ship == nil || ship.Price != nil || ship.Description != "3営業日以内に発送" {
				t.Errorf("flag=%d Shipping = %+v, want nil Price and preserved Description", flagVal, ship)
			}
		}
	})

	t.Run("variant fee and shippingInfo standard/base/first", func(t *testing.T) {
		s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"shippingInfo": {
						"data": {
							"standard": {"postageIncluded": false, "fee": "770", "deliveryCaption": "2日以内に発送"}
						}
					},
					"itemInfo": {
						"data": {
							"title": "ShippingInfo Fee Item",
							"availability": 1,
							"variants": [
								{
									"skuId": "sku-from-shipinfo",
									"standardPrice": "5000",
									"quantity": 3,
									"shipping": {"postageIncluded": false, "singleItemShipping": 1}
								},
								{
									"skuId": "sku-variant-fee",
									"standardPrice": "5000",
									"quantity": 3,
									"shipping": {"postageIncluded": false, "singleItemShipping": 1, "fee": "1,100"}
								}
							]
						}
					}
				}
			}`))
		})

		res1, err := s.Offers(context.Background(), "100:200@sku-from-shipinfo", nil)
		if err != nil {
			t.Fatalf("Offers(shipinfo) error: %v", err)
		}
		if res1.Offers[0].Shipping == nil || res1.Offers[0].Shipping.Price == nil ||
			*res1.Offers[0].Shipping.Price != jpyMoney(770) ||
			res1.Offers[0].Shipping.Description != "2日以内に発送" {
			t.Errorf("Shipping from shippingInfo = %+v, want 770 JPY / 2日以内に発送", res1.Offers[0].Shipping)
		}

		res2, err := s.Offers(context.Background(), "100:200@sku-variant-fee", nil)
		if err != nil {
			t.Fatalf("Offers(variant fee) error: %v", err)
		}
		if res2.Offers[0].Shipping == nil || res2.Offers[0].Shipping.Price == nil ||
			*res2.Offers[0].Shipping.Price != jpyMoney(1100) {
			t.Errorf("Shipping from variant fee = %+v, want 1100 JPY", res2.Offers[0].Shipping)
		}

		// shippingInfo.base postageIncluded=true marks freeShipping=true on Product and 0 JPY on Offer.
		sFree := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"shippingInfo": {
						"data": {
							"base": {"postageIncluded": true, "deliveryCaption": "送料無料でお届け"}
						}
					},
					"itemInfo": {
						"data": {
							"title": "Base Free Shipping Item",
							"availability": 1,
							"variants": [
								{"skuId": "sku-base", "standardPrice": "4000", "quantity": 2}
							]
						}
					}
				}
			}`))
		})

		p, err := sFree.Product(context.Background(), "100:200")
		if err != nil {
			t.Fatalf("Product() error: %v", err)
		}
		if p.Attributes["freeShipping"] != true || p.Availability.Message != "送料無料でお届け" {
			t.Errorf("Product freeShipping=%v msg=%q", p.Attributes["freeShipping"], p.Availability.Message)
		}
		oRes, err := sFree.Offers(context.Background(), "100:200", nil)
		if err != nil {
			t.Fatalf("Offers() error: %v", err)
		}
		if oRes.Offers[0].Shipping == nil || oRes.Offers[0].Shipping.Price == nil ||
			*oRes.Offers[0].Shipping.Price != jpyMoney(0) {
			t.Errorf("Offers free shipping = %+v, want 0 JPY", oRes.Offers[0].Shipping)
		}
	})
}

func TestSearchFiltersPaginationResizableAndModuleErrors(t *testing.T) {
	t.Run("comma-separated filters merge, deduplication, and deterministic order", func(t *testing.T) {
		var gotParams map[string]any
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			gotParams = req["features"].(map[string]any)["dynamicSearchInfo"].(map[string]any)["params"].(map[string]any)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"SUCCESS","body":{"dynamicSearchInfo":{"data":{"modules":[{"id":"ichiba_search","data":{"pagination":{"numFound":0},"items":[]}}]}}}}`))
		})

		_, err := s.Search(context.Background(), &shop.SearchQuery{
			Query: "coffee",
			Filters: map[string]string{
				"filters":       "fs_fsl, free_shipping",
				"free_shipping": "true",
				"superDeal":     "1",
				"out_of_stock":  "1",
				"outOfStock":    "0",
			},
		})
		if err != nil {
			t.Fatalf("Search() error: %v", err)
		}
		if gotParams["filters"] != "fs_fsl,free_shipping,out_of_stock,super_deal" {
			t.Errorf("params[filters] = %#v, want fs_fsl,free_shipping,out_of_stock,super_deal", gotParams["filters"])
		}

		// When all boolean flags are 0/false and no caller filters, omit params["filters"].
		_, err = s.Search(context.Background(), &shop.SearchQuery{
			Query: "coffee",
			Filters: map[string]string{
				"free_shipping": "false",
				"out_of_stock":  "0",
				"super_deal":    "false",
			},
		})
		if err != nil {
			t.Fatalf("Search(disabled flags) error: %v", err)
		}
		if _, exists := gotParams["filters"]; exists {
			t.Errorf("expected params[filters] to be omitted when all flags disabled, got %#v", gotParams["filters"])
		}
	})

	t.Run("resizableUrl placeholder, preorder, subset cap, facet dedup", func(t *testing.T) {
		s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"dynamicSearchInfo": {
						"data": {
							"modules": [
								{
									"id": "ichiba_filters_recommended",
									"type": "ichiba_filters",
									"data": {
										"title": "おすすめ",
										"filters": [
											{"id": "rec-brand", "title": "ブランド", "options": [{"param": "brand_tags", "title": "Rec Apple", "value": "9999"}]}
										]
									}
								},
								{
									"id": "brand_filter",
									"type": "brand_filter",
									"data": {"brandName": "apple", "brandTags": ["1002851"]}
								},
								{
									"id": "ichiba_filters_brand",
									"type": "ichiba_filters",
									"data": {
										"title": "ブランド",
										"filters": [
											{"id": "brand-dup", "title": "ブランド", "options": [{"param": "brand_tags", "title": "Dup Apple", "value": "1002851"}]}
										]
									}
								},
								{
									"id": "ichiba_search",
									"type": "ichiba_search",
									"data": {
										"pagination": {"numFound": 5000, "subset": 2},
										"items": [
											{
												"code": "10001",
												"name": "Sponsored Item",
												"price": 1000,
												"url": "https://item.rakuten.co.jp/s/10001/",
												"shop": {"id": 10},
												"itemOptions": {"cpc": {"type": "rpp"}}
											},
											{
												"code": "10002",
												"name": "Preorder Item",
												"price": 2000,
												"url": "https://item.rakuten.co.jp/s/10002/",
												"images": [{"resizableUrl": "https://thumbnail.image.rakuten.co.jp/item.jpg?_ex=${width}x${height}"}],
												"shop": {"id": 10},
												"itemOptions": {"preOrder": true}
											},
											{
												"code": "bad-id",
												"name": "Malformed Organic Item",
												"price": 3000,
												"shop": {"id": 10}
											}
										]
									}
								}
							]
						}
					}
				}
			}`))
		})

		res, err := s.Search(context.Background(), &shop.SearchQuery{Query: "test", Page: 1, PageSize: 2})
		if err != nil {
			t.Fatalf("Search() error: %v", err)
		}
		// effectiveTotal = min(5000, 2) = 2; organic items = 2 (preorder + malformed); 0+2 < 2 -> HasMore=false.
		if res.HasMore {
			t.Errorf("HasMore = true, want false when capped by pagination.subset=2")
		}
		if len(res.Products) != 2 {
			t.Fatalf("len(Products) = %d, want 2", len(res.Products))
		}
		if res.Products[1].ImageURL != "https://thumbnail.image.rakuten.co.jp/item.jpg?_ex=400x400" {
			t.Errorf("ImageURL = %q, want resolved 400x400 URL", res.Products[1].ImageURL)
		}
		if res.Products[1].Availability.Status != shop.AvailabilityPreorder {
			t.Errorf("Availability = %+v, want preorder", res.Products[1].Availability)
		}
		if len(res.Filters) != 1 || res.Filters[0].Key != "brand_tags" || res.Filters[0].Options[0].Label != "apple" {
			t.Errorf("Filters = %+v, want single deduplicated brand_filter facet", res.Filters)
		}
	})

	t.Run("ichiba_search module error returns ErrStoreError", func(t *testing.T) {
		s := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"status": "SUCCESS",
				"body": {
					"dynamicSearchInfo": {
						"data": {
							"modules": [
								{"id": "ichiba_search", "error": {"code": 500, "message": "search backend failed"}}
							]
						}
					}
				}
			}`))
		})

		_, err := s.Search(context.Background(), &shop.SearchQuery{Query: "test"})
		assertShopErrorCode(t, err, shop.ErrStoreError)
	})

	t.Run("NaN/Inf MinRating and negative or overflow Page/PageSize", func(t *testing.T) {
		s, err := New(t.TempDir(), nil)
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		ctx := context.Background()

		for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			v := bad
			_, err := s.Search(ctx, &shop.SearchQuery{Query: "iphone", MinRating: &v})
			assertShopErrorCode(t, err, shop.ErrInvalidInput)
		}
		_, err = s.Search(ctx, &shop.SearchQuery{Query: "iphone", Page: -1})
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
		_, err = s.Search(ctx, &shop.SearchQuery{Query: "iphone", PageSize: -5})
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
		_, err = s.Search(ctx, &shop.SearchQuery{Query: "iphone", Page: 1001})
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
	})
}

func TestOffersDedupBuyBoxConditionsAndHasMore(t *testing.T) {
	t.Run("sponsored+organic dedup, single IsBuyBox, zero-price skip, preorder", func(t *testing.T) {
		var capturedCond any
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/mobile-bff/itemscreen/get/v16":
				_, _ = w.Write([]byte(sampleItemScreenJSON))
			case "/mobile-bff/dynamic/search/v1":
				var req map[string]any
				_ = json.NewDecoder(r.Body).Decode(&req)
				params := req["features"].(map[string]any)["dynamicSearchInfo"].(map[string]any)["params"].(map[string]any)
				capturedCond = params["condition"]
				_, _ = w.Write([]byte(`{
					"status": "SUCCESS",
					"body": {
						"dynamicSearchInfo": {
							"data": {
								"modules": [{
									"id": "ichiba_search",
									"data": {
										"pagination": {"numFound": 10},
										"items": [
											{
												"code": "10001910",
												"name": "Sponsored duplicate",
												"price": 133400,
												"url": "https://ad.rakuten.co.jp/redirect",
												"variantId": "r-sku00000003",
												"shop": {"id": 384677, "name": "Sponsored Name", "urlCode": "rakutenmobile-store"},
												"itemOptions": {"cpc": {"type": "rpp"}}
											},
											{
												"code": "10001910",
												"name": "Other variant same item",
												"price": 133400,
												"originalItemUrl": "https://item.rakuten.co.jp/rakutenmobile-store/iphone-17e/",
												"variantId": "r-sku00000001",
												"shop": {"id": 384677, "name": "楽天モバイル公式"},
												"itemOptions": {"preOrder": true}
											},
											{
												"code": "10001910",
												"name": "Organic preferred entry",
												"price": 133400,
												"originalItemUrl": "https://item.rakuten.co.jp/rakutenmobile-store/iphone-17e/",
												"variantId": "r-sku00000003",
												"shop": {"id": 384677, "name": "Organic Name"},
												"itemOptions": {}
											},
											{
												"code": "99999999",
												"name": "Zero price item",
												"price": 0,
												"shop": {"id": 555555, "name": "Freebie"}
											}
										]
									}
								}]
							}
						}
					}
				}`))
			}
		})

		res, err := s.Offers(context.Background(), "384677:10001910", &shop.OffersQuery{Condition: shop.ConditionNew})
		if err != nil {
			t.Fatalf("Offers() error: %v", err)
		}
		if capturedCond != "new" {
			t.Errorf("server condition param = %#v, want new", capturedCond)
		}
		if len(res.Offers) != 2 {
			t.Fatalf("len(Offers) = %d, want 2 (deduped + zero-price skipped): %+v", len(res.Offers), res.Offers)
		}
		// Entry 0 was sponsored r-sku00000003, upgraded in-place to organic r-sku00000003.
		if res.Offers[0].Seller.Name != "Organic Name" || !res.Offers[0].IsBuyBox {
			t.Errorf("Offers[0] = %+v, want organic upgraded IsBuyBox=true", res.Offers[0])
		}
		// Entry 1 is same shop+item but different variant: must NOT also be IsBuyBox, and preorder maps cleanly.
		if res.Offers[1].IsBuyBox || res.Offers[1].Availability.Status != shop.AvailabilityPreorder {
			t.Errorf("Offers[1] = %+v, want IsBuyBox=false and preorder", res.Offers[1])
		}
	})

	t.Run("strict condition filter and HasMore when page filtered to 0 offers", func(t *testing.T) {
		var capturedCond any
		s := newTestStore(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/mobile-bff/itemscreen/get/v16":
				_, _ = w.Write([]byte(sampleItemScreenJSON))
			case "/mobile-bff/dynamic/search/v1":
				var req map[string]any
				_ = json.NewDecoder(r.Body).Decode(&req)
				params := req["features"].(map[string]any)["dynamicSearchInfo"].(map[string]any)["params"].(map[string]any)
				capturedCond = params["condition"]
				_, _ = w.Write([]byte(`{
					"status": "SUCCESS",
					"body": {
						"dynamicSearchInfo": {
							"data": {
								"modules": [{
									"id": "ichiba_search",
									"data": {
										"pagination": {"numFound": 50},
										"items": [
											{
												"code": "30007777",
												"name": "Used Good Item",
												"price": 98000,
												"shop": {"id": 777222, "name": "中古ショップ"},
												"itemOptions": {"used": true, "usedCondition": "中古品-良い"}
											}
										]
									}
								}]
							}
						}
					}
				}`))
			}
		})

		res, err := s.Offers(context.Background(), "384677:10001910", &shop.OffersQuery{
			Condition: shop.ConditionUsedFair,
			Page:      1,
			PageSize:  1,
		})
		if err != nil {
			t.Fatalf("Offers(used_fair) error: %v", err)
		}
		if capturedCond != "used" {
			t.Errorf("server condition param = %#v, want used", capturedCond)
		}
		if len(res.Offers) != 0 {
			t.Errorf("len(Offers) = %d, want 0 (strictly filtered out used_good)", len(res.Offers))
		}
		if !res.HasMore {
			t.Errorf("HasMore = false, want true based on upstream progress (0+1 < 50)")
		}

		// Validation checks on Offers page/pageSize.
		_, err = s.Offers(context.Background(), "384677:10001910", &shop.OffersQuery{Page: -1})
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
		_, err = s.Offers(context.Background(), "384677:10001910", &shop.OffersQuery{PageSize: -1})
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
		_, err = s.Offers(context.Background(), "384677:10001910", &shop.OffersQuery{Page: 1001})
		assertShopErrorCode(t, err, shop.ErrInvalidInput)
	})
}

func TestReviewsLimitsCountFallbackAndEvaluationClamping(t *testing.T) {
	s, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	ctx := context.Background()

	_, err = s.Reviews(ctx, "384677:10001910", &shop.ReviewsQuery{Page: 101})
	assertShopErrorCode(t, err, shop.ErrInvalidInput)
	_, err = s.Reviews(ctx, "384677:10001910", &shop.ReviewsQuery{Page: -1})
	assertShopErrorCode(t, err, shop.ErrInvalidInput)
	_, err = s.Reviews(ctx, "384677:10001910", &shop.ReviewsQuery{PageSize: -1})
	assertShopErrorCode(t, err, shop.ErrInvalidInput)

	// Empty page must not report HasMore=true even if pageCount > page, and Count falls back to evalTotal.
	sEmptyPage := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"status": "SUCCESS",
			"body": {
				"reviewListInfo": {
					"data": {
						"summary": {
							"total": 0,
							"pageCount": 5,
							"evaluationTotals": [
								{"evaluationNumber": 5, "count": 4},
								{"evaluationNumber": 4, "count": 1}
							]
						},
						"reviews": []
					}
				}
			}
		}`))
	})
	resEmpty, err := sEmptyPage.Reviews(ctx, "384677:10001910", &shop.ReviewsQuery{Page: 2})
	if err != nil {
		t.Fatalf("Reviews(empty page) error: %v", err)
	}
	if resEmpty.HasMore {
		t.Errorf("HasMore = true on empty page, want false")
	}
	if resEmpty.Rating.Count != 5 {
		t.Errorf("Rating.Count = %d, want fallback evalTotal=5", resEmpty.Rating.Count)
	}

	// PageCount == 0 falls back to Total, and evaluation values clamp/guard NaN/Inf.
	sFallback := newTestStore(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"status": "SUCCESS",
			"body": {
				"reviewListInfo": {
					"data": {
						"summary": {"total": 10, "pageCount": 0},
						"reviews": [
							{"body": "nan", "userEvaluation": "NaN"},
							{"body": "inf", "userEvaluation": "Inf"},
							{"body": "high", "userEvaluation": "9"},
							{"body": "neg", "userEvaluation": "-3"}
						]
					}
				}
			}
		}`))
	})
	resFallback, err := sFallback.Reviews(ctx, "384677:10001910", &shop.ReviewsQuery{Page: 1, PageSize: 4})
	if err != nil {
		t.Fatalf("Reviews(fallback) error: %v", err)
	}
	if !resFallback.HasMore {
		t.Errorf("HasMore = false, want true when PageCount==0 and 4 < 10")
	}
	wantRatings := []int{0, 0, 5, 0}
	for i, want := range wantRatings {
		if got := resFallback.Reviews[i].Rating; got != want {
			t.Errorf("Reviews[%d].Rating = %d, want %d", i, got, want)
		}
	}
}
