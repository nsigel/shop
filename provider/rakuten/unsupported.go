package rakuten

import (
	"context"

	"github.com/saucesteals/shop"
)

func (s *Store) Checkout(_ context.Context, _ *shop.CheckoutOpts) (*shop.CheckoutResult, error) {
	return nil, shop.NotImplemented(providerName, "checkout")
}

func (s *Store) PlaceOrder(_ context.Context, _ string) (*shop.Order, error) {
	return nil, shop.NotImplemented(providerName, "order placement")
}

func (s *Store) Addresses(_ context.Context) ([]shop.Address, error) {
	return nil, shop.NotImplemented(providerName, "addresses")
}

func (s *Store) PaymentMethods(_ context.Context) ([]shop.PaymentMethod, error) {
	return nil, shop.NotImplemented(providerName, "payment methods")
}

type cartImpl struct {
	store *Store
}

func (c *cartImpl) Add(_ context.Context, _ string, _ int, _ *shop.CartAddOptions) (*shop.CartContents, error) {
	return nil, shop.NotImplemented(providerName, "cart")
}

func (c *cartImpl) Remove(_ context.Context, _ string) (*shop.CartContents, error) {
	return nil, shop.NotImplemented(providerName, "cart")
}

func (c *cartImpl) View(_ context.Context) (*shop.CartContents, error) {
	return nil, shop.NotImplemented(providerName, "cart")
}

func (c *cartImpl) Clear(_ context.Context) (*shop.CartContents, error) {
	return nil, shop.NotImplemented(providerName, "cart")
}
