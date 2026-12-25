package rakuten

import (
	"compress/gzip"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/saucesteals/shop"
)

func TestProviderMetaAndDetect(t *testing.T) {
	p := &Provider{}
	if got := p.Name(); got != "rakuten" {
		t.Fatalf("Name() = %q, want %q", got, "rakuten")
	}
	if got := p.DetectCost(); got != shop.DetectCostFree {
		t.Fatalf("DetectCost() = %v, want %v", got, shop.DetectCostFree)
	}

	validHandles := []string{
		"rakuten",
		"RAKUTEN",
		"  rakuten.co.jp  ",
		"rakuten.co.jp",
		"www.rakuten.co.jp",
		"ichiba.rakuten.co.jp",
		"item.rakuten.co.jp",
		"search.rakuten.co.jp",
		"sp.cart.step.rakuten.co.jp",
		"cart.step.rakuten.co.jp",
		"https://rakuten.co.jp",
		"http://www.rakuten.co.jp/category/",
		"https://item.rakuten.co.jp/shopname/item123/?s-id=test",
	}

	for _, h := range validHandles {
		info, err := p.Detect(context.Background(), h)
		if err != nil {
			t.Errorf("Detect(%q) unexpected error: %v", h, err)
			continue
		}
		if info == nil {
			t.Errorf("Detect(%q) = nil, want StoreInfo", h)
			continue
		}
		if info.Name != "Rakuten Ichiba" || info.Domain != "rakuten.co.jp" || info.Provider != "rakuten" || info.Country != "JP" || info.Currency != "JPY" {
			t.Errorf("Detect(%q) = %+v, unexpected StoreInfo", h, info)
		}
	}

	invalidHandles := []string{
		"",
		"   ",
		"amazon.co.jp",
		"rakuten.com",
		"evilrakuten.co.jp",
		"rakuten.co.jp.evil.com",
		"books.rakuten.co.jp",
		"https://rakuten.co.jp:443",
		"https://rakuten.co.jp:8080/path",
		"https://user@rakuten.co.jp",
		"https://user:pass@www.rakuten.co.jp",
		"ftp://rakuten.co.jp",
		"javascript://rakuten.co.jp",
	}

	for _, h := range invalidHandles {
		info, err := p.Detect(context.Background(), h)
		if err != nil {
			t.Errorf("Detect(%q) unexpected error: %v", h, err)
		}
		if info != nil {
			t.Errorf("Detect(%q) = %+v, want nil", h, info)
		}
	}
}

func TestProviderStoreAndNewClientIsolation(t *testing.T) {
	p := &Provider{}
	if _, err := p.Store(context.Background(), "amazon.co.jp", t.TempDir()); !shop.IsStoreNotFound(err) {
		t.Fatalf("Store(invalid) error = %v, want ErrStoreNotFound", err)
	}

	st, err := p.Store(context.Background(), "item.rakuten.co.jp", t.TempDir())
	if err != nil {
		t.Fatalf("Store(valid) unexpected error: %v", err)
	}
	if info := st.Info(); info.Domain != "rakuten.co.jp" || info.Provider != "rakuten" {
		t.Fatalf("Info() = %+v, unexpected", info)
	}
	if caps := st.Capabilities(); caps != (shop.Capabilities{}) {
		t.Fatalf("Capabilities() = %+v, want zero Capabilities in Stage 1", caps)
	}

	custom := &http.Client{Timeout: 0}
	store, err := New(t.TempDir(), custom)
	if err != nil {
		t.Fatalf("New(custom) error: %v", err)
	}
	if custom.Timeout != 0 {
		t.Fatalf("New mutated caller's http.Client Timeout to %v", custom.Timeout)
	}
	if store.client.Timeout != httpTimeout {
		t.Fatalf("store.client.Timeout = %v, want %v", store.client.Timeout, httpTimeout)
	}
}

func TestUnsupportedStubs(t *testing.T) {
	s, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New() error: %v", err)
	}
	ctx := context.Background()

	checks := []struct {
		name string
		err  error
	}{
		{"Search", func() error { _, err := s.Search(ctx, &shop.SearchQuery{Query: "tea"}); return err }()},
		{"Product", func() error { _, err := s.Product(ctx, "shop:123"); return err }()},
		{"Offers", func() error { _, err := s.Offers(ctx, "shop:123", nil); return err }()},
		{"Reviews", func() error { _, err := s.Reviews(ctx, "shop:123", nil); return err }()},
		{"Variants", func() error { _, err := s.Variants(ctx, "shop:123"); return err }()},
		{"Checkout", func() error { _, err := s.Checkout(ctx, nil); return err }()},
		{"PlaceOrder", func() error { _, err := s.PlaceOrder(ctx, "chk-1"); return err }()},
		{"Addresses", func() error { _, err := s.Addresses(ctx); return err }()},
		{"PaymentMethods", func() error { _, err := s.PaymentMethods(ctx); return err }()},
		{"Cart.Add", func() error { _, err := s.Cart().Add(ctx, "shop:123", 1, nil); return err }()},
		{"Cart.Remove", func() error { _, err := s.Cart().Remove(ctx, "shop:123"); return err }()},
		{"Cart.View", func() error { _, err := s.Cart().View(ctx); return err }()},
		{"Cart.Clear", func() error { _, err := s.Cart().Clear(ctx); return err }()},
	}

	for _, tc := range checks {
		if !shop.IsNotSupported(tc.err) {
			t.Errorf("%s error = %v, want ErrNotSupported", tc.name, tc.err)
		}
	}
}

func TestDPoPAndPKCE(t *testing.T) {
	seed, pub, err := generateKeyPair()
	if err != nil {
		t.Fatalf("generateKeyPair() error: %v", err)
	}
	if len(seed) != ed25519.SeedSize {
		t.Fatalf("len(seed) = %d, want %d", len(seed), ed25519.SeedSize)
	}
	if len(pub) != ed25519.PublicKeySize {
		t.Fatalf("len(pub) = %d, want %d", len(pub), ed25519.PublicKeySize)
	}

	priv := ed25519.NewKeyFromSeed(seed)

	// Verify r10_cepk exact format: "1a\x00" + 32-byte pubkey = 35 raw bytes = 47 base64url chars.
	cepk := publicKeyExchangeFormat(pub)
	if len(cepk) != 47 {
		t.Fatalf("len(r10_cepk) = %d, want 47", len(cepk))
	}
	rawCEPK, err := base64.RawURLEncoding.DecodeString(cepk)
	if err != nil {
		t.Fatalf("decode r10_cepk: %v", err)
	}
	if len(rawCEPK) != 35 {
		t.Fatalf("len(raw r10_cepk) = %d, want 35", len(rawCEPK))
	}
	if rawCEPK[0] != '1' || rawCEPK[1] != 'a' || rawCEPK[2] != 0x00 {
		t.Fatalf("r10_cepk prefix = %x, want 316100", rawCEPK[:3])
	}
	if string(rawCEPK[3:]) != string(pub) {
		t.Fatalf("r10_cepk trailing bytes do not match Ed25519 public key")
	}

	fixedNow := time.Unix(1735000000, 0).UTC()
	uuidv4Re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

	for _, tc := range []struct {
		name  string
		nonce string
	}{
		{"without nonce", ""},
		{"with nonce", "server-nonce-abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proof, err := buildDPoPProof(priv, http.MethodPost, "https://login.account.rakuten.com/sso/token?foo=bar#frag", tc.nonce, fixedNow)
			if err != nil {
				t.Fatalf("buildDPoPProof() error: %v", err)
			}

			parts := strings.Split(proof, ".")
			if len(parts) != 3 {
				t.Fatalf("JWT parts = %d, want 3", len(parts))
			}

			hdrBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
			if err != nil {
				t.Fatalf("decode header: %v", err)
			}
			var hdr dpopHeader
			if err := json.Unmarshal(hdrBytes, &hdr); err != nil {
				t.Fatalf("unmarshal header: %v", err)
			}
			if hdr.Typ != "dpop+jwt" || hdr.Alg != "EdDSA" || hdr.JWK.Kty != "OKP" || hdr.JWK.Crv != "Ed25519" {
				t.Fatalf("unexpected header: %+v", hdr)
			}
			if hdr.JWK.X != base64.RawURLEncoding.EncodeToString(pub) {
				t.Fatalf("jwk.x = %q, want %q", hdr.JWK.X, base64.RawURLEncoding.EncodeToString(pub))
			}

			payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
			if err != nil {
				t.Fatalf("decode payload: %v", err)
			}
			var rawClaims map[string]any
			if err := json.Unmarshal(payloadBytes, &rawClaims); err != nil {
				t.Fatalf("unmarshal payload: %v", err)
			}
			if _, hasATH := rawClaims["ath"]; hasATH {
				t.Fatalf("dpop claims must never include ath")
			}
			if tc.nonce == "" {
				if _, hasNonce := rawClaims["nonce"]; hasNonce {
					t.Fatalf("dpop claims must omit nonce when empty")
				}
			} else {
				if got, _ := rawClaims["nonce"].(string); got != tc.nonce {
					t.Fatalf("dpop nonce = %q, want %q", got, tc.nonce)
				}
			}
			if got, _ := rawClaims["htm"].(string); got != http.MethodPost {
				t.Fatalf("dpop htm = %q, want POST", got)
			}
			if got, _ := rawClaims["htu"].(string); got != "https://login.account.rakuten.com/sso/token" {
				t.Fatalf("dpop htu = %q, want stripped URL", got)
			}
			if got, _ := rawClaims["iat"].(float64); int64(got) != fixedNow.Unix() {
				t.Fatalf("dpop iat = %v, want %d", got, fixedNow.Unix())
			}
			if jti, _ := rawClaims["jti"].(string); !uuidv4Re.MatchString(jti) {
				t.Fatalf("dpop jti = %q, not valid UUIDv4", jti)
			}

			sig, err := base64.RawURLEncoding.DecodeString(parts[2])
			if err != nil {
				t.Fatalf("decode sig: %v", err)
			}
			signingInput := parts[0] + "." + parts[1]
			if !ed25519.Verify(pub, []byte(signingInput), sig) {
				t.Fatalf("ed25519.Verify failed for DPoP proof")
			}
		})
	}

	// Verify PKCE S256 correctness.
	verifier, challenge, err := generatePKCE()
	if err != nil {
		t.Fatalf("generatePKCE() error: %v", err)
	}
	rawVerifier, err := base64.RawURLEncoding.DecodeString(verifier)
	if err != nil || len(rawVerifier) != 32 {
		t.Fatalf("verifier decoded len = %d, err = %v, want 32 bytes", len(rawVerifier), err)
	}
	sum := sha256.Sum256([]byte(verifier))
	wantChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if challenge != wantChallenge {
		t.Fatalf("challenge = %q, want %q", challenge, wantChallenge)
	}

	state1, err := generateState()
	if err != nil {
		t.Fatalf("generateState() error: %v", err)
	}
	state2, err := generateState()
	if err != nil {
		t.Fatalf("generateState() error: %v", err)
	}
	if state1 == state2 || len(state1) == 0 {
		t.Fatalf("generateState() produced non-unique or empty values: %q vs %q", state1, state2)
	}
}

func TestDoBFFGuestAndErrorMapping(t *testing.T) {
	t.Run("207 multi-status success and headers", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				t.Errorf("method = %s, want POST", r.Method)
			}
			if r.URL.Path != "/mobile-bff/item/get/v1/" {
				t.Errorf("path = %s, want /mobile-bff/item/get/v1/", r.URL.Path)
			}
			if got := r.Header.Get("x-clientid"); got != clientID {
				t.Errorf("x-clientid = %q, want %q", got, clientID)
			}
			if got := r.Header.Get("Accept-Language"); got != "ja-JP" {
				t.Errorf("Accept-Language = %q, want ja-JP", got)
			}
			if got := r.Header.Get("User-Agent"); got != ichibaAppUserAgent {
				t.Errorf("User-Agent = %q, want %q", got, ichibaAppUserAgent)
			}
			if got := r.Header.Get("Authorization"); got != "" {
				t.Errorf("unexpected Authorization header on guest request: %q", got)
			}

			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusMultiStatus)
			_, _ = w.Write([]byte(`{"status":"partial","body":{"itemInfo":{"data":{"title":"Matcha"}}}}`))
		}))
		defer srv.Close()

		s, err := New(t.TempDir(), srv.Client())
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		s.endpoints.guestBFFBaseURL = srv.URL + "/mobile-bff/"

		var out struct {
			Title string `json:"title"`
		}
		req := bffEnvelopeRequest{
			Common: bffCommon{Include: []string{"itemInfo"}},
		}
		if err := s.doBFFGuest(context.Background(), "item/get/v1/", req, "itemInfo", &out); err != nil {
			t.Fatalf("doBFFGuest() error: %v", err)
		}
		if out.Title != "Matcha" {
			t.Fatalf("out.Title = %q, want Matcha", out.Title)
		}
	})

	t.Run("feature error code mapping", func(t *testing.T) {
		cases := []struct {
			code     int
			wantCode shop.ErrorCode
		}{
			{401, shop.ErrAuthRequired},
			{403, shop.ErrStoreError},
			{404, shop.ErrNotFound},
			{429, shop.ErrRateLimited},
			{400, shop.ErrInvalidInput},
			{500, shop.ErrStoreError},
			{503, shop.ErrStoreError},
		}

		for _, tc := range cases {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusMultiStatus)
				_ = json.NewEncoder(w).Encode(bffEnvelopeResponse{
					Status: "error",
					Body: map[string]bffFeatureResponse{
						"feat": {Error: &bffError{Code: tc.code, Message: "boom"}},
					},
				})
			}))

			s, _ := New(t.TempDir(), srv.Client())
			s.endpoints.guestBFFBaseURL = srv.URL + "/mobile-bff/"

			err := s.doBFFGuest(context.Background(), "test/", nil, "feat", nil)
			srv.Close()

			se, ok := err.(*shop.Error)
			if !ok {
				t.Fatalf("code %d: expected *shop.Error, got %T (%v)", tc.code, err, err)
			}
			if se.Code != tc.wantCode {
				t.Errorf("code %d: got ErrorCode %q, want %q", tc.code, se.Code, tc.wantCode)
			}
		}
	})

	t.Run("truncateBody caps at 256 bytes without splitting UTF-8", func(t *testing.T) {
		short := []byte("hello")
		if got := truncateBody(short); got != "hello" {
			t.Fatalf("truncateBody(short) = %q, want hello", got)
		}
		long := []byte(strings.Repeat("x", 300))
		got := truncateBody(long)
		if !strings.HasSuffix(got, "...(truncated)") || len(got) != 256+len("...(truncated)") {
			t.Fatalf("truncateBody(long) len=%d, suffix=%v", len(got), strings.HasSuffix(got, "...(truncated)"))
		}
		jp := []byte(strings.Repeat("楽天市場", 40)) // 4*3=12 bytes per repeat -> 480 bytes
		gotJP := truncateBody(jp)
		if !utf8.ValidString(gotJP) {
			t.Fatalf("truncateBody(jp) produced invalid UTF-8: %q", gotJP)
		}
		if !strings.HasSuffix(gotJP, "...(truncated)") {
			t.Fatalf("truncateBody(jp) missing suffix")
		}
	})

	t.Run("gzip response decoding with DisableCompression transport", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Content-Encoding", "gzip")
			gz := gzip.NewWriter(w)
			_, _ = gz.Write([]byte(`{"status":"SUCCESS","body":{"feat":{"data":{"ok":true}}}}`))
			_ = gz.Close()
		}))
		defer srv.Close()

		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.DisableCompression = true
		s, err := New(t.TempDir(), &http.Client{Transport: tr})
		if err != nil {
			t.Fatalf("New() error: %v", err)
		}
		s.endpoints.guestBFFBaseURL = srv.URL + "/mobile-bff/"

		var out struct {
			OK bool `json:"ok"`
		}
		if err := s.doBFFGuest(context.Background(), "gz/", nil, "feat", &out); err != nil {
			t.Fatalf("doBFFGuest gzip error: %v", err)
		}
		if !out.OK {
			t.Fatal("expected ok=true from gzipped BFF response")
		}
	})

	t.Run("envelope json omits empty common and features", func(t *testing.T) {
		raw, err := json.Marshal(bffEnvelopeRequest{
			Common: bffCommon{Include: []string{"memberPointInfo"}},
		})
		if err != nil {
			t.Fatalf("marshal error: %v", err)
		}
		if string(raw) != `{"common":{"include":["memberPointInfo"]}}` {
			t.Fatalf("marshaled = %s, unexpected", raw)
		}
	})
}
