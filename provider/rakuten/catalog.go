package rakuten

import (
	"cmp"
	"context"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	rk "github.com/nsigel/rakuten"

	"github.com/saucesteals/shop"
)

// Search performs a product search on Rakuten Ichiba.
func (s *Store) Search(ctx context.Context, query *shop.SearchQuery) (*shop.SearchResult, error) {
	if query == nil {
		return nil, shop.Errorf(shop.ErrInvalidInput, "search query is required")
	}
	if query.Cursor != "" {
		return nil, shop.Errorf(shop.ErrNotSupported, "rakuten: cursor pagination is not supported")
	}

	sortVal, err := mapSearchSort(query.Sort)
	if err != nil {
		return nil, err
	}

	params := rk.SearchParams{
		Query:    query.Query,
		Category: query.Category,
		Page:     query.Page,
		PageSize: query.PageSize,
		Sort:     sortVal,
	}
	if query.MinPrice != nil {
		if *query.MinPrice < 0 {
			return nil, shop.Errorf(shop.ErrInvalidInput, "minPrice must be non-negative")
		}
		params.MinPriceYen = *query.MinPrice
	}
	if query.MaxPrice != nil {
		if *query.MaxPrice < 0 {
			return nil, shop.Errorf(shop.ErrInvalidInput, "maxPrice must be non-negative")
		}
		params.MaxPriceYen = *query.MaxPrice
	}
	if query.MinRating != nil {
		if *query.MinRating < 0 || *query.MinRating > 5 {
			return nil, shop.Errorf(shop.ErrInvalidInput, "minRating must be between 0 and 5")
		}
		params.MinRating = *query.MinRating
	}
	if err := applyShopSearchFilters(&params, query.Filters); err != nil {
		return nil, err
	}

	res, err := s.client.Search(ctx, params)
	if err != nil {
		return nil, mapError(err)
	}

	products := make([]shop.ProductSummary, 0, len(res.Items))
	for _, it := range res.Items {
		products = append(products, mapSearchItemToSummary(it))
	}
	facets := make([]shop.SearchFilter, 0, len(res.Facets))
	for _, f := range res.Facets {
		opts := make([]shop.SearchFilterOption, len(f.Options))
		for i, o := range f.Options {
			opts[i] = shop.SearchFilterOption{Value: o.Value, Label: o.Label, Count: o.Count}
		}
		facets = append(facets, shop.SearchFilter{Name: f.Name, Key: f.Key, Options: opts})
	}

	return &shop.SearchResult{
		Products: products,
		Count:    res.Total,
		Page:     res.Page,
		HasMore:  res.HasMore,
		Filters:  facets,
	}, nil
}

// Product fetches full product details for "<shopId>:<itemId>[@<variantId>]".
func (s *Store) Product(ctx context.Context, productID string) (*shop.Product, error) {
	ref, err := rk.ParseItemRef(productID)
	if err != nil {
		return nil, mapError(err)
	}

	item, err := s.client.Item(ctx, ref)
	if err != nil {
		return nil, mapError(err)
	}

	selected, err := item.SelectVariant(ref.VariantID)
	if err != nil {
		return nil, mapError(err)
	}

	description := cmp.Or(item.Description, item.SalesDescription)

	var price *shop.Money
	if selected != nil && selected.PriceYen > 0 {
		m := jpyMoney(selected.PriceYen)
		price = &m
	} else if item.MinPriceYen > 0 {
		m := jpyMoney(item.MinPriceYen)
		price = &m
	}

	var rating *shop.Rating
	if item.Rating != nil {
		rating = &shop.Rating{Average: item.Rating.Average, Count: item.Rating.Count}
	}

	var seller *shop.Seller
	if item.Shop != nil && item.Shop.Name != "" {
		seller = &shop.Seller{
			ID:   strconv.FormatInt(item.Shop.ID, 10),
			Name: item.Shop.Name,
			URL:  item.Shop.URL,
		}
	}

	var brand string
	var specs []shop.Spec
	if selected != nil {
		brand = selected.Brand
		for _, a := range selected.Attributes {
			val := strings.Join(a.Values, ", ")
			if a.Unit != "" {
				val += " " + a.Unit
			}
			specs = append(specs, shop.Spec{Name: a.Name, Value: val})
		}
		if selected.JAN != "" {
			specs = append(specs, shop.Spec{Name: "JAN", Value: selected.JAN})
		}
	}

	var variantInfo *shop.VariantInfo
	if selected != nil && (len(item.VariantSelectors) > 0 || len(selected.SelectorValues) > 0 || len(item.Variants) > 1 || ref.VariantID != "") {
		variantInfo = &shop.VariantInfo{
			ParentID: item.Ref().String(),
			Selected: selected.SelectorValues,
		}
	}

	freeShip := item.FreeShipping
	if selected != nil && selected.FreeShipping {
		freeShip = true
	}

	attrs := map[string]any{
		"shopId":       ref.ShopID,
		"itemId":       ref.ItemID,
		"freeShipping": freeShip,
	}
	if item.ItemCode != "" {
		attrs["itemCode"] = item.ItemCode
	}
	if item.ManageNumber != "" {
		attrs["manageNumber"] = item.ManageNumber
	}
	if item.CategoryID != "" {
		attrs["categoryId"] = item.CategoryID
	}
	if selected != nil && selected.ID != "" {
		attrs["variantId"] = selected.ID
	}
	if selected != nil && selected.JAN != "" {
		attrs["jan"] = selected.JAN
	}
	if item.Shop != nil {
		attrs["is39Shop"] = item.Shop.Is39Shop
	}
	if item.Points > 0 {
		attrs["points"] = item.Points
	}

	avail := shop.Availability{Status: mapAvailabilityStatus(item.Availability), Message: item.DeliveryCaption}
	if selected != nil {
		avail = shop.Availability{
			Status:  mapAvailabilityStatus(selected.Availability),
			Message: cmp.Or(selected.DeliveryCaption, item.DeliveryCaption),
		}
	}

	return &shop.Product{
		ID:           ref.String(),
		Title:        item.Title,
		Brand:        brand,
		Description:  description,
		URL:          item.URL,
		Images:       collectShopImages(selected, item.Images),
		Price:        price,
		Rating:       rating,
		Availability: avail,
		Seller:       seller,
		Specs:        specs,
		VariantInfo:  variantInfo,
		Attributes:   attrs,
	}, nil
}

// Variants returns the full variant dimension and combination tree for a product.
func (s *Store) Variants(ctx context.Context, productID string) (*shop.VariantsResult, error) {
	ref, err := rk.ParseItemRef(productID)
	if err != nil {
		return nil, mapError(err)
	}
	item, err := s.client.Item(ctx, ref)
	if err != nil {
		return nil, mapError(err)
	}

	type optKey struct{ dim, val string }
	type optAgg struct {
		availID, availImg, fallbackID, fallbackImg string
	}

	optIdx := make(map[optKey]*optAgg)
	combos := make([]shop.VariantCombo, 0, len(item.Variants))
	for i := range item.Variants {
		v := &item.Variants[i]
		pid := (rk.ItemRef{ShopID: ref.ShopID, ItemID: ref.ItemID, VariantID: v.ID}).String()
		avail := v.Available()
		combo := shop.VariantCombo{
			Values:    v.SelectorValues,
			ProductID: pid,
			Available: avail,
		}
		if v.PriceYen > 0 {
			m := jpyMoney(v.PriceYen)
			combo.Price = &m
		}
		combos = append(combos, combo)

		var img string
		if len(v.Images) > 0 {
			img = v.Images[0]
		}
		for dim, val := range v.SelectorValues {
			k := optKey{dim: dim, val: val}
			agg := optIdx[k]
			if agg == nil {
				agg = &optAgg{}
				optIdx[k] = agg
			}
			if avail {
				if agg.availID == "" {
					agg.availID = pid
				}
				if agg.availImg == "" && img != "" {
					agg.availImg = img
				}
			} else {
				if agg.fallbackID == "" {
					agg.fallbackID = pid
				}
				if agg.fallbackImg == "" && img != "" {
					agg.fallbackImg = img
				}
			}
		}
	}

	dims := make([]shop.VariantDimension, 0, len(item.VariantSelectors))
	for _, sel := range item.VariantSelectors {
		opts := make([]shop.VariantOption, 0, len(sel.Values))
		for _, sv := range sel.Values {
			opt := shop.VariantOption{Value: sv.Label}
			if agg := optIdx[optKey{dim: sel.Label, val: sv.Label}]; agg != nil {
				opt.Available = agg.availID != ""
				opt.ProductID = cmp.Or(agg.availID, agg.fallbackID)
				opt.ImageURL = cmp.Or(agg.availImg, agg.fallbackImg)
			}
			opts = append(opts, opt)
		}
		dims = append(dims, shop.VariantDimension{Name: sel.Label, Options: opts})
	}

	return &shop.VariantsResult{
		ParentID:     item.Ref().String(),
		Dimensions:   dims,
		Combinations: combos,
	}, nil
}

// Reviews fetches customer reviews for a product.
func (s *Store) Reviews(ctx context.Context, productID string, opts *shop.ReviewsQuery) (*shop.ReviewsResult, error) {
	ref, err := rk.ParseItemRef(productID)
	if err != nil {
		return nil, mapError(err)
	}
	if opts == nil {
		opts = &shop.ReviewsQuery{}
	}
	sortVal, err := mapReviewSort(opts.Sort)
	if err != nil {
		return nil, err
	}

	var ratingFilter int
	if opts.Rating != nil {
		if *opts.Rating < 1 || *opts.Rating > 5 {
			return nil, shop.Errorf(shop.ErrInvalidInput, "rating filter must be between 1 and 5")
		}
		ratingFilter = *opts.Rating
	}

	res, err := s.client.Reviews(ctx, ref, rk.ReviewParams{
		Page:     opts.Page,
		PageSize: opts.PageSize,
		Sort:     sortVal,
		Rating:   ratingFilter,
	})
	if err != nil {
		return nil, mapError(err)
	}

	pageSize := opts.PageSize
	if pageSize <= 0 {
		pageSize = 20
	} else if pageSize > 30 {
		pageSize = 30
	}
	idPrefix := (rk.ItemRef{ShopID: ref.ShopID, ItemID: ref.ItemID}).String() + ":"
	baseIdx := (res.Page-1)*pageSize + 1

	reviews := make([]shop.Review, 0, len(res.Reviews))
	for i, r := range res.Reviews {
		var imgs []shop.Image
		for _, img := range r.Images {
			imgs = append(imgs, shop.Image{URL: img.URL, Alt: img.Title})
		}
		var attrs map[string]any
		for _, kv := range [3][2]string{
			{"variantInfo", r.VariantInfo},
			{"shopReply", r.ShopReply},
			{"ageDisplay", r.AgeDisplay},
		} {
			if kv[1] != "" {
				if attrs == nil {
					attrs = make(map[string]any, 3)
				}
				attrs[kv[0]] = kv[1]
			}
		}
		var dateStr string
		if !r.Date.IsZero() {
			dateStr = r.Date.Format(time.DateOnly)
		}
		reviews = append(reviews, shop.Review{
			ID:         idPrefix + strconv.Itoa(baseIdx+i),
			Author:     r.Author,
			Title:      r.Title,
			Body:       r.Body,
			Rating:     r.Rating,
			Date:       dateStr,
			Verified:   r.Verified,
			Helpful:    r.Helpful,
			Images:     imgs,
			Attributes: attrs,
		})
	}

	rating := shop.Rating{
		Average: res.Summary.Average,
		Count:   int(res.Summary.Total),
		Stars:   starBreakdown(res.Summary.StarCounts),
	}

	return &shop.ReviewsResult{
		Rating:  rating,
		Reviews: reviews,
		Page:    res.Page,
		HasMore: res.HasMore,
	}, nil
}

// Offers lists competing shop offers for a product.
func (s *Store) Offers(ctx context.Context, productID string, opts *shop.OffersQuery) (*shop.OffersResult, error) {
	ref, err := rk.ParseItemRef(productID)
	if err != nil {
		return nil, mapError(err)
	}
	if opts == nil {
		opts = &shop.OffersQuery{}
	}
	if err := validateOfferCondition(opts.Condition); err != nil {
		return nil, err
	}

	res, err := s.client.Offers(ctx, ref, rk.OfferParams{
		Condition: mapOfferConditionToParam(opts.Condition),
		Page:      opts.Page,
		PageSize:  opts.PageSize,
	})
	if err != nil {
		return nil, mapError(err)
	}

	offers := make([]shop.Offer, 0, len(res.Offers))
	for _, o := range res.Offers {
		cond := mapOfferCondition(o.Used, o.UsedCondition)
		if opts.Condition != shop.ConditionAny && cond != opts.Condition {
			continue
		}
		offers = append(offers, mapOffer(o, cond))
	}

	return &shop.OffersResult{
		Offers:  offers,
		Page:    res.Page,
		HasMore: res.HasMore,
	}, nil
}

func mapSearchSort(sort shop.SearchSort) (rk.SearchSort, error) {
	switch sort {
	case "", shop.SortRelevance:
		return rk.SortRelevance, nil
	case shop.SortPriceLow:
		return rk.SortPriceAsc, nil
	case shop.SortPriceHigh:
		return rk.SortPriceDesc, nil
	case shop.SortRating:
		return rk.SortRating, nil
	case shop.SortNewest:
		return rk.SortNewest, nil
	case shop.SortBestSeller:
		return rk.SortReviewCount, nil
	default:
		return "", shop.Errorf(shop.ErrInvalidInput, "unsupported sort %q", sort)
	}
}

func mapReviewSort(sort shop.ReviewSort) (rk.ReviewSort, error) {
	switch sort {
	case "", shop.ReviewSortRecent:
		return rk.ReviewSortRecent, nil
	case shop.ReviewSortHelpful:
		return rk.ReviewSortHelpful, nil
	case shop.ReviewSortRating:
		return rk.ReviewSortRating, nil
	default:
		return "", shop.Errorf(shop.ErrInvalidInput, "unsupported review sort %q", sort)
	}
}

func applyShopSearchFilters(p *rk.SearchParams, filters map[string]string) error {
	for _, k := range slices.Sorted(maps.Keys(filters)) {
		v := strings.TrimSpace(filters[k])
		if v == "" {
			continue
		}
		switch k {
		case "free_shipping", "freeShipping":
			p.FreeShipping = v == "1" || strings.EqualFold(v, "true")
		case "out_of_stock", "outOfStock", "include_sold_out":
			p.IncludeSoldOut = v == "1" || strings.EqualFold(v, "true")
		case "super_deal", "superDeal":
			p.SuperDeal = v == "1" || strings.EqualFold(v, "true")
		case "shop_id", "shopId":
			id, err := strconv.ParseInt(v, 10, 64)
			if err != nil || id <= 0 {
				return shop.Errorf(shop.ErrInvalidInput, "invalid shop_id filter %q", v)
			}
			p.ShopID = id
		case "shop_code", "shopCode":
			p.ShopCode = v
		case "region":
			p.Region = v
		case "condition":
			p.Condition = v
		case "excluded_keyword", "excludedKeyword":
			p.ExcludedKeyword = v
		}
	}
	return nil
}

func mapSearchItemToSummary(it rk.SearchItem) shop.ProductSummary {
	var price *shop.Money
	if it.PriceYen > 0 {
		m := jpyMoney(it.PriceYen)
		price = &m
	}
	var rating *shop.Rating
	if it.Rating != nil {
		rating = &shop.Rating{Average: it.Rating.Average, Count: it.Rating.Count}
	}
	var badge string
	if it.SuperDeal {
		badge = "Super DEAL"
	}

	attrs := map[string]any{
		"shopId": it.ShopID,
		"itemId": it.ItemID,
		"shop39": it.Shop39,
	}
	if it.Shop != nil && it.Shop.Name != "" {
		attrs["shopName"] = it.Shop.Name
	}
	if it.VariantID != "" {
		attrs["variantId"] = it.VariantID
	}
	if it.Points > 0 {
		attrs["points"] = it.Points
	}
	if it.Shipping != nil && it.Shipping.FeeYen != nil {
		attrs["shippingFee"] = *it.Shipping.FeeYen
	}
	if it.ProductURL != "" {
		attrs["productUrl"] = it.ProductURL
	}

	return shop.ProductSummary{
		ID:           (rk.ItemRef{ShopID: it.ShopID, ItemID: it.ItemID}).String(),
		Title:        it.Title,
		Brand:        it.Brand,
		URL:          it.URL,
		ImageURL:     it.ImageURL,
		Price:        price,
		Rating:       rating,
		Availability: shop.Availability{Status: mapAvailabilityStatus(it.Availability)},
		Sponsored:    it.Sponsored,
		Badge:        badge,
		Attributes:   attrs,
	}
}

func mapAvailabilityStatus(st rk.AvailabilityStatus) shop.AvailabilityStatus {
	switch st {
	case rk.AvailabilityOutOfStock:
		return shop.AvailabilityOutOfStock
	case rk.AvailabilityPreorder:
		return shop.AvailabilityPreorder
	case rk.AvailabilityUnavailable:
		return shop.AvailabilityUnavailable
	default:
		return shop.AvailabilityInStock
	}
}

func collectShopImages(selected *rk.Variant, itemImages []string) []shop.Image {
	images := make([]shop.Image, 0, len(itemImages))
	seen := make(map[string]struct{}, len(itemImages))
	add := func(urls []string) {
		for _, u := range urls {
			if u == "" {
				continue
			}
			if _, ok := seen[u]; ok {
				continue
			}
			seen[u] = struct{}{}
			images = append(images, shop.Image{URL: u})
		}
	}
	if selected != nil {
		add(selected.Images)
	}
	add(itemImages)
	return images
}

func starBreakdown(counts map[int]int64) *shop.StarBreakdown {
	var total int64
	for star := 1; star <= 5; star++ {
		total += counts[star]
	}
	if total <= 0 {
		return nil
	}
	pct := func(n int64) float64 {
		return math.Round(float64(n)*1000/float64(total)) / 10
	}
	return &shop.StarBreakdown{
		Five:  pct(counts[5]),
		Four:  pct(counts[4]),
		Three: pct(counts[3]),
		Two:   pct(counts[2]),
		One:   pct(counts[1]),
	}
}

func validateOfferCondition(cond shop.OfferCondition) error {
	switch cond {
	case shop.ConditionAny, shop.ConditionNew, shop.ConditionUsedLikeNew,
		shop.ConditionUsedGood, shop.ConditionUsedFair, shop.ConditionRefurbished:
		return nil
	default:
		return shop.Errorf(shop.ErrInvalidInput, "unsupported offer condition %q", cond)
	}
}

func mapOfferConditionToParam(cond shop.OfferCondition) string {
	switch cond {
	case shop.ConditionNew:
		return "new"
	case shop.ConditionUsedLikeNew, shop.ConditionUsedGood, shop.ConditionUsedFair, shop.ConditionRefurbished:
		return "used"
	default:
		return ""
	}
}

func mapOfferCondition(used bool, usedCond string) shop.OfferCondition {
	if !used {
		return shop.ConditionNew
	}
	switch {
	case strings.Contains(usedCond, "ほぼ新品"), strings.Contains(usedCond, "非常に良い"):
		return shop.ConditionUsedLikeNew
	case strings.Contains(usedCond, "良い"):
		return shop.ConditionUsedGood
	case strings.Contains(usedCond, "可"):
		return shop.ConditionUsedFair
	default:
		return shop.ConditionUsedGood
	}
}

func mapOffer(o rk.Offer, cond shop.OfferCondition) shop.Offer {
	seller := shop.Seller{
		ID:   strconv.FormatInt(o.Shop.ID, 10),
		Name: o.Shop.Name,
		URL:  o.Shop.URL,
	}
	var shipping *shop.ShippingInfo
	if o.ShippingFeeYen != nil || o.DeliveryCaption != "" {
		var price *shop.Money
		if o.ShippingFeeYen != nil && *o.ShippingFeeYen >= 0 {
			m := jpyMoney(*o.ShippingFeeYen)
			price = &m
		}
		shipping = &shop.ShippingInfo{Price: price, Description: o.DeliveryCaption}
	}
	attrs := map[string]any{"shop39": o.Shop.Is39Shop}
	if o.JAN != "" {
		attrs["jan"] = o.JAN
	}
	if o.Points > 0 {
		attrs["points"] = o.Points
	}
	if o.URL != "" {
		attrs["itemUrl"] = o.URL
	}
	return shop.Offer{
		ID:           o.Ref.String(),
		Seller:       seller,
		Condition:    cond,
		Price:        jpyMoney(o.PriceYen),
		Shipping:     shipping,
		Availability: shop.Availability{Status: mapAvailabilityStatus(o.Availability), Message: o.DeliveryCaption},
		IsBuyBox:     o.Primary,
		Attributes:   attrs,
	}
}
