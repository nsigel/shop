package rakuten

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/saucesteals/shop"
)

const (
	dynamicSearchPath       = "dynamic/search/v1"
	dynamicSearchFeatureKey = "dynamicSearchInfo"
	dynamicSearchConfig     = "ichiba_search_android"
	defaultSearchPageSize   = 30
	maxSearchPageSize       = 60
	maxSearchPage           = 1000
)

type dynamicSearchResponse struct {
	Modules []dynamicSearchModule `json:"modules"`
}

type dynamicSearchModule struct {
	ID    string          `json:"id"`
	Type  string          `json:"type"`
	Data  json.RawMessage `json:"data"`
	Error json.RawMessage `json:"error,omitempty"`
}

type ichibaSearchModuleData struct {
	Pagination *searchPagination `json:"pagination"`
	Items      []searchItem      `json:"items"`
	Error      json.RawMessage   `json:"error,omitempty"`
}

type searchPagination struct {
	NumFound int `json:"numFound"`
	Subset   int `json:"subset"`
}

type searchItem struct {
	Code            string             `json:"code"`
	Name            string             `json:"name"`
	Price           int64              `json:"price"`
	OriginalItemURL string             `json:"originalItemUrl"`
	URL             string             `json:"url"`
	ProductURL      string             `json:"productUrl"`
	RanCode         string             `json:"rancode"`
	VariantID       string             `json:"variantId"`
	Brand           json.RawMessage    `json:"brand"`
	IsSoldOut       bool               `json:"isSoldOut"`
	Images          []searchImage      `json:"images"`
	Review          *searchReview      `json:"review"`
	Point           *searchPoint       `json:"point"`
	Shipping        *searchShipping    `json:"shipping"`
	Shop            *searchShop        `json:"shop"`
	ItemOptions     *searchItemOptions `json:"itemOptions"`
}

type searchImage struct {
	URL          string `json:"url"`
	ResizableURL string `json:"resizableUrl"`
}

type searchReview struct {
	Score      float64 `json:"score"`
	NumReviews int     `json:"numReviews"`
}

type searchPoint struct {
	Count int64 `json:"count"`
}

type searchShipping struct {
	Price               *int64 `json:"price"`
	EstimateDeliveryDay string `json:"estimateDeliveryDay"`
}

type searchShop struct {
	ID      int64  `json:"id"`
	Code    string `json:"code"`
	URLCode string `json:"urlCode"`
	Name    string `json:"name"`
	URL     string `json:"url"`
}

type searchItemOptions struct {
	Shop39        bool            `json:"shop39"`
	Used          bool            `json:"used"`
	UsedCondition string          `json:"usedCondition"`
	SuperDeal     bool            `json:"superDeal"`
	PreOrder      bool            `json:"preOrder"`
	CPC           json.RawMessage `json:"cpc"`
}

type genreTreeModuleData struct {
	ParentCategory *genreTreeNode `json:"parentCategory"`
}

type genreTreeNode struct {
	ID       int64           `json:"id"`
	Name     string          `json:"name"`
	Count    int             `json:"count"`
	Children []genreTreeNode `json:"children"`
}

type brandFilterModuleData struct {
	BrandName string            `json:"brandName"`
	BrandTags []string          `json:"brandTags"`
	Labels    map[string]string `json:"labels"`
}

type ichibaFiltersModuleData struct {
	Title   string              `json:"title"`
	Filters []ichibaFilterGroup `json:"filters"`
}

type ichibaFilterGroup struct {
	ID      string               `json:"id"`
	Title   string               `json:"title"`
	Options []ichibaFilterOption `json:"options"`
}

type ichibaFilterOption struct {
	Param string `json:"param"`
	Title string `json:"title"`
	Value string `json:"value"`
}

// Search performs a product search on Rakuten Ichiba using the guest mobile BFF.
func (s *Store) Search(ctx context.Context, query *shop.SearchQuery) (*shop.SearchResult, error) {
	if query == nil {
		return nil, shop.Errorf(shop.ErrInvalidInput, "search query is required")
	}
	if query.Cursor != "" {
		return nil, shop.Errorf(shop.ErrNotSupported, "rakuten: cursor pagination is not supported")
	}

	q := strings.TrimSpace(query.Query)
	cat := strings.TrimSpace(query.Category)
	if q == "" && cat == "" && !hasShopFilter(query.Filters) {
		return nil, shop.Errorf(shop.ErrInvalidInput, "search query, category, or shop filter is required")
	}

	if query.MinPrice != nil && *query.MinPrice < 0 {
		return nil, shop.Errorf(shop.ErrInvalidInput, "minPrice must be non-negative")
	}
	if query.MaxPrice != nil && *query.MaxPrice < 0 {
		return nil, shop.Errorf(shop.ErrInvalidInput, "maxPrice must be non-negative")
	}
	if query.MinPrice != nil && query.MaxPrice != nil && *query.MinPrice > *query.MaxPrice {
		return nil, shop.Errorf(shop.ErrInvalidInput, "minPrice cannot exceed maxPrice")
	}
	if query.MinRating != nil && (math.IsNaN(*query.MinRating) || math.IsInf(*query.MinRating, 0) || *query.MinRating < 0 || *query.MinRating > 5) {
		return nil, shop.Errorf(shop.ErrInvalidInput, "minRating must be between 0 and 5")
	}
	if query.Page < 0 {
		return nil, shop.Errorf(shop.ErrInvalidInput, "page must be non-negative")
	}
	if query.Page > maxSearchPage {
		return nil, shop.Errorf(shop.ErrInvalidInput, "page must not exceed %d", maxSearchPage)
	}
	if query.PageSize < 0 {
		return nil, shop.Errorf(shop.ErrInvalidInput, "pageSize must be non-negative")
	}

	sortParam, err := mapSearchSort(query.Sort)
	if err != nil {
		return nil, err
	}

	page := query.Page
	if page == 0 {
		page = 1
	}
	pageSize := clampPageSize(query.PageSize, defaultSearchPageSize, maxSearchPageSize)
	offset := (page - 1) * pageSize

	params := map[string]any{
		"config": dynamicSearchConfig,
		"lang":   "ja",
		"v":      4,
		"offset": offset,
		"items":  pageSize,
		"sort":   sortParam,
	}
	if q != "" {
		params["query"] = q
	}
	if query.MinPrice != nil {
		params["priceMin"] = *query.MinPrice
	}
	if query.MaxPrice != nil {
		params["priceMax"] = *query.MaxPrice
	}
	if query.MinRating != nil {
		params["review"] = strconv.FormatFloat(*query.MinRating, 'f', -1, 64)
	}
	if cat != "" {
		params["category"] = cat
	}
	applySearchFilters(params, query.Filters)

	resp, err := s.doDynamicSearch(ctx, params)
	if err != nil {
		return nil, err
	}

	searchMod, facets, err := extractSearchModules(resp.Modules)
	if err != nil {
		return nil, err
	}

	var rawItems []searchItem
	var numFound int
	var effectiveTotal int
	if searchMod != nil {
		rawItems = searchMod.Items
		if searchMod.Pagination != nil {
			numFound = searchMod.Pagination.NumFound
		}
		effectiveTotal = effectiveSearchTotal(searchMod.Pagination)
	}

	limit := min(len(rawItems), pageSize)

	products := make([]shop.ProductSummary, 0, limit)
	for _, item := range rawItems {
		if len(products) >= pageSize {
			break
		}
		summary, ok := mapSearchItemToSummary(item)
		if !ok {
			continue
		}
		products = append(products, summary)
	}

	count := numFound
	if count <= 0 && len(products) > 0 {
		count = len(products)
	}
	consumed := min(countOrganicItems(rawItems), pageSize)
	hasMore := consumed > 0 && offset+consumed < effectiveTotal

	return &shop.SearchResult{
		Products: products,
		Count:    count,
		Page:     page,
		HasMore:  hasMore,
		Filters:  facets,
	}, nil
}

func (s *Store) doDynamicSearch(ctx context.Context, params map[string]any) (*dynamicSearchResponse, error) {
	req := bffEnvelopeRequest{
		Features: map[string]bffFeatureRequest{
			dynamicSearchFeatureKey: {Params: params},
		},
	}

	var resp dynamicSearchResponse
	if err := s.doBFFGuest(ctx, dynamicSearchPath, req, dynamicSearchFeatureKey, &resp); err != nil {
		return nil, err
	}

	return &resp, nil
}

func mapSearchSort(sort shop.SearchSort) (string, error) {
	switch sort {
	case "", shop.SortRelevance:
		return "relevancy", nil
	case shop.SortPriceLow:
		return "price_low_to_high", nil
	case shop.SortPriceHigh:
		return "price_high_to_low", nil
	case shop.SortRating:
		return "review_score", nil
	case shop.SortNewest:
		return "newest", nil
	case shop.SortBestSeller:
		return "review_count", nil
	default:
		return "", shop.Errorf(shop.ErrInvalidInput, "unsupported sort %q", sort)
	}
}

func hasShopFilter(filters map[string]string) bool {
	for _, key := range []string{"shop_id", "shopId", "shop_code", "shopCode"} {
		if strings.TrimSpace(filters[key]) != "" {
			return true
		}
	}

	return false
}

func applySearchFilters(params map[string]any, filters map[string]string) {
	if len(filters) == 0 {
		return
	}

	keys := make([]string, 0, len(filters))
	for k := range filters {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var filterTokens []string
	seenTokens := make(map[string]struct{})
	addFilterToken := func(tok string) {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			return
		}
		if _, exists := seenTokens[tok]; exists {
			return
		}
		seenTokens[tok] = struct{}{}
		filterTokens = append(filterTokens, tok)
	}

	for _, rawKey := range keys {
		val := strings.TrimSpace(filters[rawKey])
		if val == "" {
			continue
		}
		switch rawKey {
		case "free_shipping", "freeShipping":
			if isBoolFilterEnabled(val) {
				addFilterToken("free_shipping")
			}
		case "shop_id", "shopId":
			params["shopId"] = val
		case "shop_code", "shopCode":
			params["shopCode"] = val
		case "region":
			params["region"] = val
		case "out_of_stock", "outOfStock":
			if isBoolFilterEnabled(val) {
				addFilterToken("out_of_stock")
			}
		case "super_deal", "superDeal":
			if isBoolFilterEnabled(val) {
				addFilterToken("super_deal")
			}
		case "condition":
			params["condition"] = val
		case "excluded_keyword", "excludedKeyword":
			params["excludedKeyword"] = val
		case "tags":
			params["tags"] = val
		case "brand_tags", "brandTags":
			params["brandTags"] = val
		case "filters":
			for _, part := range strings.Split(val, ",") {
				addFilterToken(part)
			}
		}
	}

	if len(filterTokens) > 0 {
		params["filters"] = strings.Join(filterTokens, ",")
	}
}

func isBoolFilterEnabled(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true":
		return true
	default:
		return false
	}
}

func effectiveSearchTotal(p *searchPagination) int {
	if p == nil || p.NumFound <= 0 {
		return 0
	}
	total := p.NumFound
	if p.Subset > 0 && p.Subset < total {
		total = p.Subset
	}

	return total
}

func countOrganicItems(items []searchItem) int {
	n := 0
	for _, item := range items {
		if !isSearchItemSponsored(item.ItemOptions) {
			n++
		}
	}

	return n
}

func clampPageSize(requested, def, max int) int {
	if requested <= 0 {
		return def
	}
	if requested > max {
		return max
	}

	return requested
}

func searchModuleErrorMessage(raw json.RawMessage) (string, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 ||
		bytes.Equal(trimmed, []byte("null")) ||
		bytes.Equal(trimmed, []byte(`""`)) ||
		bytes.Equal(trimmed, []byte("{}")) ||
		bytes.Equal(trimmed, []byte("false")) {
		return "", false
	}

	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		s = strings.TrimSpace(s)
		if s == "" {
			return "", false
		}

		return s, true
	}

	var obj struct {
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		msg := strings.TrimSpace(obj.Message)
		if detail := strings.TrimSpace(obj.Detail); detail != "" {
			if msg != "" {
				msg += ": " + detail
			} else {
				msg = detail
			}
		}
		if msg != "" {
			return msg, true
		}
	}

	return truncateBody(trimmed), true
}

func extractSearchModules(modules []dynamicSearchModule) (*ichibaSearchModuleData, []shop.SearchFilter, error) {
	var searchMod *ichibaSearchModuleData
	var facets []shop.SearchFilter
	seenFacetKeys := make(map[string]struct{})
	addFacet := func(f shop.SearchFilter) {
		if f.Key == "" || len(f.Options) == 0 {
			return
		}
		if _, dup := seenFacetKeys[f.Key]; dup {
			return
		}
		seenFacetKeys[f.Key] = struct{}{}
		facets = append(facets, f)
	}

	for _, mod := range modules {
		if mod.ID == "ichiba_search" {
			if msg, hasErr := searchModuleErrorMessage(mod.Error); hasErr {
				return nil, nil, shop.Errorf(shop.ErrStoreError, "rakuten search module error: %s", msg)
			}
		}
		if mod.ID == "ichiba_filters_recommended" {
			continue
		}

		trimmed := bytes.TrimSpace(mod.Data)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}

		switch {
		case mod.ID == "ichiba_search":
			var data ichibaSearchModuleData
			if err := json.Unmarshal(trimmed, &data); err == nil {
				if msg, hasErr := searchModuleErrorMessage(data.Error); hasErr {
					return nil, nil, shop.Errorf(shop.ErrStoreError, "rakuten search module error: %s", msg)
				}
				searchMod = &data
			}

		case mod.ID == "genre_tree" || mod.Type == "genre_tree":
			var data genreTreeModuleData
			if err := json.Unmarshal(trimmed, &data); err == nil && data.ParentCategory != nil && len(data.ParentCategory.Children) > 0 {
				opts := make([]shop.SearchFilterOption, 0, len(data.ParentCategory.Children))
				for _, child := range data.ParentCategory.Children {
					if child.ID <= 0 || child.Name == "" {
						continue
					}
					opts = append(opts, shop.SearchFilterOption{
						Value: strconv.FormatInt(child.ID, 10),
						Label: child.Name,
						Count: child.Count,
					})
				}
				addFacet(shop.SearchFilter{
					Name:    "Category",
					Key:     "category",
					Options: opts,
				})
			}

		case mod.ID == "brand_filter" || mod.Type == "brand_filter":
			var data brandFilterModuleData
			if err := json.Unmarshal(trimmed, &data); err == nil && len(data.BrandTags) > 0 {
				name := strings.TrimSpace(data.Labels["banner.filter.title"])
				if name == "" {
					name = "Brand"
				}
				label := strings.TrimSpace(data.BrandName)
				if label == "" {
					label = name
				}
				addFacet(shop.SearchFilter{
					Name: name,
					Key:  "brand_tags",
					Options: []shop.SearchFilterOption{
						{
							Value: strings.Join(data.BrandTags, ","),
							Label: label,
						},
					},
				})
			}

		case mod.Type == "ichiba_filters" || mod.ID == "ichiba_filters":
			var data ichibaFiltersModuleData
			if err := json.Unmarshal(trimmed, &data); err != nil {
				continue
			}
			for _, grp := range data.Filters {
				opts := make([]shop.SearchFilterOption, 0, len(grp.Options))
				key := grp.ID
				for _, o := range grp.Options {
					val := strings.TrimSpace(o.Value)
					if val == "" {
						continue
					}
					if o.Param != "" && key == grp.ID {
						key = o.Param
					}
					label := strings.TrimSpace(o.Title)
					if label == "" {
						label = val
					}
					opts = append(opts, shop.SearchFilterOption{
						Value: val,
						Label: label,
					})
				}
				if len(opts) == 0 {
					continue
				}
				name := strings.TrimSpace(grp.Title)
				if name == "" {
					name = strings.TrimSpace(data.Title)
				}
				if name == "" {
					name = key
				}
				addFacet(shop.SearchFilter{
					Name:    name,
					Key:     key,
					Options: opts,
				})
			}
		}
	}

	return searchMod, facets, nil
}

func extractShopAndItemID(item searchItem) (shopID, itemID int64, ok bool) {
	if item.Shop != nil {
		shopID = item.Shop.ID
		if shopID <= 0 && item.Shop.Code != "" {
			if parsed, valid := parsePositiveInt64(strings.TrimSpace(item.Shop.Code)); valid {
				shopID = parsed
			}
		}
	}
	if parsed, valid := parsePositiveInt64(strings.TrimSpace(item.Code)); valid {
		itemID = parsed
	}

	return shopID, itemID, shopID > 0 && itemID > 0
}

func mapSearchItemToSummary(item searchItem) (shop.ProductSummary, bool) {
	shopID, itemID, ok := extractShopAndItemID(item)
	if !ok {
		return shop.ProductSummary{}, false
	}

	itemURL := strings.TrimSpace(item.OriginalItemURL)
	if itemURL == "" {
		itemURL = strings.TrimSpace(item.URL)
	}

	var imageURL string
	for _, img := range item.Images {
		if u := strings.TrimSpace(img.URL); u != "" {
			imageURL = u
			break
		}
		if u := resolveResizableImageURL(img.ResizableURL); u != "" {
			imageURL = u
			break
		}
	}

	var price *shop.Money
	if item.Price > 0 {
		m := jpyMoney(item.Price)
		price = &m
	}

	var rating *shop.Rating
	if item.Review != nil && (item.Review.NumReviews > 0 || item.Review.Score > 0) {
		rating = &shop.Rating{
			Average: item.Review.Score,
			Count:   item.Review.NumReviews,
		}
	}

	availability := mapSearchItemAvailability(item)

	sponsored := isSearchItemSponsored(item.ItemOptions)
	var badge string
	if item.ItemOptions != nil && item.ItemOptions.SuperDeal {
		badge = "Super DEAL"
	}

	attrs := map[string]any{
		"shopId": shopID,
		"itemId": itemID,
	}
	if item.Shop != nil && item.Shop.Name != "" {
		attrs["shopName"] = item.Shop.Name
	}
	if item.VariantID != "" {
		attrs["variantId"] = item.VariantID
	}
	if item.Point != nil && item.Point.Count > 0 {
		attrs["points"] = item.Point.Count
	}
	if item.Shipping != nil && item.Shipping.Price != nil {
		attrs["shippingFee"] = *item.Shipping.Price
	}
	if item.ItemOptions != nil {
		attrs["shop39"] = item.ItemOptions.Shop39
	}
	if item.RanCode != "" {
		attrs["rancode"] = item.RanCode
	}
	if item.ProductURL != "" {
		attrs["productUrl"] = item.ProductURL
	}

	return shop.ProductSummary{
		ID:           formatItemID(shopID, itemID, ""),
		Title:        strings.TrimSpace(item.Name),
		Brand:        extractSearchBrand(item.Brand),
		URL:          itemURL,
		ImageURL:     imageURL,
		Price:        price,
		Rating:       rating,
		Availability: availability,
		Sponsored:    sponsored,
		Badge:        badge,
		Attributes:   attrs,
	}, true
}

func resolveResizableImageURL(raw string) string {
	u := strings.TrimSpace(raw)
	if u == "" {
		return ""
	}
	u = strings.ReplaceAll(u, "${width}x${height}", "400x400")
	u = strings.ReplaceAll(u, "${width}", "400")
	u = strings.ReplaceAll(u, "${height}", "400")

	return u
}

func mapSearchItemAvailability(item searchItem) shop.Availability {
	if item.IsSoldOut {
		return shop.Availability{Status: shop.AvailabilityOutOfStock}
	}
	if item.ItemOptions != nil && item.ItemOptions.PreOrder {
		return shop.Availability{Status: shop.AvailabilityPreorder}
	}

	return shop.Availability{Status: shop.AvailabilityInStock}
}

func isSearchItemSponsored(opts *searchItemOptions) bool {
	if opts == nil {
		return false
	}
	trimmed := bytes.TrimSpace(opts.CPC)

	return len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null"))
}

func extractSearchBrand(raw json.RawMessage) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(trimmed, &obj); err == nil {
		return strings.TrimSpace(obj.Name)
	}

	return ""
}
