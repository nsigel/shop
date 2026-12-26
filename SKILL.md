---
name: shop
description: >
  Multi-store shopping CLI. Search products, check prices, compare items, read reviews, manage
  carts, place orders, and track packages via the `shop` CLI. Supports Amazon (US/UK/DE/JP/CA/AU),
  Rakuten Ichiba (rakuten.co.jp), and Facebook Marketplace (read-only).
---

# shop

JSON on stdout, errors on stderr. Pass `--json` when parsing (overrides `SHOP_OUTPUT=text`). `--text` is for human display.

Prices are minor units: cents for USD/EUR/GBP/CAD/AUD (`2999` = $29.99), whole yen for JPY (`2999` = ¥2,999).

## Auth

Auth is per-store and saved in `~/.config/shop/auth/`. On `auth_required` (exit 10) or `auth_expired` (exit 11), re-run login.

**Amazon** (device code — run twice):
```bash
shop login amazon   # returns .challenge.url and .challenge.code
shop login amazon   # run again after user authorizes
```

**Rakuten Ichiba** (`-s rakuten`; catalog reads need no login):
```bash
# Password login
shop login rakuten username='<email>' password='<password>'

# OAuth callback (for 2FA/passkey accounts; pass force=true to re-auth)
shop login rakuten
shop login rakuten callback='<redirect-url>'

# If checkout returns auth_expired with details.checkoutAuthUrl
shop login rakuten checkout_callback='<redirect-url>'
```

```bash
shop whoami -s <store>
shop logout <store>
```

## Global Flags

```
-s, --store <name>   # target store (default: config or $SHOP_STORE)
--json               # compact JSON
--pretty             # pretty JSON
--text               # human-readable output (incompatible with --json/--pretty)
--timeout <dur>      # request timeout (default 30s)
--config <path>      # config and local state directory
```

Set a default store: `shop config set defaults.store amazon`. `SHOP_OUTPUT` accepts `text`, `json`, or `pretty` (explicit flags override it).

## Commands

### Search

```bash
shop search "protein powder"
shop search "usb-c cable" --sort price_low --page 2
shop search "headphones" --min-price 2000 --max-price 10000 --min-rating 4.0
shop search "desk" -s facebook --filter latitude=30.2677 --filter longitude=-97.7475 --filter radius=15mi
```

Flags: `--sort` (`relevance|price_low|price_high|rating|newest|best_seller`), `--page`, `--page-size`, `--cursor`, `--min-price`, `--max-price`, `--min-rating`, `--category`, `--filter key=value` (repeatable).

- **Facebook Marketplace**: requires `--filter latitude=` and `--filter longitude=`. Optional `radius=` (miles or `km` suffix), `days_since_listed=1..365`, `shipping=true`. `--sort newest` disables shipping unless `--filter shipping=true`. Use `--cursor` with `.nextCursor` (not with `--page`).
- **Rakuten Ichiba**: `--filter` accepts `free_shipping`, `out_of_stock`, `super_deal`, `shop_id`/`shop_code`, `region`, `condition`, `excluded_keyword`, `tags`, `brand_tags`, `filters`. Page size up to `60`, max page `1000`, no `--cursor`.

Response: `.products[]` (`id`, `title`, `price`, `rating`, `url`, `badge`, `availability`), `.hasMore`.

### Product Details

```bash
shop product <product-id>
```

Pass an `.id` from `shop search` (or a Facebook listing URL). Returns `title`, `brand`, `price`, `listPrice`, `rating`, `images`, `specs`, `features`, `description`, `seller`, `availability`, `variantInfo`.

### Variants

```bash
shop variants <product-id>
```

Use when a product has options (color, size, etc.). Returns `.dimensions[]` (each option + optional swatch `.imageUrl`) and `.combinations[]` (`{ productId, values, price, available }`).

```bash
# Find product ID for a specific option
shop variants B0C33XXS56 | jq -r '.combinations[] | select(.values.Color == "Silver") | .productId'
```

### Reviews

```bash
shop reviews <product-id>
shop reviews <product-id> --sort recent --rating 5 --page 2
```

Flags: `--sort` (`recent|helpful` on Amazon; `recent|helpful|rating` on Rakuten), `--rating` (`1-5`), `--page` (`1-100`), `--page-size` (`1-100` Amazon, `1-30` Rakuten).

Aggregate `.rating` is product-wide even when filtering by `--rating`. On Amazon, a truncated review body sets `attributes.possiblyTruncated`.

### Offers

```bash
shop offers <product-id>
shop offers <product-id> --condition used_good
```

Flags: `--condition` (`new|used_like_new|used_good|used_fair|refurbished`), `--page`, `--page-size`. Pass an offer's `.id` to `shop cart add --offer`.

### Cart

```bash
shop cart add <product-id>
shop cart add <product-id> --qty 3
shop cart add <product-id> --offer '<offer-id>'
shop cart view
shop cart remove <product-id>
shop cart clear
```

All cart commands return `.items[]` and `.subtotal`. Omit `--offer` to use the store default.

### Checkout

```bash
shop checkout
shop checkout --address <id> --payment <id> --shipping <id> --coupon <code>
```

Uses the store's default address, payment, and shipping unless overridden. Pass IDs returned by `shop addresses`, `shop payments`, and `shop checkout` (`.shippingOptions[].id`, `.attributes.shopShippingOptions` for multi-shop carts, `.attributes.availableCoupons` for coupons). Returns `checkoutId`, items, totals, selected address/payment/shipping, options, and warnings.

### Place Order

```bash
shop order place <checkout-id>
```

Confirm with the user before running. Fails with `cart_changed` (exit 41) if the cart changed after checkout. If `store_error` includes `details.requires3DS` and `details.redirectUrl`, share `redirectUrl` with the user to complete verification.

### Shipment Tracking

Works without `--store` or login. Supports USPS, UPS, 12/15-digit FedEx, GOFO US (`GFUS` + 14 digits), and Yanwen (`YWE` + 14 digits).

```bash
shop track <tracking-number>
shop track add <tracking-number> --label "Desk" --merchant "Store" --order-id "ORD1" --note "Office"
shop track list                         # active + delivered today (offline)
shop track list --all                   # all saved shipments
shop track refresh                      # refresh active + delivered today
shop track refresh --delivered-since 2026-01-01
shop track refresh <tracking-number>
shop track remove <tracking-number>
```

- `track <number>` looks up scans without saving. `add` saves local metadata only (duplicates return `invalid_input`). `remove` is idempotent.
- `refresh` returns `{total, refreshed, failed, shipments}`. Failed entries retain their previous snapshot with `refreshed: false` and an `error` object (exit 51 on partial failure).
- Report latest scan, date/time (preserve timezone offsets if given), location, link, and `expectedDelivery` only when present.

### Account & Stores

```bash
shop addresses
shop payments
shop stores
shop store info
```

## Search → Buy Pipeline

```bash
ID=$(shop search "thing" | jq -r '.products[0].id')
shop product "$ID"
shop cart add "$ID"
CID=$(shop checkout | jq -r '.checkoutId')
# confirm with user first
shop order place "$CID"
```

## Error Codes

Stderr JSON: `{"code": "...", "message": "..."}`.

- `10` `auth_required` / `11` `auth_expired` — re-login
- `30` `not_found` / `31` `out_of_stock`
- `40` `cart_empty` / `41` `cart_changed` — re-run `shop checkout`
- `42` `quantity_limit`
- `50` `rate_limited` — back off; honor `details.retryAfter` if set
- `51` `store_error` / `upstream_error` — check `details.requires3DS` + `details.redirectUrl` on `order place`
- `2` `invalid_input`

## Presenting Results to Users

Format for humans instead of dumping JSON.

**Product (markdown):**
```
**[Sony WF-1000XM5](https://amazon.com/dp/B0C33XXS56)** — $248.00
⭐ 4.0 (5,813 reviews) · In Stock · Prime
https://m.media-amazon.com/images/I/example.jpg
```
- Post `.imageUrl` on its own line so Discord/Telegram auto-embed it.
- Search lists: 3–5 results max unless asked for more, one line each.
- Omit `listPrice` (unless >10% off), `specs`, `description`, and `features` unless requested.
- Plain-text surfaces: same layout without markdown links.

**Checkout:** show items, shipping, tax, total, address, and payment method, then ask for confirmation before `order place`.

**Reviews:** show 2–3 max by default, top helpful first.

## Gotchas

- `addresses` and `payments` require at least one item in the cart on Amazon and Rakuten.
- `cart clear` clears the store cart on the server.
- Facebook Marketplace is read-only.
