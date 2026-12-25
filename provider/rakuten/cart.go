package rakuten

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/saucesteals/shop"
)

const (
	directCartAddOrigin  = "https://item.rakuten.co.jp"
	directCartAddReferer = "https://item.rakuten.co.jp/"
)

type cartImpl struct {
	store *Store
}

type directCartAddResponse struct {
	ResultCode    flexString `json:"resultCode"`
	ResultMessage string     `json:"resultMessage,omitempty"`
	DialogTitle   string     `json:"dialogTitle,omitempty"`
}

type deleteCartItemRequest struct {
	AggregatedShops []string `json:"aggregatedShops"`
}

// Add adds a product to the authenticated Rakuten Ichiba cart via Rakuten's web
// direct cart-add endpoint (direct.step.rakuten.co.jp/rms/mall/cartAdd/) and
// returns a refreshed cart snapshot.
func (c *cartImpl) Add(ctx context.Context, id string, quantity int, options *shop.CartAddOptions) (*shop.CartContents, error) {
	if quantity < 1 {
		return nil, shop.Errorf(shop.ErrInvalidInput, "quantity must be >= 1, got %d", quantity)
	}

	targetID := strings.TrimSpace(id)
	if options != nil && strings.TrimSpace(options.OfferID) != "" {
		targetID = strings.TrimSpace(options.OfferID)
	}

	ref, err := parseItemID(targetID)
	if err != nil {
		return nil, err
	}

	// Fail fast with ErrAuthRequired before issuing guest itemscreen lookups.
	if _, err := c.store.loadAuthenticatedAuth(); err != nil {
		return nil, err
	}

	variantID := ref.VariantID
	if variantID == "" {
		if variantID, err = c.resolveDefaultVariantID(ctx, ref); err != nil {
			return nil, err
		}
	}

	auth, err := c.store.ensureCookies(ctx, false)
	if err != nil {
		return nil, err
	}

	cs := c.store.newCartSession(auth, true)
	respData, usedVariantID, err := c.postDirectCartAddWithSingleSKUFallback(ctx, cs, ref, variantID, quantity)
	if err != nil && shop.IsAuthExpired(err) {
		// The cartAdd mutation itself was rejected before applying; refresh
		// cookies and retry once.
		auth, err = c.store.ensureCookies(ctx, true)
		if err != nil {
			return nil, err
		}
		cs = c.store.newCartSession(auth, false)
		respData, usedVariantID, err = c.postDirectCartAddWithSingleSKUFallback(ctx, cs, ref, usedVariantID, quantity)
	}
	if err != nil {
		return nil, err
	}

	if err := validateDirectCartAddResult(respData); err != nil {
		return nil, err
	}

	// Cart mutation already succeeded (resultCode == "0"); never replay the
	// add POST if the follow-up cart read hits an auth expiry — refresh auth
	// and retry only the cart read.
	cartState, err := cs.loadCartState(ctx)
	if err == nil && cartState.isLoggedIn() {
		return mapCartState(cartState), nil
	}
	if err != nil && !shop.IsAuthExpired(err) {
		return nil, err
	}

	auth, err = c.store.ensureCookies(ctx, true)
	if err != nil {
		return nil, err
	}
	cs = c.store.newCartSession(auth, false)
	cartState, err = cs.loadCartState(ctx)
	if err != nil {
		return nil, err
	}
	if !cartState.isLoggedIn() {
		return nil, shop.Errorf(shop.ErrAuthExpired, "rakuten cart session not authenticated; %s", c.store.reloginHint())
	}
	return mapCartState(cartState), nil
}

func (c *cartImpl) postDirectCartAddWithSingleSKUFallback(ctx context.Context, cs *cartSession, ref itemRef, variantID string, quantity int) (*directCartAddResponse, string, error) {
	respData, err := c.postDirectCartAdd(ctx, cs, ref, variantID, quantity)
	if err != nil {
		return nil, variantID, err
	}

	// Single-SKU normal-inventory items reject variant_id with P0301 on the web
	// directCartAdd endpoint; if an explicit @variantId matches the sole SKU of
	// an inventoryType==1 item, retry once without variant_id.
	if strings.TrimSpace(string(respData.ResultCode)) == "P0301" && ref.VariantID != "" && variantID != "" {
		if c.isSingleSKUNormalItem(ctx, ref) {
			respData, err = c.postDirectCartAdd(ctx, cs, ref, "", quantity)
			return respData, "", err
		}
	}
	return respData, variantID, nil
}

func (c *cartImpl) postDirectCartAdd(ctx context.Context, cs *cartSession, ref itemRef, variantID string, quantity int) (*directCartAddResponse, error) {
	addURL, err := url.Parse(c.store.endpoints.cartAddURL)
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "parse rakuten cartAdd URL: %v", err)
	}

	form := url.Values{
		"device":          {"sp"},
		"shopid":          {strconv.FormatInt(ref.ShopID, 10)},
		"itemid":          {strconv.FormatInt(ref.ItemID, 10)},
		"units":           {strconv.Itoa(quantity)},
		"response_encode": {"utf8"},
	}
	if variantID != "" {
		form.Set("variant_id", variantID)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, addURL.String(), strings.NewReader(form.Encode()))
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "build rakuten cartAdd request: %v", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Origin", directCartAddOrigin)
	req.Header.Set("Referer", directCartAddReferer)
	req.Header.Set("Accept-Language", "ja-JP,ja;q=0.9")
	req.Header.Set("User-Agent", webUserAgent)
	if hdr := cs.cookieHeaderForURL(addURL); hdr != "" {
		req.Header.Set("Cookie", hdr)
	}

	resp, err := c.store.client.Do(req)
	if err != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "rakuten cartAdd request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	cs.absorbResponseHeaders(addURL, resp.Header)

	body, err := readResponseBody(resp, "rakuten cartAdd")
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, mapHTTPStatusError(resp.StatusCode, "rakuten cartAdd", truncateBody(body), true)
	}

	var parsed directCartAddResponse
	if err := json.Unmarshal(bytes.TrimSpace(body), &parsed); err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "parse rakuten cartAdd response: %v", err)
	}
	return &parsed, nil
}

func (c *cartImpl) isSingleSKUNormalItem(ctx context.Context, ref itemRef) bool {
	screen, err := c.store.fetchItemScreen(ctx, ref)
	if err != nil {
		return false
	}
	item := screen.Item
	if item.InventoryType != 1 || len(item.VariantSelectors) > 0 || len(item.Variants) != 1 {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(item.Variants[0].SkuID), ref.VariantID)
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
	// Single-SKU normal-inventory items omit variant_id on directCartAdd.
	if item.InventoryType == 1 && len(item.VariantSelectors) == 0 && len(item.Variants) <= 1 {
		return "", nil
	}
	if len(item.Variants) == 0 {
		return "", nil
	}

	// Prefer immediately in-stock variants over backorder-only variants.
	for i := range item.Variants {
		if v := &item.Variants[i]; variantInStock(item.InventoryType, v) {
			return strings.TrimSpace(v.SkuID), nil
		}
	}
	for i := range item.Variants {
		if v := &item.Variants[i]; variantIsAvailable(item, v) {
			return strings.TrimSpace(v.SkuID), nil
		}
	}

	return "", shop.Errorf(shop.ErrOutOfStock, "rakuten item %s has no available variants", formatItemID(ref.ShopID, ref.ItemID, ""))
}

func validateDirectCartAddResult(resp *directCartAddResponse) error {
	if resp == nil {
		return shop.Errorf(shop.ErrStoreError, "rakuten cartAdd response is empty")
	}

	code := strings.TrimSpace(string(resp.ResultCode))
	if code == "0" {
		return nil
	}

	msg := strings.TrimSpace(resp.ResultMessage)
	if msg == "" {
		msg = strings.TrimSpace(resp.DialogTitle)
	}
	return mapBasketAddError(code, msg)
}

func mapBasketAddError(code, message string) *shop.Error {
	lower := strings.ToLower(message)
	lowerCode := strings.ToLower(code)
	detail := cmp.Or(message, "addItem failed")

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
	case containsAny(lower, "unauthorized", "login", "ログイン", "認証", "セッション"):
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

func (s *Store) viewCartWithAuth(ctx context.Context) (*shop.CartContents, *authState, error) {
	_, state, auth, err := s.bootstrapCartSession(ctx)
	if err != nil {
		return nil, nil, err
	}
	return mapCartState(state), auth, nil
}

// View returns the current authenticated Rakuten Ichiba cart snapshot.
func (c *cartImpl) View(ctx context.Context) (*shop.CartContents, error) {
	cart, _, err := c.store.viewCartWithAuth(ctx)
	return cart, err
}

// Remove removes all active cart line items matching id (by exact orderLineId,
// exact <shopId>:<itemId>@<variantId>, or <shopId>:<itemId>).
func (c *cartImpl) Remove(ctx context.Context, id string) (*shop.CartContents, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, shop.Errorf(shop.ErrInvalidInput, "product ID is required")
	}

	cs, state, _, err := c.store.bootstrapCartSession(ctx)
	if err != nil {
		return nil, err
	}

	lines := orderedActiveLines(state)
	ref, parseErr := parseItemID(id)

	matched := make([]activeCartLine, 0, len(lines))
	matchedIDs := make(map[string]struct{})
	for _, line := range lines {
		isMatch := line.orderLineID == id
		if !isMatch && parseErr == nil {
			isMatch = line.shopID == ref.ShopID && line.itemID == ref.ItemID &&
				(ref.VariantID == "" || line.variantID == ref.VariantID)
		}
		if isMatch {
			matched = append(matched, line)
			matchedIDs[line.orderLineID] = struct{}{}
		}
	}
	if len(matched) == 0 {
		return nil, shop.Errorf(shop.ErrNotFound, "item %q not in cart", id)
	}

	allActiveShops := activeShopIDs(lines)
	expectedRemainingShops := make(map[string]struct{})
	for _, line := range lines {
		if _, removed := matchedIDs[line.orderLineID]; !removed && line.shopIDStr != "" {
			expectedRemainingShops[line.shopIDStr] = struct{}{}
		}
	}

	return c.deleteLinesAndRefresh(ctx, cs, matched, allActiveShops, false, func(last *cartStatePayload) bool {
		return len(matched) == 1 && isCompleteDeleteResponse(last, allActiveShops, expectedRemainingShops)
	})
}

// Clear removes every active (non-buy-later) line item from the Rakuten cart.
func (c *cartImpl) Clear(ctx context.Context) (*shop.CartContents, error) {
	cs, state, _, err := c.store.bootstrapCartSession(ctx)
	if err != nil {
		return nil, err
	}

	lines := orderedActiveLines(state)
	if len(lines) == 0 {
		return &shop.CartContents{Items: []shop.CartEntry{}, Subtotal: jpyMoney(0)}, nil
	}

	return c.deleteLinesAndRefresh(ctx, cs, lines, activeShopIDs(lines), true, func(last *cartStatePayload) bool {
		return last.hasCartState() && len(orderedActiveLines(last)) == 0
	})
}

func (c *cartImpl) deleteLinesAndRefresh(
	ctx context.Context,
	cs *cartSession,
	targets []activeCartLine,
	allActiveShops []string,
	ignoreNotFound bool,
	canUseLastResp func(*cartStatePayload) bool,
) (*shop.CartContents, error) {
	var (
		lastResp     cartStatePayload
		removedCount int
	)
	reqBody := deleteCartItemRequest{AggregatedShops: allActiveShops}

	for _, line := range targets {
		lastResp = cartStatePayload{}
		path := fmt.Sprintf("/cart/shops/%s/items/%s", url.PathEscape(line.shopIDStr), url.PathEscape(line.orderLineID))
		if err := cs.doUIAPI(ctx, http.MethodDelete, path, reqBody, true, &lastResp); err != nil {
			if ignoreNotFound && shop.IsNotFound(err) {
				lastResp = cartStatePayload{}
				continue
			}
			return nil, annotatePartialDeleteError(err, removedCount, len(targets), line.orderLineID)
		}
		removedCount++
	}

	if canUseLastResp(&lastResp) {
		return mapCartState(&lastResp), nil
	}

	refreshed, err := cs.loadCartState(ctx)
	if err != nil {
		return nil, err
	}
	if refreshed == nil || refreshed.CheckoutUser == nil || !refreshed.CheckoutUser.IsLoggedIn {
		return nil, shop.Errorf(shop.ErrAuthExpired, "rakuten cart session not authenticated; %s", c.store.reloginHint())
	}

	return mapCartState(refreshed), nil
}

func annotatePartialDeleteError(err error, removedCount, totalMatched int, failedOrderLineID string) error {
	if err == nil || removedCount <= 0 {
		return err
	}
	var se *shop.Error
	if errors.As(err, &se) {
		return se.WithDetails(map[string]any{
			"removedCount":      removedCount,
			"totalMatched":      totalMatched,
			"failedOrderLineId": failedOrderLineID,
		})
	}
	return err
}

func activeShopIDs(lines []activeCartLine) []string {
	seen := make(map[string]struct{})
	shops := make([]string, 0)
	for _, line := range lines {
		if line.shopIDStr == "" {
			continue
		}
		if _, ok := seen[line.shopIDStr]; ok {
			continue
		}
		seen[line.shopIDStr] = struct{}{}
		shops = append(shops, line.shopIDStr)
	}
	return shops
}

func isCompleteDeleteResponse(resp *cartStatePayload, initialActiveShops []string, expectedRemainingShops map[string]struct{}) bool {
	if !resp.hasCartState() {
		return false
	}

	respShops := activeShopIDs(orderedActiveLines(resp))
	respShopSet := make(map[string]struct{}, len(respShops))
	for _, sid := range respShops {
		respShopSet[sid] = struct{}{}
	}
	for sid := range expectedRemainingShops {
		if _, ok := respShopSet[sid]; !ok {
			return false
		}
	}
	if len(initialActiveShops) <= 1 {
		return true
	}

	for _, sid := range respShops {
		if _, hasMeta := resp.Shops[sid]; !hasMeta {
			return false
		}
		if _, hasSub := resp.ShopItemSubtotals[sid]; !hasSub {
			return false
		}
	}
	return true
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

	var preferredShops []flexString
	if state.ShopDisplayOrder != nil {
		preferredShops = state.ShopDisplayOrder.Cart
	}

	var lines []activeCartLine
	for _, shopIDStr := range orderedMapKeys(state.ShopItems, preferredShops, nil) {
		si := state.ShopItems[shopIDStr]
		if len(si.Items) == 0 {
			continue
		}
		shopData := state.Shops[shopIDStr]

		for _, orderLineID := range orderedMapKeys(si.Items, si.ItemDisplayOrder, nil) {
			item := si.Items[orderLineID]
			if item.IsBuyLater {
				continue
			}

			resolvedOrderLineID := cmp.Or(strings.TrimSpace(orderLineID), strings.TrimSpace(item.OrderLineID))
			if resolvedOrderLineID == "" {
				continue
			}

			shopID, _ := parsePositiveInt64(shopIDStr)
			if shopID <= 0 {
				shopID = int64(item.ShopID)
			}
			if shopID <= 0 {
				shopID = int64(shopData.ShopID)
			}

			variantID := cmp.Or(extractVariantIDFromURL(item.ItemURL), strings.TrimSpace(string(item.VariantID)))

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

func mapCartState(state *cartStatePayload) *shop.CartContents {
	lines := orderedActiveLines(state)
	entries := make([]shop.CartEntry, 0, len(lines))
	activeShops := activeShopIDs(lines)
	shopComputedSubtotal := make(map[string]int64, len(activeShops))
	shopActiveQty := make(map[string]int, len(activeShops))
	var (
		computedSubtotal int64
		activeQty        int
	)

	shopHasBuyLater := make(map[string]bool)
	hasAnyBuyLater := false
	if state != nil {
		for sid, si := range state.ShopItems {
			for _, item := range si.Items {
				if item.IsBuyLater {
					hasAnyBuyLater = true
					shopHasBuyLater[sid] = true
					break
				}
			}
		}
	}

	for _, line := range lines {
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
				if axis := strings.TrimSpace(sku.AxisName); axis != "" {
					selected[axis] = strings.TrimSpace(sku.AxisChoiceName)
				}
			}
			var parentID string
			if line.shopID > 0 && line.itemID > 0 {
				parentID = formatItemID(line.shopID, line.itemID, "")
			}
			variantInfo = &shop.VariantInfo{ParentID: parentID, Selected: selected}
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
		if qty > 0 {
			activeQty += qty
			shopActiveQty[line.shopIDStr] += qty
		}
		if item.Price > 0 && qty > 0 {
			lineTotal := int64(item.Price) * int64(qty)
			computedSubtotal += lineTotal
			shopComputedSubtotal[line.shopIDStr] += lineTotal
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
			if sumSub, ok := state.ShopItemSubtotals["SUM"]; ok && canTrustSubtotal(sumSub, activeQty, computedSubtotal, hasAnyBuyLater) {
				subtotal = int64(sumSub.ItemTotalPrice)
			} else {
				for _, sid := range activeShops {
					if sub, ok := state.ShopItemSubtotals[sid]; ok && canTrustSubtotal(sub, shopActiveQty[sid], shopComputedSubtotal[sid], shopHasBuyLater[sid]) {
						subtotal += int64(sub.ItemTotalPrice)
					} else {
						subtotal += shopComputedSubtotal[sid]
					}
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

func canTrustSubtotal(sub cartShopItemSubtotal, expectedQty int, computed int64, hasBuyLater bool) bool {
	if sub.ItemTotalPrice <= 0 {
		return false
	}
	if sub.ItemTotalCount != 0 && int(sub.ItemTotalCount) != expectedQty {
		return false
	}
	if hasBuyLater {
		// When buy-later items exist, only trust server totals if the server's
		// itemTotalCount matches active quantity (proving buy-later items were
		// excluded) or the total matches the computed active-entry subtotal.
		if int(sub.ItemTotalCount) == expectedQty && expectedQty > 0 {
			return true
		}
		return int64(sub.ItemTotalPrice) == computed
	}
	return true
}

func extractVariantIDFromURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(u.Query().Get("variantId"))
}
