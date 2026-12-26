<div align="center">

<img src="assets/banner.png" alt="shop" width="100%">

# shop

**Shopping from your terminal. Any store. One interface. Just `shop`.**

[![Go](https://img.shields.io/badge/Go-1.25+-00ADD8?style=flat&logo=go&logoColor=white)](https://go.dev)
[![License](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![Platform](https://img.shields.io/badge/Platform-macOS%20%7C%20Linux%20%7C%20Windows-lightgrey)]()

A multi-store shopping CLI with a unified interface. Search products, read reviews, manage your cart, and place real orders — all from your terminal with structured JSON.

---

**Search** · **Product Details** · **Reviews** · **Variants** · **Offers** · **Cart** · **Checkout** · **Order** · **Tracking**

</div>

---

## What is this?

`shop` is a single-binary CLI that gives you programmatic access to online stores through their internal APIs — the same APIs their own apps use. Store integrations use direct HTTP requests with native authentication. Shipment tracking works independently, without a store login or API key.

```bash
# Search from your terminal
$ shop search "sony wf-1000xm5" | jq '.products[0] | {title, price, rating}'
{
  "title": "Sony WF-1000XM5 Wireless Earbuds",
  "price": { "amount": 22800, "currency": "USD" },
  "rating": { "average": 4.5, "count": 12847 }
}
```

Commands output structured JSON by default. Same interface regardless of store. Pipe to `jq`, feed to scripts, build automations — or use `--text` for a human-readable view.

---

## Features

|                                                     |                                                    |                                                      |
| :-------------------------------------------------- | :------------------------------------------------- | :--------------------------------------------------- |
| 🔍 **Product Search**                               | 📦 **Full Product Details**                        | 🌳 **Variant Trees**                                 |
| Filters, sorting, pagination, price ranges, ratings | Specs, features, images, descriptions, seller info | Every color, size, and configuration mapped to ASINs |
| ⭐ **Customer Reviews**                             | 🏷️ **Multi-Seller Offers**                         | 🛒 **Cart Management**                               |
| Sort by recent/helpful/rating, filter by stars      | All available sellers, conditions, and prices      | Add, remove, view, clear — full cart lifecycle       |
| 💳 **Real Checkout**                                | 📍 **Address & Payment**                           | 🌍 **6 Amazon Regions**                              |
| Preview orders, auto-select fastest shipping        | List saved addresses and payment methods           | US, UK, DE, JP, CA, AU — same binary                 |

---

## Quick Start

### Install

```bash
go install github.com/saucesteals/shop/cmd/shop@latest
```

### Authenticate

```bash
# Step 1: Start the auth flow
$ shop login amazon
{
  "status": "challenge",
  "challenge": {
    "type": "device_code",
    "code": "A4K7X2",
    "url": "https://www.amazon.com/code",
    "expiresIn": 600
  }
}

# Step 2: Complete the challenge, then run again
$ shop login amazon
{
  "status": "authenticated",
  "account": { "id": "A2F0K..." }
}
```

### Use as an AI agent skill

`shop skill` prints the embedded `SKILL.md` to stdout — pipe it anywhere to enable autonomous shopping for your AI agent:

```bash
# OpenClaw
mkdir -p ~/.openclaw/workspace/skills/shop
shop skill > ~/.openclaw/workspace/skills/shop/SKILL.md

# Claude Code
shop skill > .claude/shop.md
```

The skill teaches the agent every command, flag, and workflow — search, cart, checkout, order — so it can shop on your behalf.

### Set your default store

```bash
shop config set defaults.store amazon
```

### Search → Cart → Buy

```bash
# Find what you want
shop search "usb-c cable" --sort price_low --min-rating 4.0

# Get the details
shop product B0D1XD1ZV3

# Check the variants
shop variants B0D1XD1ZV3

# Read the reviews
shop reviews B0D1XD1ZV3 --sort helpful

# Add to cart
shop cart add B0D1XD1ZV3

# Preview checkout
shop checkout

# Place the order
shop order place <checkout-id>
```

That's the full flow. Search to doorstep, never leaving the terminal.

---

## How It Works

### Provider Architecture

Each store is implemented as a **provider** that reverse-engineers the store's public APIs. Providers normalize their upstream responses into a common JSON interface.

### Amazon Provider

The Amazon provider speaks **TVSS** (TV Shopping Service) — the internal API behind Amazon's Fire TV Shopping app at `tvss.amazon.com`.

```
┌──────────┐     device-code auth     ┌──────────────────┐
│          │ ◄──────────────────────► │  Amazon Auth API │
│   shop   │                          └──────────────────┘
│   CLI    │     TVSS JSON API        ┌──────────────────┐
│          │ ◄──────────────────────► │  tvss.amazon.com │
└──────────┘                          └──────────────────┘
```

**Authentication** uses Amazon's device-code pairing flow — the same mechanism Fire TV uses. You get a code, enter it at `amazon.com/code`, and the CLI registers as a device on your account. No passwords ever touch the CLI.

**Product data** comes from TVSS endpoints that return richly typed JSON — prices in minor units, structured variant dimensions, review distributions, full merchant info, and availability details.

**Search** uses Amazon's mobile search for ASIN discovery and ranking, then enriches results through TVSS for structured data.

### Rakuten Ichiba Provider

The Rakuten Ichiba provider talks directly to Rakuten's Mobile BFF (`app-ichiba-gateway.rakuten.co.jp` / `mobileapp-gateway.rakuten.co.jp`) and web cart/checkout endpoints (`(direct|ui-api|sp).step.rakuten.co.jp`) over a browser-impersonating `mimic` transport.

```
┌──────────┐     direct HTTP auth        ┌─────────────────────────────┐
│          │ ◄─────────────────────────► │  login.account.rakuten.com  │
│          │                             └─────────────────────────────┘
│   shop   │      Mobile BFF (JSON)      ┌─────────────────────────────┐
│   CLI    │ ◄─────────────────────────► │  app-ichiba / mobileapp BFF │
│          │                             └─────────────────────────────┘
│          │  Cart & Checkout Web APIs   ┌─────────────────────────────┐
│          │ ◄─────────────────────────► │  (direct|ui-api|sp).step... │
└──────────┘                             └─────────────────────────────┘
```

**Authentication** supports direct `username=` + `password=` login over HTTP as well as a non-blocking OAuth challenge + `callback=` flow for 2FA/passkey accounts. Catalog reads (`search`, `product`, `variants`, `reviews`, `offers`) work without login; account, cart, and checkout require `shop login rakuten`.

### The approach

- **No API keys** — stores don't offer public product APIs. We don't need them.
- **Structured output** — API and HTML responses are normalized into JSON for scripts and agents.
- **Direct HTTP** — every catalog, auth, cart, and checkout call uses direct HTTP requests with zero browser automation.
- **Native auth** — authenticated as a real device on your account, per-provider.

---

## Command Reference

### Auth

```bash
shop login <store>       # Start or complete auth flow
shop logout <store>      # Revoke credentials and clear tokens
shop whoami              # Check current auth state
```

Auth is provider-specific — each store uses its native auth mechanism (device code, OAuth, etc.). Run `login` twice: first call returns a challenge, second call (after completing it) finishes auth. State persists in `~/.config/shop/auth/` with `0600` permissions.

### Search

```bash
shop search "protein powder"
shop search "headphones" --sort price_low --min-price 2000 --max-price 15000
shop search "laptop" --min-rating 4.0 --category Electronics
shop search "keyboard" --filter brand=Keychron --page 2
shop search "desk" --store facebook --filter latitude=30.2677 --filter longitude=-97.7475 --filter radius=15mi
```

> **Prices are in cents** (minor units). `--min-price 2000` = $20.00.

<details>
<summary><strong>Search flags</strong></summary>

- `--sort` — `relevance`, `price_low`, `price_high`, `rating`, `newest`, `best_seller`
- `--page` — Page number (default 1)
- `--page-size` — Results per page
- `--cursor` — Optional continuation token; support and pagination constraints are validated by the provider
- `--min-price` — Minimum price in minor units (cents)
- `--max-price` — Maximum price in minor units (cents)
- `--min-rating` — Minimum average rating (e.g. `4.0`)
- `--category` — Category filter (provider-specific)
- `--filter` — Arbitrary `key=value` filter (repeatable). Facebook Marketplace uses paired `latitude`/`longitude`, plus `radius`, `days_since_listed`, and `shipping`.

</details>

### Facebook Marketplace

Anonymous search and listing details (read-only — no login, cart, or checkout).

- Requires `--filter latitude=<lat>` and `--filter longitude=<lng>`. Optional: `radius=` (miles, or `km` suffix; default 65 km), `days_since_listed=1..365`, `shipping=true`.
- `--sort newest` queries local-pickup listings and disables shipping unless `--filter shipping=true`. `--min-price` and `--max-price` apply.
- Search responses include `nextCursor`; pass `--cursor` with the same query/filters to continue (cannot be combined with `--page`; cursor responses report `page: 0`). Numbered `--page` pagination also works.

```bash
shop search "desk" --store facebook --filter latitude=30.2677 --filter longitude=-97.7475 --filter radius=15mi
shop search "desk" --store facebook --sort newest --filter latitude=30.2677 --filter longitude=-97.7475 --filter days_since_listed=1
shop search "desk" --store facebook --filter latitude=30.2677 --filter longitude=-97.7475 --filter radius=15mi --page 2
shop product 2643088989483257 --store facebook
```

<details>
<summary><strong>Example output</strong></summary>

```json
{
  "products": [
    {
      "id": "B0D1XD1ZV3",
      "title": "Sony WF-1000XM5 Wireless Earbuds",
      "url": "https://www.amazon.com/dp/B0D1XD1ZV3",
      "price": { "amount": 22800, "currency": "USD" },
      "rating": { "average": 4.5, "count": 12847 },
      "availability": { "status": "in_stock" },
      "badge": "best_seller"
    }
  ],
  "total": 16,
  "page": 1,
  "hasMore": true
}
```

</details>

### Rakuten Ichiba

Full shopping support for `rakuten.co.jp` (`--store rakuten` or `rakuten.co.jp`) with whole-JPY pricing.

- **Auth**: `shop login rakuten username=<email> password=<pass>`, or `shop login rakuten` + `callback='<redirect-url>'` for 2FA/passkey accounts (`force=true` to re-authenticate). Catalog reads work without login.
- **Search**: supports `--filter` keys `free_shipping`, `out_of_stock`, `super_deal`, `filters`, `shop_id`/`shop_code`, `region`, `condition`, `excluded_keyword`, `tags`, and `brand_tags`. Page size defaults to `30` (max `60`); max page `1000`; `--cursor` returns `not_supported`.
- **Reviews**: `--sort recent|helpful|rating` (max `--page-size 30`, max `--page 100`).
- **Checkout**: uses account defaults automatically; override `--address`, `--payment`, `--shipping`, or `--coupon` with IDs returned by `addresses`, `payments`, and `checkout`. `addresses` and `payments` require an item in the cart. 3DS2 challenges return `store_error` with `details.requires3DS` and `details.redirectUrl`.

```bash
shop login rakuten username=<email> password=<pass>

shop search "matcha" --store rakuten --min-price 1000 --filter free_shipping=true
shop product <product-id> --store rakuten
shop cart add <product-id> --store rakuten
shop checkout --store rakuten
shop order place <checkout-id> --store rakuten
```

### Product Details

```bash
shop product B0D1XD1ZV3
```

Returns the full product record: title, brand, price, list price, images, specs, features, description, seller info, availability, and variant metadata. Pass any product ID returned by `shop search`.

### Variants

```bash
shop variants B0D1XD1ZV3
```

Returns variant dimensions (Color, Size, etc.) with all options and a `combinations` array mapping dimension values to product IDs and prices.

### Reviews

```bash
shop reviews B0D1XD1ZV3
shop reviews B0D1XD1ZV3 --sort recent --rating 5 --page 2
```

Returns product-wide aggregate ratings and paginated reviews. On Amazon, a truncated review body sets `attributes.possiblyTruncated`.

<details>
<summary><strong>Review flags</strong></summary>

- `--sort` — `recent`, `helpful`, or `rating` (provider-dependent; Amazon supports `recent`/`helpful`)
- `--rating` — Filter to specific star rating (1–5)
- `--page` / `--page-size` — Pages 1–100; page size 1–100 on Amazon (default 10), 1–30 on Rakuten (default 20).

</details>

### Offers

```bash
shop offers B0D1XD1ZV3
shop offers B0D1XD1ZV3 --condition used_good
```

Returns seller offers for a product, including condition and pricing.

<details>
<summary><strong>Offer flags</strong></summary>

- `--condition` — `new`, `used_like_new`, `used_good`, `used_fair`, `refurbished`
- `--page` / `--page-size` — Pagination

</details>

### Cart

```bash
shop cart add B0D1XD1ZV3              # Add 1 unit
shop cart add B0D1XD1ZV3 --qty 3     # Add 3 units
shop cart add B0D1XD1ZV3 --offer '<offer-id>' # Add a specific offer returned by `shop offers`
shop cart view                        # View cart with subtotal
shop cart remove B0D1XD1ZV3           # Remove item
shop cart clear                       # Empty the cart
```

All cart commands return the full cart snapshot with items and subtotal.

`--offer` is provider-neutral: pass an offer ID returned by `shop offers` for
the same product. Omit it to let the store choose its default offer.

Go callers can pass `&shop.CartAddOptions{OfferID: offerID}` to select an
offer, or `nil` to use the provider-selected default.

### Checkout & Order

```bash
shop checkout
shop order place <checkout-id>
```

`shop checkout` returns totals, selected address/payment/shipping, available options, and a `checkoutId`. If the cart changes before `shop order place <checkout-id>`, placement fails with `cart_changed`.

<details>
<summary><strong>Checkout flags</strong></summary>

- `--address` — Shipping address ID
- `--payment` — Payment method ID
- `--shipping` — Shipping option ID
- `--coupon` — Coupon/promo code

</details>

### Shipment Tracking

Look up a package without choosing a store or signing in:

```bash
shop track <tracking-number>
shop track <tracking-number> --pretty
shop track <tracking-number> | jq '.events[0]'
```

Returns the tracking number, source, tracking URL, `fetchedAt`, optional `expectedDelivery`, and scan events (`date`, `time`, `description`, `location`).

Save packages locally under `state/shipments/<tracking-number>.json`:

```bash
shop track add <tracking-number> --label "Desk equipment" \
  --merchant "Example Store" --order-id "ORDER001" --note "Office delivery"
shop track list                       # Active + delivered today (offline)
shop track list --all                 # Include older deliveries
shop track refresh --delivered-since 2026-01-01
shop track refresh                    # Refresh active + delivered today
shop track refresh <tracking-number>  # Refresh one saved shipment
shop track remove <tracking-number>
```

- Supports USPS (via Stamps), UPS, 12- or 15-digit FedEx, GOFO US (`GFUS` + 14 digits), and Yanwen Express (`YWE` + 14 digits). Unsupported formats return `not_supported`.
- `track <number>` looks up scans without saving. `add` saves local metadata only (duplicates return `invalid_input`). `remove` is idempotent.
- `list` and batch `refresh` default to undelivered shipments plus deliveries dated today; use `--all` or `--delivered-since YYYY-MM-DD` to widen the filter.
- `refresh` returns `{total, refreshed, failed, shipments}`. Failed entries retain their previous snapshot with `refreshed: false` and an `error` object, exiting `51` on partial failure. `--timeout` applies to the whole batch; `--store` is ignored.

### Account

```bash
shop addresses                        # List saved shipping addresses
shop payments                         # List saved payment methods
```

### Stores

```bash
shop stores                           # List all known stores
shop stores --provider amazon         # Filter by provider
shop store info                       # Current store details + capabilities
shop capabilities                     # What the store supports
```

---

## Global Flags

- `-s, --store` — Target store (name or domain). Default: config value or `SHOP_STORE` env.
- `--json` — Force compact JSON output
- `--pretty` — Force pretty-printed JSON output
- `--text` — Human-readable output (cannot be combined with `--json` or `--pretty`)
- `--config` — Config directory path (default `~/.config/shop/`)
- `--timeout` — Request timeout (default `30s`)

---

## Output Format

Data commands output **JSON to stdout by default**: pretty-printed when interactive,
compact when piped. Override with `--json` or `--pretty`. Existing JSON fields,
exit codes, and saved state are unchanged.

Use `--text` for plain, human-readable output. It works even when redirected. Set an environment default in your shell:

```bash
export SHOP_OUTPUT=text
```

`SHOP_OUTPUT` accepts `text`, `json` (compact), or `pretty` (indented JSON).
Precedence is explicit output flags, then `SHOP_OUTPUT`, then saved JSON
formatting preferences. For example, `shop track list --json` still emits JSON
when `SHOP_OUTPUT=text`. An explicit false flag such as `--text=false` disables
the environment/config output default for that invocation. Unset or empty
`SHOP_OUTPUT` keeps the existing behavior; invalid values are rejected unless
an explicit output flag overrides them. Help, completion,
and `shop skill` keep their native output.

```bash
shop search "coffee" --text
shop product <product-id> --text
shop cart view --text
shop track list --text
shop track refresh --text
```

Text views show product IDs and links, prices with currency codes, pagination
hints, checkout totals and warnings, and shipment estimates separately from scan
times. Failed refreshes identify the previous saved data as not refreshed.
Empty collections are explicit. No colors, terminal control sequences, or
terminal-width-dependent layouts are emitted.

For example, a saved shipment with no scans yet:

```text
Saved shipments (1)

Desk equipment
  Tracking: <tracking-number>
  Merchant: Example Store
  Status: Not refreshed yet
```

Text is a display format, not a stable scripting interface. Use JSON for all
fields, including provider-specific attributes, and for parsing.

```bash
# Pretty in terminal
shop search "coffee"

# Compact for piping (auto-detected)
shop search "coffee" | jq '.products[] | {title, price}'

# Force compact
shop search "coffee" --json
```

### Money

All prices use **minor units** (cents). Never floating point.

```json
{ "amount": 2999, "currency": "USD" }
```

`2999` = $29.99. For JPY, minor units = whole yen. Text output displays these as
`USD 29.99` and `JPY 2999`, respectively. Unrecognized currency codes retain an
explicit minor-unit amount rather than assuming a decimal scale.

### Errors

Errors use structured JSON on stderr by default. With `--text`, errors are plain
text on stderr and retain the same exit codes. A partially failed tracking
refresh still prints its summary to stdout before the error.

Default error format:

```json
{
  "code": "auth_required",
  "message": "not authenticated; run 'shop login --store amazon' first"
}
```

<details>
<summary><strong>Error code reference</strong></summary>

- `auth_required` (exit 10) — Not authenticated
- `auth_expired` (exit 11) — Session expired
- `auth_failed` (exit 12) — Authentication rejected
- `auth_timeout` (exit 13) — Auth flow timed out
- `store_not_found` (exit 20) — Unknown store
- `not_supported` (exit 21) — Operation not supported
- `not_found` (exit 30) — Product/resource not found
- `out_of_stock` (exit 31) — Product unavailable
- `cart_empty` (exit 40) — Cart has no items
- `cart_changed` (exit 41) — Cart changed since checkout preview
- `quantity_limit` (exit 42) — Exceeds store limit
- `rate_limited` (exit 50) — Too many requests
- `store_error` (exit 51) — Store-side error
- `upstream_error` (exit 51) — Tracking source did not provide usable history; does not imply the package is invalid
- `network` (exit 60) — Network failure
- `invalid_input` (exit 2) — Bad arguments
- `config_error` (exit 3) — Config read/write failure
- `internal` (exit 1) — Unexpected error

</details>

---

## Configuration

```
~/.config/shop/
├── config.json          # User settings
├── registry.json        # Store → provider mapping
├── auth/
│   └── amazon.json      # Auth state (0600 permissions)
└── state/
    ├── <store>/        # Store-scoped checkout and order state
    └── shipments/      # Attribution and tracking snapshots (0600 permissions)
```

```bash
shop config set defaults.store amazon
shop config set defaults.timeout 60s
shop config get defaults.store
shop config list
```

### Store Resolution

When you pass `--store amazon`, the CLI resolves it through:

1. **Registry** — exact alias or domain match in `registry.json`
2. **Auto-discovery** — providers probe the domain (sorted by cost, cheapest first)
3. **Cache** — discovered stores are saved for future lookups
4. **Fail** — `store_not_found` error

Also accepts raw domains (`amazon.co.uk`, `amazon.de`), `SHOP_STORE` env var, or the config default.

---

## Architecture

### Provider Abstraction

`shop` is built on a provider interface. Each store is a self-contained provider that implements the same interface:

```
                    ┌─────────────────────────────────────────┐
                    │              shop.Store                 │
                    │                                         │
                    │  Login · Search · Product · Reviews     │
                    │  Offers · Variants · Cart · Checkout    │
                    │  PlaceOrder · Addresses · Payments      │
                    └──────────────────┬──────────────────────┘
                                       │
                    ┌──────────────────┴──────────────────────┐
                    │          amazon.Store                   │
                    │                                         │
                    │  TVSS API ←→ tvss.amazon.com            │
                    │  Device auth ←→ api.amazon.com          │
                    │                                         │
                    │  US · UK · DE · JP · CA · AU            │
                    └─────────────────────────────────────────┘
```

Providers self-register via `init()` and a `shop.Register()` call. The resolution layer discovers them automatically — zero wiring:

```go
// provider/amazon/amazon.go
func init() {
    shop.Register(&Provider{})
}

// cmd/shop/main.go
import _ "github.com/saucesteals/shop/provider/amazon"
```

### Library Usage

Create one configured client for shopping and tracking. An empty `ConfigDir` uses
`~/.config/shop`; an explicit directory isolates configuration, authentication,
and saved shipments. `New` reads defaults from `config.json` without creating
files. Shopping aliases
are loaded only when opening a store; tracking does not depend on `registry.json`.
Shopping providers still register through direct imports.

```go
import (
    "context"
    "time"

    "github.com/saucesteals/shop"
    "github.com/saucesteals/shop/tracking"

    _ "github.com/saucesteals/shop/provider/amazon"
)

func refresh(ctx context.Context, configDir string) ([]tracking.Result, error) {
    client, err := shop.New(shop.Options{ConfigDir: configDir})
    if err != nil {
        return nil, err
    }
    return client.Tracking().RefreshAll(ctx, tracking.RefreshOptions{
        Timeout: 35 * time.Second,
    })
}

func openStore(ctx context.Context, client *shop.Client) (shop.Store, error) {
    return client.Store(ctx, "amazon")
}
```

`client.Store(ctx, "")` uses the configured default store. Both shopping and
tracking use the same absolute `client.ConfigDir()`. `client.Tracking()` returns
the same reusable service, with all five supported carriers wired by default;
tracking does not require a shopping login or provider import.

#### Shipment tracking

The service owns its tracker and saved records under `state/shipments/`:

- `Track(ctx, number)` retrieves a snapshot **without saving it**.
- `Add(ctx, shipment)` creates a saved record; duplicate errors preserve `os.ErrExist`.
- `Get(ctx, number)` reads one record; missing errors preserve `os.ErrNotExist`.
- `Update(ctx, shipment)` replaces a record while preserving its original `AddedAt`.
- `List(ctx, filter)` reads records offline. The default includes active shipments and deliveries dated today; `Filter{All: true}` includes all records and `DeliveredSince` accepts a `time.Time` calendar date.
- `Remove(ctx, number)` removes local state and ignores missing records.
- `Refresh(ctx, number)` refreshes one saved shipment regardless of age. On failure it returns the previous record when available, alongside the error.
- `RefreshAll(ctx, options)` returns `[]Result{Shipment, Err}`. Individual failures do not abort the batch; cancellation returns partial results and a top-level error. Check both result errors and the returned error.

Successful refreshes persist the full snapshot. Failed lookups never replace saved
history. Writes are atomic, but read-modify-write operations are not cross-process
transactions. Unknown delivery statuses or dates remain eligible for polling.
`Snapshot.Latest()` returns the newest scan, or nil for an empty snapshot.

By default, tracking's HTTP client uses `defaults.timeout` from configuration (30
seconds when unset). `Options.HTTPClient` overrides that transport and timeout;
the client is reused without mutation, and UPS isolates cookies per lookup.
Contexts control operation deadlines, and `RefreshOptions.Timeout` gives each
shipment an independent allowance. The earliest applicable deadline wins.
Shopping providers continue to manage their own HTTP transports.

For standalone tracking or custom routing, use
`tracking.New(configDir, trackingClient)` with a `tracking.NewRegistry(...)` or
another `tracking.Tracker`. Direct clients remain available in `tracking/ups`,
`tracking/stamps`, `tracking/fedex`, `tracking/gofo`, and `tracking/yanwen`, each
with `New(*http.Client)`. The configured Shop client uses the built-in registry;
no registration is
required for normal tracking use.

Tracking failures support `errors.Is(err, tracking.ErrRateLimited)` and the other
tracking categories. Use `errors.As` with `*tracking.Error` for HTTP status, retry
hints, and carrier diagnostics. Storage failures retain `os.ErrExist` and
`os.ErrNotExist`; contexts retain cancellation and deadline errors.

Compact JSON summaries belong to the CLI, not library results. Change-only
notifications should compare scans and ETA, not `FetchedAt`. Compare against
`List(ctx, tracking.Filter{All: true})` to catch late delivery updates even after
selection stops further polling.

### Adding a New Provider

1. Create `provider/<name>/` implementing `shop.Provider`, `shop.Store`, and `shop.Cart`
2. Call `shop.Register(&Provider{})` in `init()`
3. Add a blank import in `cmd/shop/main.go`

That's it. No config files, no factory registration, no dependency injection. The provider exists and the CLI finds it.

### Shipment Tracking Providers

Tracking providers are separate from shopping stores. Each implements `tracking.Provider`: `Track` retrieves a snapshot and `Carriers` declares the typed carrier IDs it handles. `tracking.NewRegistry` builds the routing map and rejects duplicate handlers or undeclared carrier IDs.

`shop.New` wires built-in clients once. Standalone tracking services can use a custom registry. Number detection lives in `tracking.DetectCarrier`, not in the CLI or individual providers. Unknown formats and carriers without a registered handler return `not_supported`; a selected provider's error is returned without silently switching sources.

To add a tracking provider, implement the interface and include it in the application's registry. A new carrier also needs a declared ID and a documented number-format detection rule. Numeric detection is heuristic: FedEx currently accepts 12- and 15-digit formats, not every FedEx service format.

---

## Supported Stores

### Amazon

6 regions, full feature support:

| Store        | Domain          | Currency |
| :----------- | :-------------- | :------- |
| 🇺🇸 Amazon US | `amazon.com`    | USD      |
| 🇬🇧 Amazon UK | `amazon.co.uk`  | GBP      |
| 🇩🇪 Amazon DE | `amazon.de`     | EUR      |
| 🇯🇵 Amazon JP | `amazon.co.jp`  | JPY      |
| 🇨🇦 Amazon CA | `amazon.ca`     | CAD      |
| 🇦🇺 Amazon AU | `amazon.com.au` | AUD      |

```bash
shop search "coffee" --store amazon.co.jp
shop search "kaffee" --store amazon.de
```

### Rakuten Ichiba

| Store             | Domain          | Currency | Support      |
| :---------------- | :-------------- | :------- | :----------- |
| 🇯🇵 Rakuten Ichiba | `rakuten.co.jp` | JPY      | Full support |

More providers coming. The `shop.Provider` interface is all you need to add one.

---

## License

MIT

<sub>Built with ⚡ Jarvis</sub>
