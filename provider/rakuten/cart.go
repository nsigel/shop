package rakuten

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"github.com/saucesteals/shop"
)

const (
	basketWrapperAddPath    = "direct/basketwrapper/add/v2"
	basketWrapperFeatureKey = "basketWrapperInfo"
	basketWrapperClientCode = 105
)

type cartImpl struct {
	store *Store
}

type basketWrapperEnvelopeRequest struct {
	Common   basketWrapperCommon                       `json:"common"`
	Features map[string]basketWrapperFeatureReqWrapper `json:"features"`
}

type basketWrapperCommon struct {
	Params map[string]any `json:"params"`
}

type basketWrapperFeatureReqWrapper struct {
	Params basketWrapperParams `json:"params"`
}

type basketWrapperParams struct {
	ClientCode     int                   `json:"clientCode"`
	CartSessionKey string                `json:"cartSessionKey"`
	Actions        []basketWrapperAction `json:"actions"`
}

type basketWrapperAction struct {
	Service string                     `json:"service"`
	Request *basketWrapperAddItemInput `json:"request,omitempty"`
}

type basketWrapperAddItemInput struct {
	ShopID      int64          `json:"shopId"`
	ItemID      int64          `json:"itemId"`
	SocialGift  bool           `json:"socialGift"`
	InventoryID int            `json:"inventoryId"`
	VariantID   string         `json:"variantId"`
	Units       int            `json:"units"`
	ChoiceList  []any          `json:"choiceList"`
	InfoMap     map[string]any `json:"infoMap"`
}

type basketWrapperResponseData struct {
	ActionResults []basketWrapperActionResult `json:"actionResults"`
}

type basketWrapperActionResult struct {
	Service  string                      `json:"service"`
	Response basketWrapperActionResponse `json:"response"`
}

type basketWrapperActionResponse struct {
	ResultCode    flexString `json:"resultCode"`
	ManageID      string     `json:"manageId,omitempty"`
	SessionKey    string     `json:"sessionKey,omitempty"`
	ResultMessage string     `json:"resultMessage,omitempty"`
}

type deleteCartItemRequest struct {
	AggregatedShops []string `json:"aggregatedShops"`
}

// Add adds a product to the authenticated Rakuten Ichiba cart via mobile BFF
// direct/basketwrapper/add/v2 and returns a refreshed cart snapshot.
func (c *cartImpl) Add(ctx context.Context, id string, quantity int, options *shop.CartAddOptions) (*shop.CartContents, error) {
	if quantity < 1 {
		return nil, shop.Errorf(shop.ErrInvalidInput, "quantity must be >= 1, got %d", quantity)
	}

	targetID := id
	if options != nil && strings.TrimSpace(options.OfferID) != "" {
		targetID = strings.TrimSpace(options.OfferID)
	}

	ref, err := parseItemID(targetID)
	if err != nil {
		return nil, err
	}

	// Fail fast with ErrAuthRequired before issuing guest itemscreen lookups.
	state, err := c.store.loadAuth()
	if err != nil {
		return nil, err
	}
	if state == nil || !state.isAuthenticated() {
		return nil, shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", c.store.handle)
	}

	variantID := ref.VariantID
	if variantID == "" {
		resolved, resolveErr := c.resolveDefaultVariantID(ctx, ref)
		if resolveErr != nil {
			return nil, resolveErr
		}
		variantID = resolved
	}

	reqBody := basketWrapperEnvelopeRequest{
		Common: basketWrapperCommon{
			Params: map[string]any{},
		},
		Features: map[string]basketWrapperFeatureReqWrapper{
			basketWrapperFeatureKey: {
				Params: basketWrapperParams{
					ClientCode:     basketWrapperClientCode,
					CartSessionKey: "",
					Actions: []basketWrapperAction{
						{
							Service: "addItem",
							Request: &basketWrapperAddItemInput{
								ShopID:      ref.ShopID,
								ItemID:      ref.ItemID,
								SocialGift:  false,
								InventoryID: 0,
								VariantID:   variantID,
								Units:       quantity,
								ChoiceList:  []any{},
								InfoMap:     map[string]any{},
							},
						},
						{
							Service: "createCartSessionKey",
						},
					},
				},
			},
		},
	}

	var respData basketWrapperResponseData
	if err := c.store.doBFFAuthed(ctx, basketWrapperAddPath, reqBody, basketWrapperFeatureKey, &respData); err != nil {
		return nil, err
	}

	if err := validateBasketAddResult(&respData); err != nil {
		return nil, err
	}

	return c.View(ctx)
}

func (c *cartImpl) resolveDefaultVariantID(ctx context.Context, ref itemRef) (string, error) {
	screen, err := c.store.fetchItemScreen(ctx, ref)
	if err != nil {
		return "", err
	}

	item := screen.Item
	if _, blocked := itemAvailabilityBlock(item); blocked {
		return "", shop.Errorf(shop.ErrOutOfStock, "rakuten item %s is out of stock or unavailable", formatItemID(ref.ShopID, ref.ItemID, ""))
	}

	if len(item.Variants) == 0 {
		return "", nil
	}

	for i := range item.Variants {
		v := &item.Variants[i]
		if variantIsAvailable(item, v) {
			return strings.TrimSpace(v.SkuID), nil
		}
	}

	return "", shop.Errorf(shop.ErrOutOfStock, "rakuten item %s has no available variants", formatItemID(ref.ShopID, ref.ItemID, ""))
}

func validateBasketAddResult(resp *basketWrapperResponseData) error {
	if resp == nil {
		return shop.Errorf(shop.ErrStoreError, "rakuten basketwrapper response is empty")
	}

	for _, action := range resp.ActionResults {
		if action.Service != "addItem" {
			continue
		}

		code := strings.TrimSpace(string(action.Response.ResultCode))
		if code == "0" {
			return nil
		}

		return mapBasketAddError(code, strings.TrimSpace(action.Response.ResultMessage))
	}

	return shop.Errorf(shop.ErrStoreError, "rakuten basketwrapper response missing addItem result")
}

func mapBasketAddError(code, message string) *shop.Error {
	lower := strings.ToLower(message)
	lowerCode := strings.ToLower(code)

	detail := message
	if detail == "" {
		detail = "addItem failed"
	}

	isQtyLimit := containsAny(lower,
		"quantity", "limit", "maximum", "max ",
		"上限", "購入可能数", "購入制限", "お一人様", "個数制限", "点数制限", "数量制限", "最大",
	) || containsAny(lowerCode, "quantity", "limit")

	isOutOfStock := containsAny(lower,
		"stock", "sold out", "soldout", "unavailable",
		"在庫", "売り切れ", "売切れ", "品切れ", "欠品", "販売終了", "販売期間", "取扱終了",
	) || containsAny(lowerCode, "stock", "soldout")

	switch {
	case isQtyLimit:
		return shop.Errorf(shop.ErrQuantityLimit, "rakuten add to cart quantity limit (code %s): %s", code, detail)
	case isOutOfStock:
		return shop.Errorf(shop.ErrOutOfStock, "rakuten add to cart out of stock (code %s): %s", code, detail)
	case containsAny(lower, "not found", "存在しません", "見つかりません"):
		return shop.Errorf(shop.ErrNotFound, "rakuten add to cart item not found (code %s): %s", code, detail)
	case containsAny(lower, "unauthorized", "login", "ログイン"):
		return shop.Errorf(shop.ErrAuthExpired, "rakuten add to cart auth error (code %s): %s", code, detail)
	default:
		return shop.Errorf(shop.ErrStoreError, "rakuten add to cart failed (code %s): %s", code, detail)
	}
}

func containsAny(s string, substrs ...string) bool {
	for _, sub := range substrs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// View returns the current authenticated Rakuten Ichiba cart snapshot.
func (c *cartImpl) View(ctx context.Context) (*shop.CartContents, error) {
	_, state, err := c.store.bootstrapCartSession(ctx)
	if err != nil {
		return nil, err
	}

	return mapCartState(state), nil
}

// Remove removes all active cart line items matching id (by exact orderLineId,
// exact <shopId>:<itemId>@<variantId>, or <shopId>:<itemId>).
func (c *cartImpl) Remove(ctx context.Context, id string) (*shop.CartContents, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, shop.Errorf(shop.ErrInvalidInput, "product ID is required")
	}

	cs, state, err := c.store.bootstrapCartSession(ctx)
	if err != nil {
		return nil, err
	}

	lines := orderedActiveLines(state)
	ref, parseErr := parseItemID(id)

	matched := make([]activeCartLine, 0, len(lines))
	for _, line := range lines {
		if line.orderLineID == id {
			matched = append(matched, line)
			continue
		}
		if parseErr != nil {
			continue
		}
		if ref.VariantID != "" {
			if line.shopID == ref.ShopID && line.itemID == ref.ItemID && line.variantID == ref.VariantID {
				matched = append(matched, line)
			}
		} else if line.shopID == ref.ShopID && line.itemID == ref.ItemID {
			matched = append(matched, line)
		}
	}

	if len(matched) == 0 {
		return nil, shop.Errorf(shop.ErrNotFound, "item %q not in cart", id)
	}

	var lastResp cartStatePayload
	for _, line := range matched {
		lastResp = cartStatePayload{}
		path := fmt.Sprintf("/cart/shops/%s/items/%s", url.PathEscape(line.shopIDStr), url.PathEscape(line.orderLineID))
		reqBody := deleteCartItemRequest{
			AggregatedShops: []string{line.shopIDStr},
		}
		if err := cs.doUIAPI(ctx, http.MethodDelete, path, reqBody, true, &lastResp); err != nil {
			return nil, err
		}
	}

	if len(matched) == 1 && lastResp.hasCartState() {
		return mapCartState(&lastResp), nil
	}

	refreshed, err := cs.loadCartState(ctx)
	if err != nil {
		return nil, err
	}
	if refreshed.CheckoutUser != nil && !refreshed.CheckoutUser.IsLoggedIn {
		return nil, shop.Errorf(shop.ErrAuthExpired, "rakuten cart session not authenticated; run 'shop login --store %s' again", c.store.handle)
	}

	return mapCartState(refreshed), nil
}

// Clear removes every active (non-buy-later) line item from the Rakuten cart.
func (c *cartImpl) Clear(ctx context.Context) (*shop.CartContents, error) {
	cs, state, err := c.store.bootstrapCartSession(ctx)
	if err != nil {
		return nil, err
	}

	lines := orderedActiveLines(state)
	if len(lines) == 0 {
		return &shop.CartContents{
			Items:    []shop.CartEntry{},
			Subtotal: jpyMoney(0),
		}, nil
	}

	var lastResp cartStatePayload
	for _, line := range lines {
		lastResp = cartStatePayload{}
		path := fmt.Sprintf("/cart/shops/%s/items/%s", url.PathEscape(line.shopIDStr), url.PathEscape(line.orderLineID))
		reqBody := deleteCartItemRequest{
			AggregatedShops: []string{line.shopIDStr},
		}
		if err := cs.doUIAPI(ctx, http.MethodDelete, path, reqBody, true, &lastResp); err != nil {
			return nil, err
		}
	}

	if lastResp.hasCartState() && len(orderedActiveLines(&lastResp)) == 0 {
		return mapCartState(&lastResp), nil
	}

	refreshed, err := cs.loadCartState(ctx)
	if err != nil {
		return nil, err
	}
	if refreshed.CheckoutUser != nil && !refreshed.CheckoutUser.IsLoggedIn {
		return nil, shop.Errorf(shop.ErrAuthExpired, "rakuten cart session not authenticated; run 'shop login --store %s' again", c.store.handle)
	}

	return mapCartState(refreshed), nil
}

type activeCartLine struct {
	shopIDStr   string
	shopID      int64
	itemID      int64
	variantID   string
	orderLineID string
	shop        cartShop
	item        cartLineItem
}

func orderedActiveLines(state *cartStatePayload) []activeCartLine {
	if state == nil || len(state.ShopItems) == 0 {
		return nil
	}

	shopOrder := orderedShopIDs(state)
	lines := make([]activeCartLine, 0)

	for _, shopIDStr := range shopOrder {
		si, ok := state.ShopItems[shopIDStr]
		if !ok || len(si.Items) == 0 {
			continue
		}
		shopData := state.Shops[shopIDStr]

		lineOrder := orderedLineIDs(si)
		for _, orderLineID := range lineOrder {
			item, exists := si.Items[orderLineID]
			if !exists || item.IsBuyLater {
				continue
			}

			shopID, _ := parsePositiveInt64(shopIDStr)
			if shopID <= 0 {
				shopID = int64(item.ShopID)
			}
			if shopID <= 0 {
				shopID = int64(shopData.ShopID)
			}

			resolvedOrderLineID := orderLineID
			if resolvedOrderLineID == "" {
				resolvedOrderLineID = strings.TrimSpace(item.OrderLineID)
			}

			variantID := extractVariantIDFromURL(item.ItemURL)
			if variantID == "" {
				variantID = strings.TrimSpace(string(item.VariantID))
			}

			lines = append(lines, activeCartLine{
				shopIDStr:   shopIDStr,
				shopID:      shopID,
				itemID:      int64(item.ItemID),
				variantID:   variantID,
				orderLineID: resolvedOrderLineID,
				shop:        shopData,
				item:        item,
			})
		}
	}

	return lines
}

func orderedShopIDs(state *cartStatePayload) []string {
	seen := make(map[string]struct{}, len(state.ShopItems))
	order := make([]string, 0, len(state.ShopItems))

	if state.ShopDisplayOrder != nil {
		for _, raw := range state.ShopDisplayOrder.Cart {
			sid := strings.TrimSpace(string(raw))
			if sid == "" {
				continue
			}
			if _, ok := seen[sid]; ok {
				continue
			}
			seen[sid] = struct{}{}
			order = append(order, sid)
		}
	}

	extra := make([]string, 0)
	for sid := range state.ShopItems {
		if _, ok := seen[sid]; !ok {
			extra = append(extra, sid)
		}
	}
	sort.Strings(extra)
	order = append(order, extra...)

	return order
}

func orderedLineIDs(si cartShopItems) []string {
	seen := make(map[string]struct{}, len(si.Items))
	order := make([]string, 0, len(si.Items))

	for _, lid := range si.ItemDisplayOrder {
		lid = strings.TrimSpace(lid)
		if lid == "" {
			continue
		}
		if _, ok := seen[lid]; ok {
			continue
		}
		seen[lid] = struct{}{}
		order = append(order, lid)
	}

	extra := make([]string, 0)
	for lid := range si.Items {
		if _, ok := seen[lid]; !ok {
			extra = append(extra, lid)
		}
	}
	sort.Strings(extra)
	order = append(order, extra...)

	return order
}

func mapCartState(state *cartStatePayload) *shop.CartContents {
	lines := orderedActiveLines(state)
	entries := make([]shop.CartEntry, 0, len(lines))
	activeShops := make(map[string]struct{})
	var computedSubtotal int64

	for _, line := range lines {
		activeShops[line.shopIDStr] = struct{}{}
		item := line.item

		prodID := line.orderLineID
		if line.shopID > 0 && line.itemID > 0 {
			prodID = formatItemID(line.shopID, line.itemID, line.variantID)
		}

		images := []shop.Image{}
		if imgURL := strings.TrimSpace(item.ImageURL); imgURL != "" {
			images = []shop.Image{{URL: imgURL}}
		}

		var price *shop.Money
		if item.Price > 0 {
			m := jpyMoney(int64(item.Price))
			price = &m
		}

		var seller *shop.Seller
		shopIDStr := line.shopIDStr
		if shopIDStr == "" && line.shopID > 0 {
			shopIDStr = strconv.FormatInt(line.shopID, 10)
		}
		if shopIDStr != "" || strings.TrimSpace(line.shop.ShopName) != "" {
			seller = &shop.Seller{
				ID:   shopIDStr,
				Name: strings.TrimSpace(line.shop.ShopName),
				URL:  strings.TrimSpace(line.shop.ShopURL),
			}
		}

		var variantInfo *shop.VariantInfo
		if len(item.Skus) > 0 {
			selected := make(map[string]string, len(item.Skus))
			for _, sku := range item.Skus {
				axis := strings.TrimSpace(sku.AxisName)
				choice := strings.TrimSpace(sku.AxisChoiceName)
				if axis != "" {
					selected[axis] = choice
				}
			}
			var parentID string
			if line.shopID > 0 && line.itemID > 0 {
				parentID = formatItemID(line.shopID, line.itemID, "")
			}
			variantInfo = &shop.VariantInfo{
				ParentID: parentID,
				Selected: selected,
			}
		}

		attrs := map[string]any{
			"shopId": line.shopID,
			"itemId": line.itemID,
		}
		if line.orderLineID != "" {
			attrs["orderLineId"] = line.orderLineID
		}
		if line.variantID != "" {
			attrs["variantId"] = line.variantID
		}
		if item.QuantityLimit > 0 {
			attrs["quantityLimit"] = int(item.QuantityLimit)
		}
		if sft := strings.TrimSpace(string(item.ShippingFeeType)); sft != "" {
			attrs["shippingFeeType"] = sft
		}

		qty := int(item.Quantity)
		if item.Price > 0 && qty > 0 {
			computedSubtotal += int64(item.Price) * int64(qty)
		}

		entries = append(entries, shop.CartEntry{
			Quantity: qty,
			Product: shop.Product{
				ID:           prodID,
				Title:        strings.TrimSpace(item.ItemName),
				URL:          strings.TrimSpace(item.ItemURL),
				Images:       images,
				Price:        price,
				Seller:       seller,
				Availability: shop.Availability{Status: shop.AvailabilityInStock},
				VariantInfo:  variantInfo,
				Attributes:   attrs,
			},
		})
	}

	var subtotal int64
	if len(entries) > 0 {
		if state != nil && len(state.ShopItemSubtotals) > 0 {
			if sumSub, ok := state.ShopItemSubtotals["SUM"]; ok && sumSub.ItemTotalPrice > 0 {
				subtotal = int64(sumSub.ItemTotalPrice)
			} else {
				var shopSubSum int64
				for sid := range activeShops {
					if sub, ok := state.ShopItemSubtotals[sid]; ok && sub.ItemTotalPrice > 0 {
						shopSubSum += int64(sub.ItemTotalPrice)
					}
				}
				if shopSubSum > 0 {
					subtotal = shopSubSum
				}
			}
		}
		if subtotal == 0 {
			subtotal = computedSubtotal
		}
	}

	return &shop.CartContents{
		Items:    entries,
		Subtotal: jpyMoney(subtotal),
	}
}

func extractVariantIDFromURL(rawURL string) string {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(u.Query().Get("variantId"))
}
