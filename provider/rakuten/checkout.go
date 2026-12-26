package rakuten

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/saucesteals/shop"
)

var (
	cardBrands = [...]string{
		1: "Visa",
		2: "Mastercard",
		3: "JCB",
		4: "Diners Club",
		5: "American Express",
	}
	paymentMethodMeta = map[string][2]string{
		"1":  {"credit_card", "Credit Card"},
		"2":  {"cash_on_delivery", "Cash on Delivery"},
		"3":  {"pay_after_delivery", "Pay After Delivery"},
		"7":  {"invoice", "Invoice Payment"},
		"9":  {"bank_transfer", "Bank Transfer"},
		"10": {"bank_debit", "Rakuten Bank Direct Debit"},
		"11": {"e_money", "Rakuten Edy"},
		"12": {"apple_pay", "Apple Pay"},
		"13": {"convenience_store", "7-Eleven"},
		"14": {"convenience_store", "Lawson / Japan Post ATM"},
		"17": {"paypal", "PayPal"},
		"19": {"pay_easy", "Pay-easy"},
		"21": {"pay_after_delivery", "Pay After Delivery"},
	}
)

// --- Checkout Session Initiation ---

type checkoutSession struct {
	cs            *cartSession
	auth          *authState
	cartContents  *shop.CartContents
	shopIDs       []string
	primaryShopID string
	step1         *step1StatePayload
}

func (s *Store) initiateCheckoutSession(ctx context.Context, includeCart bool) (*checkoutSession, error) {
	cs, cartState, auth, err := s.bootstrapCartSession(ctx)
	if err != nil {
		return nil, err
	}

	lines := orderedActiveLines(cartState)
	selectedShops := activeShopIDs(lines)
	if len(lines) == 0 || len(selectedShops) == 0 {
		return nil, shop.Errorf(shop.ErrCartEmpty, "cart is empty")
	}

	primaryShopID := selectedShops[0]
	orderMode := "single"
	if len(selectedShops) > 1 {
		orderMode = "multiple"
	}

	reqBody := cartSubmitRequest{
		SelectedShops:  selectedShops,
		ShopName:       strings.TrimSpace(cartState.Shops[primaryShopID].ShopName),
		OrderMode:      orderMode,
		CanUseApplePay: false,
		ClientWidth:    checkoutClientWidth,
		ClientHeight:   checkoutClientHeight,
	}

	var submitResp step1MutationResponse
	if err := cs.doUIAPI(ctx, http.MethodPost, "/cart/submit", reqBody, true, &submitResp); err != nil {
		return nil, err
	}
	if strings.TrimSpace(submitResp.RedirectURL) == "" && strings.TrimSpace(submitResp.NavigatePath) == "" && !submitResp.hasInlineStep1State() {
		return nil, shop.Errorf(shop.ErrStoreError, "rakuten checkout submit returned neither navigation target nor checkout state")
	}

	sess := &checkoutSession{
		cs:            cs,
		auth:          auth,
		shopIDs:       selectedShops,
		primaryShopID: primaryShopID,
		step1:         &step1StatePayload{},
	}
	if _, err := s.applyMutationResponse(ctx, sess, &submitResp); err != nil {
		return nil, err
	}
	if sess.step1.CheckoutUser != nil && !sess.step1.CheckoutUser.IsLoggedIn {
		return nil, shop.Errorf(shop.ErrAuthExpired, "rakuten checkout session not authenticated; %s", s.reloginHint())
	}
	if sess.auth != nil {
		s.persistProfileFromOrdererBestEffort(sess.auth.SessionID, sess.step1.OrdererContactInfo)
	}
	if includeCart {
		sess.cartContents = mapCartState(cartState)
	}
	return sess, nil
}

func (s *Store) resolveCheckoutNavigationURL(ctx context.Context, sess *checkoutSession, rawTarget string) (string, error) {
	rawTarget = strings.TrimSpace(rawTarget)
	if rawTarget == "" {
		return "", shop.Errorf(shop.ErrStoreError, "empty rakuten checkout navigation target")
	}
	cartOrigin := sess.cs.cartOrigin
	if cartOrigin == nil {
		var err error
		if cartOrigin, err = url.Parse(s.endpoints.cartBaseURL); err != nil {
			return "", shop.Errorf(shop.ErrInternal, "parse cart base URL: %v", err)
		}
	}

	targetURL, err := cartOrigin.Parse(rawTarget)
	if err != nil {
		return "", shop.Errorf(shop.ErrStoreError, "invalid rakuten checkout navigation URL: %s", sanitizeCallbackError(err))
	}
	if (targetURL.Scheme != "http" && targetURL.Scheme != "https") || targetURL.Host == "" {
		return "", shop.Errorf(shop.ErrStoreError, "unsupported rakuten checkout navigation scheme %q", targetURL.Scheme)
	}
	if isRakutenAuthRedirect(targetURL, s.endpoints.authBaseURL, cartOrigin) {
		ssoRes, ssoErr := s.resolveSilentSSO(ctx, sess.auth, targetURL, sess.cs)
		if ssoErr == nil {
			s.persistSilentSSOCookies(sess.auth, ssoRes, sess.cs)
			return ssoRes.callbackURL, nil
		}
		if !errors.Is(ssoErr, errSilentSSOInteractive) {
			return "", ssoErr
		}
		return "", shop.Errorf(
			shop.ErrAuthExpired,
			"rakuten checkout step-up authentication required; open checkoutAuthUrl and run 'shop login --store %s checkout_callback=<redirect-url>'",
			s.handle,
		).WithDetails(map[string]any{"checkoutAuthUrl": targetURL.String()})
	}
	if !sess.cs.isAllowedRedirect(cartOrigin, targetURL) {
		return "", shop.Errorf(shop.ErrStoreError, "rakuten checkout redirect to untrusted host %q", targetURL.Host)
	}
	return targetURL.String(), nil
}

// --- Public Store Methods ---

// Addresses returns saved shipping addresses from the authenticated Rakuten Step 1 checkout session.
func (s *Store) Addresses(ctx context.Context) ([]shop.Address, error) {
	sess, err := s.initiateCheckoutSession(ctx, false)
	if err != nil {
		return nil, err
	}
	return mapStep1Addresses(sess.step1.ShippingInfo), nil
}

// PaymentMethods returns saved credit cards and available non-card shop payment methods.
func (s *Store) PaymentMethods(ctx context.Context) ([]shop.PaymentMethod, error) {
	sess, err := s.initiateCheckoutSession(ctx, false)
	if err != nil {
		return nil, err
	}
	return mapStep1PaymentMethods(sess.step1.PaymentInfo, sess.primaryShopID), nil
}

// Checkout initiates a Rakuten Step 1 checkout preview, applies any requested
// options, persists checkout state for PlaceOrder, and returns the preview.
func (s *Store) Checkout(ctx context.Context, opts *shop.CheckoutOpts) (*shop.CheckoutResult, error) {
	sess, err := s.initiateCheckoutSession(ctx, true)
	if err != nil {
		return nil, err
	}
	if opts != nil {
		if err := s.applyCheckoutOpts(ctx, sess, opts); err != nil {
			return nil, err
		}
	}

	cartHash := computeCartHash(sess.cartContents.Items)
	checkoutID := generateCheckoutID(cartHash)
	cr := mapStep1CheckoutResult(checkoutID, sess)

	var accountID, sessionID string
	if sess.auth != nil {
		accountID = strings.TrimSpace(sess.auth.IDTokenSub)
		sessionID = strings.TrimSpace(sess.auth.SessionID)
	}

	state := &checkoutState{
		CheckoutID:      checkoutID,
		AccountID:       accountID,
		SessionID:       sessionID,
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

// PlaceOrder commits a previously previewed Rakuten checkout via POST /order/commit
// after verifying the live cart still matches the saved checkout preview hash.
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

	// Cart-change guard: re-verify live cart and reuse freshAuth for both
	// ownership binding and /order/commit without a redundant ensureCookies call.
	cart, freshAuth, err := s.viewCartWithAuth(ctx)
	if err != nil {
		return nil, err
	}
	savedAccountID, currentAccountID := strings.TrimSpace(saved.AccountID), strings.TrimSpace(freshAuth.IDTokenSub)
	if (savedAccountID != "" || currentAccountID != "") && savedAccountID != currentAccountID {
		return nil, shop.Errorf(shop.ErrAuthExpired, "checkout session belongs to a different Rakuten account; run 'shop checkout' again")
	}
	savedSessionID, currentSessionID := strings.TrimSpace(saved.SessionID), strings.TrimSpace(freshAuth.SessionID)
	if (savedSessionID != "" || currentSessionID != "") && savedSessionID != currentSessionID {
		return nil, shop.Errorf(shop.ErrAuthExpired, "checkout session belongs to a previous Rakuten login; run 'shop checkout' again")
	}
	if cart == nil || len(cart.Items) == 0 {
		return nil, shop.Errorf(shop.ErrCartEmpty, "cart is empty")
	}
	if computeCartHash(cart.Items) != saved.CartHash {
		return nil, shop.Errorf(shop.ErrCartChanged, "cart changed since checkout preview; run 'shop checkout' again")
	}

	cs := s.restoreCartSession(saved)
	cs.reconcileAuthCookies(freshAuth)

	var commitResp orderCommitResponse
	if err := cs.doUIAPI(ctx, http.MethodPost, "/order/commit", orderCommitRequest{RegisterNewCreditCard: false}, false, &commitResp); err != nil {
		return nil, err
	}

	redirectURL := strings.TrimSpace(commitResp.RedirectURL)
	navPath := strings.TrimSpace(commitResp.NavigatePath)

	var (
		parsedRedirect  *url.URL
		isCompleteRedir bool
	)
	if redirectURL != "" {
		if cs.cartOrigin != nil {
			parsedRedirect, _ = cs.cartOrigin.Parse(redirectURL)
		} else {
			parsedRedirect, _ = url.Parse(redirectURL)
		}
		isCompleteRedir = parsedRedirect != nil && isCompletePath(parsedRedirect.Path) &&
			(parsedRedirect.Host == "" || cs.isAllowedRedirect(cs.cartOrigin, parsedRedirect))
	}

	if redirectURL != "" && !isCompleteRedir {
		if parsedRedirect != nil && isRakutenAuthRedirect(parsedRedirect, s.endpoints.authBaseURL, cs.cartOrigin) {
			return nil, shop.Errorf(
				shop.ErrAuthExpired,
				"rakuten order commit requires re-authentication; open checkoutAuthUrl and run 'shop login --store %s checkout_callback=<redirect-url>'",
				s.handle,
			).WithDetails(map[string]any{"checkoutAuthUrl": redirectURL})
		}
		if cs.isCheckoutErrorRedirect(parsedRedirect) {
			return nil, shop.Errorf(shop.ErrStoreError, "rakuten order commit redirected to checkout error page").
				WithDetails(map[string]any{"redirectUrl": redirectURL})
		}

		// Preserve checkout state (including rotated CSRF token and cookies) for 3DS2 completion.
		saved.CSRFToken = cs.csrfToken
		saved.Cookies = cs.exportCookies()
		details := map[string]any{"redirectUrl": redirectURL, "requires3DS": true}
		if saveErr := s.saveCheckout(saved); saveErr != nil {
			details["stateSaveError"] = saveErr.Error()
		}
		return nil, shop.Errorf(shop.ErrStoreError, "rakuten order requires 3DS/external verification; open redirectUrl to complete").
			WithDetails(details)
	}

	orderNumbers := make([]string, 0, len(commitResp.OrderInfoList))
	for _, oi := range commitResp.OrderInfoList {
		if num := strings.TrimSpace(oi.OrderNumber); num != "" {
			orderNumbers = append(orderNumbers, num)
		}
	}
	if len(orderNumbers) == 0 && !isCompletePath(navPath) && !isCompleteRedir {
		return nil, shop.Errorf(shop.ErrStoreError, "rakuten order commit did not return order confirmation")
	}

	orderID := checkoutID
	if len(orderNumbers) > 0 {
		orderID = orderNumbers[0]
	}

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
		order.Attributes = map[string]any{"orderNumbers": orderNumbers}
	}
	// Persist the placed order record before deleting the checkout preview.
	_ = s.saveOrder(order, checkoutID, orderNumbers)
	_ = s.deleteCheckout(checkoutID)

	return order, nil
}

func (cs *cartSession) isCheckoutErrorRedirect(u *url.URL) bool {
	if u == nil || !cs.isAllowedRedirect(cs.cartOrigin, u) {
		return false
	}
	p := strings.TrimRight(strings.ToLower(strings.TrimSpace(u.Path)), "/")
	return p == "/error" || strings.HasPrefix(p, "/error/")
}

func isCompletePath(p string) bool {
	p = strings.ToLower(strings.TrimSpace(p))
	p, _, _ = strings.Cut(p, "?")
	p, _, _ = strings.Cut(p, "#")
	return strings.TrimRight(p, "/") == "/complete"
}

// --- Checkout Option Mutations ---

func (s *Store) applyCheckoutOpts(ctx context.Context, sess *checkoutSession, opts *shop.CheckoutOpts) error {
	// Follow Rakuten's Step 2 -> 3 -> 4 wizard order: Address -> Payment -> ShippingMethod -> Coupon.
	steps := [...]struct {
		val string
		fn  func(context.Context, *checkoutSession, string) error
	}{
		{strings.TrimSpace(opts.AddressID), s.applyAddressOpt},
		{strings.TrimSpace(opts.PaymentMethodID), s.applyPaymentOpt},
		{strings.TrimSpace(opts.ShippingOption), s.applyShippingOpt},
		{strings.TrimSpace(opts.CouponCode), s.applyCouponOpt},
	}
	for _, st := range steps {
		if st.val != "" {
			if err := st.fn(ctx, sess, st.val); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) submitStep1Mutation(ctx context.Context, sess *checkoutSession, method, path string, reqBody any) (*step1MutationResponse, *step1StatePayload, error) {
	var resp step1MutationResponse
	if err := sess.cs.doUIAPI(ctx, method, path, reqBody, false, &resp); err != nil {
		return nil, nil, err
	}
	navState, err := s.applyMutationResponse(ctx, sess, &resp)
	if err != nil {
		return nil, nil, err
	}
	return &resp, navState, nil
}

func (s *Store) applyAddressOpt(ctx context.Context, sess *checkoutSession, addrID string) error {
	if sess.step1.ShippingInfo != nil && len(sess.step1.ShippingInfo.ShippingAddresses) > 0 {
		if _, exists := sess.step1.ShippingInfo.ShippingAddresses[addrID]; !exists {
			return shop.Errorf(shop.ErrNotFound, "shipping address %q not found", addrID)
		}
	}

	reqBody := shippingAddressSubmitRequest{
		SelectedShippingAddresses: map[string]shippingAddressSelection{addrID: {Selected: true, Quantity: 1}},
	}
	resp, navState, err := s.submitStep1Mutation(ctx, sess, http.MethodPut, "/shipping-address/submit", reqBody)
	if err != nil {
		return err
	}

	hadUpdate := (resp.ShippingInfo != nil && len(resp.ShippingInfo.ShippingAddresses) > 0) ||
		(navState != nil && navState.ShippingInfo != nil && len(navState.ShippingInfo.ShippingAddresses) > 0)
	if !hadUpdate && sess.step1.ShippingInfo != nil {
		for id, addr := range sess.step1.ShippingInfo.ShippingAddresses {
			addr.Selected = (id == addrID)
			sess.step1.ShippingInfo.ShippingAddresses[id] = addr
		}
	}
	return nil
}

// applyShippingOpt selects a shipping method. rawOpt accepts "<methodId>",
// "<methodId>:<carrierId>" (targeting primaryShopID), or
// "<shopId>:<methodId>:<carrierId>" for multi-shop carts.
func (s *Store) applyShippingOpt(ctx context.Context, sess *checkoutSession, rawOpt string) error {
	shopID := sess.primaryShopID
	optSpec := rawOpt
	if parts := strings.Split(rawOpt, ":"); len(parts) == 3 {
		shopID = strings.TrimSpace(parts[0])
		if shopID == "" {
			return shop.Errorf(shop.ErrInvalidInput, "invalid shipping option %q: expected <shopId>:<methodId>:<carrierId>", rawOpt)
		}
		if len(sess.shopIDs) > 0 && !slices.Contains(sess.shopIDs, shopID) {
			return shop.Errorf(shop.ErrNotFound, "shop %q not in checkout session", shopID)
		}
		optSpec = parts[1] + ":" + parts[2]
	}

	methodID, carrierID, err := resolveShippingOption(sess.step1.ShopShippingMethods[shopID], optSpec, rawOpt)
	if err != nil {
		return err
	}

	reqBody := shippingMethodSubmitRequest{
		SelectedShippingMethods: map[string]shippingMethodSelection{
			shopID: {MethodID: methodID, CarrierID: carrierID},
		},
	}
	resp, navState, err := s.submitStep1Mutation(ctx, sess, http.MethodPost, "/shipping-method/submit", reqBody)
	if err != nil {
		return err
	}

	hasSel := func(st *step1StatePayload) bool {
		return st != nil && st.ShopShippingMethods[shopID].SelectedShippingMethod != nil
	}
	if !hasSel(&resp.step1StatePayload) && !hasSel(navState) {
		if sess.step1.ShopShippingMethods == nil {
			sess.step1.ShopShippingMethods = make(map[string]step1ShopShippingMethod)
		}
		sm := sess.step1.ShopShippingMethods[shopID]
		sm.SelectedShippingMethod = &step1SelectedShippingMethod{MethodID: flexInt(methodID), CarrierID: flexInt(carrierID)}
		sess.step1.ShopShippingMethods[shopID] = sm
	}
	return nil
}

func resolveShippingOption(sm step1ShopShippingMethod, optSpec, rawOpt string) (methodID, carrierID int, err error) {
	mStr, cStr, hasColon := strings.Cut(optSpec, ":")
	m, mErr := strconv.Atoi(strings.TrimSpace(mStr))
	c, cErr := 0, error(nil)
	if hasColon {
		c, cErr = strconv.Atoi(strings.TrimSpace(cStr))
	}
	if mErr != nil || cErr != nil || m <= 0 || c < 0 {
		return 0, 0, shop.Errorf(shop.ErrInvalidInput, "invalid shipping option %q: expected <methodId>:<carrierId>, <methodId>, or <shopId>:<methodId>:<carrierId>", rawOpt)
	}
	if len(sm.ShippingMethodDetails) > 0 {
		for _, d := range sm.ShippingMethodDetails {
			if int(d.MethodID) == m && (!hasColon || int(d.CarrierID) == c) {
				return int(d.MethodID), int(d.CarrierID), nil
			}
		}
		return 0, 0, shop.Errorf(shop.ErrNotFound, "shipping option %q not found", rawOpt)
	}
	return m, c, nil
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

	resp, navState, err := s.submitStep1Mutation(ctx, sess, http.MethodPut, "/payment/submit", paymentSubmitRequest{SelectedPaymentMethods: selected})
	if err != nil {
		return err
	}

	hasSel := func(st *step1StatePayload) bool {
		if st == nil || st.PaymentInfo == nil || len(shopIDs) == 0 {
			return false
		}
		for _, sid := range shopIDs {
			if st.PaymentInfo.ShopPayments[sid].SelectedPaymentMethod == nil {
				return false
			}
		}
		return true
	}
	if !hasSel(&resp.step1StatePayload) && !hasSel(navState) {
		if sess.step1.PaymentInfo == nil {
			sess.step1.PaymentInfo = &step1PaymentInfo{}
		}
		if sess.step1.PaymentInfo.ShopPayments == nil {
			sess.step1.PaymentInfo.ShopPayments = make(map[string]step1ShopPayment, len(selected))
		}
		for sid, sel := range selected {
			sp := sess.step1.PaymentInfo.ShopPayments[sid]
			sp.SelectedPaymentMethod = &step1SelectedPaymentMethod{
				PaymentID: flexString(sel.PaymentID), CreditCardID: flexString(sel.CreditCardID), InstallmentID: flexString(sel.InstallmentID),
			}
			sess.step1.PaymentInfo.ShopPayments[sid] = sp
		}
	}
	return nil
}

func resolvePaymentSelection(info *step1PaymentInfo, shopID, rawID string) (paymentMethodSelection, error) {
	var cards map[string]step1CreditCard
	var payments map[string]step1PaymentMethodDef
	if info != nil {
		if info.UserCreditCards != nil {
			cards = info.UserCreditCards.CreditCards
		}
		payments = info.ShopPayments[shopID].Payments
	}

	validateCard := func(cardID string) (paymentMethodSelection, error) {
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
		return paymentMethodSelection{PaymentID: paymentMethodIDCreditCard, CreditCardID: cardID, InstallmentID: "1"}, nil
	}

	if rest, ok := strings.CutPrefix(rawID, "card:"); ok {
		cardID := strings.TrimSpace(rest)
		if cardID == "" {
			return paymentMethodSelection{}, shop.Errorf(shop.ErrInvalidInput, "payment method %q missing card ID", rawID)
		}
		return validateCard(cardID)
	}
	if rest, ok := strings.CutPrefix(rawID, "method:"); ok {
		payID := strings.TrimSpace(rest)
		if payID == "" {
			return paymentMethodSelection{}, shop.Errorf(shop.ErrInvalidInput, "payment method %q missing method ID", rawID)
		}
		if len(payments) > 0 {
			if _, ok := payments[payID]; !ok {
				return paymentMethodSelection{}, shop.Errorf(shop.ErrNotFound, "payment method %q not supported for shop %s", rawID, shopID)
			}
		}
		return paymentMethodSelection{PaymentID: payID}, nil
	}
	if _, ok := cards[rawID]; ok {
		return validateCard(rawID)
	}
	if _, ok := payments[rawID]; ok {
		return paymentMethodSelection{PaymentID: rawID}, nil
	}
	return paymentMethodSelection{}, shop.Errorf(shop.ErrNotFound, "payment method %q not found for shop %s", rawID, shopID)
}

func (s *Store) applyCouponOpt(ctx context.Context, sess *checkoutSession, couponCode string) error {
	shopID := sess.primaryShopID
	if sess.step1 != nil && len(sess.step1.ShopCoupons) > 0 {
	search:
		for _, sid := range sess.shopIDs {
			for _, c := range sess.step1.ShopCoupons[sid] {
				if strings.TrimSpace(c.CouponCode) == couponCode {
					shopID = sid
					break search
				}
			}
		}
	}
	_, _, err := s.submitStep1Mutation(ctx, sess, http.MethodPost, "/coupon/select", couponSelectRequest{
		CouponCode: couponCode, ShopID: shopID, Selected: true,
	})
	return err
}

func (s *Store) applyMutationResponse(ctx context.Context, sess *checkoutSession, resp *step1MutationResponse) (*step1StatePayload, error) {
	if resp == nil {
		return nil, nil
	}
	mergeStep1State(sess.step1, &resp.step1StatePayload)

	target := cmp.Or(strings.TrimSpace(resp.RedirectURL), strings.TrimSpace(resp.NavigatePath))
	if target == "" {
		return nil, nil
	}
	nextURL, err := s.resolveCheckoutNavigationURL(ctx, sess, target)
	if err != nil {
		return nil, err
	}

	var navState step1StatePayload
	if err := sess.cs.loadPageState(ctx, nextURL, &navState); err != nil {
		return nil, err
	}
	if navState.CheckoutUser != nil && !navState.CheckoutUser.IsLoggedIn {
		return nil, shop.Errorf(shop.ErrAuthExpired, "rakuten checkout session not authenticated; %s", s.reloginHint())
	}
	mergeStep1State(sess.step1, &navState)
	return &navState, nil
}

func (s *Store) persistProfileFromOrdererBestEffort(expectedSessionID string, info *step1OrdererContactInfo) {
	if info == nil {
		return
	}
	email := strings.TrimSpace(info.EmailAddress)
	var name string
	if info.BillingAddress != nil {
		name = joinNonEmpty(" ", info.BillingAddress.LastName, info.BillingAddress.FirstName)
	}
	if email == "" && name == "" {
		return
	}
	s.updateAuthIfSessionMatches(expectedSessionID, func(latest *authState) bool {
		changed := false
		if latest.Email == "" && email != "" {
			latest.Email = email
			changed = true
		}
		if latest.AccountName == "" && name != "" {
			latest.AccountName = name
			changed = true
		}
		return changed
	})
}

func mergeMap[V any](dst *map[string]V, src map[string]V, merge func(prev, cur V) V) {
	if len(src) == 0 {
		return
	}
	if *dst == nil {
		*dst = make(map[string]V, len(src))
	}
	if merge == nil {
		maps.Copy(*dst, src)
		return
	}
	for k, v := range src {
		if prev, ok := (*dst)[k]; ok {
			v = merge(prev, v)
		}
		(*dst)[k] = v
	}
}

func mergeStep1State(dst, src *step1StatePayload) {
	if dst == nil || src == nil {
		return
	}
	if src.CheckoutUser != nil {
		dst.CheckoutUser = src.CheckoutUser
	}
	if src.UIControl != nil {
		if dst.UIControl == nil {
			cp := *src.UIControl
			dst.UIControl = &cp
		} else if src.UIControl.RequiredUserToDecide != nil {
			dst.UIControl.RequiredUserToDecide = src.UIControl.RequiredUserToDecide
		}
	}
	if src.RequiredUserToDecide != nil {
		dst.RequiredUserToDecide = src.RequiredUserToDecide
	}
	mergeMap(&dst.ShopItemSubtotals, src.ShopItemSubtotals, nil)
	mergeMap(&dst.ShopShippingMethods, src.ShopShippingMethods, func(prev, cur step1ShopShippingMethod) step1ShopShippingMethod {
		if len(cur.ShippingMethodDetails) == 0 {
			cur.ShippingMethodDetails = prev.ShippingMethodDetails
		}
		if cur.SelectedShippingMethod == nil {
			cur.SelectedShippingMethod = prev.SelectedShippingMethod
		}
		return cur
	})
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
		mergeMap(&dst.PaymentInfo.ShopPayments, src.PaymentInfo.ShopPayments, func(prev, cur step1ShopPayment) step1ShopPayment {
			if cur.SelectedPaymentMethod == nil {
				cur.SelectedPaymentMethod = prev.SelectedPaymentMethod
			}
			if len(cur.Payments) == 0 {
				cur.Payments = prev.Payments
			}
			if len(cur.PaymentDisplayOrder) == 0 {
				cur.PaymentDisplayOrder = prev.PaymentDisplayOrder
			}
			if len(cur.PaymentCategories) == 0 {
				cur.PaymentCategories = prev.PaymentCategories
			}
			return cur
		})
		if src.PaymentInfo.UserCreditCards != nil {
			dst.PaymentInfo.UserCreditCards = src.PaymentInfo.UserCreditCards
		}
	}
	mergeMap(&dst.ShopCoupons, src.ShopCoupons, nil)
	if src.PointsUsage != nil {
		dst.PointsUsage = src.PointsUsage
	}
	if src.OrdererContactInfo != nil {
		dst.OrdererContactInfo = src.OrdererContactInfo
	}
	if src.CheckoutMessages != nil {
		dst.CheckoutMessages = src.CheckoutMessages
	}
}

// --- Mappers ---

func joinNonEmpty(sep string, parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, sep)
}

func lookupPrimaryShop[V any](m map[string]V, primaryShopID string) (V, bool) {
	var zero V
	if len(m) == 0 {
		return zero, false
	}
	if v, ok := m[primaryShopID]; ok {
		return v, true
	}
	return m[slices.Sorted(maps.Keys(m))[0]], true
}

func mapStep1Addresses(info *step1ShippingInfo) []shop.Address {
	if info == nil || len(info.ShippingAddresses) == 0 {
		return []shop.Address{}
	}
	order := orderedMapKeys(info.ShippingAddresses, info.ShippingAddressesDisplayOrder, nil)
	out := make([]shop.Address, len(order))
	for i, id := range order {
		a := info.ShippingAddresses[id]
		state := prefectureName(string(a.PrefectureID))
		city, street, postal := strings.TrimSpace(a.City), strings.TrimSpace(a.Street), strings.TrimSpace(a.PostalCode)
		out[i] = shop.Address{
			ID:         id,
			Label:      joinNonEmpty(" ", postal, state, city, street),
			Name:       joinNonEmpty(" ", a.LastName, a.FirstName),
			Line1:      street,
			Line2:      strings.TrimSpace(a.Building),
			City:       city,
			State:      state,
			PostalCode: postal,
			Country:    cmp.Or(strings.TrimSpace(a.CountryCode), "JP"),
			Phone:      joinNonEmpty("-", a.TelFirst, a.TelSecond, a.TelLast),
			IsDefault:  a.DefaultAddress,
		}
	}
	return out
}

func selectStep1ShippingAddress(info *step1ShippingInfo) *shop.Address {
	addrs := mapStep1Addresses(info)
	if len(addrs) == 0 {
		return nil
	}
	for i := range addrs {
		if info.ShippingAddresses[addrs[i].ID].Selected {
			return &addrs[i]
		}
	}
	for i := range addrs {
		if addrs[i].IsDefault {
			return &addrs[i]
		}
	}
	return &addrs[0]
}

func mapStep1PaymentMethods(info *step1PaymentInfo, primaryShopID string) []shop.PaymentMethod {
	if info == nil {
		return []shop.PaymentMethod{}
	}

	shopPay, hasShopPay := lookupPrimaryShop(info.ShopPayments, primaryShopID)
	var selectedPayID, selectedCardID string
	if hasShopPay && shopPay.SelectedPaymentMethod != nil {
		selectedPayID = strings.TrimSpace(string(shopPay.SelectedPaymentMethod.PaymentID))
		selectedCardID = strings.TrimSpace(string(shopPay.SelectedPaymentMethod.CreditCardID))
	}

	methods := make([]shop.PaymentMethod, 0)
	if info.UserCreditCards != nil && len(info.UserCreditCards.CreditCards) > 0 {
		for _, cardID := range orderedMapKeys(info.UserCreditCards.CreditCards, info.UserCreditCards.CreditCardsDisplayOrder, nil) {
			card := info.UserCreditCards.CreditCards[cardID]
			methods = append(methods, mapStep1CreditCard(cardID, card, selectedPayID == paymentMethodIDCreditCard && selectedCardID == cardID))
		}
	}

	if hasShopPay && len(shopPay.Payments) > 0 {
		displayOrder := shopPay.PaymentDisplayOrder
		if len(displayOrder) == 0 {
			for _, cat := range shopPay.PaymentCategories {
				displayOrder = append(displayOrder, cat.PaymentIDs...)
			}
		}
		for _, payID := range orderedMapKeys(shopPay.Payments, displayOrder, cmpNumericKey) {
			if payID != paymentMethodIDCreditCard {
				methods = append(methods, mapStep1ShopPaymentMethod(payID, shopPay.Payments[payID], selectedPayID == payID))
			}
		}
	}
	return methods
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
		ID: "card:" + cardID, Type: "credit_card", Label: label,
		Last4: last4, ExpMonth: expMonth, ExpYear: expYear, IsDefault: isDefault,
	}
}

func mapStep1ShopPaymentMethod(payID string, def step1PaymentMethodDef, isDefault bool) shop.PaymentMethod {
	pmType, fallbackLabel := "other", "Payment Method "+payID
	if meta, ok := paymentMethodMeta[payID]; ok {
		pmType, fallbackLabel = meta[0], meta[1]
	}
	return shop.PaymentMethod{
		ID: "method:" + payID, Type: pmType, Label: cmp.Or(strings.TrimSpace(def.PaymentName), fallbackLabel), IsDefault: isDefault,
	}
}

func selectStep1PaymentMethod(info *step1PaymentInfo, primaryShopID string) *shop.PaymentMethod {
	if info == nil {
		return nil
	}
	shopPay, ok := lookupPrimaryShop(info.ShopPayments, primaryShopID)
	if !ok || shopPay.SelectedPaymentMethod == nil {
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
		return &shop.PaymentMethod{ID: id, Type: "credit_card", Label: "Credit Card", IsDefault: true}
	}
	pm := mapStep1ShopPaymentMethod(payID, shopPay.Payments[payID], true)
	return &pm
}

func creditCardBrand(brandID int, brandName string) string {
	if s := strings.TrimSpace(brandName); s != "" {
		return s
	}
	if brandID >= 1 && brandID < len(cardBrands) {
		return cardBrands[brandID]
	}
	return "Card"
}

// parseCardExpiry parses "MM/YY", "MM/YYYY", "YYYY/MM", "YYYY-MM", "MM-YY",
// "MM-YYYY", "YYYYMM", and "MMYY".
func parseCardExpiry(raw string) (month, year int) {
	s := strings.TrimSpace(raw)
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

	p1, p2 = strings.TrimSpace(p1), strings.TrimSpace(p2)
	n1, err1 := strconv.Atoi(p1)
	n2, err2 := strconv.Atoi(p2)
	if err1 != nil || err2 != nil {
		return 0, 0
	}
	m, y := n1, n2
	if len(p1) == 4 {
		y, m = n1, n2
	} else if y >= 0 && y < 100 {
		y += 2000
	}
	if m < 1 || m > 12 || y < 2000 || y > 2200 {
		return 0, 0
	}
	return m, y
}

func mapShopShippingMethodOptions(sm step1ShopShippingMethod, idPrefix string) ([]shop.ShippingOption, *shop.ShippingOption) {
	if len(sm.ShippingMethodDetails) == 0 {
		return nil, nil
	}
	opts := make([]shop.ShippingOption, len(sm.ShippingMethodDetails))
	var selected *shop.ShippingOption
	for i, d := range sm.ShippingMethodDetails {
		isSel := sm.SelectedShippingMethod != nil &&
			sm.SelectedShippingMethod.MethodID == d.MethodID &&
			sm.SelectedShippingMethod.CarrierID == d.CarrierID
		opts[i] = shop.ShippingOption{
			ID:        fmt.Sprintf("%s%d:%d", idPrefix, int(d.MethodID), int(d.CarrierID)),
			Label:     cmp.Or(strings.TrimSpace(d.MethodDisplayName), fmt.Sprintf("Method %d", int(d.MethodID))),
			Price:     jpyMoney(int64(d.Fee)),
			IsDefault: isSel,
		}
		if isSel {
			cp := opts[i]
			selected = &cp
		}
	}
	return opts, selected
}

func mapStep1ShippingOptions(info map[string]step1ShopShippingMethod, primaryShopID string) ([]shop.ShippingOption, *shop.ShippingOption) {
	sm, ok := lookupPrimaryShop(info, primaryShopID)
	if !ok {
		return nil, nil
	}
	return mapShopShippingMethodOptions(sm, "")
}

func mapStep1CheckoutResult(checkoutID string, sess *checkoutSession) *shop.CheckoutResult {
	step1 := sess.step1
	shippingOpts, selectedShipping := mapStep1ShippingOptions(step1.ShopShippingMethods, sess.primaryShopID)

	var subtotalYen, shippingYen, taxYen, couponDiscountYen, pointDiscountYen, totalYen, pointsEarned int64
	hasSubtotals := false
	addSub := func(sub step1ShopItemSubtotal) {
		hasSubtotals = true
		subtotalYen += int64(sub.ItemTotalPrice)
		shippingYen += cmp.Or(int64(sub.ShippingFee), int64(sub.Fee))
		taxYen += int64(sub.Tax)
		couponDiscountYen += int64(sub.CouponDiscount)
		pointDiscountYen += int64(sub.PointDiscount)
		totalYen += int64(sub.PaymentAmount)
		pointsEarned += int64(sub.PointValue)
	}
	if sumSub, ok := step1.ShopItemSubtotals["SUM"]; ok {
		addSub(sumSub)
	} else {
		for _, sid := range sess.shopIDs {
			if sub, ok := step1.ShopItemSubtotals[sid]; ok {
				addSub(sub)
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
		totalYen = max(subtotalYen+shippingYen-discountYen, 0)
	}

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
		Warnings:         collectStep1Warnings(step1, sess.shopIDs),
		Attributes:       collectStep1Attributes(step1, sess.shopIDs, pointsEarned),
	}
}

func collectStep1Warnings(step1 *step1StatePayload, shopIDs []string) []string {
	if step1 == nil {
		return nil
	}
	seen := make(map[string]struct{})
	var warnings []string
	add := func(msg string) {
		if msg = strings.TrimSpace(msg); msg != "" {
			if _, dup := seen[msg]; !dup {
				seen[msg] = struct{}{}
				warnings = append(warnings, msg)
			}
		}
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
		if rem := cmp.Or(int64(step1.PointsUsage.RemainingPoints), int64(step1.PointsUsage.AvailablePoints), int64(step1.PointsUsage.HoldingPoint)); rem > 0 {
			attrs["remainingPoints"] = rem
		}
	}
	if step1 != nil && len(step1.ShopCoupons) > 0 {
		var available []map[string]any
		for _, sid := range shopIDs {
			for _, c := range step1.ShopCoupons[sid] {
				if c.Usable || c.Selected {
					available = append(available, map[string]any{
						"shopId":        sid,
						"couponCode":    c.CouponCode,
						"couponName":    c.CouponName,
						"discountPrice": int64(c.DiscountPrice),
						"selected":      c.Selected,
						"usable":        c.Usable,
					})
				}
			}
		}
		if len(available) > 0 {
			attrs["availableCoupons"] = available
		}
	}
	if step1 != nil && len(shopIDs) > 1 && len(step1.ShopShippingMethods) > 0 {
		perShop := make(map[string][]shop.ShippingOption)
		for _, sid := range shopIDs {
			if opts, _ := mapShopShippingMethodOptions(step1.ShopShippingMethods[sid], sid+":"); len(opts) > 0 {
				perShop[sid] = opts
			}
		}
		if len(perShop) > 0 {
			attrs["shopShippingOptions"] = perShop
		}
	}
	if len(attrs) == 0 {
		return nil
	}
	return attrs
}
