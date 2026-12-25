package rakuten

import (
	"cmp"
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
	if err := validatePagination(opts.Page, opts.PageSize, maxSearchPage); err != nil {
		return nil, err
	}

	page := max(opts.Page, 1)
	pageSize := clampPageSize(opts.PageSize, defaultSearchPageSize, maxSearchPageSize)

	screen, err := s.fetchItemScreen(ctx, ref)
	if err != nil {
		return nil, err
	}

	selected, err := selectItemVariant(screen.Item, ref.VariantID)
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
		if condParam := mapOfferConditionToSearchParam(opts.Condition); condParam != "" {
			params["condition"] = condParam
		}

		resp, err := s.doDynamicSearch(ctx, params)
		if err != nil {
			return nil, err
		}

		searchMod, _, err := extractSearchModules(resp.Modules)
		if err != nil {
			return nil, err
		}
		if searchMod != nil && len(searchMod.Items) > 0 {
			type offerKey struct {
				shopID    int64
				itemID    int64
				variantID string
			}
			type offerEntry struct {
				key       offerKey
				offer     shop.Offer
				sponsored bool
			}

			entries := make([]offerEntry, 0, min(len(searchMod.Items), pageSize))
			indexByKey := make(map[offerKey]int, len(searchMod.Items))

			for _, item := range searchMod.Items {
				if item.Price <= 0 {
					continue
				}
				cond := mapSearchItemCondition(item.ItemOptions)
				if opts.Condition != shop.ConditionAny && cond != opts.Condition {
					continue
				}
				shopID, itemID, ok := extractShopAndItemID(item)
				if !ok {
					continue
				}
				sponsored := isSearchItemSponsored(item.ItemOptions)
				offer := mapSearchItemToOffer(item, shopID, itemID, cond, sponsored, jan)

				key := offerKey{
					shopID:    shopID,
					itemID:    itemID,
					variantID: item.VariantID,
				}
				if idx, exists := indexByKey[key]; exists {
					if entries[idx].sponsored && !sponsored {
						entries[idx] = offerEntry{key: key, offer: offer, sponsored: false}
					}
					continue
				}
				if len(entries) >= pageSize {
					continue
				}
				indexByKey[key] = len(entries)
				entries = append(entries, offerEntry{key: key, offer: offer, sponsored: sponsored})
			}

			var selectedSkuID string
			if selected != nil {
				selectedSkuID = selected.SkuID
			}
			targetVariantID := cmp.Or(ref.VariantID, selectedSkuID)

			offers := make([]shop.Offer, len(entries))
			buyBoxIdx := -1
			exactFound := false
			for i, e := range entries {
				offers[i] = e.offer
				if exactFound || e.key.shopID != ref.ShopID || e.key.itemID != ref.ItemID {
					continue
				}
				if targetVariantID != "" && e.key.variantID == targetVariantID {
					buyBoxIdx = i
					exactFound = true
				} else if buyBoxIdx < 0 {
					buyBoxIdx = i
				}
			}
			if buyBoxIdx >= 0 {
				offers[buyBoxIdx].IsBuyBox = true
			}

			effectiveTotal := effectiveSearchTotal(searchMod.Pagination)
			consumed := min(countOrganicItems(searchMod.Items), pageSize)
			hasMore := consumed > 0 && offset+consumed < effectiveTotal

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

func mapOfferConditionToSearchParam(cond shop.OfferCondition) string {
	switch cond {
	case shop.ConditionNew:
		return "new"
	case shop.ConditionUsedLikeNew, shop.ConditionUsedGood, shop.ConditionUsedFair, shop.ConditionRefurbished:
		return "used"
	default:
		return ""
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

func mapSearchItemToOffer(item searchItem, shopID, itemID int64, cond shop.OfferCondition, sponsored bool, jan string) shop.Offer {
	seller := shop.Seller{
		ID: strconv.FormatInt(shopID, 10),
	}
	if item.Shop != nil {
		seller.Name = strings.TrimSpace(item.Shop.Name)
		seller.URL = strings.TrimSpace(item.Shop.URL)
		if urlCode := strings.Trim(strings.TrimSpace(item.Shop.URLCode), "/"); urlCode != "" && (seller.URL == "" || sponsored) {
			seller.URL = "https://www.rakuten.co.jp/" + urlCode + "/"
		}
	}

	var shipping *shop.ShippingInfo
	if item.Shipping != nil {
		var shipPrice *shop.Money
		if item.Shipping.Price != nil && *item.Shipping.Price >= 0 {
			m := jpyMoney(*item.Shipping.Price)
			shipPrice = &m
		}
		desc := strings.TrimSpace(item.Shipping.EstimateDeliveryDay)
		if shipPrice != nil || desc != "" {
			shipping = &shop.ShippingInfo{
				Price:       shipPrice,
				Description: desc,
			}
		}
	}

	itemURL := cmp.Or(strings.TrimSpace(item.OriginalItemURL), strings.TrimSpace(item.URL))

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
		Condition:    cond,
		Price:        jpyMoney(item.Price),
		Shipping:     shipping,
		Availability: mapSearchItemAvailability(item),
		Attributes:   attrs,
	}
}

func primaryOfferFromItemScreen(ref itemRef, screen *itemScreenData, selected *itemVariant, jan string) shop.Offer {
	var selectedSkuID string
	if selected != nil {
		selectedSkuID = selected.SkuID
	}
	variantID := cmp.Or(ref.VariantID, selectedSkuID)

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

	yen, _ := variantPriceYen(selected, screen.Item)

	var shipping *shop.ShippingInfo
	deliveryCaption := itemDeliveryCaption(selected, screen.Shipping)
	if isItemFreeShipping(screen.Item, selected, screen.Shipping) {
		m := jpyMoney(0)
		shipping = &shop.ShippingInfo{
			Price:       &m,
			Description: deliveryCaption,
		}
	} else if fee, ok := itemShippingFeeYen(screen.Item, selected, screen.Shipping); ok {
		m := jpyMoney(fee)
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
	if pts := itemPoints(screen.Item); pts > 0 {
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
		Availability: mapProductAvailability(screen.Item, selected, screen.Shipping),
		IsBuyBox:     true,
		Attributes:   attrs,
	}
}
