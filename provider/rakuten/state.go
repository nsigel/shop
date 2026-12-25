package rakuten

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/saucesteals/shop"
	"github.com/saucesteals/shop/internal/config"
)

const (
	nsCheckouts = "checkouts"
	nsOrders    = "orders"
)

// checkoutState is the persisted checkout preview session. It stores the cart
// hash for PlaceOrder's cart-change guard along with the checkout session
// cookies, CSRF token, tab ID, and last page URL needed to call /order/commit.
type checkoutState struct {
	CheckoutID      string              `json:"checkoutId"`
	AccountID       string              `json:"accountId,omitempty"`
	CartHash        string              `json:"cartHash"`
	ShopIDs         []string            `json:"shopIds,omitempty"`
	PrimaryShopID   string              `json:"primaryShopId,omitempty"`
	CSRFToken       string              `json:"csrfToken,omitempty"`
	TabID           string              `json:"tabId,omitempty"`
	LastPageURL     string              `json:"lastPageUrl,omitempty"`
	Cookies         []storedCookie      `json:"cookies,omitempty"`
	Items           []shop.CartEntry    `json:"items,omitempty"`
	Total           shop.Money          `json:"total"`
	ShippingAddress *shop.Address       `json:"shippingAddress,omitempty"`
	PaymentMethod   *shop.PaymentMethod `json:"paymentMethod,omitempty"`
	CreatedAt       string              `json:"createdAt"`
}

// orderState is a persisted order record written after /order/commit succeeds.
type orderState struct {
	OrderID      string      `json:"orderId"`
	CheckoutID   string      `json:"checkoutId"`
	OrderNumbers []string    `json:"orderNumbers,omitempty"`
	Total        *shop.Money `json:"total,omitempty"`
	PlacedAt     string      `json:"placedAt"`
}

// saveCheckout atomically persists a checkout session to disk (0600 permissions).
func (s *Store) saveCheckout(state *checkoutState) error {
	if state == nil || strings.TrimSpace(state.CheckoutID) == "" {
		return shop.Errorf(shop.ErrInternal, "checkout state missing checkoutId")
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "marshal checkout state: %v", err)
	}

	if err := config.SaveState(s.configDir, s.handle, nsCheckouts, state.CheckoutID, data); err != nil {
		return shop.Errorf(shop.ErrConfigError, "save checkout: %v", err)
	}

	return nil
}

// loadCheckout reads a persisted checkout session from disk.
func (s *Store) loadCheckout(checkoutID string) (*checkoutState, error) {
	raw, err := config.LoadState(s.configDir, s.handle, nsCheckouts, checkoutID)
	if err != nil {
		return nil, shop.Errorf(shop.ErrConfigError, "load checkout: %v", err)
	}
	if raw == nil {
		return nil, shop.Errorf(shop.ErrNotFound, "no checkout session for %s", checkoutID)
	}

	var state checkoutState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, shop.Errorf(shop.ErrConfigError, "parse checkout state: %v", err)
	}
	if state.CheckoutID != checkoutID {
		return nil, shop.Errorf(shop.ErrNotFound, "no checkout session for %s", checkoutID)
	}

	return &state, nil
}

// deleteCheckout removes a persisted checkout session.
func (s *Store) deleteCheckout(checkoutID string) error {
	return config.DeleteState(s.configDir, s.handle, nsCheckouts, checkoutID)
}

// saveOrder persists a placed order record to disk.
func (s *Store) saveOrder(order *shop.Order, checkoutID string, orderNumbers []string) error {
	state := orderState{
		OrderID:      order.OrderID,
		CheckoutID:   checkoutID,
		OrderNumbers: orderNumbers,
		PlacedAt:     order.PlacedAt,
	}

	if order.Total.Currency != "" {
		total := order.Total
		state.Total = &total
	}

	data, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return shop.Errorf(shop.ErrInternal, "marshal order state: %v", err)
	}

	if err := config.SaveState(s.configDir, s.handle, nsOrders, order.OrderID, data); err != nil {
		return shop.Errorf(shop.ErrConfigError, "save order: %v", err)
	}

	return nil
}

// computeCartHash computes a deterministic SHA-256 hex digest over the sorted
// canonical (shopId, itemId, variantId, quantity, price) tuples of active cart
// entries.
func computeCartHash(entries []shop.CartEntry) string {
	tuples := make([]string, 0, len(entries))
	for _, entry := range entries {
		shopID, itemID, variantID := cartEntryIdentity(entry)
		var price int64
		if entry.Product.Price != nil {
			price = entry.Product.Price.Amount
		}
		tuples = append(tuples, fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%d", shopID, itemID, variantID, entry.Quantity, price))
	}

	sort.Strings(tuples)
	sum := sha256.Sum256([]byte(strings.Join(tuples, "\n")))

	return hex.EncodeToString(sum[:])
}

func cartEntryIdentity(entry shop.CartEntry) (shopID, itemID, variantID string) {
	if attrs := entry.Product.Attributes; attrs != nil {
		if v, ok := attrs["shopId"]; ok {
			shopID = formatAnyID(v)
		}
		if v, ok := attrs["itemId"]; ok {
			itemID = formatAnyID(v)
		}
		if v, ok := attrs["variantId"]; ok {
			variantID = strings.TrimSpace(formatAnyID(v))
		}
	}

	if (shopID == "" || shopID == "0") || (itemID == "" || itemID == "0") || variantID == "" {
		if ref, err := parseItemID(strings.TrimSpace(entry.Product.ID)); err == nil {
			if shopID == "" || shopID == "0" {
				shopID = strconv.FormatInt(ref.ShopID, 10)
			}
			if itemID == "" || itemID == "0" {
				itemID = strconv.FormatInt(ref.ItemID, 10)
			}
			if variantID == "" {
				variantID = ref.VariantID
			}
		} else if itemID == "" || itemID == "0" {
			itemID = strings.TrimSpace(entry.Product.ID)
		}
	}

	return shopID, itemID, variantID
}

func formatAnyID(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatInt(int64(x), 10)
	case json.Number:
		return strings.TrimSpace(x.String())
	default:
		if v == nil {
			return ""
		}
		return strings.TrimSpace(fmt.Sprint(v))
	}
}

func generateCheckoutID(cartHash string, now time.Time) string {
	var salt [16]byte
	h := sha256.New()
	_, _ = h.Write([]byte(cartHash))
	_, _ = h.Write([]byte{0})
	if _, err := rand.Read(salt[:]); err == nil {
		_, _ = h.Write(salt[:])
	} else {
		_, _ = h.Write([]byte(strconv.FormatInt(now.UnixNano(), 10)))
	}
	sum := h.Sum(nil)

	return "rk_" + hex.EncodeToString(sum[:12])
}
