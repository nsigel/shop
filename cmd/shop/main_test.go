package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/saucesteals/shop"
	"github.com/saucesteals/shop/internal/cli"
	"github.com/saucesteals/shop/internal/config"
)

// runCLI executes cli.New() with args against an isolated configDir, capturing
// everything written to os.Stdout and cmd.OutOrStdout() without touching any
// real user config or live network.
func runCLI(t *testing.T, configDir string, args ...string) (string, error) {
	t.Helper()

	// Clear host environment defaults so tests are deterministic.
	t.Setenv("SHOP_OUTPUT", "")
	t.Setenv("SHOP_STORE", "")

	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w

	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		_, copyErr := io.Copy(&buf, r)
		done <- copyErr
	}()

	writerClosed := false
	readerClosed := false
	defer func() {
		os.Stdout = origStdout
		if !writerClosed {
			_ = w.Close()
			<-done
		}
		if !readerClosed {
			_ = r.Close()
		}
	}()

	root := cli.New()
	root.SetOut(w)
	root.SetErr(io.Discard)
	fullArgs := append([]string{"--config", configDir}, args...)
	root.SetArgs(fullArgs)

	execErr := root.Execute()

	os.Stdout = origStdout
	writerClosed = true
	if closeErr := w.Close(); closeErr != nil {
		t.Fatalf("close stdout pipe writer: %v", closeErr)
	}
	copyErr := <-done
	readerClosed = true
	if closeErr := r.Close(); closeErr != nil {
		t.Fatalf("close stdout pipe reader: %v", closeErr)
	}
	if copyErr != nil {
		t.Fatalf("read captured stdout: %v", copyErr)
	}

	return buf.String(), execErr
}

func assertAllRakutenCapabilities(t *testing.T, caps shop.Capabilities) {
	t.Helper()
	want := shop.Capabilities{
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
	if caps != want {
		t.Fatalf("capabilities = %+v, want all 10 enabled (%+v)", caps, want)
	}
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
				t.Fatalf("shop store info -s %s --json error: %v", handle, err)
			}

			var got storeInfoResp
			if err := json.Unmarshal([]byte(out), &got); err != nil {
				t.Fatalf("unmarshal store info JSON (%q): %v", out, err)
			}

			if got.Name != "Rakuten Ichiba" {
				t.Errorf("name = %q, want %q", got.Name, "Rakuten Ichiba")
			}
			if got.Domain != "rakuten.co.jp" {
				t.Errorf("domain = %q, want %q", got.Domain, "rakuten.co.jp")
			}
			if got.Provider != "rakuten" {
				t.Errorf("provider = %q, want %q", got.Provider, "rakuten")
			}
			if got.Country != "JP" {
				t.Errorf("country = %q, want %q", got.Country, "JP")
			}
			if got.Currency != "JPY" {
				t.Errorf("currency = %q, want %q", got.Currency, "JPY")
			}
			assertAllRakutenCapabilities(t, got.Capabilities)

			// Verify auto-discovery populated registry.json and `shop stores --provider rakuten --json` returns it.
			storesOut, err := runCLI(t, cfgDir, "stores", "--provider", "rakuten", "--json")
			if err != nil {
				t.Fatalf("shop stores --provider rakuten --json error: %v", err)
			}

			var entries []config.RegistryEntry
			if err := json.Unmarshal([]byte(storesOut), &entries); err != nil {
				t.Fatalf("unmarshal stores JSON (%q): %v", storesOut, err)
			}
			if len(entries) != 1 {
				t.Fatalf("len(entries) = %d, want 1 (output: %s)", len(entries), storesOut)
			}
			entry := entries[0]
			if entry.Alias != handle || entry.Domain != "rakuten.co.jp" || entry.Provider != "rakuten" || entry.Country != "JP" || entry.Currency != "JPY" {
				t.Fatalf("registry entry = %+v, unexpected", entry)
			}
		})
	}
}

func TestRakutenCapabilitiesFormats(t *testing.T) {
	cfgDir := t.TempDir()

	t.Run("compact_json", func(t *testing.T) {
		out, err := runCLI(t, cfgDir, "capabilities", "-s", "rakuten", "--json")
		if err != nil {
			t.Fatalf("shop capabilities -s rakuten --json error: %v", err)
		}
		trimmed := strings.TrimSpace(out)
		if strings.Contains(trimmed, "\n") {
			t.Errorf("expected single-line compact JSON output, got:\n%s", out)
		}

		var caps shop.Capabilities
		if err := json.Unmarshal([]byte(trimmed), &caps); err != nil {
			t.Fatalf("unmarshal compact capabilities JSON: %v", err)
		}
		assertAllRakutenCapabilities(t, caps)
	})

	t.Run("pretty_json", func(t *testing.T) {
		out, err := runCLI(t, cfgDir, "capabilities", "-s", "rakuten", "--pretty")
		if err != nil {
			t.Fatalf("shop capabilities -s rakuten --pretty error: %v", err)
		}
		if !strings.Contains(out, "\n  \"search\": true") {
			t.Errorf("expected pretty-printed JSON output, got:\n%s", out)
		}

		var caps shop.Capabilities
		if err := json.Unmarshal([]byte(out), &caps); err != nil {
			t.Fatalf("unmarshal capabilities JSON: %v", err)
		}
		assertAllRakutenCapabilities(t, caps)
	})

	t.Run("text", func(t *testing.T) {
		out, err := runCLI(t, cfgDir, "capabilities", "-s", "rakuten", "--text")
		if err != nil {
			t.Fatalf("shop capabilities -s rakuten --text error: %v", err)
		}
		for _, wantToken := range []string{
			"Supported:",
			"search",
			"reviews",
			"offers",
			"variants",
			"cart",
			"checkout",
			"addresses",
			"payment methods",
			"shipping options",
			"coupons",
		} {
			if !strings.Contains(out, wantToken) {
				t.Errorf("capabilities --text output missing %q:\n%s", wantToken, out)
			}
		}
	})
}

func TestSkillIncludesRakutenGuidance(t *testing.T) {
	cfgDir := t.TempDir()

	out, err := runCLI(t, cfgDir, "skill")
	if err != nil {
		t.Fatalf("shop skill error: %v", err)
	}

	for _, want := range []string{
		"rakuten.co.jp",
		"checkout_callback",
		"<shopId>:<itemId>",
		"card:<cardId>",
		"method:<paymentId>",
		"<methodId>:<carrierId>",
		"requires3DS",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("shop skill output missing %q", want)
		}
	}
}

func TestRakutenWhoAmIUnauthenticatedOffline(t *testing.T) {
	cfgDir := t.TempDir()

	out, err := runCLI(t, cfgDir, "whoami", "-s", "rakuten", "--json")
	if err == nil {
		t.Fatalf("expected ErrAuthRequired on fresh config, got nil error with output: %q", out)
	}
	if !shop.IsAuthRequired(err) {
		t.Fatalf("expected ErrAuthRequired, got: %v", err)
	}
	var se *shop.Error
	if !errors.As(err, &se) {
		t.Fatalf("expected *shop.Error, got %T (%v)", err, err)
	}
	if se.Code != shop.ErrAuthRequired {
		t.Errorf("error code = %q, want %q", se.Code, shop.ErrAuthRequired)
	}
	if code := shop.ExitCode(err); code != 10 {
		t.Errorf("exit code = %d, want 10", code)
	}
	if !strings.Contains(se.Message, "shop login") {
		t.Errorf("error message = %q, want mention of 'shop login'", se.Message)
	}
	if out != "" {
		t.Errorf("expected empty stdout on auth_required error, got %q", out)
	}
}
