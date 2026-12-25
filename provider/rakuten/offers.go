package rakuten

import (
	"context"
	"strconv"
	"strings"

	"github.com/saucesteals/shop"
)

const offersSortPricePlusShipping = "price_plus_shippingfee_low_to_high_all"

// Offers returns competing shop offers for a Rakuten Ichiba product. When the
// item has a JAN code, it discovers offers across Rakuten Ichiba shops sorted
// by total price + shipping; otherwise (or when search returns no matches), it
// falls back to the primary shop's offer from itemscreen/get/v16.
func (s *Store) Offers(ctx context.Context, productID string, opts *shop.OffersQuery) (*shop.OffersResult, error) {
	ref, err := parseItemID(productID)
	if err != nil {
		return nil, err
	}

	if opts == nil {
		opts = &shop.OffersQuery{}
	}
	if err := validateOfferCondition(opts.Condition); err != nil {
		return nil, err
	}

	page := opts.Page
	if page <= 0 {
		page = 1
	}
	pageSize := clampPageSize(opts.PageSize, defaultSearchPageSize, maxSearchPageSize)

	screen, err := s.fetchItemScreen(ctx, ref)
	if err != nil {
		return nil, err
	}

	selected, err := selectItemVariant(screen.Item.Variants, ref.VariantID)
	if err != nil {
		return nil, err
	}

	jan := variantJAN(selected)
	if jan != "" {
		offset := (page - 1) * pageSize
		params := map[string]any{
			"config": dynamicSearchConfig,
			"lang":   "ja",
			"v":      4,
			"query":  jan,
			"offset": offset,
			"items":  pageSize,
			"sort":   offersSortPricePlusShipping,
		}

		resp, err := s.doDynamicSearch(ctx, params)
		if err != nil {
			return nil, err
		}

		searchMod, _ := extractSearchModules(resp.Modules)
		if searchMod != nil && len(searchMod.Items) > 0 {
			offers := make([]shop.Offer, 0, min(len(searchMod.Items), pageSize))
			for _, item := range searchMod.Items {
				if len(offers) >= pageSize {
					break
				}
				if !matchesOfferCondition(item.ItemOptions, opts.Condition) {
					continue
				}
				offer, ok := mapSearchItemToOffer(item, ref, jan)
				if !ok {
					continue
				}
				offers = append(offers, offer)
			}

			var numFound int
			if searchMod.Pagination != nil {
				numFound = searchMod.Pagination.NumFound
			}
			processed := min(len(searchMod.Items), pageSize)
			hasMore := len(offers) > 0 && offset+processed < numFound

			return &shop.OffersResult{
				Offers:  offers,
				Page:    page,
				HasMore: hasMore,
			}, nil
		}
	}

	// Fallback to the primary shop's own offer when the item has no JAN or
	// cross-shop search returned 0 items.
	offers := make([]shop.Offer, 0, 1)
	if page == 1 && (opts.Condition == shop.ConditionAny || opts.Condition == shop.ConditionNew) {
		offers = append(offers, primaryOfferFromItemScreen(ref, screen, selected, jan))
	}

	return &shop.OffersResult{
		Offers:  offers,
		Page:    page,
		HasMore: false,
	}, nil
}

func validateOfferCondition(cond shop.OfferCondition) error {
	switch cond {
	case shop.ConditionAny,
		shop.ConditionNew,
		shop.ConditionUsedLikeNew,
		shop.ConditionUsedGood,
		shop.ConditionUsedFair,
		shop.ConditionRefurbished:
		return nil
	default:
		return shop.Errorf(shop.ErrInvalidInput, "unsupported offer condition %q", cond)
	}
}

func matchesOfferCondition(opts *searchItemOptions, filter shop.OfferCondition) bool {
	used := opts != nil && opts.Used
	switch filter {
	case shop.ConditionAny:
		return true
	case shop.ConditionNew:
		return !used
	case shop.ConditionUsedLikeNew, shop.ConditionUsedGood, shop.ConditionUsedFair, shop.ConditionRefurbished:
		return used
	default:
		return false
	}
}

func mapSearchItemCondition(opts *searchItemOptions) shop.OfferCondition {
	if opts == nil || !opts.Used {
		return shop.ConditionNew
	}
	cond := strings.TrimSpace(opts.UsedCondition)
	switch {
	case strings.Contains(cond, "ほぼ新品"), strings.Contains(cond, "非常に良い"):
		return shop.ConditionUsedLikeNew
	case strings.Contains(cond, "良い"):
		return shop.ConditionUsedGood
	case strings.Contains(cond, "可"):
		return shop.ConditionUsedFair
	default:
		return shop.ConditionUsedGood
	}
}

func mapSearchItemToOffer(item searchItem, ref itemRef, jan string) (shop.Offer, bool) {
	shopID, itemID, ok := extractShopAndItemID(item)
	if !ok {
		return shop.Offer{}, false
	}

	seller := shop.Seller{
		ID: strconv.FormatInt(shopID, 10),
	}
	if item.Shop != nil {
		seller.Name = strings.TrimSpace(item.Shop.Name)
		sellerURL := strings.TrimSpace(item.Shop.URL)
		if urlCode := strings.Trim(strings.TrimSpace(item.Shop.URLCode), "/"); urlCode != "" && (sellerURL == "" || isSearchItemSponsored(item.ItemOptions)) {
			sellerURL = "https://www.rakuten.co.jp/" + urlCode + "/"
		}
		seller.URL = sellerURL
	}

	var shipping *shop.ShippingInfo
	if item.Shipping != nil && (item.Shipping.Price != nil || strings.TrimSpace(item.Shipping.EstimateDeliveryDay) != "") {
		var shipPrice *shop.Money
		if item.Shipping.Price != nil {
			m := jpyMoney(*item.Shipping.Price)
			shipPrice = &m
		}
		shipping = &shop.ShippingInfo{
			Price:       shipPrice,
			Description: strings.TrimSpace(item.Shipping.EstimateDeliveryDay),
		}
	}

	availability := shop.Availability{Status: shop.AvailabilityInStock}
	if item.IsSoldOut {
		availability.Status = shop.AvailabilityOutOfStock
	}

	itemURL := strings.TrimSpace(item.OriginalItemURL)
	if itemURL == "" {
		itemURL = strings.TrimSpace(item.URL)
	}

	attrs := map[string]any{
		"jan": jan,
	}
	if item.Point != nil && item.Point.Count > 0 {
		attrs["points"] = item.Point.Count
	}
	if item.ItemOptions != nil {
		attrs["shop39"] = item.ItemOptions.Shop39
	}
	if itemURL != "" {
		attrs["itemUrl"] = itemURL
	}

	return shop.Offer{
		ID:           formatItemID(shopID, itemID, item.VariantID),
		Seller:       seller,
		Condition:    mapSearchItemCondition(item.ItemOptions),
		Price:        jpyMoney(item.Price),
		Shipping:     shipping,
		Availability: availability,
		IsBuyBox:     shopID == ref.ShopID && itemID == ref.ItemID,
		Attributes:   attrs,
	}, true
}

func primaryOfferFromItemScreen(ref itemRef, screen *itemScreenData, selected *itemVariant, jan string) shop.Offer {
	variantID := ref.VariantID
	if variantID == "" && selected != nil {
		variantID = selected.SkuID
	}

	seller := shop.Seller{
		ID: strconv.FormatInt(ref.ShopID, 10),
	}
	if screen.Shop != nil {
		if screen.Shop.ShopID > 0 {
			seller.ID = strconv.FormatInt(screen.Shop.ShopID, 10)
		}
		seller.Name = strings.TrimSpace(screen.Shop.ShopName)
		seller.URL = strings.TrimSpace(screen.Shop.ShopURL)
	}

	yen, _ := variantPriceYen(selected, screen.Item.DisplayPrice)

	var shipping *shop.ShippingInfo
	var deliveryCaption string
	if selected != nil {
		deliveryCaption = strings.TrimSpace(selected.DeliveryCaption)
	}
	if isItemFreeShipping(screen.Item, selected, screen.Shipping) {
		m := jpyMoney(0)
		shipping = &shop.ShippingInfo{
			Price:       &m,
			Description: deliveryCaption,
		}
	} else if selected != nil && selected.Shipping != nil {
		m := jpyMoney(selected.Shipping.SingleItemShipping)
		shipping = &shop.ShippingInfo{
			Price:       &m,
			Description: deliveryCaption,
		}
	} else if deliveryCaption != "" {
		shipping = &shop.ShippingInfo{
			Description: deliveryCaption,
		}
	}

	attrs := map[string]any{}
	if pts := itemPoints(screen.Item.DisplayPoint); pts > 0 {
		attrs["points"] = pts
	}
	if screen.Shop != nil {
		attrs["shop39"] = screen.Shop.Is39Shop
	}
	if jan != "" {
		attrs["jan"] = jan
	}
	if u := strings.TrimSpace(screen.Item.ItemURL); u != "" {
		attrs["itemUrl"] = u
	}

	return shop.Offer{
		ID:           formatItemID(ref.ShopID, ref.ItemID, variantID),
		Seller:       seller,
		Condition:    shop.ConditionNew,
		Price:        jpyMoney(yen),
		Shipping:     shipping,
		Availability: mapProductAvailability(screen.Item, selected),
		IsBuyBox:     true,
		Attributes:   attrs,
	}
}
