package rakuten

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
)

const (
	checkoutClientWidth       = 390
	checkoutClientHeight      = 844
	paymentMethodIDCreditCard = "1"
	maxMessageDepth           = 16
	maxWarningRunes           = 240
)

// jpPrefectures maps official JIS X 0401 prefecture codes (1..47) to English
// prefecture names. Index 0 is unused.
var jpPrefectures = [48]string{
	1: "Hokkaido", 2: "Aomori", 3: "Iwate", 4: "Miyagi", 5: "Akita",
	6: "Yamagata", 7: "Fukushima", 8: "Ibaraki", 9: "Tochigi", 10: "Gunma",
	11: "Saitama", 12: "Chiba", 13: "Tokyo", 14: "Kanagawa", 15: "Niigata",
	16: "Toyama", 17: "Ishikawa", 18: "Fukui", 19: "Yamanashi", 20: "Nagano",
	21: "Gifu", 22: "Shizuoka", 23: "Aichi", 24: "Mie", 25: "Shiga",
	26: "Kyoto", 27: "Osaka", 28: "Hyogo", 29: "Nara", 30: "Wakayama",
	31: "Tottori", 32: "Shimane", 33: "Okayama", 34: "Hiroshima", 35: "Yamaguchi",
	36: "Tokushima", 37: "Kagawa", 38: "Ehime", 39: "Kochi", 40: "Fukuoka",
	41: "Saga", 42: "Nagasaki", 43: "Kumamoto", 44: "Oita", 45: "Miyazaki",
	46: "Kagoshima", 47: "Okinawa",
}

func prefectureName(raw string) string {
	id := strings.TrimSpace(raw)
	if n, err := strconv.Atoi(id); err == nil && n >= 1 && n < len(jpPrefectures) {
		return jpPrefectures[n]
	}
	return id
}

// --- Step 1 Wire Types ---

type cartSubmitRequest struct {
	SelectedShops  []string `json:"selectedShops"`
	ShopName       string   `json:"shopName"`
	OrderMode      string   `json:"orderMode"`
	CanUseApplePay bool     `json:"canUseApplePay"`
	ClientWidth    int      `json:"clientWidth"`
	ClientHeight   int      `json:"clientHeight"`
}

type step1MutationResponse struct {
	RedirectURL  string `json:"redirectUrl,omitempty"`
	NavigatePath string `json:"navigatePath,omitempty"`
	step1StatePayload
}

type step1StatePayload struct {
	CheckoutUser         *cartCheckoutUser                  `json:"checkoutUser,omitempty"`
	UIControl            *step1UIControl                    `json:"uiControl,omitempty"`
	RequiredUserToDecide step1Decisions                     `json:"requiredUserToDecide,omitempty"`
	ShopItemSubtotals    map[string]step1ShopItemSubtotal   `json:"shopItemSubtotals,omitempty"`
	ShopShippingMethods  map[string]step1ShopShippingMethod `json:"shopShippingMethods,omitempty"`
	ShippingInfo         *step1ShippingInfo                 `json:"shippingInfo,omitempty"`
	PaymentInfo          *step1PaymentInfo                  `json:"paymentInfo,omitempty"`
	ShopCoupons          map[string][]step1Coupon           `json:"shopCoupons,omitempty"`
	PointsUsage          *step1PointsUsage                  `json:"pointsUsage,omitempty"`
	OrdererContactInfo   *step1OrdererContactInfo           `json:"ordererContactInfo,omitempty"`
	CheckoutMessages     step1Messages                      `json:"checkoutMessages,omitempty"`
}

type step1OrdererContactInfo struct {
	EmailAddress   string            `json:"emailAddress,omitempty"`
	BillingAddress *step1OrdererAddr `json:"billingAddress,omitempty"`
}

type step1OrdererAddr struct {
	LastName  string `json:"lastName,omitempty"`
	FirstName string `json:"firstName,omitempty"`
}

func (p *step1StatePayload) hasInlineStep1State() bool {
	return p != nil && (p.ShippingInfo != nil || p.PaymentInfo != nil ||
		len(p.ShopItemSubtotals) > 0 || len(p.ShopShippingMethods) > 0)
}

type step1UIControl struct {
	RequiredUserToDecide step1Decisions `json:"requiredUserToDecide,omitempty"`
}

// step1Decisions unmarshals requiredUserToDecide whether the server sends a
// string slice, a map of flags/values, or a single string.
type step1Decisions []string

func (d *step1Decisions) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*d = nil
		return nil
	}
	switch b[0] {
	case '[':
		var raw []any
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if item != nil {
				if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
					out = append(out, s)
				}
			}
		}
		*d = out
	case '{':
		var obj map[string]any
		if err := json.Unmarshal(b, &obj); err != nil {
			return err
		}
		keys := make([]string, 0, len(obj))
		for k, v := range obj {
			switch tv := v.(type) {
			case bool:
				if tv {
					keys = append(keys, k)
				}
			case string:
				if s := strings.TrimSpace(tv); s != "" {
					keys = append(keys, s)
				}
			case nil:
			default:
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		*d = keys
	case '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s = strings.TrimSpace(s); s != "" {
			*d = []string{s}
		}
	}
	return nil
}

type step1ShopItemSubtotal struct {
	ItemTotalPrice flexInt64 `json:"itemTotalPrice,omitempty"`
	PaymentAmount  flexInt64 `json:"paymentAmount,omitempty"`
	ShippingFee    flexInt64 `json:"shippingFee,omitempty"`
	Fee            flexInt64 `json:"fee,omitempty"`
	PointValue     flexInt64 `json:"pointValue,omitempty"`
	CouponDiscount flexInt64 `json:"couponDiscount,omitempty"`
	PointDiscount  flexInt64 `json:"pointDiscount,omitempty"`
	Tax            flexInt64 `json:"tax,omitempty"`
}

type step1ShopShippingMethod struct {
	ShippingMethodDetails  []step1ShippingMethodDetail  `json:"shippingMethodDetails,omitempty"`
	SelectedShippingMethod *step1SelectedShippingMethod `json:"selectedShippingMethod,omitempty"`
}

type step1ShippingMethodDetail struct {
	MethodID          flexInt   `json:"methodId,omitempty"`
	CarrierID         flexInt   `json:"carrierId,omitempty"`
	MethodDisplayName string    `json:"methodDisplayName,omitempty"`
	Fee               flexInt64 `json:"fee,omitempty"`
}

type step1SelectedShippingMethod struct {
	MethodID  flexInt `json:"methodId,omitempty"`
	CarrierID flexInt `json:"carrierId,omitempty"`
}

type step1ShippingInfo struct {
	ShippingAddressesDisplayOrder []flexString                    `json:"shippingAddressesDisplayOrder,omitempty"`
	ShippingAddresses             map[string]step1ShippingAddress `json:"shippingAddresses,omitempty"`
}

type step1ShippingAddress struct {
	LastName       string     `json:"lastName,omitempty"`
	FirstName      string     `json:"firstName,omitempty"`
	PostalCode     string     `json:"postalCode,omitempty"`
	PrefectureID   flexString `json:"prefectureId,omitempty"`
	City           string     `json:"city,omitempty"`
	Street         string     `json:"street,omitempty"`
	Building       string     `json:"building,omitempty"`
	CountryCode    string     `json:"countryCode,omitempty"`
	TelFirst       string     `json:"telFirst,omitempty"`
	TelSecond      string     `json:"telSecond,omitempty"`
	TelLast        string     `json:"telLast,omitempty"`
	DefaultAddress bool       `json:"defaultAddress,omitempty"`
	Selected       bool       `json:"selected,omitempty"`
}

type step1PaymentInfo struct {
	ShopPayments    map[string]step1ShopPayment `json:"shopPayments,omitempty"`
	UserCreditCards *step1UserCreditCards       `json:"userCreditCards,omitempty"`
}

type step1ShopPayment struct {
	SelectedPaymentMethod *step1SelectedPaymentMethod      `json:"selectedPaymentMethod,omitempty"`
	Payments              map[string]step1PaymentMethodDef `json:"payments,omitempty"`
	PaymentDisplayOrder   []flexString                     `json:"paymentDisplayOrder,omitempty"`
	PaymentCategories     []step1PaymentCategory           `json:"paymentCategories,omitempty"`
}

type step1PaymentCategory struct {
	PaymentIDs []flexString `json:"paymentIds,omitempty"`
}

type step1SelectedPaymentMethod struct {
	PaymentID     flexString `json:"paymentId,omitempty"`
	CreditCardID  flexString `json:"creditCardId,omitempty"`
	InstallmentID flexString `json:"installmentId,omitempty"`
}

type step1PaymentMethodDef struct {
	PaymentName string `json:"paymentName,omitempty"`
}

type step1UserCreditCards struct {
	CreditCardsDisplayOrder []flexString               `json:"creditCardsDisplayOrder,omitempty"`
	CreditCards             map[string]step1CreditCard `json:"creditCards,omitempty"`
}

type step1CreditCard struct {
	BrandID    flexInt    `json:"brandId,omitempty"`
	BrandName  string     `json:"brandName,omitempty"`
	Last4Digit flexString `json:"last4digit,omitempty"`
	Expiry     string     `json:"expiry,omitempty"`
	Expired    bool       `json:"expired,omitempty"`
}

type step1Coupon struct {
	CouponCode    string    `json:"couponCode,omitempty"`
	CouponName    string    `json:"couponName,omitempty"`
	DiscountPrice flexInt64 `json:"discountPrice,omitempty"`
	Selected      bool      `json:"selected,omitempty"`
	Usable        bool      `json:"usable,omitempty"`
	Alerts        []string  `json:"alerts,omitempty"`
}

type step1PointsUsage struct {
	AvailablePoints flexInt64 `json:"availablePoints,omitempty"`
	HoldingPoint    flexInt64 `json:"holdingPoint,omitempty"`
	RemainingPoints flexInt64 `json:"remainingPoints,omitempty"`
}

// step1Messages extracts warning strings from checkoutMessages whether shaped
// as []string, []{message|text|description}, flat objects, or Rakuten's nested
// {priorityHeaderMessages, itemMessagesForChangeDetection, featureMessages} tree.
type step1Messages []string

func (m *step1Messages) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*m = nil
		return nil
	}
	var out []string
	if err := collectMessageTexts(b, 0, &out); err != nil {
		return err
	}
	*m = out
	return nil
}

func collectMessageTexts(raw json.RawMessage, depth int, out *[]string) error {
	if depth > maxMessageDepth {
		return nil
	}
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}

	switch b[0] {
	case '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s = sanitizeCheckoutWarning(s); s != "" {
			*out = append(*out, s)
		}
	case '[':
		var list []json.RawMessage
		if err := json.Unmarshal(b, &list); err != nil {
			return err
		}
		for _, item := range list {
			if err := collectMessageTexts(item, depth+1, out); err != nil {
				return err
			}
		}
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(b, &obj); err != nil {
			return err
		}
		// Leaf message records: emit only the message text, never sibling metadata.
		isLeaf := false
		for _, field := range [...]string{"message", "text", "description", "errorMessage"} {
			if trimmed := bytes.TrimSpace(obj[field]); len(trimmed) > 0 && trimmed[0] == '"' {
				isLeaf = true
				var s string
				if json.Unmarshal(trimmed, &s) == nil {
					if s = sanitizeCheckoutWarning(s); s != "" {
						*out = append(*out, s)
						return nil
					}
				}
			}
		}
		if isLeaf {
			return nil
		}
		if msgs := bytes.TrimSpace(obj["messages"]); len(msgs) > 0 && msgs[0] == '[' {
			return collectMessageTexts(msgs, depth+1, out)
		}
		// Recurse only into nested containers, skipping stray scalar metadata.
		for _, k := range slices.Sorted(maps.Keys(obj)) {
			if val := bytes.TrimSpace(obj[k]); len(val) > 0 && (val[0] == '[' || val[0] == '{') {
				if err := collectMessageTexts(val, depth+1, out); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// sanitizeCheckoutWarning strips HTML and Rakuten <Rat .../> tracking tags,
// collapses whitespace, drops empty/URL-only strings, and caps verbose shop
// policy walls so CLI JSON and --text warnings remain scannable.
func sanitizeCheckoutWarning(raw string) string {
	text := strings.TrimSpace(raw)
	if text == "" {
		return ""
	}
	if strings.ContainsAny(text, "<&") {
		text = stripHTML(text)
	}
	text = strings.Join(strings.Fields(text), " ")
	if text == "" || strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://") {
		return ""
	}
	if runes := []rune(text); len(runes) > maxWarningRunes {
		return strings.TrimSpace(string(runes[:maxWarningRunes-1])) + "…"
	}
	return text
}

// --- Mutation & Commit Wire Types ---

type shippingAddressSelection struct {
	Selected bool `json:"selected"`
	Quantity int  `json:"quantity"`
}

type shippingAddressSubmitRequest struct {
	SelectedShippingAddresses map[string]shippingAddressSelection `json:"selectedShippingAddresses"`
}

type shippingMethodSelection struct {
	MethodID  int `json:"methodId"`
	CarrierID int `json:"carrierId"`
}

type shippingMethodSubmitRequest struct {
	SelectedShippingMethods map[string]shippingMethodSelection `json:"selectedShippingMethods"`
}

type paymentMethodSelection struct {
	PaymentID     string `json:"paymentId"`
	CreditCardID  string `json:"creditCardId,omitempty"`
	InstallmentID string `json:"installmentId,omitempty"`
}

type paymentSubmitRequest struct {
	SelectedPaymentMethods map[string]paymentMethodSelection `json:"selectedPaymentMethods"`
}

type couponSelectRequest struct {
	CouponCode string `json:"couponCode"`
	ShopID     string `json:"shopId"`
	Selected   bool   `json:"selected"`
}

type orderCommitRequest struct {
	RegisterNewCreditCard bool `json:"registerNewCreditCard"`
}

type orderCommitResponse struct {
	RedirectURL   string          `json:"redirectUrl,omitempty"`
	NavigatePath  string          `json:"navigatePath,omitempty"`
	OrderInfoList []orderInfoItem `json:"orderInfoList,omitempty"`
}

type orderInfoItem struct {
	OrderNumber string `json:"orderNumber,omitempty"`
}
