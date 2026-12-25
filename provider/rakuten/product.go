package rakuten

import (
	"cmp"
	"context"
	"io"
	"math"
	"strconv"
	"strings"

	"github.com/saucesteals/shop"
	"golang.org/x/net/html"
)

const itemScreenPath = "itemscreen/get/v16"

type itemScreenData struct {
	Item     itemInfoData
	Shop     *shopInfoData
	Shipping *shippingInfoData
}

type itemInfoData struct {
	ItemCode           string   `json:"itemCode"`
	ManageNumber       string   `json:"manageNumber"`
	Title              string   `json:"title"`
	ItemURL            string   `json:"itemUrl"`
	ProductDescription string   `json:"productDescription"`
	SalesDescription   string   `json:"salesDescription"`
	Availability       *int     `json:"availability,omitempty"`
	InventoryType      int      `json:"inventoryType"`
	RCategoryID        string   `json:"rCategoryId"`
	Images             []string `json:"images"`
	DisplayPrice       *struct {
		Standard *struct {
			MinimumPrice *float64 `json:"minimumPrice,omitempty"`
		} `json:"standard,omitempty"`
	} `json:"displayPrice,omitempty"`
	DisplayPoint *struct {
		Standard *struct {
			MinimumPointsCalculation *struct {
				Value float64 `json:"value"`
			} `json:"minimumPointsCalculation,omitempty"`
		} `json:"standard,omitempty"`
	} `json:"displayPoint,omitempty"`
	DefaultShipping *struct {
		Standard *itemShippingSummary `json:"standard,omitempty"`
	} `json:"defaultShipping,omitempty"`
	Review           *itemReviewSummary    `json:"review,omitempty"`
	VariantSelectors []itemVariantSelector `json:"variantSelectors,omitempty"`
	Variants         []itemVariant         `json:"variants,omitempty"`
}

type itemShippingSummary struct {
	IsFreeShipping bool   `json:"isFreeShipping"`
	Fee            string `json:"fee,omitempty"`
}

type itemReviewSummary struct {
	Average float64 `json:"average"`
	Count   int     `json:"count"`
}

type itemVariantSelector struct {
	Key    string                     `json:"key"`
	Label  string                     `json:"label"`
	Values []itemVariantSelectorValue `json:"values"`
}

type itemVariantSelectorValue struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

type itemVariant struct {
	SkuID                    string                   `json:"skuId"`
	StandardPrice            string                   `json:"standardPrice"`
	TaxIncludedStandardPrice *float64                 `json:"taxIncludedStandardPrice,omitempty"`
	Quantity                 *int                     `json:"quantity,omitempty"`
	BackOrderFlag            bool                     `json:"backOrderFlag"`
	Images                   []string                 `json:"images"`
	SelectorValues           []itemVariantSelectorVal `json:"selectorValues"`
	ArticleNumber            *struct {
		Value string `json:"value"`
	} `json:"articleNumber,omitempty"`
	Attributes      []itemAttribute      `json:"attributes"`
	Shipping        *itemVariantShipping `json:"shipping,omitempty"`
	DeliveryCaption string               `json:"deliveryCaption"`
}

type itemVariantSelectorVal struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type itemAttribute struct {
	Name   string   `json:"name"`
	Values []string `json:"values"`
	Unit   string   `json:"unit,omitempty"`
}

// itemVariantShipping models the variant-level shipping block from
// itemscreen/get/v16. Note: singleItemShipping is a 0/1 flag (not a yen price)
// and is intentionally ignored.
type itemVariantShipping struct {
	PostageIncluded *bool  `json:"postageIncluded,omitempty"`
	Fee             string `json:"fee,omitempty"`
}

type shopInfoData struct {
	ShopID   int64  `json:"shopId"`
	ShopName string `json:"shopName"`
	ShopURL  string `json:"shopURL"`
	Is39Shop bool   `json:"is39Shop"`
}

type shippingInfoData struct {
	Standard *shippingInfoEntry `json:"standard,omitempty"`
	Base     *shippingInfoEntry `json:"base,omitempty"`
	First    *shippingInfoEntry `json:"first,omitempty"`
}

type shippingInfoEntry struct {
	PostageIncluded *bool  `json:"postageIncluded,omitempty"`
	Fee             string `json:"fee,omitempty"`
	DeliveryCaption string `json:"deliveryCaption,omitempty"`
}

func (s *Store) fetchItemScreen(ctx context.Context, ref itemRef) (*itemScreenData, error) {
	req := bffEnvelopeRequest{
		Common: bffCommon{
			Params: map[string]any{
				"shopId":     ref.ShopID,
				"itemId":     ref.ItemID,
				"locale":     "ja-JP",
				"deviceType": "sp",
			},
		},
		Features: map[string]bffFeatureRequest{
			"itemInfo":     {},
			"shopInfo":     {},
			"shippingInfo": {},
		},
	}

	env, err := s.doBFFGuestEnvelope(ctx, itemScreenPath, req)
	if err != nil {
		return nil, err
	}

	var out itemScreenData
	if err := decodeBFFFeature(env, "itemInfo", false, &out.Item); err != nil {
		return nil, err
	}

	// shopInfo and shippingInfo are best-effort (itemscreen/get/v16 frequently
	// returns HTTP 207 Multi-Status when auxiliary features fail).
	var shopInfo shopInfoData
	if err := decodeBFFFeature(env, "shopInfo", false, &shopInfo); err == nil {
		out.Shop = &shopInfo
	}

	var shipInfo shippingInfoData
	if err := decodeBFFFeature(env, "shippingInfo", false, &shipInfo); err == nil {
		out.Shipping = &shipInfo
	}

	return &out, nil
}

// Product fetches full product details for a canonical Rakuten product ID.
func (s *Store) Product(ctx context.Context, productID string) (*shop.Product, error) {
	ref, err := parseItemID(productID)
	if err != nil {
		return nil, err
	}

	screen, err := s.fetchItemScreen(ctx, ref)
	if err != nil {
		return nil, err
	}

	item := screen.Item
	selected, err := selectItemVariant(item, ref.VariantID)
	if err != nil {
		return nil, err
	}

	description := stripHTML(item.ProductDescription)
	if description == "" {
		description = stripHTML(item.SalesDescription)
	}

	var price *shop.Money
	if yen, ok := variantPriceYen(selected, item); ok {
		m := jpyMoney(yen)
		price = &m
	}

	var rating *shop.Rating
	if item.Review != nil && (item.Review.Count > 0 || item.Review.Average > 0) {
		rating = &shop.Rating{
			Average: item.Review.Average,
			Count:   item.Review.Count,
		}
	}

	var seller *shop.Seller
	if screen.Shop != nil && strings.TrimSpace(screen.Shop.ShopName) != "" {
		sellerID := screen.Shop.ShopID
		if sellerID <= 0 {
			sellerID = ref.ShopID
		}
		seller = &shop.Seller{
			ID:   strconv.FormatInt(sellerID, 10),
			Name: strings.TrimSpace(screen.Shop.ShopName),
			URL:  strings.TrimSpace(screen.Shop.ShopURL),
		}
	}

	jan := variantJAN(selected)
	brand, specs := extractVariantBrandAndSpecs(selected, jan)

	var variantInfo *shop.VariantInfo
	if selected != nil && (len(item.VariantSelectors) > 0 || len(selected.SelectorValues) > 0 || len(item.Variants) > 1 || ref.VariantID != "") {
		selLookup := newSelectorLookup(item.VariantSelectors)
		variantInfo = &shop.VariantInfo{
			ParentID: formatItemID(ref.ShopID, ref.ItemID, ""),
			Selected: selLookup.mapValues(selected.SelectorValues),
		}
	}

	attrs := map[string]any{
		"shopId":        ref.ShopID,
		"itemId":        ref.ItemID,
		"freeShipping":  isItemFreeShipping(item, selected, screen.Shipping),
		"inventoryType": item.InventoryType,
	}
	if item.ItemCode != "" {
		attrs["itemCode"] = item.ItemCode
	}
	if item.ManageNumber != "" {
		attrs["manageNumber"] = item.ManageNumber
	}
	if catID := strings.TrimSpace(item.RCategoryID); catID != "" {
		attrs["categoryId"] = catID
	}
	if selected != nil && selected.SkuID != "" {
		attrs["variantId"] = selected.SkuID
	}
	if jan != "" {
		attrs["jan"] = jan
	}
	if screen.Shop != nil {
		attrs["is39Shop"] = screen.Shop.Is39Shop
	}
	if pts := itemPoints(item); pts > 0 {
		attrs["points"] = pts
	}

	return &shop.Product{
		ID:           formatItemID(ref.ShopID, ref.ItemID, ref.VariantID),
		Title:        strings.TrimSpace(item.Title),
		Brand:        brand,
		Description:  description,
		URL:          strings.TrimSpace(item.ItemURL),
		Images:       collectProductImages(selected, item.Images),
		Price:        price,
		Rating:       rating,
		Availability: mapProductAvailability(item, selected, screen.Shipping),
		Seller:       seller,
		Specs:        specs,
		VariantInfo:  variantInfo,
		Attributes:   attrs,
	}, nil
}

// Variants fetches the full variant dimension and combination tree for a product.
func (s *Store) Variants(ctx context.Context, productID string) (*shop.VariantsResult, error) {
	ref, err := parseItemID(productID)
	if err != nil {
		return nil, err
	}

	screen, err := s.fetchItemScreen(ctx, ref)
	if err != nil {
		return nil, err
	}

	item := screen.Item
	parentID := formatItemID(ref.ShopID, ref.ItemID, "")
	lookup := newSelectorLookup(item.VariantSelectors)

	type optionKey struct {
		key, val string
	}
	type optionAgg struct {
		availProductID string
		availImageURL  string
		fallbackID     string
		fallbackImage  string
	}

	optionIdx := make(map[optionKey]*optionAgg)
	combinations := make([]shop.VariantCombo, 0, len(item.Variants))
	for i := range item.Variants {
		v := &item.Variants[i]
		prodID := formatItemID(ref.ShopID, ref.ItemID, v.SkuID)
		avail := variantIsAvailable(item, v)
		combo := shop.VariantCombo{
			Values:    lookup.mapValues(v.SelectorValues),
			ProductID: prodID,
			Available: avail,
		}
		if yen, ok := variantPriceYen(v, item); ok {
			m := jpyMoney(yen)
			combo.Price = &m
		}
		combinations = append(combinations, combo)

		vImg := firstNonEmpty(v.Images)
		for _, sv := range v.SelectorValues {
			k := optionKey{key: sv.Key, val: sv.Value}
			agg := optionIdx[k]
			if agg == nil {
				agg = &optionAgg{}
				optionIdx[k] = agg
			}
			if avail {
				if agg.availProductID == "" {
					agg.availProductID = prodID
				}
				if agg.availImageURL == "" && vImg != "" {
					agg.availImageURL = vImg
				}
			} else {
				if agg.fallbackID == "" {
					agg.fallbackID = prodID
				}
				if agg.fallbackImage == "" && vImg != "" {
					agg.fallbackImage = vImg
				}
			}
		}
	}

	dimensions := make([]shop.VariantDimension, 0, len(item.VariantSelectors))
	for _, sel := range item.VariantSelectors {
		opts := make([]shop.VariantOption, 0, len(sel.Values))
		for _, sv := range sel.Values {
			opt := shop.VariantOption{Value: selectorValueDisplayName(sv)}
			if agg := optionIdx[optionKey{key: sel.Key, val: sv.Value}]; agg != nil {
				opt.Available = agg.availProductID != ""
				opt.ProductID = cmp.Or(agg.availProductID, agg.fallbackID)
				opt.ImageURL = cmp.Or(agg.availImageURL, agg.fallbackImage)
			}
			opts = append(opts, opt)
		}

		dimensions = append(dimensions, shop.VariantDimension{
			Name:    selectorDisplayName(sel),
			Options: opts,
		})
	}

	return &shop.VariantsResult{
		ParentID:     parentID,
		Dimensions:   dimensions,
		Combinations: combinations,
	}, nil
}

func itemAvailabilityBlock(item itemInfoData) (shop.AvailabilityStatus, bool) {
	if item.Availability == nil {
		return "", false
	}
	switch *item.Availability {
	case 0:
		return shop.AvailabilityUnavailable, true
	case 2, 3:
		return shop.AvailabilityOutOfStock, true
	default:
		return "", false
	}
}

func variantInStock(inventoryType int, v *itemVariant) bool {
	return v != nil && (inventoryType == 0 || v.Quantity == nil || *v.Quantity > 0)
}

func selectItemVariant(item itemInfoData, variantID string) (*itemVariant, error) {
	variants := item.Variants
	if variantID != "" {
		for i := range variants {
			if variants[i].SkuID == variantID {
				return &variants[i], nil
			}
		}

		return nil, shop.Errorf(shop.ErrNotFound, "rakuten variant %q not found", variantID)
	}

	if len(variants) == 0 {
		return nil, nil
	}

	for i := range variants {
		if variantInStock(item.InventoryType, &variants[i]) || variants[i].BackOrderFlag {
			return &variants[i], nil
		}
	}

	return &variants[0], nil
}

func variantIsAvailable(item itemInfoData, v *itemVariant) bool {
	if _, blocked := itemAvailabilityBlock(item); blocked || v == nil {
		return false
	}

	return variantInStock(item.InventoryType, v) || v.BackOrderFlag
}

func mapProductAvailability(item itemInfoData, selected *itemVariant, ship *shippingInfoData) shop.Availability {
	if status, blocked := itemAvailabilityBlock(item); blocked {
		return shop.Availability{Status: status}
	}

	caption := itemDeliveryCaption(selected, ship)
	if selected == nil || variantInStock(item.InventoryType, selected) {
		return shop.Availability{
			Status:  shop.AvailabilityInStock,
			Message: caption,
		}
	}
	if selected.BackOrderFlag {
		return shop.Availability{
			Status:  shop.AvailabilityPreorder,
			Message: caption,
		}
	}

	return shop.Availability{Status: shop.AvailabilityOutOfStock}
}

func isValidPositiveFloat(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0) && f > 0 && f < 9e18
}

func parsePositiveYen(raw string) (int64, bool) {
	s := strings.ReplaceAll(strings.TrimSpace(raw), ",", "")
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || !isValidPositiveFloat(f) {
		return 0, false
	}

	return int64(math.Round(f)), true
}

func variantPriceYen(v *itemVariant, item itemInfoData) (int64, bool) {
	if v != nil {
		if v.TaxIncludedStandardPrice != nil && isValidPositiveFloat(*v.TaxIncludedStandardPrice) {
			return int64(math.Round(*v.TaxIncludedStandardPrice)), true
		}
		if yen, ok := parsePositiveYen(v.StandardPrice); ok {
			return yen, true
		}
	}
	if item.DisplayPrice != nil && item.DisplayPrice.Standard != nil && item.DisplayPrice.Standard.MinimumPrice != nil &&
		isValidPositiveFloat(*item.DisplayPrice.Standard.MinimumPrice) {
		return int64(math.Round(*item.DisplayPrice.Standard.MinimumPrice)), true
	}

	return 0, false
}

func itemPoints(item itemInfoData) int64 {
	if item.DisplayPoint == nil || item.DisplayPoint.Standard == nil || item.DisplayPoint.Standard.MinimumPointsCalculation == nil {
		return 0
	}
	val := item.DisplayPoint.Standard.MinimumPointsCalculation.Value
	if !isValidPositiveFloat(val) {
		return 0
	}

	return int64(math.Round(val))
}

func shippingInfoEntries(ship *shippingInfoData) [3]*shippingInfoEntry {
	if ship == nil {
		return [3]*shippingInfoEntry{}
	}

	return [3]*shippingInfoEntry{ship.Standard, ship.Base, ship.First}
}

func isItemFreeShipping(item itemInfoData, selected *itemVariant, ship *shippingInfoData) bool {
	if selected != nil && selected.Shipping != nil && selected.Shipping.PostageIncluded != nil && *selected.Shipping.PostageIncluded {
		return true
	}
	if item.DefaultShipping != nil && item.DefaultShipping.Standard != nil && item.DefaultShipping.Standard.IsFreeShipping {
		return true
	}
	for _, entry := range shippingInfoEntries(ship) {
		if entry != nil && entry.PostageIncluded != nil && *entry.PostageIncluded {
			return true
		}
	}

	return false
}

func itemShippingFeeYen(item itemInfoData, selected *itemVariant, ship *shippingInfoData) (int64, bool) {
	if selected != nil && selected.Shipping != nil {
		if fee, ok := parsePositiveYen(selected.Shipping.Fee); ok {
			return fee, true
		}
	}
	for _, entry := range shippingInfoEntries(ship) {
		if entry != nil {
			if fee, ok := parsePositiveYen(entry.Fee); ok {
				return fee, true
			}
		}
	}
	if item.DefaultShipping != nil && item.DefaultShipping.Standard != nil {
		if fee, ok := parsePositiveYen(item.DefaultShipping.Standard.Fee); ok {
			return fee, true
		}
	}

	return 0, false
}

func itemDeliveryCaption(selected *itemVariant, ship *shippingInfoData) string {
	if selected != nil {
		if caption := strings.TrimSpace(selected.DeliveryCaption); caption != "" {
			return caption
		}
	}
	for _, entry := range shippingInfoEntries(ship) {
		if entry != nil {
			if caption := strings.TrimSpace(entry.DeliveryCaption); caption != "" {
				return caption
			}
		}
	}

	return ""
}

func variantJAN(v *itemVariant) string {
	if v == nil || v.ArticleNumber == nil {
		return ""
	}

	return strings.TrimSpace(v.ArticleNumber.Value)
}

func extractVariantBrandAndSpecs(v *itemVariant, jan string) (brand string, specs []shop.Spec) {
	var fallbackBrand string
	if v != nil {
		for _, attr := range v.Attributes {
			name := strings.TrimSpace(attr.Name)
			if name == "" {
				continue
			}
			vals := make([]string, 0, len(attr.Values))
			for _, raw := range attr.Values {
				if trimmed := strings.TrimSpace(raw); trimmed != "" {
					vals = append(vals, trimmed)
				}
			}
			if len(vals) == 0 {
				continue
			}
			joined := strings.Join(vals, ", ")
			if unit := strings.TrimSpace(attr.Unit); unit != "" {
				joined += " " + unit
			}
			specs = append(specs, shop.Spec{Name: name, Value: joined})

			switch name {
			case "ブランド名":
				brand = cmp.Or(brand, vals[0])
			case "メーカー名":
				fallbackBrand = cmp.Or(fallbackBrand, vals[0])
			}
		}
	}

	brand = cmp.Or(brand, fallbackBrand)
	if jan != "" {
		specs = append(specs, shop.Spec{Name: "JAN", Value: jan})
	}

	return brand, specs
}

func collectProductImages(selected *itemVariant, itemImages []string) []shop.Image {
	images := make([]shop.Image, 0, len(itemImages))
	seen := make(map[string]struct{}, len(itemImages))

	add := func(urls []string) {
		for _, raw := range urls {
			u := strings.TrimSpace(raw)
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

func firstNonEmpty(values []string) string {
	for _, raw := range values {
		if trimmed := strings.TrimSpace(raw); trimmed != "" {
			return trimmed
		}
	}

	return ""
}

type selectorLookup struct {
	keyToLabel map[string]string
	valToLabel map[string]map[string]string
}

func newSelectorLookup(selectors []itemVariantSelector) selectorLookup {
	l := selectorLookup{
		keyToLabel: make(map[string]string, len(selectors)),
		valToLabel: make(map[string]map[string]string, len(selectors)),
	}
	for _, sel := range selectors {
		l.keyToLabel[sel.Key] = selectorDisplayName(sel)
		vm := make(map[string]string, len(sel.Values))
		for _, sv := range sel.Values {
			vm[sv.Value] = selectorValueDisplayName(sv)
		}
		l.valToLabel[sel.Key] = vm
	}

	return l
}

func (l selectorLookup) mapValues(vals []itemVariantSelectorVal) map[string]string {
	out := make(map[string]string, len(vals))
	for _, sv := range vals {
		if dimName := cmp.Or(l.keyToLabel[sv.Key], sv.Key); dimName != "" {
			out[dimName] = cmp.Or(l.valToLabel[sv.Key][sv.Value], sv.Value)
		}
	}

	return out
}

func selectorDisplayName(sel itemVariantSelector) string {
	return cmp.Or(strings.TrimSpace(sel.Label), strings.TrimSpace(sel.Key))
}

func selectorValueDisplayName(sv itemVariantSelectorValue) string {
	return cmp.Or(strings.TrimSpace(sv.Label), strings.TrimSpace(sv.Value))
}

// stripHTML removes HTML markup and decodes entities into clean plain text
// using a streaming html.Tokenizer.
func stripHTML(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}

	var b strings.Builder
	tokens := html.NewTokenizer(strings.NewReader(raw))
	skipDepth := 0

	for {
		tt := tokens.Next()
		if tt == html.ErrorToken {
			if tokens.Err() != io.EOF && b.Len() == 0 {
				return strings.TrimSpace(raw)
			}
			break
		}

		switch tt {
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			nameBytes, _ := tokens.TagName()
			tag := string(nameBytes)
			switch tag {
			case "script", "style", "noscript":
				switch tt {
				case html.StartTagToken:
					skipDepth++
				case html.EndTagToken:
					if skipDepth > 0 {
						skipDepth--
					}
				}
			case "br", "hr", "p", "div", "li", "tr", "section", "article", "blockquote", "dt", "dd",
				"h1", "h2", "h3", "h4", "h5", "h6", "center", "table", "ul", "ol":
				if skipDepth == 0 {
					b.WriteByte('\n')
				}
			case "td", "th":
				if skipDepth == 0 {
					b.WriteByte(' ')
				}
			}
		case html.TextToken:
			if skipDepth == 0 {
				b.WriteString(html.UnescapeString(string(tokens.Text())))
			}
		}
	}

	var lines []string
	blankPending := false
	for line := range strings.SplitSeq(strings.ReplaceAll(b.String(), "\r\n", "\n"), "\n") {
		cleaned := strings.Join(strings.Fields(line), " ")
		if cleaned == "" {
			if len(lines) > 0 {
				blankPending = true
			}
			continue
		}
		if blankPending {
			lines = append(lines, "")
			blankPending = false
		}
		lines = append(lines, cleaned)
	}

	return strings.Join(lines, "\n")
}
