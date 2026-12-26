// Package rakuten implements the shop.Provider interface for Rakuten Ichiba
// (rakuten.co.jp) as a thin adapter over github.com/nsigel/rakuten.
package rakuten

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	rk "github.com/nsigel/rakuten"

	"github.com/saucesteals/shop"
	"github.com/saucesteals/shop/internal/config"
)

const (
	providerName    = "rakuten"
	canonicalDomain = "rakuten.co.jp"
	currencyJPY     = "JPY"
	nsCheckouts     = "checkouts"
	nsOrders        = "orders"
)

func init() {
	shop.Register(&Provider{})
}

var (
	_ shop.Provider = (*Provider)(nil)
	_ shop.Store    = (*Store)(nil)
	_ shop.Cart     = (*cartImpl)(nil)
)

var supportedHosts = map[string]struct{}{
	"rakuten.co.jp":              {},
	"www.rakuten.co.jp":          {},
	"ichiba.rakuten.co.jp":       {},
	"item.rakuten.co.jp":         {},
	"search.rakuten.co.jp":       {},
	"sp.cart.step.rakuten.co.jp": {},
	"cart.step.rakuten.co.jp":    {},
}

// Provider handles Rakuten Ichiba (rakuten.co.jp).
type Provider struct{}

func (p *Provider) Name() string                { return providerName }
func (p *Provider) DetectCost() shop.DetectCost { return shop.DetectCostFree }

func (p *Provider) Detect(_ context.Context, handle string) (*shop.StoreInfo, error) {
	if !rakutenHandle(handle) {
		return nil, nil
	}
	info := storeInfo()
	return &info, nil
}

func (p *Provider) Store(_ context.Context, handle, configDir string) (shop.Store, error) {
	if !rakutenHandle(handle) {
		return nil, shop.Errorf(shop.ErrStoreNotFound, "unsupported Rakuten handle %q", handle)
	}
	return New(configDir, nil)
}

func rakutenHandle(handle string) bool {
	handle = strings.ToLower(strings.TrimSpace(handle))
	if handle == "" {
		return false
	}
	if handle == providerName {
		return true
	}
	if !strings.Contains(handle, "://") {
		handle = "https://" + handle
	}
	u, err := url.Parse(handle)
	if err != nil {
		return false
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.Port() != "" {
		return false
	}
	_, ok := supportedHosts[u.Hostname()]
	return ok
}

// Store implements shop.Store for Rakuten Ichiba using github.com/nsigel/rakuten.
type Store struct {
	handle    string
	configDir string
	client    *rk.Client
	cart      *cartImpl
}

// New creates a Rakuten Ichiba Store backed by configDir for auth and checkout
// state and an optional HTTP client.
func New(configDir string, httpClient *http.Client) (*Store, error) {
	client, err := rk.New(rk.Options{
		HTTPClient: httpClient,
		SessionStore: &configSessionStore{
			configDir: configDir,
			handle:    canonicalDomain,
		},
	})
	if err != nil {
		return nil, mapError(err)
	}
	s := &Store{
		handle:    canonicalDomain,
		configDir: configDir,
		client:    client,
	}
	s.cart = &cartImpl{store: s}
	return s, nil
}

func storeInfo() shop.StoreInfo {
	return shop.StoreInfo{
		Name:     "Rakuten Ichiba",
		Domain:   canonicalDomain,
		Provider: providerName,
		Country:  "JP",
		Currency: currencyJPY,
	}
}

func (s *Store) Info() shop.StoreInfo { return storeInfo() }
func (s *Store) Cart() shop.Cart      { return s.cart }

func (s *Store) Capabilities() shop.Capabilities {
	return shop.Capabilities{
		Search:          true,
		Reviews:         true,
		Offers:          true,
		Variants:        true,
		Cart:            true,
		Checkout:        true,
		Addresses:       true,
		PaymentMethods:  true,
		ShippingOptions: true,
		Coupons:         true,
	}
}

// Login implements shop.Store.Login supporting username/password and
// checkout_callback step-up credentials.
func (s *Store) Login(ctx context.Context, creds map[string]string) (*shop.LoginResult, error) {
	var (
		username         string
		password         string
		checkoutCallback string
		hasCheckoutKey   bool
	)
	for k, v := range creds {
		switch k {
		case "checkout_callback":
			hasCheckoutKey = true
			checkoutCallback = strings.TrimSpace(v)
		case "username":
			username = strings.TrimSpace(v)
		case "password":
			password = v
		default:
			return nil, shop.Errorf(shop.ErrInvalidInput, "unsupported credential key %q; expected username, password, or checkout_callback", k)
		}
	}

	if hasCheckoutKey && checkoutCallback == "" {
		return nil, shop.Errorf(shop.ErrInvalidInput, "checkout_callback URL is required")
	}
	hasPass := username != "" || password != ""
	if checkoutCallback != "" && hasPass {
		return nil, shop.Errorf(shop.ErrInvalidInput, "cannot combine checkout_callback with username/password")
	}
	if username != "" && password == "" {
		return nil, shop.Errorf(shop.ErrInvalidInput, "password is required with username")
	}
	if password != "" && username == "" {
		return nil, shop.Errorf(shop.ErrInvalidInput, "username is required with password")
	}

	if checkoutCallback != "" {
		acct, err := s.client.CompleteStepUp(ctx, checkoutCallback)
		if err != nil {
			return nil, mapError(err)
		}
		return &shop.LoginResult{Authenticated: true, Account: mapAccount(acct)}, nil
	}

	if hasPass {
		acct, err := s.client.Login(ctx, username, password)
		if err != nil {
			return nil, mapError(err)
		}
		return &shop.LoginResult{Authenticated: true, Account: mapAccount(acct)}, nil
	}

	ok, err := s.client.LoggedIn(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	if ok {
		acct, err := s.client.WhoAmI(ctx)
		if err != nil {
			return nil, mapError(err)
		}
		return &shop.LoginResult{Authenticated: true, Account: mapAccount(acct)}, nil
	}

	return nil, shop.Errorf(shop.ErrInvalidInput, "username and password are required; run 'shop login %s username=<email> password=<password>'", providerName)
}

// Logout clears stored auth credentials, purges saved checkouts, and revokes the token.
func (s *Store) Logout(ctx context.Context) error {
	logoutErr := s.client.Logout(ctx)

	keys, listErr := config.ListStates(s.configDir, s.handle, nsCheckouts)
	if listErr != nil {
		return shop.Errorf(shop.ErrInternal, "purge checkouts: %v", listErr)
	}
	var errs []error
	for _, key := range keys {
		if delErr := config.DeleteState(s.configDir, s.handle, nsCheckouts, key); delErr != nil {
			errs = append(errs, delErr)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return shop.Errorf(shop.ErrInternal, "purge checkouts: %v", err)
	}
	return mapError(logoutErr)
}

// WhoAmI returns the current Rakuten account info.
func (s *Store) WhoAmI(ctx context.Context) (*shop.AccountInfo, error) {
	acct, err := s.client.WhoAmI(ctx)
	if err != nil {
		return nil, mapError(err)
	}
	return mapAccount(acct), nil
}

func mapAccount(a *rk.Account) *shop.AccountInfo {
	if a == nil {
		return &shop.AccountInfo{}
	}
	var exp string
	if !a.ExpiresAt.IsZero() {
		exp = a.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return &shop.AccountInfo{
		Authenticated: true,
		AccountID:     a.ID,
		AccountName:   a.Name,
		Email:         a.Email,
		ExpiresAt:     exp,
	}
}

func jpyMoney(yen int64) shop.Money {
	return shop.Money{Amount: yen, Currency: currencyJPY}
}

// --- SessionStore adapter backed by shop's internal/config ---

type configSessionStore struct {
	configDir string
	handle    string
}

func (cs *configSessionStore) Load(_ context.Context) ([]byte, error) {
	return config.LoadAuth(cs.configDir, cs.handle)
}

func (cs *configSessionStore) Save(_ context.Context, data []byte) error {
	return config.SaveAuth(cs.configDir, cs.handle, data)
}

func (cs *configSessionStore) Delete(_ context.Context) error {
	return config.DeleteAuth(cs.configDir, cs.handle)
}

// --- Error translation ---

var sentinelMap = []struct {
	target error
	code   shop.ErrorCode
}{
	{rk.ErrLoginRequired, shop.ErrAuthRequired},
	{rk.ErrBadCredentials, shop.ErrAuthFailed},
	{rk.ErrNotFound, shop.ErrNotFound},
	{rk.ErrOutOfStock, shop.ErrOutOfStock},
	{rk.ErrQuantityLimit, shop.ErrQuantityLimit},
	{rk.ErrCartEmpty, shop.ErrCartEmpty},
	{rk.ErrCartChanged, shop.ErrCartChanged},
	{rk.ErrRateLimited, shop.ErrRateLimited},
	{rk.ErrInvalidInput, shop.ErrInvalidInput},
}

func mapError(err error) error {
	if err == nil {
		return nil
	}
	var existing *shop.Error
	if errors.As(err, &existing) {
		return existing
	}

	var stepUp *rk.StepUpError
	if errors.As(err, &stepUp) {
		se := shop.Errorf(shop.ErrAuthRequired, "rakuten checkout verification required; open checkoutAuthUrl and run 'shop login --store %s checkout_callback=<redirect-url>'", canonicalDomain)
		if stepUp.URL != "" {
			se = se.WithDetails(map[string]any{"checkoutAuthUrl": stepUp.URL})
		}
		return se
	}

	var verif *rk.VerificationRequiredError
	if errors.As(err, &verif) {
		return shop.Errorf(shop.ErrAuthFailed, "%s", verif.Error()).
			WithDetails(map[string]any{"kind": verif.Kind})
	}

	for _, entry := range sentinelMap {
		if errors.Is(err, entry.target) {
			if entry.code == shop.ErrAuthRequired {
				return shop.Errorf(shop.ErrAuthRequired, "not authenticated; run 'shop login --store %s' first", canonicalDomain)
			}
			return shop.Errorf(entry.code, "%s", err.Error())
		}
	}

	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return shop.Errorf(shop.ErrNetwork, "%s", err.Error())
	}

	return shop.Errorf(shop.ErrStoreError, "%s", err.Error())
}
