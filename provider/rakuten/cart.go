package rakuten

import (
	"context"
	"strconv"
	"strings"

	rk "github.com/nsigel/rakuten"

	"github.com/saucesteals/shop"
)

type cartImpl struct {
	store *Store
}

func (c *cartImpl) Add(ctx context.Context, id string, quantity int, options *shop.CartAddOptions) (*shop.CartContents, error) {
	if quantity < 1 {
		return nil, shop.Errorf(shop.ErrInvalidInput, "quantity must be >= 1, got %d", quantity)
	}
	targetID := strings.TrimSpace(id)
	if options != nil && strings.TrimSpace(options.OfferID) != "" {
		targetID = strings.TrimSpace(options.OfferID)
	}
	ref, err := rk.ParseItemRef(targetID)
	if err != nil {
		return nil, mapError(err)
	}

	cart, err := c.store.client.AddToCart(ctx, ref, quantity)
	if err != nil {
		return nil, mapError(err)
	}
	return mapCartContents(cart), nil
}

func (c *cartImpl) View(ctx context.Context) (*shop.CartContents, error) {
	cart, err := c.store.client.Cart(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return mapCartContents(cart), nil
}

func (c *cartImpl) Remove(ctx context.Context, id string) (*shop.CartContents, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return nil, shop.Errorf(shop.ErrInvalidInput, "product ID is required")
	}

	var (
		cart *rk.Cart
		err  error
	)
	if ref, parseErr := rk.ParseItemRef(id); parseErr == nil {
		cart, err = c.store.client.RemoveFromCart(ctx, ref)
	} else {
		cart, err = c.store.client.RemoveLine(ctx, id)
	}
	if err != nil {
		return nil, mapError(err)
	}
	return mapCartContents(cart), nil
}

func (c *cartImpl) Clear(ctx context.Context) (*shop.CartContents, error) {
	cart, err := c.store.client.ClearCart(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return mapCartContents(cart), nil
}

func mapCartContents(cart *rk.Cart) *shop.CartContents {
	if cart == nil {
		return &shop.CartContents{Items: []shop.CartEntry{}, Subtotal: jpyMoney(0)}
	}
	active := cart.ActiveItems()
	entries := make([]shop.CartEntry, 0, len(active))
	for _, it := range active {
		entries = append(entries, mapCartEntry(it))
	}
	return &shop.CartContents{
		Items:    entries,
		Subtotal: jpyMoney(cart.SubtotalYen),
	}
}

func mapCartEntry(it rk.CartItem) shop.CartEntry {
	prodID := it.LineID
	if it.ShopID > 0 && it.ItemID > 0 {
		prodID = it.Ref().String()
	}

	images := []shop.Image{}
	if it.ImageURL != "" {
		images = []shop.Image{{URL: it.ImageURL}}
	}
	var price *shop.Money
	if it.PriceYen > 0 {
		m := jpyMoney(it.PriceYen)
		price = &m
	}

	var seller *shop.Seller
	if it.ShopID > 0 || it.ShopName != "" {
		seller = &shop.Seller{
			ID:   strconv.FormatInt(it.ShopID, 10),
			Name: it.ShopName,
			URL:  it.ShopURL,
		}
	}

	var variantInfo *shop.VariantInfo
	if len(it.SelectedVariant) > 0 {
		var parentID string
		if it.ShopID > 0 && it.ItemID > 0 {
			parentID = (rk.ItemRef{ShopID: it.ShopID, ItemID: it.ItemID}).String()
		}
		variantInfo = &shop.VariantInfo{ParentID: parentID, Selected: it.SelectedVariant}
	}

	attrs := map[string]any{"shopId": it.ShopID, "itemId": it.ItemID}
	if it.LineID != "" {
		attrs["lineId"] = it.LineID
	}
	if it.VariantID != "" {
		attrs["variantId"] = it.VariantID
	}
	if it.QuantityLimit > 0 {
		attrs["quantityLimit"] = it.QuantityLimit
	}

	return shop.CartEntry{
		Quantity: it.Quantity,
		Product: shop.Product{
			ID:           prodID,
			Title:        it.Title,
			URL:          it.URL,
			Images:       images,
			Price:        price,
			Seller:       seller,
			Availability: shop.Availability{Status: shop.AvailabilityInStock},
			VariantInfo:  variantInfo,
			Attributes:   attrs,
		},
	}
}
