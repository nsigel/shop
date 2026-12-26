// Package rakuten implements the shop.Provider interface for Rakuten Ichiba
// (rakuten.co.jp) using its mobile BFF for catalog discovery and Rakuten's web
// cart/checkout flow over mimic browser TLS/HTTP2 impersonation.
package rakuten

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/saucesteals/mimic"
	"github.com/saucesteals/mimic/chromium"

	"github.com/saucesteals/shop"
)

const (
	providerName    = "rakuten"
	canonicalDomain = "rakuten.co.jp"
	httpTimeout     = 30 * time.Second

	mimicChromeVersion = "136.0.0.0"
)

func init() {
	shop.Register(&Provider{})
}

// Verify interface compliance at compile time.
var (
	_ shop.Provider = (*Provider)(nil)
	_ shop.Store    = (*Store)(nil)
	_ shop.Cart     = (*cartImpl)(nil)
)

// supportedHosts enumerates the Rakuten Ichiba hostnames recognized by Detect
// and Store.
var supportedHosts = map[string]struct{}{
	"rakuten.co.jp":              {},
	"www.rakuten.co.jp":          {},
	"ichiba.rakuten.co.jp":       {},
	"item.rakuten.co.jp":         {},
	"search.rakuten.co.jp":       {},
	"sp.cart.step.rakuten.co.jp": {},
	"cart.step.rakuten.co.jp":    {},
}

// endpoints holds the base URLs for Rakuten's auth, BFF, cart, checkout, and
// challenger services. Defaults point to production and can be overridden in
// tests.
type endpoints struct {
	authBaseURL          string
	memberIDBaseURL      string
	guestBFFBaseURL      string
	authedBFFBaseURL     string
	cartBaseURL          string
	cartAddURL           string
	checkoutAPIBaseURL   string
	challengerAPIBaseURL string
}

func defaultEndpoints() endpoints {
	return endpoints{
		authBaseURL:          "https://login.account.rakuten.com",
		memberIDBaseURL:      "https://member.id.rakuten.co.jp",
		guestBFFBaseURL:      "https://app-ichiba-gateway.rakuten.co.jp/mobile-bff/",
		authedBFFBaseURL:     "https://mobileapp-gateway.rakuten.co.jp/mobile-bff/",
		cartBaseURL:          "https://sp.cart.step.rakuten.co.jp",
		cartAddURL:           "https://direct.step.rakuten.co.jp/rms/mall/cartAdd/",
		checkoutAPIBaseURL:   "https://ui-api.cart.step.rakuten.co.jp",
		challengerAPIBaseURL: "https://challenger.api.global.rakuten.com/v1.0",
	}
}

// Provider handles Rakuten Ichiba (rakuten.co.jp).
type Provider struct{}

// Name returns "rakuten".
func (p *Provider) Name() string { return providerName }

// DetectCost returns DetectCostFree — Rakuten handles are matched by string.
func (p *Provider) DetectCost() shop.DetectCost { return shop.DetectCostFree }

// Detect recognizes the "rakuten" alias and supported rakuten.co.jp domains or URLs.
func (p *Provider) Detect(_ context.Context, handle string) (*shop.StoreInfo, error) {
	if !rakutenHandle(handle) {
		return nil, nil
	}

	info := storeInfo()

	return &info, nil
}

// Store creates a Rakuten Ichiba Store instance after validating handle.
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

// New creates a Rakuten Ichiba Store using configDir for auth state I/O and
// client for HTTP requests. A nil client uses a browser-impersonating mimic
// transport with httpTimeout. A supplied client is shallow-copied and never
// mutated.
func New(configDir string, client *http.Client) (*Store, error) {
	if client == nil {
		tr, err := defaultMimicTransport()
		if err != nil {
			return nil, shop.Errorf(shop.ErrInternal, "init rakuten http transport: %v", err)
		}
		client = &http.Client{
			Transport: tr,
			Timeout:   httpTimeout,
		}
	} else {
		copied := *client
		client = &copied
		if client.Timeout == 0 {
			client.Timeout = httpTimeout
		}
	}

	// Never mutate a caller-supplied cookie jar or follow cross-origin redirects
	// that could replay DPoP headers or POSTed token payloads.
	client.Jar = nil
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

	s := &Store{
		handle:    canonicalDomain,
		configDir: configDir,
		client:    client,
		endpoints: defaultEndpoints(),
		tokenSem:  make(chan struct{}, 1),
		now:       time.Now,
	}
	s.cart = &cartImpl{store: s}

	return s, nil
}

// defaultMimicTransport reuses one shared browser-impersonating transport pool
// across Store instances created with a nil *http.Client.
var defaultMimicTransport = sync.OnceValues(newMimicTransport)

func newMimicTransport() (mimic.Transport, error) {
	profile, err := chromium.New(chromium.Config{
		Brand:    chromium.Chrome,
		Version:  mimicChromeVersion,
		Platform: chromium.Android,
	})
	if err != nil {
		return nil, err
	}
	var base *http.Transport
	if dt, ok := http.DefaultTransport.(*http.Transport); ok && dt != nil {
		base = dt.Clone()
	} else {
		base = &http.Transport{Proxy: http.ProxyFromEnvironment}
	}
	return mimic.NewTransport(mimic.Config{
		Profile: profile,
		HTTP:    base,
	})
}

// Store implements shop.Store for Rakuten Ichiba.
type Store struct {
	handle    string
	configDir string
	client    *http.Client
	endpoints endpoints
	cart      *cartImpl

	// tokenSem serializes /sso/token calls while respecting context cancellation
	// so mu is never held across network I/O.
	tokenSem chan struct{}

	// placeOrderMu serializes PlaceOrder calls on this Store to prevent
	// concurrent double-commits of /order/commit.
	placeOrderMu sync.Mutex

	challengeProvider ChallengeProvider

	mu  sync.Mutex
	now func() time.Time
}

func storeInfo() shop.StoreInfo {
	return shop.StoreInfo{
		Name:     "Rakuten Ichiba",
		Domain:   canonicalDomain,
		Provider: providerName,
		Country:  "JP",
		Currency: "JPY",
	}
}

// Info returns metadata for Rakuten Ichiba.
func (s *Store) Info() shop.StoreInfo { return storeInfo() }

// Cart returns the cart singleton for this store.
func (s *Store) Cart() shop.Cart { return s.cart }

// Capabilities returns Rakuten's supported feature set.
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
