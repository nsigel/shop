package rakuten

import (
	"cmp"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

type cookieKey struct {
	name   string
	domain string // normalized lowercase without leading dot, or ""
	path   string // normalized path starting with "/"
}

type sessionCookie struct {
	cookie   storedCookie
	hostOnly bool
}

// reconcileAuthCookies reconciles RIAM Rz/Ra/Rb against checkout-scoped or
// persisted cookies in cs.cookies. Expired entries are removed; stale, older,
// or session-only auth cookies lose to RIAM; strictly fresher checkout-scoped
// auth cookies are kept and replace base .rakuten.co.jp ONLY when they are
// domain-scoped (!hostOnly) and cover both cartBaseURL and checkoutAPIBaseURL.
// It returns the base .rakuten.co.jp keys written with RIAM values.
func (cs *cartSession) reconcileAuthCookies(auth *authState) []cookieKey {
	if auth == nil {
		return nil
	}

	entries := []struct{ name, val, expiry string }{
		{"Rz", strings.TrimSpace(auth.RzCookie), auth.RzExpiry},
		{"Ra", strings.TrimSpace(auth.RaCookie), auth.RaExpiry},
		{"Rb", strings.TrimSpace(auth.RbCookie), auth.RbExpiry},
	}

	now := cs.store.now()
	var baseReplaced []cookieKey

	for _, e := range entries {
		if e.val == "" || !validStoredCookie(e.name, e.val) {
			continue
		}

		hasFresherCovering := false
		for k, sc := range cs.cookies {
			if k.name != e.name {
				continue
			}
			var existingExp time.Time
			if parsed, ok := parseCookieExpiry(sc.cookie.Expires); ok {
				if !parsed.After(now) {
					delete(cs.cookies, k)
					continue
				}
				existingExp = parsed
			}
			if isCheckoutAuthCookieFresher(existingExp, e.val, e.expiry) {
				if cs.coversCheckoutBases(sc) {
					hasFresherCovering = true
				}
				continue
			}
			delete(cs.cookies, k)
		}

		if !hasFresherCovering {
			baseKey := cookieKey{name: e.name, domain: canonicalDomain, path: "/"}
			cs.cookies[baseKey] = sessionCookie{
				cookie: storedCookie{Name: e.name, Value: e.val, Domain: "." + canonicalDomain, Path: "/", Expires: e.expiry, Secure: true},
			}
			baseReplaced = append(baseReplaced, baseKey)
		}
	}

	return baseReplaced
}

func isCheckoutAuthCookieFresher(cookieExp time.Time, riamVal, riamExpiry string) bool {
	if strings.TrimSpace(riamVal) == "" {
		return true
	}
	if cookieExp.IsZero() {
		return false
	}
	if riamExp, err := time.Parse(time.RFC3339, riamExpiry); err == nil {
		return cookieExp.After(riamExp)
	}
	return true
}

func (cs *cartSession) coversCheckoutBases(sc sessionCookie) bool {
	if sc.hostOnly || normalizeCookieDomain(sc.cookie.Domain) == "" || normalizeCookiePath(sc.cookie.Path) != "/" {
		return false
	}
	if cs.cartOrigin == nil || cs.apiOrigin == nil || cs.cartOrigin.Host == "" || cs.apiOrigin.Host == "" {
		return false
	}
	cartRoot := &url.URL{Scheme: cs.cartOrigin.Scheme, Host: cs.cartOrigin.Host, Path: "/"}
	apiRoot := &url.URL{Scheme: cs.apiOrigin.Scheme, Host: cs.apiOrigin.Host, Path: "/"}
	return cs.cookieMatchesURL(sc, cartRoot) && cs.cookieMatchesURL(sc, apiRoot)
}

func (cs *cartSession) addStoredCookie(c storedCookie) {
	name := strings.TrimSpace(c.Name)
	val := strings.TrimSpace(c.Value)
	if !validStoredCookie(name, val) {
		return
	}
	path := normalizeCookiePath(c.Path)
	rawDom := strings.TrimSpace(c.Domain)
	keyDom := normalizeCookieDomain(rawDom)
	hostOnly := rawDom != "" && !strings.HasPrefix(rawDom, ".")
	storedDom := rawDom
	if keyDom != "" && !hostOnly {
		storedDom = "." + keyDom
	}
	cs.cookies[cookieKey{name: name, domain: keyDom, path: path}] = sessionCookie{
		cookie: storedCookie{
			Name: name, Value: val, Domain: storedDom, Path: path,
			Expires: c.Expires, Secure: c.Secure, HttpOnly: c.HttpOnly,
		},
		hostOnly: hostOnly,
	}
}

// absorbSetCookies parses raw Set-Cookie headers via http.ParseSetCookie while
// preserving quoted cookie values (e.g. cart-key="...") verbatim and tracking
// structured Domain, Path, Expires, Secure, and HttpOnly attributes so scoped
// deletions never clobber cookies on other domains or paths.
func (cs *cartSession) absorbSetCookies(reqURL *url.URL, headers []string) (setKeys, deletedKeys []cookieKey) {
	now := cs.store.now()
	for _, raw := range headers {
		parsed, err := http.ParseSetCookie(raw)
		if err != nil {
			continue
		}

		val := parsed.Value
		if parsed.Quoted {
			val = `"` + val + `"`
		}

		path := parsed.Path
		if !strings.HasPrefix(path, "/") {
			path = defaultCookiePath(reqURL)
		}

		var keyDomain, storedDomain string
		var hostOnly bool
		if norm := normalizeCookieDomain(parsed.Domain); norm != "" {
			if reqURL != nil && !cs.cookieDomainMatchesHost(norm, normalizeHost(reqURL.Hostname())) {
				continue
			}
			keyDomain, storedDomain = norm, "."+norm
		} else if reqURL != nil && reqURL.Hostname() != "" {
			host := normalizeHost(reqURL.Hostname())
			keyDomain, storedDomain, hostOnly = host, host, true
		}

		key := cookieKey{name: parsed.Name, domain: keyDomain, path: path}

		// Per RFC 6265, Max-Age takes precedence over Expires.
		var expiresStr string
		switch {
		case parsed.MaxAge < 0:
			delete(cs.cookies, key)
			deletedKeys = append(deletedKeys, key)
			continue
		case parsed.MaxAge > 0:
			const maxSeconds = 10 * 365 * 24 * 3600
			expiresStr = now.Add(time.Duration(min(parsed.MaxAge, maxSeconds)) * time.Second).UTC().Format(time.RFC3339)
		default:
			expTime := parsed.Expires
			if expTime.IsZero() && parsed.RawExpires != "" {
				expTime = parseFallbackSetCookieExpires(parsed.RawExpires)
			}
			if !expTime.IsZero() {
				if !expTime.After(now) {
					delete(cs.cookies, key)
					deletedKeys = append(deletedKeys, key)
					continue
				}
				expiresStr = expTime.UTC().Format(time.RFC3339)
			}
		}

		cs.cookies[key] = sessionCookie{
			cookie: storedCookie{
				Name: parsed.Name, Value: val, Domain: storedDomain, Path: path,
				Expires: expiresStr, Secure: parsed.Secure, HttpOnly: parsed.HttpOnly,
			},
			hostOnly: hostOnly,
		}
		setKeys = append(setKeys, key)
	}
	return setKeys, deletedKeys
}

// parseFallbackSetCookieExpires handles non-RFC1123 Set-Cookie Expires dates
// that http.ParseSetCookie leaves unparsed (such as single-digit day dates).
func parseFallbackSetCookieExpires(raw string) time.Time {
	for _, layout := range []string{"Mon, 2-Jan-2006 15:04:05 MST", "Mon, 2 Jan 2006 15:04:05 MST", time.RFC850, time.ANSIC} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

func (cs *cartSession) exportCookies() []storedCookie { return cs.exportCookiesForKeys(nil) }

func (cs *cartSession) exportCookiesForKeys(allowed map[cookieKey]bool) []storedCookie {
	if len(cs.cookies) == 0 {
		return nil
	}
	now := cs.store.now()
	out := make([]storedCookie, 0, len(cs.cookies))
	for k, sc := range cs.cookies {
		if (allowed != nil && !allowed[k]) || !validStoredCookie(sc.cookie.Name, sc.cookie.Value) || isStoredCookieExpired(sc.cookie.Expires, now) {
			continue
		}
		out = append(out, sc.cookie)
	}
	if len(out) == 0 {
		return nil
	}
	slices.SortFunc(out, func(a, b storedCookie) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Domain, b.Domain), cmp.Compare(a.Path, b.Path))
	})
	return out
}

func (cs *cartSession) cookieHeaderForURL(targetURL *url.URL) string {
	if len(cs.cookies) == 0 {
		return ""
	}
	now := cs.store.now()
	matched := make([]storedCookie, 0, len(cs.cookies))
	for _, sc := range cs.cookies {
		if !validStoredCookie(sc.cookie.Name, sc.cookie.Value) || isStoredCookieExpired(sc.cookie.Expires, now) || !cs.cookieMatchesURL(sc, targetURL) {
			continue
		}
		matched = append(matched, sc.cookie)
	}
	if len(matched) == 0 {
		return ""
	}

	// Per RFC 6265 §5.4, longer paths precede shorter ones; break ties deterministically.
	slices.SortFunc(matched, func(a, b storedCookie) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(len(b.Path), len(a.Path)), cmp.Compare(len(b.Domain), len(a.Domain)), cmp.Compare(a.Domain, b.Domain))
	})

	parts := make([]string, len(matched))
	for i, c := range matched {
		parts[i] = c.Name + "=" + c.Value
	}
	return strings.Join(parts, "; ")
}

func validStoredCookie(name, val string) bool {
	if name == "" || strings.ContainsAny(val, ";\r\n") {
		return false
	}
	_, err := http.ParseSetCookie(name + "=" + val)
	return err == nil
}

func parseCookieExpiry(expires string) (time.Time, bool) {
	if expires == "" {
		return time.Time{}, false
	}
	exp, err := time.Parse(time.RFC3339, expires)
	return exp, err == nil
}

func isStoredCookieExpired(expires string, now time.Time) bool {
	exp, ok := parseCookieExpiry(expires)
	return ok && !exp.After(now)
}

func normalizeHost(raw string) string {
	return strings.ToLower(strings.TrimSuffix(raw, "."))
}

func normalizeCookieDomain(raw string) string {
	d := strings.Trim(strings.ToLower(strings.TrimSpace(raw)), ".")
	for i := range len(d) {
		if d[i] <= 0x20 || d[i] >= 0x7f {
			return ""
		}
	}
	return d
}

func normalizeCookiePath(raw string) string {
	if p := strings.TrimSpace(raw); strings.HasPrefix(p, "/") {
		return p
	}
	return "/"
}

func defaultCookiePath(reqURL *url.URL) string {
	if reqURL != nil && strings.HasPrefix(reqURL.Path, "/") {
		if idx := strings.LastIndexByte(reqURL.Path, '/'); idx > 0 {
			return reqURL.Path[:idx]
		}
	}
	return "/"
}

func (cs *cartSession) cookieMatchesURL(sc sessionCookie, targetURL *url.URL) bool {
	if targetURL == nil {
		return true
	}
	reqHost := normalizeHost(targetURL.Hostname())
	if sc.cookie.Secure && !strings.EqualFold(targetURL.Scheme, "https") && !(strings.EqualFold(targetURL.Scheme, "http") && cs.allowsLoopback(reqHost)) {
		return false
	}
	if !cookiePathMatches(normalizeCookiePath(sc.cookie.Path), targetURL.Path) {
		return false
	}
	cDom := normalizeCookieDomain(sc.cookie.Domain)
	if cDom == "" {
		return true
	}
	if sc.hostOnly {
		return reqHost == cDom
	}
	return cs.cookieDomainMatchesHost(cDom, reqHost)
}

func (cs *cartSession) cookieDomainMatchesHost(cookieDom, reqHost string) bool {
	return domainMatchesHost(cookieDom, reqHost) ||
		(cs.allowsLoopback(reqHost) && domainMatchesHost(canonicalDomain, cookieDom))
}

// allowsLoopback reports whether host is a loopback address explicitly
// configured as an HTTP test endpoint on cs.store. Production defaultEndpoints
// are all HTTPS rakuten.* origins, so this is always false in production.
func (cs *cartSession) allowsLoopback(host string) bool {
	if cs == nil || cs.store == nil || !isLoopbackHost(host) {
		return false
	}
	for _, raw := range []string{
		cs.store.endpoints.authBaseURL,
		cs.store.endpoints.memberIDBaseURL,
		cs.store.endpoints.cartBaseURL,
		cs.store.endpoints.cartAddURL,
		cs.store.endpoints.checkoutAPIBaseURL,
	} {
		if u, err := url.Parse(raw); err == nil && strings.EqualFold(u.Scheme, "http") && normalizeHost(u.Hostname()) == host {
			return true
		}
	}
	return false
}

func domainMatchesHost(domain, host string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

func cookiePathMatches(cookiePath, reqPath string) bool {
	reqPath = cmp.Or(reqPath, "/")
	return reqPath == cookiePath ||
		(strings.HasPrefix(reqPath, cookiePath) && (strings.HasSuffix(cookiePath, "/") || reqPath[len(cookiePath)] == '/'))
}

func isLoopbackHost(host string) bool {
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}
