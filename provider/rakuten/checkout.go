package rakuten

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/saucesteals/shop"
)

const (
	checkoutClientWidth  = 390
	checkoutClientHeight = 844

	paymentMethodIDCreditCard             = "1"
	paymentMethodIDCashOnDelivery         = "2"
	paymentMethodIDPayAfterDelivery       = "3"
	paymentMethodIDInvoicePayment         = "7"
	paymentMethodIDBankTransfer           = "9"
	paymentMethodIDRakutenBankDirectDebit = "10"
	paymentMethodIDRakutenEdy             = "11"
	paymentMethodIDApplePay               = "12"
	paymentMethodIDSevenEleven            = "13"
	paymentMethodIDLawsonJapanPostATM     = "14"
	paymentMethodIDPayPal                 = "17"
	paymentMethodIDPayEasy                = "19"
)

// jpPrefectures maps official JIS X 0401 prefecture codes ("01".."47") to
// English prefecture names.
var jpPrefectures = map[string]string{
	"01": "Hokkaido",
	"02": "Aomori",
	"03": "Iwate",
	"04": "Miyagi",
	"05": "Akita",
	"06": "Yamagata",
	"07": "Fukushima",
	"08": "Ibaraki",
	"09": "Tochigi",
	"10": "Gunma",
	"11": "Saitama",
	"12": "Chiba",
	"13": "Tokyo",
	"14": "Kanagawa",
	"15": "Niigata",
	"16": "Toyama",
	"17": "Ishikawa",
	"18": "Fukui",
	"19": "Yamanashi",
	"20": "Nagano",
	"21": "Gifu",
	"22": "Shizuoka",
	"23": "Aichi",
	"24": "Mie",
	"25": "Shiga",
	"26": "Kyoto",
	"27": "Osaka",
	"28": "Hyogo",
	"29": "Nara",
	"30": "Wakayama",
	"31": "Tottori",
	"32": "Shimane",
	"33": "Okayama",
	"34": "Hiroshima",
	"35": "Yamaguchi",
	"36": "Tokushima",
	"37": "Kagawa",
	"38": "Ehime",
	"39": "Kochi",
	"40": "Fukuoka",
	"41": "Saga",
	"42": "Nagasaki",
	"43": "Kumamoto",
	"44": "Oita",
	"45": "Miyazaki",
	"46": "Kagoshima",
	"47": "Okinawa",
}

func prefectureName(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" {
		return ""
	}
	norm := id
	if len(norm) == 1 && norm[0] >= '1' && norm[0] <= '9' {
		norm = "0" + norm
	}
	if name, ok := jpPrefectures[norm]; ok {
		return name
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

type cartSubmitResponse struct {
	RedirectURL  string `json:"redirectUrl,omitempty"`
	NavigatePath string `json:"navigatePath,omitempty"`
	step1StatePayload
}

type step1MutationResponse struct {
	RedirectURL  string `json:"redirectUrl,omitempty"`
	NavigatePath string `json:"navigatePath,omitempty"`
	step1StatePayload
}

type step1StatePayload struct {
	ClientTabID          string                             `json:"clientTabId,omitempty"`
	CheckoutUser         *cartCheckoutUser                  `json:"checkoutUser,omitempty"`
	UIControl            *step1UIControl                    `json:"uiControl,omitempty"`
	RequiredUserToDecide step1Decisions                     `json:"requiredUserToDecide,omitempty"`
	ShopDisplayOrder     *step1ShopDisplayOrder             `json:"shopDisplayOrder,omitempty"`
	Shops                map[string]cartShop                `json:"shops,omitempty"`
	ShopItems            map[string]cartShopItems           `json:"shopItems,omitempty"`
	ShopItemSubtotals    map[string]step1ShopItemSubtotal   `json:"shopItemSubtotals,omitempty"`
	ShopShippingMethods  map[string]step1ShopShippingMethod `json:"shopShippingMethods,omitempty"`
	ShippingInfo         *step1ShippingInfo                 `json:"shippingInfo,omitempty"`
	PaymentInfo          *step1PaymentInfo                  `json:"paymentInfo,omitempty"`
	ShopCoupons          map[string][]step1Coupon           `json:"shopCoupons,omitempty"`
	PointsUsage          *step1PointsUsage                  `json:"pointsUsage,omitempty"`
	CheckoutMessages     step1Messages                      `json:"checkoutMessages,omitempty"`
}

func (p *step1StatePayload) hasInlineStep1State() bool {
	if p == nil {
		return false
	}
	return p.ShippingInfo != nil ||
		p.PaymentInfo != nil ||
		len(p.ShopItemSubtotals) > 0 ||
		len(p.ShopShippingMethods) > 0
}

type step1UIControl struct {
	ClientTabID          string            `json:"clientTabId,omitempty"`
	ActionLog            *cartUIControlLog `json:"actionLog,omitempty"`
	RequiredUserToDecide step1Decisions    `json:"requiredUserToDecide,omitempty"`
}

// step1Decisions unmarshals requiredUserToDecide whether the server sends a
// string slice, a map of booleans/objects, or a single string.
type step1Decisions []string

func (d *step1Decisions) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*d = nil
		return nil
	}

	switch b[0] {
	case '[':
		var arr []flexString
		if err := json.Unmarshal(b, &arr); err == nil {
			out := make([]string, 0, len(arr))
			for _, v := range arr {
				if s := strings.TrimSpace(string(v)); s != "" {
					out = append(out, s)
				}
			}
			*d = out
			return nil
		}
		var rawArr []any
		if err := json.Unmarshal(b, &rawArr); err != nil {
			return err
		}
		var out []string
		for _, item := range rawArr {
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, s)
			}
		}
		*d = out
		return nil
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
				if strings.TrimSpace(tv) != "" {
					keys = append(keys, strings.TrimSpace(tv))
				}
			case nil:
			default:
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		*d = keys
		return nil
	case '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		if s = strings.TrimSpace(s); s != "" {
			*d = []string{s}
		}
		return nil
	default:
		return nil
	}
}

type step1ShopDisplayOrder struct {
	Cart     []flexString `json:"cart,omitempty"`
	Order    []flexString `json:"order,omitempty"`
	Checkout []flexString `json:"checkout,omitempty"`
}

func (o *step1ShopDisplayOrder) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		return nil
	}
	if b[0] == '[' {
		var arr []flexString
		if err := json.Unmarshal(b, &arr); err != nil {
			return err
		}
		o.Order = arr
		return nil
	}
	type alias step1ShopDisplayOrder
	var a alias
	if err := json.Unmarshal(b, &a); err != nil {
		return err
	}
	*o = step1ShopDisplayOrder(a)
	return nil
}

type step1ShopItemSubtotal struct {
	ItemCount       flexInt    `json:"itemCount,omitempty"`
	ItemTotalCount  flexInt    `json:"itemTotalCount,omitempty"`
	ItemTotalPrice  flexInt64  `json:"itemTotalPrice,omitempty"`
	PaymentAmount   flexInt64  `json:"paymentAmount,omitempty"`
	ShippingFee     flexInt64  `json:"shippingFee,omitempty"`
	ShippingFeeType flexString `json:"shippingFeeType,omitempty"`
	PointValue      flexInt64  `json:"pointValue,omitempty"`
	CouponDiscount  flexInt64  `json:"couponDiscount,omitempty"`
	PointDiscount   flexInt64  `json:"pointDiscount,omitempty"`
	Tax             flexInt64  `json:"tax,omitempty"`
}

type step1ShopShippingMethod struct {
	ShippingMethodDetails  []step1ShippingMethodDetail  `json:"shippingMethodDetails,omitempty"`
	SelectedShippingMethod *step1SelectedShippingMethod `json:"selectedShippingMethod,omitempty"`
}

type step1ShippingMethodDetail struct {
	MethodID          flexInt    `json:"methodId,omitempty"`
	CarrierID         flexInt    `json:"carrierId,omitempty"`
	MethodDisplayName string     `json:"methodDisplayName,omitempty"`
	Fee               flexInt64  `json:"fee,omitempty"`
	FeeType           flexString `json:"feeType,omitempty"`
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
	CategoryID   flexString   `json:"categoryId,omitempty"`
	CategoryName string       `json:"categoryName,omitempty"`
	PaymentIDs   []flexString `json:"paymentIds,omitempty"`
}

type step1SelectedPaymentMethod struct {
	PaymentID     flexString `json:"paymentId,omitempty"`
	CreditCardID  flexString `json:"creditCardId,omitempty"`
	InstallmentID flexString `json:"installmentId,omitempty"`
}

type step1PaymentMethodDef struct {
	PaymentID   flexString `json:"paymentId,omitempty"`
	PaymentName string     `json:"paymentName,omitempty"`
}

type step1UserCreditCards struct {
	CreditCardsDisplayOrder []flexString               `json:"creditCardsDisplayOrder,omitempty"`
	CreditCards             map[string]step1CreditCard `json:"creditCards,omitempty"`
}

type step1CreditCard struct {
	BrandID    flexInt    `json:"brandId,omitempty"`
	BrandName  string     `json:"brandName,omitempty"`
	OwnerName  string     `json:"ownerName,omitempty"`
	Last4Digit flexString `json:"last4digit,omitempty"`
	Expiry     string     `json:"expiry,omitempty"`
	Expired    bool       `json:"expired,omitempty"`
}

type step1Coupon struct {
	CouponCode    string     `json:"couponCode,omitempty"`
	CouponName    string     `json:"couponName,omitempty"`
	Description   string     `json:"description,omitempty"`
	Conditions    string     `json:"conditions,omitempty"`
	DiscountPrice flexInt64  `json:"discountPrice,omitempty"`
	CountStatus   flexString `json:"countStatus,omitempty"`
	Selected      bool       `json:"selected,omitempty"`
	Usable        bool       `json:"usable,omitempty"`
	Alerts        []string   `json:"alerts,omitempty"`
}

type step1PointsUsage struct {
	AvailablePoints  flexInt64 `json:"availablePoints,omitempty"`
	HoldingPoint     flexInt64 `json:"holdingPoint,omitempty"`
	RemainingPoints  flexInt64 `json:"remainingPoints,omitempty"`
	UsePoints        flexInt64 `json:"usePoints,omitempty"`
	UsePointsAndCash flexInt64 `json:"usePointsAndCash,omitempty"`
	UseAmountType    string    `json:"useAmountType,omitempty"`
	Amount           flexInt64 `json:"amount,omitempty"`
}

// step1Messages extracts warning strings from checkoutMessages whether shaped
// as []string, []{message|text|description}, flat objects, or Rakuten's nested
// {priorityHeaderMessages, itemMessagesForChangeDetection, featureMessages} tree.
type step1Messages []string

const maxMessageDepth = 16

func (m *step1Messages) UnmarshalJSON(data []byte) error {
	b := bytes.TrimSpace(data)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*m = nil
		return nil
	}

	out := make([]string, 0)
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
		if s = strings.TrimSpace(s); s != "" {
			*out = append(*out, s)
		}
		return nil
	case '[':
		var rawList []json.RawMessage
		if err := json.Unmarshal(b, &rawList); err != nil {
			return err
		}
		for _, item := range rawList {
			if err := collectMessageTexts(item, depth+1, out); err != nil {
				return err
			}
		}
		return nil
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(b, &obj); err != nil {
			return err
		}
		// If this object carries a leaf string message field (message/text/
		// description/errorMessage), treat it as a message record so sibling
		// metadata fields (code/type/severity) are not emitted as warnings.
		isLeafMsg := false
		for _, field := range []string{"message", "text", "description", "errorMessage"} {
			rawVal, ok := obj[field]
			if !ok {
				continue
			}
			trimmed := bytes.TrimSpace(rawVal)
			if len(trimmed) > 0 && trimmed[0] == '"' {
				isLeafMsg = true
				var s string
				if json.Unmarshal(trimmed, &s) == nil {
					if s = strings.TrimSpace(s); s != "" {
						*out = append(*out, s)
						return nil
					}
				}
			}
		}
		if isLeafMsg {
			return nil
		}

		keys := make([]string, 0, len(obj))
		for k := range obj {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if err := collectMessageTexts(obj[k], depth+1, out); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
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
	ShopID      flexString `json:"shopId,omitempty"`
	ShopName    string     `json:"shopName,omitempty"`
	ShopURL     string     `json:"shopUrl,omitempty"`
	ShopLogoURL string     `json:"shopLogoUrl,omitempty"`
	OrderNumber string     `json:"orderNumber,omitempty"`
}

// --- Checkout Session Initiation ---

type checkoutSession struct {
	cs            *cartSession
	cartContents  *shop.CartContents
	shopIDs       []string
	primaryShopID string
	step1         *step1StatePayload
}

func (s *Store) initiateCheckoutSession(ctx context.Context) (*checkoutSession, error) {
	cs, cartState, err := s.bootstrapCartSession(ctx)
	if err != nil {
		return nil, err
	}

	lines := orderedActiveLines(cartState)
	if len(lines) == 0 {
		return nil, shop.Errorf(shop.ErrCartEmpty, "cart is empty")
	}

	selectedShops := activeShopIDs(lines)
	if len(selectedShops) == 0 {
		return nil, shop.Errorf(shop.ErrCartEmpty, "cart is empty")
	}

	primaryShopID := selectedShops[0]
	primaryShopName := strings.TrimSpace(cartState.Shops[primaryShopID].ShopName)
	orderMode := "single"
	if len(selectedShops) > 1 {
		orderMode = "multiple"
	}

	reqBody := cartSubmitRequest{
		SelectedShops:  selectedShops,
		ShopName:       primaryShopName,
		OrderMode:      orderMode,
		CanUseApplePay: false,
		ClientWidth:    checkoutClientWidth,
		ClientHeight:   checkoutClientHeight,
	}

	var submitResp cartSubmitResponse
	if err := cs.doUIAPI(ctx, http.MethodPost, "/cart/submit", reqBody, true, &submitResp); err != nil {
		return nil, err
	}

	var step1 step1StatePayload
	redirectURL := strings.TrimSpace(submitResp.RedirectURL)
	navPath := strings.TrimSpace(submitResp.NavigatePath)

	switch {
	case redirectURL != "":
		nextURL, err := s.resolveCheckoutNavigationURL(cs, redirectURL)
		if err != nil {
			return nil, err
		}
		if _, err := cs.loadPageState(ctx, nextURL, &step1); err != nil {
			return nil, err
		}
	case navPath != "":
		nextURL, err := s.resolveCheckoutNavigationURL(cs, navPath)
		if err != nil {
			return nil, err
		}
		if _, err := cs.loadPageState(ctx, nextURL, &step1); err != nil {
			return nil, err
		}
	case submitResp.hasInlineStep1State():
		step1 = submitResp.step1StatePayload
	default:
		return nil, shop.Errorf(shop.ErrStoreError, "rakuten checkout submit returned neither navigation target nor checkout state")
	}

	if step1.CheckoutUser != nil && !step1.CheckoutUser.IsLoggedIn {
		return nil, shop.Errorf(shop.ErrAuthExpired, "rakuten checkout session not authenticated; run 'shop login --store %s' again", s.handle)
	}

	return &checkoutSession{
		cs:            cs,
		cartContents:  mapCartState(cartState),
		shopIDs:       selectedShops,
		primaryShopID: primaryShopID,
		step1:         &step1,
	}, nil
}

func (s *Store) resolveCheckoutNavigationURL(cs *cartSession, rawTarget string) (string, error) {
	rawTarget = strings.TrimSpace(rawTarget)
	if rawTarget == "" {
		return "", shop.Errorf(shop.ErrStoreError, "empty rakuten checkout navigation target")
	}
	cartOrigin, err := url.Parse(s.endpoints.cartBaseURL)
	if err != nil {
		return "", shop.Errorf(shop.ErrInternal, "parse cart base URL: %v", err)
	}

	targetURL, err := cartOrigin.Parse(rawTarget)
	if err != nil {
		return "", shop.Errorf(shop.ErrStoreError, "invalid rakuten checkout navigation URL: %s", sanitizeCallbackError(err))
	}
	if (targetURL.Scheme != "http" && targetURL.Scheme != "https") || targetURL.Host == "" {
		return "", shop.Errorf(shop.ErrStoreError, "unsupported rakuten checkout navigation scheme %q", targetURL.Scheme)
	}

	if isRakutenAuthRedirect(targetURL, s.endpoints.authBaseURL, cartOrigin) {
		return "", shop.Errorf(
			shop.ErrAuthExpired,
			"rakuten checkout step-up authentication required; open checkoutAuthUrl and run 'shop login --store %s checkout_callback=<redirect-url>'",
			s.handle,
		).WithDetails(map[string]any{
			"checkoutAuthUrl": targetURL.String(),
		})
	}

	if !cs.isAllowedRedirect(cartOrigin, targetURL) {
		return "", shop.Errorf(shop.ErrStoreError, "rakuten checkout redirect to untrusted host %q", targetURL.Host)
	}

	return targetURL.String(), nil
}

// --- Public Store Methods ---

// Addresses returns saved shipping addresses from the authenticated Rakuten
// Step 1 checkout session.
func (s *Store) Addresses(ctx context.Context) ([]shop.Address, error) {
	sess, err := s.initiateCheckoutSession(ctx)
	if err != nil {
		return nil, err
	}

	return mapStep1Addresses(sess.step1.ShippingInfo), nil
}

// PaymentMethods returns saved credit cards and available non-card shop payment
// methods from the authenticated Rakuten Step 1 checkout session.
func (s *Store) PaymentMethods(ctx context.Context) ([]shop.PaymentMethod, error) {
	sess, err := s.initiateCheckoutSession(ctx)
	if err != nil {
		return nil, err
	}

	return mapStep1PaymentMethods(sess.step1.PaymentInfo, sess.primaryShopID), nil
}

// Checkout initiates a Rakuten Step 1 checkout preview, applies any requested
// address, shipping method, payment method, and coupon selections, persists
// checkout state for PlaceOrder, and returns the preview result.
func (s *Store) Checkout(ctx context.Context, opts *shop.CheckoutOpts) (*shop.CheckoutResult, error) {
	sess, err := s.initiateCheckoutSession(ctx)
	if err != nil {
		return nil, err
	}

	if opts != nil {
		if err := s.applyCheckoutOpts(ctx, sess, opts); err != nil {
			return nil, err
		}
	}

	cartHash := computeCartHash(sess.cartContents.Items)
	checkoutID := generateCheckoutID(cartHash, s.now())

	cr := mapStep1CheckoutResult(checkoutID, sess)

	var accountID string
	if auth, loadErr := s.loadAuth(); loadErr == nil && auth != nil {
		accountID = strings.TrimSpace(auth.IDTokenSub)
	}

	state := &checkoutState{
		CheckoutID:      checkoutID,
		AccountID:       accountID,
		CartHash:        cartHash,
		ShopIDs:         sess.shopIDs,
		PrimaryShopID:   sess.primaryShopID,
		CSRFToken:       sess.cs.csrfToken,
		TabID:           sess.cs.tabID,
		LastPageURL:     sess.cs.lastPageURL,
		Cookies:         sess.cs.exportCookies(),
		Items:           cr.Items,
		Total:           cr.Total,
		ShippingAddress: cr.ShippingAddress,
		PaymentMethod:   cr.PaymentMethod,
		CreatedAt:       s.now().UTC().Format(time.RFC3339),
	}
	if err := s.saveCheckout(state); err != nil {
		return nil, err
	}

	return cr, nil
}

// PlaceOrder commits a previously previewed Rakuten checkout via
// POST /order/commit after verifying the live cart still matches the saved
// checkout preview hash.
func (s *Store) PlaceOrder(ctx context.Context, checkoutID string) (*shop.Order, error) {
	checkoutID = strings.TrimSpace(checkoutID)
	if checkoutID == "" {
		return nil, shop.Errorf(shop.ErrInvalidInput, "checkoutID is required")
	}

	s.placeOrderMu.Lock()
	defer s.placeOrderMu.Unlock()

	saved, err := s.loadCheckout(checkoutID)
	if err != nil {
		return nil, err
	}

	currentAuth, err := s.loadAuth()
	if err != nil {
		return nil, err
	}
	if currentAuth == nil || !currentAuth.isAuthenticated() {
		return nil, shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", s.handle)
	}
	savedAccountID := strings.TrimSpace(saved.AccountID)
	currentAccountID := strings.TrimSpace(currentAuth.IDTokenSub)
	if (savedAccountID != "" || currentAccountID != "") && savedAccountID != currentAccountID {
		return nil, shop.Errorf(shop.ErrAuthExpired, "checkout session belongs to a different Rakuten account; run 'shop checkout' again")
	}

	// Cart-change guard: re-verify live cart before committing the order.
	cart, err := s.Cart().View(ctx)
	if err != nil {
		return nil, err
	}
	if cart == nil || len(cart.Items) == 0 {
		return nil, shop.Errorf(shop.ErrCartEmpty, "cart is empty")
	}
	if computeCartHash(cart.Items) != saved.CartHash {
		return nil, shop.Errorf(shop.ErrCartChanged, "cart changed since checkout preview; run 'shop checkout' again")
	}

	rz, ra, rb, err := s.ensureCookies(ctx, false)
	if err != nil {
		return nil, err
	}

	cs := s.restoreCartSession(saved)
	cs.overlayFreshRIAMCookies(rz, ra, rb)

	var commitResp orderCommitResponse
	if err := cs.doUIAPI(ctx, http.MethodPost, "/order/commit", orderCommitRequest{RegisterNewCreditCard: false}, false, &commitResp); err != nil {
		return nil, err
	}

	redirectURL := strings.TrimSpace(commitResp.RedirectURL)
	navPath := strings.TrimSpace(commitResp.NavigatePath)

	if redirectURL != "" && !s.isCompleteRedirect(redirectURL) {
		cartOrigin, _ := url.Parse(s.endpoints.cartBaseURL)
		var parsedRedirect *url.URL
		if cartOrigin != nil {
			parsedRedirect, _ = cartOrigin.Parse(redirectURL)
		} else {
			parsedRedirect, _ = url.Parse(redirectURL)
		}

		if parsedRedirect != nil && isRakutenAuthRedirect(parsedRedirect, s.endpoints.authBaseURL, cartOrigin) {
			return nil, shop.Errorf(
				shop.ErrAuthExpired,
				"rakuten order commit requires re-authentication; open checkoutAuthUrl and run 'shop login --store %s checkout_callback=<redirect-url>'",
				s.handle,
			).WithDetails(map[string]any{
				"checkoutAuthUrl": redirectURL,
			})
		}

		if s.isCheckoutErrorRedirect(parsedRedirect) {
			return nil, shop.Errorf(
				shop.ErrStoreError,
				"rakuten order commit redirected to checkout error page",
			).WithDetails(map[string]any{
				"redirectUrl": redirectURL,
			})
		}

		// Preserve checkout state (including any rotated CSRF token and cookies)
		// so the caller can complete 3DS2 verification.
		saved.CSRFToken = cs.csrfToken
		saved.Cookies = cs.exportCookies()
		_ = s.saveCheckout(saved)

		return nil, shop.Errorf(
			shop.ErrStoreError,
			"rakuten order requires 3DS/external verification; open redirectUrl to complete",
		).WithDetails(map[string]any{
			"redirectUrl": redirectURL,
			"requires3DS": true,
		})
	}

	orderNumbers := make([]string, 0, len(commitResp.OrderInfoList))
	for _, oi := range commitResp.OrderInfoList {
		if num := strings.TrimSpace(oi.OrderNumber); num != "" {
			orderNumbers = append(orderNumbers, num)
		}
	}

	isComplete := isCompletePath(navPath) || (redirectURL != "" && s.isCompleteRedirect(redirectURL))
	if len(orderNumbers) == 0 && !isComplete {
		return nil, shop.Errorf(shop.ErrStoreError, "rakuten order commit did not return order confirmation")
	}

	orderID := checkoutID
	if len(orderNumbers) > 0 {
		orderID = orderNumbers[0]
	}

	_ = s.deleteCheckout(checkoutID)

	order := &shop.Order{
		OrderID:         orderID,
		Status:          "placed",
		PlacedAt:        s.now().UTC().Format(time.RFC3339),
		Items:           saved.Items,
		Total:           saved.Total,
		ShippingAddress: saved.ShippingAddress,
		PaymentMethod:   saved.PaymentMethod,
	}
	if len(orderNumbers) > 1 {
		order.Attributes = map[string]any{
			"orderNumbers": orderNumbers,
		}
	}

	_ = s.saveOrder(order, checkoutID, orderNumbers)

	return order, nil
}

func (s *Store) isCompleteRedirect(rawURL string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		return false
	}
	if !isCompletePath(u.Path) {
		return false
	}
	if u.Host == "" {
		return true
	}
	cartOrigin, _ := url.Parse(s.endpoints.cartBaseURL)
	return isAllowedCartRedirect(cartOrigin, u, s.allowedCheckoutBases()...)
}

func (s *Store) isCheckoutErrorRedirect(u *url.URL) bool {
	if u == nil {
		return false
	}
	cartOrigin, _ := url.Parse(s.endpoints.cartBaseURL)
	if !isAllowedCartRedirect(cartOrigin, u, s.allowedCheckoutBases()...) {
		return false
	}
	p := strings.ToLower(strings.TrimSpace(u.Path))
	p = strings.TrimRight(p, "/")
	return p == "/error" || strings.HasPrefix(p, "/error/")
}

func isCompletePath(p string) bool {
	p = strings.ToLower(strings.TrimSpace(p))
	if q := strings.IndexByte(p, '?'); q >= 0 {
		p = p[:q]
	}
	if f := strings.IndexByte(p, '#'); f >= 0 {
		p = p[:f]
	}
	p = strings.TrimRight(p, "/")
	return p == "/complete"
}

// --- Checkout Option Mutations ---

func (s *Store) applyCheckoutOpts(ctx context.Context, sess *checkoutSession, opts *shop.CheckoutOpts) error {
	// Follow Rakuten's Step 2 -> 3 -> 4 wizard order:
	// Address -> Payment -> ShippingMethod -> Coupon.
	if addrID := strings.TrimSpace(opts.AddressID); addrID != "" {
		if err := s.applyAddressOpt(ctx, sess, addrID); err != nil {
			return err
		}
	}

	if pmID := strings.TrimSpace(opts.PaymentMethodID); pmID != "" {
		if err := s.applyPaymentOpt(ctx, sess, pmID); err != nil {
			return err
		}
	}

	if shipOpt := strings.TrimSpace(opts.ShippingOption); shipOpt != "" {
		if err := s.applyShippingOpt(ctx, sess, shipOpt); err != nil {
			return err
		}
	}

	if coupon := strings.TrimSpace(opts.CouponCode); coupon != "" {
		if err := s.applyCouponOpt(ctx, sess, coupon); err != nil {
			return err
		}
	}

	return nil
}

func (s *Store) applyAddressOpt(ctx context.Context, sess *checkoutSession, addrID string) error {
	if sess.step1.ShippingInfo != nil && len(sess.step1.ShippingInfo.ShippingAddresses) > 0 {
		if _, exists := sess.step1.ShippingInfo.ShippingAddresses[addrID]; !exists {
			return shop.Errorf(shop.ErrNotFound, "shipping address %q not found", addrID)
		}
	}

	reqBody := shippingAddressSubmitRequest{
		SelectedShippingAddresses: map[string]shippingAddressSelection{
			addrID: {Selected: true, Quantity: 1},
		},
	}

	var resp step1MutationResponse
	if err := sess.cs.doUIAPI(ctx, http.MethodPut, "/shipping-address/submit", reqBody, false, &resp); err != nil {
		return err
	}

	navState, err := s.applyMutationResponse(ctx, sess, &resp)
	if err != nil {
		return err
	}

	hadShippingUpdate := (resp.ShippingInfo != nil && len(resp.ShippingInfo.ShippingAddresses) > 0) ||
		(navState != nil && navState.ShippingInfo != nil && len(navState.ShippingInfo.ShippingAddresses) > 0)

	// If server did not echo shippingInfo back, reflect selection locally.
	if !hadShippingUpdate && sess.step1.ShippingInfo != nil {
		for id, addr := range sess.step1.ShippingInfo.ShippingAddresses {
			addr.Selected = (id == addrID)
			sess.step1.ShippingInfo.ShippingAddresses[id] = addr
		}
	}

	return nil
}

func (s *Store) applyShippingOpt(ctx context.Context, sess *checkoutSession, rawOpt string) error {
	methodID, carrierID, err := resolveShippingOption(sess.step1.ShopShippingMethods[sess.primaryShopID], rawOpt)
	if err != nil {
		return err
	}

	reqBody := shippingMethodSubmitRequest{
		SelectedShippingMethods: map[string]shippingMethodSelection{
			sess.primaryShopID: {
				MethodID:  methodID,
				CarrierID: carrierID,
			},
		},
	}

	var resp step1MutationResponse
	if err := sess.cs.doUIAPI(ctx, http.MethodPost, "/shipping-method/submit", reqBody, false, &resp); err != nil {
		return err
	}

	navState, err := s.applyMutationResponse(ctx, sess, &resp)
	if err != nil {
		return err
	}

	hasSelectedShipping := func(st *step1StatePayload) bool {
		if st == nil {
			return false
		}
		sm, ok := st.ShopShippingMethods[sess.primaryShopID]
		return ok && sm.SelectedShippingMethod != nil
	}
	hadShippingMethodUpdate := hasSelectedShipping(&resp.step1StatePayload) || hasSelectedShipping(navState)

	if !hadShippingMethodUpdate {
		if sess.step1.ShopShippingMethods == nil {
			sess.step1.ShopShippingMethods = make(map[string]step1ShopShippingMethod)
		}
		sm := sess.step1.ShopShippingMethods[sess.primaryShopID]
		sm.SelectedShippingMethod = &step1SelectedShippingMethod{
			MethodID:  flexInt(methodID),
			CarrierID: flexInt(carrierID),
		}
		sess.step1.ShopShippingMethods[sess.primaryShopID] = sm
	}

	return nil
}

func resolveShippingOption(sm step1ShopShippingMethod, rawOpt string) (methodID, carrierID int, err error) {
	if mStr, cStr, hasColon := strings.Cut(rawOpt, ":"); hasColon {
		m, mErr := strconv.Atoi(strings.TrimSpace(mStr))
		c, cErr := strconv.Atoi(strings.TrimSpace(cStr))
		if mErr != nil || cErr != nil || m <= 0 || c < 0 {
			return 0, 0, shop.Errorf(shop.ErrInvalidInput, "invalid shipping option %q: expected <methodId>:<carrierId> or <methodId>", rawOpt)
		}
		if len(sm.ShippingMethodDetails) > 0 {
			for _, d := range sm.ShippingMethodDetails {
				if int(d.MethodID) == m && int(d.CarrierID) == c {
					return m, c, nil
				}
			}
			return 0, 0, shop.Errorf(shop.ErrNotFound, "shipping option %q not found", rawOpt)
		}
		return m, c, nil
	}

	m, mErr := strconv.Atoi(strings.TrimSpace(rawOpt))
	if mErr != nil || m <= 0 {
		return 0, 0, shop.Errorf(shop.ErrInvalidInput, "invalid shipping option %q: expected <methodId>:<carrierId> or <methodId>", rawOpt)
	}
	if len(sm.ShippingMethodDetails) > 0 {
		for _, d := range sm.ShippingMethodDetails {
			if int(d.MethodID) == m {
				return int(d.MethodID), int(d.CarrierID), nil
			}
		}
		return 0, 0, shop.Errorf(shop.ErrNotFound, "shipping option %q not found", rawOpt)
	}

	return m, 0, nil
}

func (s *Store) applyPaymentOpt(ctx context.Context, sess *checkoutSession, rawID string) error {
	shopIDs := sess.shopIDs
	if len(shopIDs) == 0 && sess.primaryShopID != "" {
		shopIDs = []string{sess.primaryShopID}
	}

	selected := make(map[string]paymentMethodSelection, len(shopIDs))
	for _, sid := range shopIDs {
		sel, err := resolvePaymentSelection(sess.step1.PaymentInfo, sid, rawID)
		if err != nil {
			return err
		}
		selected[sid] = sel
	}

	reqBody := paymentSubmitRequest{
		SelectedPaymentMethods: selected,
	}

	var resp step1MutationResponse
	if err := sess.cs.doUIAPI(ctx, http.MethodPut, "/payment/submit", reqBody, false, &resp); err != nil {
		return err
	}

	navState, err := s.applyMutationResponse(ctx, sess, &resp)
	if err != nil {
		return err
	}

	hasSelectedPayments := func(st *step1StatePayload) bool {
		if st == nil || st.PaymentInfo == nil || len(shopIDs) == 0 {
			return false
		}
		for _, sid := range shopIDs {
			sp, ok := st.PaymentInfo.ShopPayments[sid]
			if !ok || sp.SelectedPaymentMethod == nil {
				return false
			}
		}
		return true
	}
	hadPaymentUpdate := hasSelectedPayments(&resp.step1StatePayload) || hasSelectedPayments(navState)

	if !hadPaymentUpdate {
		if sess.step1.PaymentInfo == nil {
			sess.step1.PaymentInfo = &step1PaymentInfo{}
		}
		if sess.step1.PaymentInfo.ShopPayments == nil {
			sess.step1.PaymentInfo.ShopPayments = make(map[string]step1ShopPayment, len(selected))
		}
		for sid, sel := range selected {
			sp := sess.step1.PaymentInfo.ShopPayments[sid]
			sp.SelectedPaymentMethod = &step1SelectedPaymentMethod{
				PaymentID:     flexString(sel.PaymentID),
				CreditCardID:  flexString(sel.CreditCardID),
				InstallmentID: flexString(sel.InstallmentID),
			}
			sess.step1.PaymentInfo.ShopPayments[sid] = sp
		}
	}

	return nil
}

func resolvePaymentSelection(info *step1PaymentInfo, shopID, rawID string) (paymentMethodSelection, error) {
	var (
		cards    map[string]step1CreditCard
		payments map[string]step1PaymentMethodDef
	)
	if info != nil {
		if info.UserCreditCards != nil {
			cards = info.UserCreditCards.CreditCards
		}
		if sp, ok := info.ShopPayments[shopID]; ok {
			payments = sp.Payments
		}
	}

	if strings.HasPrefix(rawID, "card:") {
		cardID := strings.TrimSpace(strings.TrimPrefix(rawID, "card:"))
		if cardID == "" {
			return paymentMethodSelection{}, shop.Errorf(shop.ErrInvalidInput, "payment method %q missing card ID", rawID)
		}
		if len(cards) > 0 {
			card, ok := cards[cardID]
			if !ok {
				return paymentMethodSelection{}, shop.Errorf(shop.ErrNotFound, "credit card %q not found", rawID)
			}
			if card.Expired {
				return paymentMethodSelection{}, shop.Errorf(shop.ErrInvalidInput, "credit card %q is expired", rawID)
			}
		}
		if len(payments) > 0 {
			if _, ok := payments[paymentMethodIDCreditCard]; !ok {
				return paymentMethodSelection{}, shop.Errorf(shop.ErrNotFound, "credit card payment not supported for shop %s", shopID)
			}
		}
		return paymentMethodSelection{
			PaymentID:     paymentMethodIDCreditCard,
			CreditCardID:  cardID,
			InstallmentID: "1",
		}, nil
	}

	if strings.HasPrefix(rawID, "method:") {
		payID := strings.TrimSpace(strings.TrimPrefix(rawID, "method:"))
		if payID == "" {
			return paymentMethodSelection{}, shop.Errorf(shop.ErrInvalidInput, "payment method %q missing method ID", rawID)
		}
		if len(payments) > 0 {
			if _, ok := payments[payID]; !ok {
				return paymentMethodSelection{}, shop.Errorf(shop.ErrNotFound, "payment method %q not supported for shop %s", rawID, shopID)
			}
		}
		return paymentMethodSelection{
			PaymentID: payID,
		}, nil
	}

	// Raw ID without prefix: check saved credit cards first, then shop payment methods.
	if card, ok := cards[rawID]; ok {
		if card.Expired {
			return paymentMethodSelection{}, shop.Errorf(shop.ErrInvalidInput, "credit card %q is expired", rawID)
		}
		if len(payments) > 0 {
			if _, supported := payments[paymentMethodIDCreditCard]; !supported {
				return paymentMethodSelection{}, shop.Errorf(shop.ErrNotFound, "credit card payment not supported for shop %s", shopID)
			}
		}
		return paymentMethodSelection{
			PaymentID:     paymentMethodIDCreditCard,
			CreditCardID:  rawID,
			InstallmentID: "1",
		}, nil
	}
	if _, ok := payments[rawID]; ok {
		return paymentMethodSelection{
			PaymentID: rawID,
		}, nil
	}

	return paymentMethodSelection{}, shop.Errorf(shop.ErrNotFound, "payment method %q not found for shop %s", rawID, shopID)
}

func (s *Store) applyCouponOpt(ctx context.Context, sess *checkoutSession, couponCode string) error {
	shopID := sess.primaryShopID
	if sess.step1 != nil && len(sess.step1.ShopCoupons) > 0 {
		for _, sid := range sess.shopIDs {
			found := false
			for _, c := range sess.step1.ShopCoupons[sid] {
				if strings.TrimSpace(c.CouponCode) == couponCode {
					shopID = sid
					found = true
					break
				}
			}
			if found {
				break
			}
		}
	}

	reqBody := couponSelectRequest{
		CouponCode: couponCode,
		ShopID:     shopID,
		Selected:   true,
	}

	var resp step1MutationResponse
	if err := sess.cs.doUIAPI(ctx, http.MethodPost, "/coupon/select", reqBody, false, &resp); err != nil {
		return err
	}

	_, err := s.applyMutationResponse(ctx, sess, &resp)
	return err
}

func (s *Store) applyMutationResponse(ctx context.Context, sess *checkoutSession, resp *step1MutationResponse) (*step1StatePayload, error) {
	if resp == nil {
		return nil, nil
	}

	mergeStep1State(sess.step1, &resp.step1StatePayload)

	target := strings.TrimSpace(resp.RedirectURL)
	if target == "" {
		target = strings.TrimSpace(resp.NavigatePath)
	}
	if target == "" {
		return nil, nil
	}

	nextURL, err := s.resolveCheckoutNavigationURL(sess.cs, target)
	if err != nil {
		return nil, err
	}

	var navState step1StatePayload
	if _, err := sess.cs.loadPageState(ctx, nextURL, &navState); err != nil {
		return nil, err
	}
	if navState.CheckoutUser != nil && !navState.CheckoutUser.IsLoggedIn {
		return nil, shop.Errorf(shop.ErrAuthExpired, "rakuten checkout session not authenticated; run 'shop login --store %s' again", s.handle)
	}

	mergeStep1State(sess.step1, &navState)
	return &navState, nil
}

func mergeStep1State(dst, src *step1StatePayload) {
	if dst == nil || src == nil {
		return
	}

	if src.ClientTabID != "" {
		dst.ClientTabID = src.ClientTabID
	}
	if src.CheckoutUser != nil {
		dst.CheckoutUser = src.CheckoutUser
	}
	if src.UIControl != nil {
		if dst.UIControl == nil {
			cp := *src.UIControl
			dst.UIControl = &cp
		} else {
			if src.UIControl.ClientTabID != "" {
				dst.UIControl.ClientTabID = src.UIControl.ClientTabID
			}
			if src.UIControl.ActionLog != nil {
				dst.UIControl.ActionLog = src.UIControl.ActionLog
			}
			if src.UIControl.RequiredUserToDecide != nil {
				dst.UIControl.RequiredUserToDecide = src.UIControl.RequiredUserToDecide
			}
		}
	}
	if src.RequiredUserToDecide != nil {
		dst.RequiredUserToDecide = src.RequiredUserToDecide
	}
	if src.ShopDisplayOrder != nil {
		dst.ShopDisplayOrder = src.ShopDisplayOrder
	}
	if len(src.Shops) > 0 {
		if dst.Shops == nil {
			dst.Shops = make(map[string]cartShop, len(src.Shops))
		}
		for k, v := range src.Shops {
			dst.Shops[k] = v
		}
	}
	if len(src.ShopItems) > 0 {
		if dst.ShopItems == nil {
			dst.ShopItems = make(map[string]cartShopItems, len(src.ShopItems))
		}
		for k, v := range src.ShopItems {
			dst.ShopItems[k] = v
		}
	}
	if len(src.ShopItemSubtotals) > 0 {
		if dst.ShopItemSubtotals == nil {
			dst.ShopItemSubtotals = make(map[string]step1ShopItemSubtotal, len(src.ShopItemSubtotals))
		}
		for k, v := range src.ShopItemSubtotals {
			dst.ShopItemSubtotals[k] = v
		}
	}
	if len(src.ShopShippingMethods) > 0 {
		if dst.ShopShippingMethods == nil {
			dst.ShopShippingMethods = make(map[string]step1ShopShippingMethod, len(src.ShopShippingMethods))
		}
		for k, v := range src.ShopShippingMethods {
			if prev, hasPrev := dst.ShopShippingMethods[k]; hasPrev {
				if len(v.ShippingMethodDetails) == 0 && len(prev.ShippingMethodDetails) > 0 {
					v.ShippingMethodDetails = prev.ShippingMethodDetails
				}
				if v.SelectedShippingMethod == nil && prev.SelectedShippingMethod != nil {
					v.SelectedShippingMethod = prev.SelectedShippingMethod
				}
			}
			dst.ShopShippingMethods[k] = v
		}
	}
	if src.ShippingInfo != nil {
		if dst.ShippingInfo == nil {
			dst.ShippingInfo = src.ShippingInfo
		} else {
			if len(src.ShippingInfo.ShippingAddressesDisplayOrder) > 0 {
				dst.ShippingInfo.ShippingAddressesDisplayOrder = src.ShippingInfo.ShippingAddressesDisplayOrder
			}
			if len(src.ShippingInfo.ShippingAddresses) > 0 {
				dst.ShippingInfo.ShippingAddresses = src.ShippingInfo.ShippingAddresses
			}
		}
	}
	if src.PaymentInfo != nil {
		if dst.PaymentInfo == nil {
			dst.PaymentInfo = &step1PaymentInfo{}
		}
		if len(src.PaymentInfo.ShopPayments) > 0 {
			if dst.PaymentInfo.ShopPayments == nil {
				dst.PaymentInfo.ShopPayments = make(map[string]step1ShopPayment, len(src.PaymentInfo.ShopPayments))
			}
			for k, v := range src.PaymentInfo.ShopPayments {
				if prev, hasPrev := dst.PaymentInfo.ShopPayments[k]; hasPrev {
					if v.SelectedPaymentMethod == nil && prev.SelectedPaymentMethod != nil {
						v.SelectedPaymentMethod = prev.SelectedPaymentMethod
					}
					if len(v.Payments) == 0 && len(prev.Payments) > 0 {
						v.Payments = prev.Payments
					}
					if len(v.PaymentDisplayOrder) == 0 && len(prev.PaymentDisplayOrder) > 0 {
						v.PaymentDisplayOrder = prev.PaymentDisplayOrder
					}
					if len(v.PaymentCategories) == 0 && len(prev.PaymentCategories) > 0 {
						v.PaymentCategories = prev.PaymentCategories
					}
				}
				dst.PaymentInfo.ShopPayments[k] = v
			}
		}
		if src.PaymentInfo.UserCreditCards != nil {
			dst.PaymentInfo.UserCreditCards = src.PaymentInfo.UserCreditCards
		}
	}
	if len(src.ShopCoupons) > 0 {
		if dst.ShopCoupons == nil {
			dst.ShopCoupons = make(map[string][]step1Coupon, len(src.ShopCoupons))
		}
		for k, v := range src.ShopCoupons {
			dst.ShopCoupons[k] = v
		}
	}
	if src.PointsUsage != nil {
		dst.PointsUsage = src.PointsUsage
	}
	if src.CheckoutMessages != nil {
		dst.CheckoutMessages = src.CheckoutMessages
	}
}

// --- Mappers ---

func mapStep1Addresses(info *step1ShippingInfo) []shop.Address {
	if info == nil || len(info.ShippingAddresses) == 0 {
		return []shop.Address{}
	}

	seen := make(map[string]struct{}, len(info.ShippingAddresses))
	order := make([]string, 0, len(info.ShippingAddresses))
	for _, rawID := range info.ShippingAddressesDisplayOrder {
		id := strings.TrimSpace(string(rawID))
		if id == "" {
			continue
		}
		if _, exists := info.ShippingAddresses[id]; !exists {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		order = append(order, id)
	}

	extra := make([]string, 0)
	for id := range info.ShippingAddresses {
		if _, ok := seen[id]; !ok {
			extra = append(extra, id)
		}
	}
	sort.Strings(extra)
	order = append(order, extra...)

	out := make([]shop.Address, 0, len(order))
	for _, id := range order {
		out = append(out, mapStep1Address(id, info.ShippingAddresses[id]))
	}

	return out
}

func mapStep1Address(id string, a step1ShippingAddress) shop.Address {
	name := strings.TrimSpace(strings.TrimSpace(a.LastName) + " " + strings.TrimSpace(a.FirstName))
	state := prefectureName(string(a.PrefectureID))
	city := strings.TrimSpace(a.City)
	street := strings.TrimSpace(a.Street)
	building := strings.TrimSpace(a.Building)
	postal := strings.TrimSpace(a.PostalCode)
	country := strings.TrimSpace(a.CountryCode)
	if country == "" {
		country = "JP"
	}

	phoneParts := make([]string, 0, 3)
	for _, part := range []string{a.TelFirst, a.TelSecond, a.TelLast} {
		if p := strings.TrimSpace(part); p != "" {
			phoneParts = append(phoneParts, p)
		}
	}
	phone := strings.Join(phoneParts, "-")

	labelParts := make([]string, 0, 4)
	if postal != "" {
		labelParts = append(labelParts, postal)
	}
	if state != "" {
		labelParts = append(labelParts, state)
	}
	if city != "" {
		labelParts = append(labelParts, city)
	}
	if street != "" {
		labelParts = append(labelParts, street)
	}

	return shop.Address{
		ID:         id,
		Label:      strings.Join(labelParts, " "),
		Name:       name,
		Line1:      street,
		Line2:      building,
		City:       city,
		State:      state,
		PostalCode: postal,
		Country:    country,
		Phone:      phone,
		IsDefault:  a.DefaultAddress,
	}
}

func selectStep1ShippingAddress(info *step1ShippingInfo) *shop.Address {
	if info == nil || len(info.ShippingAddresses) == 0 {
		return nil
	}

	addrs := mapStep1Addresses(info)
	for _, a := range addrs {
		if raw, ok := info.ShippingAddresses[a.ID]; ok && raw.Selected {
			cp := a
			return &cp
		}
	}
	for _, a := range addrs {
		if a.IsDefault {
			cp := a
			return &cp
		}
	}
	if len(addrs) > 0 {
		cp := addrs[0]
		return &cp
	}

	return nil
}

func mapStep1PaymentMethods(info *step1PaymentInfo, primaryShopID string) []shop.PaymentMethod {
	if info == nil {
		return []shop.PaymentMethod{}
	}

	shopPay := lookupShopPayment(info, primaryShopID)
	var selectedPayID, selectedCardID string
	if shopPay != nil && shopPay.SelectedPaymentMethod != nil {
		selectedPayID = strings.TrimSpace(string(shopPay.SelectedPaymentMethod.PaymentID))
		selectedCardID = strings.TrimSpace(string(shopPay.SelectedPaymentMethod.CreditCardID))
	}

	methods := make([]shop.PaymentMethod, 0)

	// 1. Saved user credit cards.
	if info.UserCreditCards != nil && len(info.UserCreditCards.CreditCards) > 0 {
		seen := make(map[string]struct{}, len(info.UserCreditCards.CreditCards))
		order := make([]string, 0, len(info.UserCreditCards.CreditCards))
		for _, rawID := range info.UserCreditCards.CreditCardsDisplayOrder {
			id := strings.TrimSpace(string(rawID))
			if id == "" {
				continue
			}
			if _, exists := info.UserCreditCards.CreditCards[id]; !exists {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			order = append(order, id)
		}
		extra := make([]string, 0)
		for id := range info.UserCreditCards.CreditCards {
			if _, ok := seen[id]; !ok {
				extra = append(extra, id)
			}
		}
		sort.Strings(extra)
		order = append(order, extra...)

		for _, cardID := range order {
			card := info.UserCreditCards.CreditCards[cardID]
			isSelected := selectedPayID == paymentMethodIDCreditCard && selectedCardID == cardID
			methods = append(methods, mapStep1CreditCard(cardID, card, isSelected))
		}
	}

	// 2. Non-card shop payment methods.
	if shopPay != nil && len(shopPay.Payments) > 0 {
		displayOrder := shopPay.PaymentDisplayOrder
		if len(displayOrder) == 0 && len(shopPay.PaymentCategories) > 0 {
			for _, cat := range shopPay.PaymentCategories {
				displayOrder = append(displayOrder, cat.PaymentIDs...)
			}
		}
		seen := make(map[string]struct{}, len(shopPay.Payments))
		order := make([]string, 0, len(shopPay.Payments))
		for _, rawID := range displayOrder {
			id := strings.TrimSpace(string(rawID))
			if id == "" || id == paymentMethodIDCreditCard {
				continue
			}
			if _, exists := shopPay.Payments[id]; !exists {
				continue
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			order = append(order, id)
		}
		extra := make([]string, 0)
		for id := range shopPay.Payments {
			if id == paymentMethodIDCreditCard {
				continue
			}
			if _, ok := seen[id]; !ok {
				extra = append(extra, id)
			}
		}
		sort.Slice(extra, func(i, j int) bool {
			ni, ei := strconv.Atoi(extra[i])
			nj, ej := strconv.Atoi(extra[j])
			if ei == nil && ej == nil {
				return ni < nj
			}
			return extra[i] < extra[j]
		})
		order = append(order, extra...)

		for _, payID := range order {
			def := shopPay.Payments[payID]
			methods = append(methods, mapStep1ShopPaymentMethod(payID, def, selectedPayID == payID))
		}
	}

	return methods
}

func lookupShopPayment(info *step1PaymentInfo, primaryShopID string) *step1ShopPayment {
	if info == nil || len(info.ShopPayments) == 0 {
		return nil
	}
	if sp, ok := info.ShopPayments[primaryShopID]; ok {
		return &sp
	}
	keys := make([]string, 0, len(info.ShopPayments))
	for k := range info.ShopPayments {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	sp := info.ShopPayments[keys[0]]
	return &sp
}

func mapStep1CreditCard(cardID string, card step1CreditCard, isDefault bool) shop.PaymentMethod {
	brand := creditCardBrand(int(card.BrandID), card.BrandName)
	last4 := strings.TrimSpace(string(card.Last4Digit))
	label := brand
	if last4 != "" {
		label = fmt.Sprintf("%s ending in %s", brand, last4)
	}
	if card.Expired {
		label += " (expired)"
	}
	expMonth, expYear := parseCardExpiry(card.Expiry)

	return shop.PaymentMethod{
		ID:        "card:" + cardID,
		Type:      "credit_card",
		Label:     label,
		Last4:     last4,
		ExpMonth:  expMonth,
		ExpYear:   expYear,
		IsDefault: isDefault,
	}
}

func mapStep1ShopPaymentMethod(payID string, def step1PaymentMethodDef, isDefault bool) shop.PaymentMethod {
	pmType, fallbackLabel := mapPaymentMethodID(payID)
	label := strings.TrimSpace(def.PaymentName)
	if label == "" {
		label = fallbackLabel
	}

	return shop.PaymentMethod{
		ID:        "method:" + payID,
		Type:      pmType,
		Label:     label,
		IsDefault: isDefault,
	}
}

func selectStep1PaymentMethod(info *step1PaymentInfo, primaryShopID string) *shop.PaymentMethod {
	shopPay := lookupShopPayment(info, primaryShopID)
	if shopPay == nil || shopPay.SelectedPaymentMethod == nil {
		return nil
	}

	payID := strings.TrimSpace(string(shopPay.SelectedPaymentMethod.PaymentID))
	cardID := strings.TrimSpace(string(shopPay.SelectedPaymentMethod.CreditCardID))
	if payID == "" {
		return nil
	}

	if payID == paymentMethodIDCreditCard {
		if cardID != "" && info.UserCreditCards != nil {
			if card, ok := info.UserCreditCards.CreditCards[cardID]; ok {
				pm := mapStep1CreditCard(cardID, card, true)
				return &pm
			}
		}
		id := "method:" + paymentMethodIDCreditCard
		if cardID != "" {
			id = "card:" + cardID
		}
		return &shop.PaymentMethod{
			ID:        id,
			Type:      "credit_card",
			Label:     "Credit Card",
			IsDefault: true,
		}
	}

	def := shopPay.Payments[payID]
	pm := mapStep1ShopPaymentMethod(payID, def, true)
	return &pm
}

func creditCardBrand(brandID int, brandName string) string {
	if s := strings.TrimSpace(brandName); s != "" {
		return s
	}
	switch brandID {
	case 1:
		return "Visa"
	case 2:
		return "Mastercard"
	case 3:
		return "JCB"
	case 4:
		return "Diners Club"
	case 5:
		return "American Express"
	default:
		return "Card"
	}
}

func mapPaymentMethodID(payID string) (pmType, fallbackLabel string) {
	switch payID {
	case paymentMethodIDCreditCard:
		return "credit_card", "Credit Card"
	case paymentMethodIDCashOnDelivery:
		return "cash_on_delivery", "Cash on Delivery"
	case paymentMethodIDPayAfterDelivery:
		return "pay_after_delivery", "Pay After Delivery"
	case paymentMethodIDInvoicePayment:
		return "invoice", "Invoice Payment"
	case paymentMethodIDBankTransfer:
		return "bank_transfer", "Bank Transfer"
	case paymentMethodIDRakutenBankDirectDebit:
		return "bank_debit", "Rakuten Bank Direct Debit"
	case paymentMethodIDRakutenEdy:
		return "e_money", "Rakuten Edy"
	case paymentMethodIDApplePay:
		return "apple_pay", "Apple Pay"
	case paymentMethodIDSevenEleven:
		return "convenience_store", "7-Eleven"
	case paymentMethodIDLawsonJapanPostATM:
		return "convenience_store", "Lawson / Japan Post ATM"
	case paymentMethodIDPayPal:
		return "paypal", "PayPal"
	case paymentMethodIDPayEasy:
		return "pay_easy", "Pay-easy"
	default:
		return "other", "Payment Method " + payID
	}
}

// parseCardExpiry parses credit card expiry strings in common formats:
// "MM/YY", "MM/YYYY", "YYYY/MM", "YYYY-MM", "MM-YY", "MM-YYYY", "YYYYMM", "MMYY".
func parseCardExpiry(raw string) (month, year int) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, 0
	}

	var p1, p2 string
	switch {
	case strings.Contains(s, "/"):
		p1, p2, _ = strings.Cut(s, "/")
	case strings.Contains(s, "-"):
		p1, p2, _ = strings.Cut(s, "-")
	case len(s) == 6:
		p1, p2 = s[:4], s[4:]
	case len(s) == 4:
		p1, p2 = s[:2], s[2:]
	default:
		return 0, 0
	}

	p1 = strings.TrimSpace(p1)
	p2 = strings.TrimSpace(p2)
	n1, err1 := strconv.Atoi(p1)
	n2, err2 := strconv.Atoi(p2)
	if err1 != nil || err2 != nil {
		return 0, 0
	}

	var m, y int
	if len(p1) == 4 {
		y, m = n1, n2
	} else {
		m, y = n1, n2
		if y >= 0 && y < 100 {
			y += 2000
		}
	}

	if m < 1 || m > 12 || y < 2000 || y > 2200 {
		return 0, 0
	}

	return m, y
}

func mapStep1ShippingOptions(info map[string]step1ShopShippingMethod, primaryShopID string) ([]shop.ShippingOption, *shop.ShippingOption) {
	if len(info) == 0 {
		return nil, nil
	}

	sm, ok := info[primaryShopID]
	if !ok {
		keys := make([]string, 0, len(info))
		for k := range info {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		sm = info[keys[0]]
	}

	if len(sm.ShippingMethodDetails) == 0 {
		return nil, nil
	}

	opts := make([]shop.ShippingOption, 0, len(sm.ShippingMethodDetails))
	var selected *shop.ShippingOption

	for _, d := range sm.ShippingMethodDetails {
		isSel := sm.SelectedShippingMethod != nil &&
			sm.SelectedShippingMethod.MethodID == d.MethodID &&
			sm.SelectedShippingMethod.CarrierID == d.CarrierID

		label := strings.TrimSpace(d.MethodDisplayName)
		if label == "" {
			label = fmt.Sprintf("Method %d", int(d.MethodID))
		}

		so := shop.ShippingOption{
			ID:        fmt.Sprintf("%d:%d", int(d.MethodID), int(d.CarrierID)),
			Label:     label,
			Price:     jpyMoney(int64(d.Fee)),
			IsDefault: isSel,
		}
		opts = append(opts, so)
		if isSel {
			cp := so
			selected = &cp
		}
	}

	return opts, selected
}

func mapStep1CheckoutResult(checkoutID string, sess *checkoutSession) *shop.CheckoutResult {
	step1 := sess.step1
	shippingOpts, selectedShipping := mapStep1ShippingOptions(step1.ShopShippingMethods, sess.primaryShopID)

	var (
		subtotalYen       int64
		shippingYen       int64
		taxYen            int64
		couponDiscountYen int64
		pointDiscountYen  int64
		totalYen          int64
		pointsEarned      int64
	)

	hasSubtotals := false
	if len(step1.ShopItemSubtotals) > 0 {
		if sumSub, ok := step1.ShopItemSubtotals["SUM"]; ok {
			hasSubtotals = true
			subtotalYen = int64(sumSub.ItemTotalPrice)
			shippingYen = int64(sumSub.ShippingFee)
			taxYen = int64(sumSub.Tax)
			couponDiscountYen = int64(sumSub.CouponDiscount)
			pointDiscountYen = int64(sumSub.PointDiscount)
			totalYen = int64(sumSub.PaymentAmount)
			pointsEarned = int64(sumSub.PointValue)
		} else {
			for _, sid := range sess.shopIDs {
				if sub, ok := step1.ShopItemSubtotals[sid]; ok {
					hasSubtotals = true
					subtotalYen += int64(sub.ItemTotalPrice)
					shippingYen += int64(sub.ShippingFee)
					taxYen += int64(sub.Tax)
					couponDiscountYen += int64(sub.CouponDiscount)
					pointDiscountYen += int64(sub.PointDiscount)
					totalYen += int64(sub.PaymentAmount)
					pointsEarned += int64(sub.PointValue)
				}
			}
		}
	}

	if subtotalYen == 0 && sess.cartContents != nil {
		subtotalYen = sess.cartContents.Subtotal.Amount
	}
	if !hasSubtotals && shippingYen == 0 && selectedShipping != nil && selectedShipping.Price.Amount > 0 {
		shippingYen = selectedShipping.Price.Amount
	}
	discountYen := couponDiscountYen + pointDiscountYen
	if totalYen == 0 {
		computed := subtotalYen + shippingYen - discountYen
		if computed > 0 {
			totalYen = computed
		}
	}

	warnings := collectStep1Warnings(step1, sess.shopIDs)
	attrs := collectStep1Attributes(step1, sess.shopIDs, pointsEarned)

	items := []shop.CartEntry{}
	if sess.cartContents != nil && len(sess.cartContents.Items) > 0 {
		items = sess.cartContents.Items
	}

	return &shop.CheckoutResult{
		CheckoutID:       checkoutID,
		Items:            items,
		Subtotal:         jpyMoney(subtotalYen),
		Shipping:         jpyMoney(shippingYen),
		Tax:              jpyMoney(taxYen),
		Discount:         jpyMoney(discountYen),
		Total:            jpyMoney(totalYen),
		ShippingAddress:  selectStep1ShippingAddress(step1.ShippingInfo),
		PaymentMethod:    selectStep1PaymentMethod(step1.PaymentInfo, sess.primaryShopID),
		ShippingOptions:  shippingOpts,
		SelectedShipping: selectedShipping,
		Warnings:         warnings,
		Attributes:       attrs,
	}
}

func collectStep1Warnings(step1 *step1StatePayload, shopIDs []string) []string {
	if step1 == nil {
		return nil
	}

	seen := make(map[string]struct{})
	var warnings []string
	add := func(msg string) {
		msg = strings.TrimSpace(msg)
		if msg == "" {
			return
		}
		if _, dup := seen[msg]; dup {
			return
		}
		seen[msg] = struct{}{}
		warnings = append(warnings, msg)
	}

	for _, msg := range step1.CheckoutMessages {
		add(msg)
	}
	for _, dec := range step1.RequiredUserToDecide {
		add("action required: " + dec)
	}
	if step1.UIControl != nil {
		for _, dec := range step1.UIControl.RequiredUserToDecide {
			add("action required: " + dec)
		}
	}
	for _, sid := range shopIDs {
		for _, c := range step1.ShopCoupons[sid] {
			if c.Selected {
				for _, alert := range c.Alerts {
					add(alert)
				}
			}
		}
	}

	return warnings
}

func collectStep1Attributes(step1 *step1StatePayload, shopIDs []string, pointsEarned int64) map[string]any {
	attrs := make(map[string]any)
	if pointsEarned > 0 {
		attrs["pointsEarned"] = pointsEarned
	}

	if step1 != nil && step1.PointsUsage != nil {
		rem := int64(step1.PointsUsage.RemainingPoints)
		if rem == 0 {
			rem = int64(step1.PointsUsage.AvailablePoints)
		}
		if rem == 0 {
			rem = int64(step1.PointsUsage.HoldingPoint)
		}
		if rem > 0 {
			attrs["remainingPoints"] = rem
		}
	}

	if step1 != nil && len(step1.ShopCoupons) > 0 {
		available := make([]map[string]any, 0)
		for _, sid := range shopIDs {
			for _, c := range step1.ShopCoupons[sid] {
				if !c.Usable && !c.Selected {
					continue
				}
				entry := map[string]any{
					"shopId":        sid,
					"couponCode":    c.CouponCode,
					"couponName":    c.CouponName,
					"discountPrice": int64(c.DiscountPrice),
					"selected":      c.Selected,
					"usable":        c.Usable,
				}
				available = append(available, entry)
			}
		}
		if len(available) > 0 {
			attrs["availableCoupons"] = available
		}
	}

	if len(attrs) == 0 {
		return nil
	}

	return attrs
}
