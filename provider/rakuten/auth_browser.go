package rakuten

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/net/websocket"

	"github.com/saucesteals/shop"
)

const (
	browserStartupTimeout = 15 * time.Second
	cdpReadTimeout        = 10 * time.Second
)

type browserLoginResult struct {
	callbackURL string
	ssoCookies  []storedCookie
}

// runBrowserLoginFn can be overridden in tests to avoid spawning real browsers.
var runBrowserLoginFn = runBrowserLogin

func isInteractiveTerminal() bool {
	if os.Getenv("SHOP_NO_BROWSER") != "" {
		return false
	}
	fi, err := os.Stdin.Stat()
	return err == nil && (fi.Mode()&os.ModeCharDevice) != 0
}

// resolveAutoBrowser returns a local Chromium path when an interactive terminal
// should launch browser login automatically. An explicit but missing
// SHOP_BROWSER surfaces an error instead of silently falling back.
func (s *Store) resolveAutoBrowser() (string, error) {
	if s.endpoints.authBaseURL != defaultEndpoints().authBaseURL || !isInteractiveTerminal() {
		return "", nil
	}
	bin, err := findChromiumBinary()
	if err != nil {
		if strings.TrimSpace(os.Getenv("SHOP_BROWSER")) != "" {
			return "", err
		}
		return "", nil
	}
	return bin, nil
}

func findChromiumBinary() (string, error) {
	if envBin := strings.TrimSpace(os.Getenv("SHOP_BROWSER")); envBin != "" {
		if path, err := exec.LookPath(envBin); err == nil {
			return path, nil
		}
		return "", shop.Errorf(shop.ErrConfigError, "configured SHOP_BROWSER %q not found", envBin)
	}

	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		candidates = []string{
			"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
			"/Applications/Brave Browser.app/Contents/MacOS/Brave Browser",
			"/Applications/Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"/Applications/Chromium.app/Contents/MacOS/Chromium",
			"/Applications/Arc.app/Contents/MacOS/Arc",
		}
	case "windows":
		for _, base := range []string{os.Getenv("PROGRAMFILES"), os.Getenv("PROGRAMFILES(X86)"), os.Getenv("LOCALAPPDATA")} {
			if base == "" {
				continue
			}
			candidates = append(candidates,
				filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"),
				filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe"),
				filepath.Join(base, "BraveSoftware", "Brave-Browser", "Application", "brave.exe"),
			)
		}
	default:
		candidates = []string{
			"google-chrome", "google-chrome-stable", "chromium",
			"chromium-browser", "brave-browser", "microsoft-edge",
		}
	}

	for _, c := range candidates {
		if path, err := exec.LookPath(c); err == nil {
			return path, nil
		}
	}
	return "", shop.Errorf(shop.ErrConfigError, "no Chromium-based browser found (set SHOP_BROWSER or pass callback='<redirect-url>')")
}

// runBrowserLogin launches an ephemeral Chromium window pointed directly at
// Rakuten's HTTPS OAuth authorize URL and captures the custom-scheme redirect
// over CDP before closing the window immediately.
func runBrowserLogin(ctx context.Context, bin, authURL, expectedState, authHost string) (*browserLoginResult, error) {
	if bin == "" {
		var err error
		if bin, err = findChromiumBinary(); err != nil {
			return nil, err
		}
	}

	userDataDir, err := os.MkdirTemp("", "shop-rakuten-login-*")
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "create browser profile dir: %v", err)
	}
	defer func() { _ = os.RemoveAll(userDataDir) }()

	cmd := exec.Command(bin,
		"--remote-debugging-port=0",
		"--remote-allow-origins=http://127.0.0.1",
		"--user-data-dir="+userDataDir,
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-background-networking",
		"--disable-sync",
		"--new-window",
		authURL,
	)
	if err := cmd.Start(); err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "launch browser: %v", err)
	}

	exitCh := make(chan error, 1)
	go func() { exitCh <- cmd.Wait() }()
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-exitCh
	}()

	debugPort, err := waitForDebugPort(ctx, userDataDir, exitCh)
	if err != nil {
		return nil, err
	}
	pageWSURL, err := waitForPageTargetWS(ctx, debugPort, exitCh)
	if err != nil {
		return nil, err
	}

	return captureOAuthCallbackOverCDP(ctx, pageWSURL, expectedState, authHost, exitCh)
}

func waitForDebugPort(ctx context.Context, userDataDir string, exitCh <-chan error) (string, error) {
	startupTimer := time.NewTimer(browserStartupTimeout)
	defer startupTimer.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	activePortFile := filepath.Join(userDataDir, "DevToolsActivePort")
	for {
		select {
		case <-ticker.C:
			if data, err := os.ReadFile(activePortFile); err == nil {
				if port, _, _ := strings.Cut(strings.TrimSpace(string(data)), "\n"); port != "" {
					return port, nil
				}
			}
		case <-exitCh:
			return "", shop.Errorf(shop.ErrAuthFailed, "browser exited before Rakuten login could start")
		case <-startupTimer.C:
			return "", shop.Errorf(shop.ErrAuthTimeout, "timed out waiting for browser DevTools endpoint")
		case <-ctx.Done():
			return "", shop.Errorf(shop.ErrAuthTimeout, "rakuten browser login cancelled: %v", ctx.Err())
		}
	}
}

func waitForPageTargetWS(ctx context.Context, port string, exitCh <-chan error) (string, error) {
	listURL := "http://127.0.0.1:" + port + "/json/list"
	httpClient := &http.Client{Timeout: 2 * time.Second}
	startupTimer := time.NewTimer(browserStartupTimeout)
	defer startupTimer.Stop()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()

	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, listURL, nil)
		if err == nil {
			if resp, err := httpClient.Do(req); err == nil {
				var targets []struct {
					Type                 string `json:"type"`
					WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
				}
				_ = json.NewDecoder(resp.Body).Decode(&targets)
				_ = resp.Body.Close()
				for _, t := range targets {
					if t.Type == "page" && t.WebSocketDebuggerURL != "" {
						return t.WebSocketDebuggerURL, nil
					}
				}
			}
		}

		select {
		case <-ticker.C:
		case <-exitCh:
			return "", shop.Errorf(shop.ErrAuthFailed, "browser closed before Rakuten login completed")
		case <-startupTimer.C:
			return "", shop.Errorf(shop.ErrAuthTimeout, "timed out finding browser login tab")
		case <-ctx.Done():
			return "", shop.Errorf(shop.ErrAuthTimeout, "rakuten browser login cancelled: %v", ctx.Err())
		}
	}
}

type cdpEnvelope struct {
	ID     int             `json:"id,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

func captureOAuthCallbackOverCDP(ctx context.Context, pageWSURL, expectedState, authHost string, exitCh <-chan error) (*browserLoginResult, error) {
	ws, err := websocket.Dial(pageWSURL, "", "http://127.0.0.1")
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "connect to browser DevTools: %v", err)
	}
	defer func() { _ = ws.Close() }()

	stopWatch := make(chan struct{})
	defer close(stopWatch)
	go func() {
		select {
		case <-ctx.Done():
			_ = ws.Close()
		case <-exitCh:
			_ = ws.Close()
		case <-stopWatch:
		}
	}()

	if err := websocket.JSON.Send(ws, map[string]any{"id": 1, "method": "Network.enable"}); err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "enable browser network monitoring: %v", err)
	}

	var callbackURL string
	for callbackURL == "" {
		var env cdpEnvelope
		if err := websocket.JSON.Receive(ws, &env); err != nil {
			if ctx.Err() != nil {
				return nil, shop.Errorf(shop.ErrAuthTimeout, "rakuten browser login timed out; try again or increase --timeout")
			}
			return nil, shop.Errorf(shop.ErrAuthFailed, "browser closed before Rakuten login completed")
		}
		if cb := extractCallbackFromCDPEvent(env.Method, env.Params, expectedState); cb != "" {
			callbackURL = cb
		}
	}

	return &browserLoginResult{
		callbackURL: callbackURL,
		ssoCookies:  fetchSSOCookiesOverCDP(ws, authHost),
	}, nil
}

func extractCallbackFromCDPEvent(method string, params json.RawMessage, expectedState string) string {
	switch method {
	case "Network.responseReceivedExtraInfo":
		var ev struct {
			Headers map[string]string `json:"headers"`
		}
		if json.Unmarshal(params, &ev) == nil {
			return matchLocationHeader(ev.Headers, expectedState)
		}
	case "Network.requestWillBeSent":
		var ev struct {
			Request struct {
				URL string `json:"url"`
			} `json:"request"`
			RedirectResponse *struct {
				Headers map[string]string `json:"headers"`
			} `json:"redirectResponse"`
		}
		if json.Unmarshal(params, &ev) == nil {
			if cb := matchRIAMCallback(ev.Request.URL, expectedState); cb != "" {
				return cb
			}
			if ev.RedirectResponse != nil {
				return matchLocationHeader(ev.RedirectResponse.Headers, expectedState)
			}
		}
	}
	return ""
}

func matchLocationHeader(headers map[string]string, expectedState string) string {
	for k, v := range headers {
		if strings.EqualFold(k, "location") {
			if cb := matchRIAMCallback(v, expectedState); cb != "" {
				return cb
			}
		}
	}
	return ""
}

func matchRIAMCallback(raw, expectedState string) string {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(raw, redirectURI) {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	q := u.Query()
	if q.Get("code") == "" && q.Get("error") == "" {
		return ""
	}
	if expectedState != "" && q.Get("state") != expectedState {
		return ""
	}
	return raw
}

func fetchSSOCookiesOverCDP(ws *websocket.Conn, authHost string) []storedCookie {
	const cmdID = 99
	if err := websocket.JSON.Send(ws, map[string]any{"id": cmdID, "method": "Storage.getCookies"}); err != nil {
		return nil
	}
	_ = ws.SetReadDeadline(time.Now().Add(cdpReadTimeout))
	defer func() { _ = ws.SetReadDeadline(time.Time{}) }()

	for {
		var env cdpEnvelope
		if err := websocket.JSON.Receive(ws, &env); err != nil {
			return nil
		}
		if env.ID != cmdID {
			continue
		}
		var res struct {
			Cookies []struct {
				Name     string  `json:"name"`
				Value    string  `json:"value"`
				Domain   string  `json:"domain"`
				Path     string  `json:"path"`
				Expires  float64 `json:"expires"`
				Secure   bool    `json:"secure"`
				HttpOnly bool    `json:"httpOnly"`
			} `json:"cookies"`
		}
		if json.Unmarshal(env.Result, &res) != nil {
			return nil
		}
		var out []storedCookie
		for _, c := range res.Cookies {
			if !strings.EqualFold(normalizeCookieDomain(c.Domain), authHost) {
				continue
			}
			if c.Name != "OSSO" && c.Name != "OSAT" && c.Name != "ODID" {
				continue
			}
			var exp string
			if c.Expires > 0 {
				exp = time.Unix(int64(c.Expires), 0).UTC().Format(time.RFC3339)
			}
			out = append(out, storedCookie{
				Name:     c.Name,
				Value:    c.Value,
				Domain:   c.Domain,
				Path:     normalizeCookiePath(c.Path),
				Expires:  exp,
				Secure:   c.Secure,
				HttpOnly: c.HttpOnly,
			})
		}
		return out
	}
}

func (s *Store) authHost() string {
	if u, err := url.Parse(s.endpoints.authBaseURL); err == nil && u.Hostname() != "" {
		return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	}
	return "login.account.rakuten.com"
}
