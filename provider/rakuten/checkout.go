package rakuten

import (
	"cmp"
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	rk "github.com/nsigel/rakuten"

	"github.com/saucesteals/shop"
	"github.com/saucesteals/shop/internal/config"
)

type orderRecord struct {
	OrderID      string      `json:"orderId"`
	CheckoutID   string      `json:"checkoutId"`
	OrderNumbers []string    `json:"orderNumbers,omitempty"`
	Total        *shop.Money `json:"total,omitempty"`
	PlacedAt     string      `json:"placedAt"`
}

// Addresses returns saved shipping addresses for the signed-in account.
func (s *Store) Addresses(ctx context.Context) ([]shop.Address, error) {
	co, err := s.client.NewCheckout(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return mapAddresses(co.Preview().Addresses), nil
}

// PaymentMethods returns available payment options for the current cart.
func (s *Store) PaymentMethods(ctx context.Context) ([]shop.PaymentMethod, error) {
	co, err := s.client.NewCheckout(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	prev := co.Preview()
	if len(prev.Shops) == 0 {
		return []shop.PaymentMethod{}, nil
	}
	return mapPaymentOptions(prev.Shops[0].PaymentOptions), nil
}

// Checkout previews the current cart as a Rakuten order, applies optional
// selections, and persists checkout state for PlaceOrder.
func (s *Store) Checkout(ctx context.Context, opts *shop.CheckoutOpts) (*shop.CheckoutResult, error) {
	co, err := s.client.NewCheckout(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	if opts != nil {
		if addrID := strings.TrimSpace(opts.AddressID); addrID != "" {
			if err := co.SetAddress(ctx, addrID); err != nil {
				return nil, mapError(err)
			}
		}
		if payID := strings.TrimSpace(opts.PaymentMethodID); payID != "" {
			if err := co.SetPayment(ctx, payID); err != nil {
				return nil, mapError(err)
			}
		}
		if shipOpt := strings.TrimSpace(opts.ShippingOption); shipOpt != "" {
			if err := co.SetShipping(ctx, shipOpt); err != nil {
				return nil, mapError(err)
			}
		}
		if coupon := strings.TrimSpace(opts.CouponCode); coupon != "" {
			if err := co.ApplyCoupon(ctx, coupon); err != nil {
				return nil, mapError(err)
			}
		}
	}

	prev := co.Preview()
	if err := s.saveCheckout(prev.CheckoutID, co); err != nil {
		return nil, err
	}
	return mapCheckoutResult(prev), nil
}

// PlaceOrder places a previously previewed checkout after verifying the live
// cart still matches the preview.
func (s *Store) PlaceOrder(ctx context.Context, checkoutID string) (*shop.Order, error) {
	checkoutID = strings.TrimSpace(checkoutID)
	if checkoutID == "" {
		return nil, shop.Errorf(shop.ErrInvalidInput, "checkoutID is required")
	}

	raw, err := config.LoadState(s.configDir, s.handle, nsCheckouts, checkoutID)
	if err != nil {
		return nil, shop.Errorf(shop.ErrConfigError, "load checkout: %v", err)
	}
	if raw == nil {
		return nil, shop.Errorf(shop.ErrNotFound, "no checkout session for %s", checkoutID)
	}

	co, err := s.client.ResumeCheckout(raw)
	if err != nil {
		return nil, mapError(err)
	}

	res, err := co.Place(ctx)
	if err != nil {
		return nil, mapError(err)
	}

	if res.Status == rk.OrderPendingVerification {
		details := map[string]any{"redirectUrl": res.VerificationURL, "requires3DS": true}
		if saveErr := s.saveCheckout(checkoutID, co); saveErr != nil {
			details["stateSaveError"] = saveErr.Error()
		}
		return nil, shop.Errorf(shop.ErrStoreError, "rakuten order requires card verification; open redirectUrl to complete").
			WithDetails(details)
	}

	orderID := checkoutID
	if len(res.OrderNumbers) > 0 {
		orderID = res.OrderNumbers[0]
	}

	var placedAt string
	if !res.PlacedAt.IsZero() {
		placedAt = res.PlacedAt.UTC().Format(time.RFC3339)
	}

	order := &shop.Order{
		OrderID:  orderID,
		Status:   "placed",
		PlacedAt: placedAt,
	}
	if prev := res.Preview; prev != nil {
		order.Total = jpyMoney(prev.TotalYen)
		order.Items = make([]shop.CartEntry, 0, len(prev.Items))
		for _, it := range prev.Items {
			order.Items = append(order.Items, mapCartEntry(it))
		}
		if prev.SelectedAddress != nil {
			a := mapAddress(*prev.SelectedAddress)
			order.ShippingAddress = &a
		}
		if len(prev.Shops) > 0 && prev.Shops[0].SelectedPayment != nil {
			pm := mapPaymentOption(*prev.Shops[0].SelectedPayment)
			order.PaymentMethod = &pm
		}
	}
	if len(res.OrderNumbers) > 1 {
		order.Attributes = map[string]any{"orderNumbers": res.OrderNumbers}
	}

	_ = s.saveOrderRecord(order, checkoutID, res.OrderNumbers)
	_ = config.DeleteState(s.configDir, s.handle, nsCheckouts, checkoutID)
	return order, nil
}

// --- Persistence helpers ---

func (s *Store) saveCheckout(checkoutID string, co *rk.Checkout) error {
	if strings.TrimSpace(checkoutID) == "" {
		return shop.Errorf(shop.ErrInternal, "checkout state missing checkoutId")
	}
	data, err := co.MarshalBinary()
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "marshal checkout state: %v", err)
	}
	if err := config.SaveState(s.configDir, s.handle, nsCheckouts, checkoutID, data); err != nil {
		return shop.Errorf(shop.ErrConfigError, "save checkout: %v", err)
	}
	return nil
}

func (s *Store) saveOrderRecord(order *shop.Order, checkoutID string, orderNumbers []string) error {
	rec := orderRecord{
		OrderID:      order.OrderID,
		CheckoutID:   checkoutID,
		OrderNumbers: orderNumbers,
		PlacedAt:     order.PlacedAt,
	}
	if order.Total.Currency != "" {
		tot := order.Total
		rec.Total = &tot
	}
	data, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "marshal order state: %v", err)
	}
	if err := config.SaveState(s.configDir, s.handle, nsOrders, order.OrderID, data); err != nil {
		return shop.Errorf(shop.ErrConfigError, "save order: %v", err)
	}
	return nil
}

// --- Mapping helpers ---

func mapAddresses(in []rk.Address) []shop.Address {
	out := make([]shop.Address, len(in))
	for i, a := range in {
		out[i] = mapAddress(a)
	}
	return out
}

func mapAddress(a rk.Address) shop.Address {
	parts := make([]string, 0, 4)
	for _, s := range []string{a.PostalCode, a.Prefecture.Name, a.City, a.Street} {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return shop.Address{
		ID:         a.ID,
		Label:      strings.Join(parts, " "),
		Name:       a.Name,
		Line1:      a.Street,
		Line2:      a.Building,
		City:       a.City,
		State:      a.Prefecture.Name,
		PostalCode: a.PostalCode,
		Country:    a.Country,
		Phone:      a.Phone,
		IsDefault:  a.IsDefault,
	}
}

func mapPaymentOptions(in []rk.PaymentOption) []shop.PaymentMethod {
	out := make([]shop.PaymentMethod, len(in))
	for i, pm := range in {
		out[i] = mapPaymentOption(pm)
	}
	return out
}

func mapPaymentOption(pm rk.PaymentOption) shop.PaymentMethod {
	return shop.PaymentMethod{
		ID:        pm.ID,
		Type:      pm.Type,
		Label:     pm.Label,
		Last4:     pm.Last4,
		ExpMonth:  pm.ExpMonth,
		ExpYear:   pm.ExpYear,
		IsDefault: pm.Selected,
	}
}

func mapShippingOptions(in []rk.ShippingOption) ([]shop.ShippingOption, *shop.ShippingOption) {
	if len(in) == 0 {
		return nil, nil
	}
	opts := make([]shop.ShippingOption, len(in))
	var selected *shop.ShippingOption
	for i, m := range in {
		opts[i] = shop.ShippingOption{
			ID:        m.ID,
			Label:     m.Label,
			Price:     jpyMoney(m.FeeYen),
			IsDefault: m.Selected,
		}
		if m.Selected {
			cp := opts[i]
			selected = &cp
		}
	}
	return opts, selected
}

func mapCheckoutResult(prev *rk.CheckoutPreview) *shop.CheckoutResult {
	if prev == nil {
		return &shop.CheckoutResult{}
	}

	items := make([]shop.CartEntry, 0, len(prev.Items))
	for _, it := range prev.Items {
		items = append(items, mapCartEntry(it))
	}

	var addr *shop.Address
	if prev.SelectedAddress != nil {
		a := mapAddress(*prev.SelectedAddress)
		addr = &a
	}

	var (
		payMethod    *shop.PaymentMethod
		shipOpts     []shop.ShippingOption
		selectedShip *shop.ShippingOption
	)
	if len(prev.Shops) > 0 {
		primary := prev.Shops[0]
		if primary.SelectedPayment != nil {
			pm := mapPaymentOption(*primary.SelectedPayment)
			payMethod = &pm
		}
		shipOpts, selectedShip = mapShippingOptions(primary.ShippingOptions)
	}

	warnings := append([]string(nil), prev.Warnings...)
	for _, dec := range prev.RequiredDecisions {
		warnings = append(warnings, "action required: "+dec)
	}

	attrs := make(map[string]any)
	if prev.PointsEarned > 0 {
		attrs["pointsEarned"] = prev.PointsEarned
	}
	if prev.PointsUsage != nil {
		if rem := cmp.Or(prev.PointsUsage.Remaining, prev.PointsUsage.Available, prev.PointsUsage.Holding); rem > 0 {
			attrs["remainingPoints"] = rem
		}
	}
	var availableCoupons []map[string]any
	for _, sh := range prev.Shops {
		for _, c := range sh.Coupons {
			if c.Usable || c.Selected {
				availableCoupons = append(availableCoupons, map[string]any{
					"shopId":        c.ShopID,
					"couponCode":    c.Code,
					"couponName":    c.Name,
					"discountPrice": c.DiscountYen,
					"selected":      c.Selected,
					"usable":        c.Usable,
				})
			}
		}
	}
	if len(availableCoupons) > 0 {
		attrs["availableCoupons"] = availableCoupons
	}
	if len(prev.Shops) > 1 {
		perShop := make(map[string][]shop.ShippingOption)
		for _, sh := range prev.Shops {
			if opts, _ := mapShippingOptions(sh.ShippingOptions); len(opts) > 0 {
				perShop[strconv.FormatInt(sh.ShopID, 10)] = opts
			}
		}
		if len(perShop) > 0 {
			attrs["shopShippingOptions"] = perShop
		}
	}
	if len(attrs) == 0 {
		attrs = nil
	}

	return &shop.CheckoutResult{
		CheckoutID:       prev.CheckoutID,
		Items:            items,
		Subtotal:         jpyMoney(prev.SubtotalYen),
		Shipping:         jpyMoney(prev.ShippingYen),
		Tax:              jpyMoney(prev.TaxYen),
		Discount:         jpyMoney(prev.CouponDiscountYen + prev.PointDiscountYen),
		Total:            jpyMoney(prev.TotalYen),
		ShippingAddress:  addr,
		PaymentMethod:    payMethod,
		ShippingOptions:  shipOpts,
		SelectedShipping: selectedShip,
		Warnings:         warnings,
		Attributes:       attrs,
	}
}
