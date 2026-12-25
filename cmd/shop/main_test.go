package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/saucesteals/shop"
	"github.com/saucesteals/shop/internal/cli"
	"github.com/saucesteals/shop/internal/config"
)

var wantRakutenCapabilities = shop.Capabilities{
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

// runCLI executes cli.New() against an isolated configDir, capturing stdout.
func runCLI(t *testing.T, configDir string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("SHOP_OUTPUT", "")
	t.Setenv("SHOP_STORE", "")

	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w

	var (
		buf        bytes.Buffer
		copyErr    error
		finishOnce sync.Once
	)
	done := make(chan struct{})
	go func() {
		_, copyErr = io.Copy(&buf, r)
		close(done)
	}()

	finish := func() {
		finishOnce.Do(func() {
			os.Stdout = origStdout
			_ = w.Close()
			<-done
			_ = r.Close()
		})
	}
	defer finish()

	root := cli.New()
	root.SetOut(w)
	root.SetErr(io.Discard)
	root.SetArgs(append([]string{"--config", configDir}, args...))

	execErr := root.Execute()
	finish()
	if copyErr != nil {
		t.Fatalf("read captured stdout: %v", copyErr)
	}
	return buf.String(), execErr
}

func TestRakutenStoreInfoAndAutoDiscovery(t *testing.T) {
	type storeInfoResp struct {
		shop.StoreInfo
		Capabilities shop.Capabilities `json:"capabilities"`
	}

	for _, handle := range []string{"rakuten", "rakuten.co.jp", "item.rakuten.co.jp"} {
		t.Run("store_info_"+handle, func(t *testing.T) {
			cfgDir := t.TempDir()

			out, err := runCLI(t, cfgDir, "store", "info", "-s", handle, "--json")
			if err != nil {
				t.Fatalf("store info -s %s: %v", handle, err)
			}

			var got storeInfoResp
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("unmarshal store info (%q): %v", out, err)
			}
			if got.Name != "Rakuten Ichiba" || got.Domain != "rakuten.co.jp" ||
				got.Provider != "rakuten" || got.Country != "JP" || got.Currency != "JPY" {
				t.Fatalf("StoreInfo = %+v, unexpected", got.StoreInfo)
			}
			if got.Capabilities != wantRakutenCapabilities {
				t.Fatalf("capabilities = %+v, want %+v", got.Capabilities, wantRakutenCapabilities)
			}

			storesOut, err := runCLI(t, cfgDir, "stores", "--provider", "rakuten", "--json")
			if err != nil {
				t.Fatalf("stores --provider rakuten: %v", err)
			}

			var entries []config.RegistryEntry
			if err := json.Unmarshal([]byte(storesOut), &entries); err != nil {
				t.Fatalf("unmarshal stores (%q): %v", storesOut, err)
			}
			if len(entries) != 1 {
				t.Fatalf("len(entries) = %d, want 1 (%s)", len(entries), storesOut)
			}
			e := entries[0]
			if e.Alias != handle || e.Domain != "rakuten.co.jp" ||
				e.Provider != "rakuten" || e.Country != "JP" || e.Currency != "JPY" {
				t.Fatalf("registry entry = %+v, unexpected", e)
			}
		})
	}
}

func TestRakutenCapabilitiesFormats(t *testing.T) {
	cfgDir := t.TempDir()

	t.Run("compact_json", func(t *testing.T) {
		out, err := runCLI(t, cfgDir, "capabilities", "-s", "rakuten", "--json")
		if err != nil {
			t.Fatalf("capabilities --json: %v", err)
		}
		trimmed := strings.TrimSpace(out)
		if strings.Contains(trimmed, "\n") {
			t.Errorf("expected single-line JSON, got:\n%s", out)
		}
		var caps shop.Capabilities
		if err := json.Unmarshal([]byte(trimmed), &caps); err != nil {
			t.Fatalf("unmarshal capabilities: %v", err)
		}
		if caps != wantRakutenCapabilities {
			t.Fatalf("capabilities = %+v, want %+v", caps, wantRakutenCapabilities)
		}
	})

	t.Run("pretty_json", func(t *testing.T) {
		out, err := runCLI(t, cfgDir, "capabilities", "-s", "rakuten", "--pretty")
		if err != nil {
			t.Fatalf("capabilities --pretty: %v", err)
		}
		if !strings.Contains(out, "\n  \"search\": true") {
			t.Errorf("expected pretty-printed JSON, got:\n%s", out)
		}
		var caps shop.Capabilities
		if err := json.Unmarshal([]byte(out), &caps); err != nil {
			t.Fatalf("unmarshal capabilities: %v", err)
		}
		if caps != wantRakutenCapabilities {
			t.Fatalf("capabilities = %+v, want %+v", caps, wantRakutenCapabilities)
		}
	})

	t.Run("text", func(t *testing.T) {
		out, err := runCLI(t, cfgDir, "capabilities", "-s", "rakuten", "--text")
		if err != nil {
			t.Fatalf("capabilities --text: %v", err)
		}
		for _, tok := range []string{
			"Supported:", "search", "reviews", "offers", "variants",
			"cart", "checkout", "addresses", "payment methods", "shipping options", "coupons",
		} {
			if !strings.Contains(out, tok) {
				t.Errorf("capabilities --text missing %q:\n%s", tok, out)
			}
		}
	})
}

func TestSkillIncludesRakutenGuidance(t *testing.T) {
	out, err := runCLI(t, t.TempDir(), "skill")
	if err != nil {
		t.Fatalf("shop skill: %v", err)
	}
	for _, anchor := range []string{"rakuten.co.jp", "checkout_callback", "JPY", "<shopId>:<itemId>"} {
		if !strings.Contains(out, anchor) {
			t.Errorf("shop skill output missing %q", anchor)
		}
	}
}

func TestRakutenWhoAmIUnauthenticatedOffline(t *testing.T) {
	out, err := runCLI(t, t.TempDir(), "whoami", "-s", "rakuten", "--json")
	if !shop.IsAuthRequired(err) {
		t.Fatalf("whoami error = %v (stdout=%q), want ErrAuthRequired", err, out)
	}
	var se *shop.Error
	if !errors.As(err, &se) || se.Code != shop.ErrAuthRequired {
		t.Fatalf("expected *shop.Error(auth_required), got %T (%v)", err, err)
	}
	if code := shop.ExitCode(err); code != 10 {
		t.Errorf("exit code = %d, want 10", code)
	}
	if !strings.Contains(se.Message, "shop login") {
		t.Errorf("error message = %q, want mention of 'shop login'", se.Message)
	}
	if out != "" {
		t.Errorf("expected empty stdout on auth_required, got %q", out)
	}
}

func TestRakutenLoginChallengeAndValidationCLI(t *testing.T) {
	t.Run("non-interactive login returns RIAM PKCE challenge without launching a browser", func(t *testing.T) {
		t.Setenv("SHOP_NO_BROWSER", "1")
		cfgDir := t.TempDir()
		out, err := runCLI(t, cfgDir, "login", "rakuten", "--json")
		if err != nil {
			t.Fatalf("login rakuten: %v", err)
		}
		var res shop.LoginResult
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			t.Fatalf("unmarshal login result (%q): %v", out, err)
		}
		if res.Authenticated || res.Challenge == nil ||
			!strings.Contains(res.Challenge.URL, "client_id=ichiba_android_long") ||
			!strings.Contains(res.Challenge.Message, "browser=true") {
			t.Fatalf("unexpected login challenge: %+v", res)
		}
	})

	t.Run("unsupported cred key returns invalid_input", func(t *testing.T) {
		_, err := runCLI(t, t.TempDir(), "login", "rakuten", "cookies=Rz=nope", "--json")
		var se *shop.Error
		if !errors.As(err, &se) || se.Code != shop.ErrInvalidInput {
			t.Fatalf("login rakuten cookies=... err = %v, want ErrInvalidInput", err)
		}
	})
}
