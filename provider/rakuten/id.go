package rakuten

import (
	"strconv"
	"strings"
	"unicode"

	"github.com/saucesteals/shop"
)

const currencyJPY = "JPY"

// itemRef is the parsed representation of a canonical Rakuten Ichiba product ID:
// "<shopId>:<itemId>" or "<shopId>:<itemId>@<variantId>".
type itemRef struct {
	ShopID    int64
	ItemID    int64
	VariantID string
}

// parseItemID parses and validates a canonical Rakuten product ID.
func parseItemID(raw string) (itemRef, error) {
	if raw == "" {
		return itemRef{}, shop.Errorf(shop.ErrInvalidInput, "rakuten product ID is required")
	}

	base, variantID, hasVariant := strings.Cut(raw, "@")
	if hasVariant {
		if variantID == "" || !isValidVariantID(variantID) {
			return itemRef{}, shop.Errorf(shop.ErrInvalidInput, "invalid rakuten product ID %q: invalid variant ID", raw)
		}
	}

	shopStr, itemStr, hasColon := strings.Cut(base, ":")
	if !hasColon || strings.Contains(itemStr, ":") {
		return itemRef{}, shop.Errorf(shop.ErrInvalidInput, "invalid rakuten product ID %q: expected <shopId>:<itemId>[@<variantId>]", raw)
	}

	shopID, ok := parsePositiveInt64(shopStr)
	if !ok {
		return itemRef{}, shop.Errorf(shop.ErrInvalidInput, "invalid rakuten product ID %q: shopId must be a positive integer", raw)
	}

	itemID, ok := parsePositiveInt64(itemStr)
	if !ok {
		return itemRef{}, shop.Errorf(shop.ErrInvalidInput, "invalid rakuten product ID %q: itemId must be a positive integer", raw)
	}

	return itemRef{
		ShopID:    shopID,
		ItemID:    itemID,
		VariantID: variantID,
	}, nil
}

// formatItemID formats a canonical Rakuten product ID.
func formatItemID(shopID, itemID int64, variantID string) string {
	base := strconv.FormatInt(shopID, 10) + ":" + strconv.FormatInt(itemID, 10)
	if variantID == "" {
		return base
	}

	return base + "@" + variantID
}

// jpyMoney constructs a shop.Money value in whole Japanese Yen (0 decimal places).
func jpyMoney(yen int64) shop.Money {
	return shop.Money{
		Amount:   yen,
		Currency: currencyJPY,
	}
}

func parsePositiveInt64(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil || v <= 0 {
		return 0, false
	}

	return v, true
}

func isValidVariantID(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}

	return true
}
