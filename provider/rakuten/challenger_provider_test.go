package rakuten

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/saucesteals/shop"
)

// TestPowChallengeSessionPayloads verifies the wire payloads a provider
// session hands to loginWithOmni: a browser-shaped rat that is stable for the
// whole login, bio counters in the login APIs' field order, and the telemetry
// push body in the web component's field order.
func TestPowChallengeSessionPayloads(t *testing.T) {
	const trackingID = "0d7bd4a2-97de-4c62-b5ef-71a71fa56a99"

	provider := NewPowChallengeProvider()
	sess, err := provider.NewSession(context.Background(), trackingID, omniUILocale)
	if err != nil || sess == nil {
		t.Fatalf("NewSession = (%T, %v), want non-nil session", sess, err)
	}

	// Rat: byte-identical across calls and equal to the synthesized Android rat.
	rat := sess.Rat()
	if len(rat) == 0 {
		t.Fatal("Rat() is empty")
	}
	if again := sess.Rat(); !bytes.Equal(rat, again) {
		t.Fatalf("Rat() not stable within a session:\n %s\n %s", rat, again)
	}
	want, err := marshalFPJSON(androidRat(defaultAndroidProfile()))
	if err != nil {
		t.Fatalf("marshal reference rat: %v", err)
	}
	if string(rat) != string(want) {
		t.Errorf("Rat() differs from androidRat(defaultAndroidProfile())")
	}
	var parsed ratPayload
	if err := json.Unmarshal(rat, &parsed); err != nil {
		t.Fatalf("reparse Rat(): %v", err)
	}
	if len(parsed.Components.order) != 37 {
		t.Errorf("rat wire components = %d, want 37", len(parsed.Components.order))
	}
	if _, ok := parsed.Components.get("canvas"); ok {
		t.Error("wire rat must not carry canvas")
	}
	if !isHex32(parsed.Hash) || !isHex32(parsed.HashesOther.HashHardware) {
		t.Errorf("rat hashes malformed: %q / %q", parsed.Hash, parsed.HashesOther.HashHardware)
	}

	// Bio: kp, mc, mm, start_time, ts — the login APIs' encoding order.
	bio := string(sess.Bio())
	if !strings.HasPrefix(bio, `{"kp":`) ||
		strings.Index(bio, `"mc":`) < strings.Index(bio, `"kp":`) ||
		strings.Index(bio, `"mm":`) < strings.Index(bio, `"mc":`) ||
		strings.Index(bio, `"start_time":`) < strings.Index(bio, `"mm":`) ||
		!strings.HasSuffix(bio, `,"ts":2}`) {
		t.Errorf("bio field order = %s, want kp,mc,mm,start_time,ts", bio)
	}
	var bioCounters bioCounters
	if err := json.Unmarshal(sess.Bio(), &bioCounters); err != nil {
		t.Fatalf("reparse Bio(): %v", err)
	}
	if bioCounters.KP < 24 || bioCounters.MC != 4 || bioCounters.MM < 12 || bioCounters.StartTime <= 0 {
		t.Errorf("bio counters implausible: %+v", bioCounters)
	}

	// Telemetry push: skipped without a cid; otherwise cid + push-ordered bio + non-bot BotD.
	if got := sess.TelemetryPush(""); got != nil {
		t.Errorf(`TelemetryPush("") = %s, want nil`, got)
	}
	push := sess.TelemetryPush("cid-LOGIN_START")
	if !strings.HasPrefix(string(push), `{"cid":"cid-LOGIN_START","bio":{"start_time":`) {
		t.Errorf("push field order = %s, want cid then start_time-first bio", push)
	}
	if !strings.HasSuffix(string(push), `,"botd":{"isBot":false,"botType":""}}`) {
		t.Errorf("push botd = %s, want non-bot verdict", push)
	}
	var pushBody pushRequest
	if err := json.Unmarshal(push, &pushBody); err != nil {
		t.Fatalf("reparse TelemetryPush(): %v", err)
	}
	if pushBody.CID != "cid-LOGIN_START" || pushBody.BotD.IsBot {
		t.Errorf("push = %+v, want cid-LOGIN_START and non-bot", pushBody)
	}
	if pushBody.Bio.KP != bioCounters.KP || pushBody.Bio.StartTime != bioCounters.StartTime ||
		pushBody.Bio.MC != bioCounters.MC || pushBody.Bio.MM != bioCounters.MM || pushBody.Bio.TS != bioCounters.TS {
		t.Errorf("push bio %+v does not mirror session bio %+v", pushBody.Bio, bioCounters)
	}
}

// TestPowChallengeSessionSolve covers the solver: EMPTY passes through, the
// live-issued PoW puzzle and a second PoW variant produce server-verifiable
// cres answers, non-PoW challenge types fail with auth_failed, and malformed
// puzzles or a cancelled context surface as errors.
func TestPowChallengeSessionSolve(t *testing.T) {
	const liveMD = `{"status":200,"body":{"mask":"6756","key":"bd","seed":4094747052}}`

	sess, err := NewPowChallengeProvider().NewSession(context.Background(), "tracking-id", omniUILocale)
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	ctx := context.Background()

	// EMPTY challenges (ctype 0) carry no answer.
	if cres, err := sess.Solve(ctx, Challenge{CType: omniChallengeEmpty, PageType: omniPageLoginStart}); err != nil || cres != "" {
		t.Fatalf("Solve(EMPTY) = (%q, %v), want empty pass-through", cres, err)
	}

	// PoW challenges (127 and the 301 variant 129) solve with valid cres.
	for _, tc := range []struct {
		ctype int
		mdata string
		key   string
		mask  string
		seed  uint32
	}{
		{127, liveMD, "bd", "6756", 4094747052},
		{129, `{"status":200,"body":{"mask":"c0de","key":"ff","seed":123456789}}`, "ff", "c0de", 123456789},
	} {
		cres, err := sess.Solve(ctx, Challenge{
			CType: tc.ctype, MData: tc.mdata, PageType: omniPageLoginCompletePassword,
			Token: "@St.ott-v3.gc", CID: "cid-1", TrackingID: "tracking-id",
		})
		if err != nil {
			t.Fatalf("Solve(ctype=%d): %v", tc.ctype, err)
		}
		if len(cres) != powCandidateLength || !strings.HasPrefix(cres, tc.key) {
			t.Errorf("Solve(ctype=%d) cres = %q, want %d chars starting with %q", tc.ctype, cres, powCandidateLength, tc.key)
		}
		// Verify exactly the way the server replays the answer.
		if hash := powMurmurHash128(cres, tc.seed); !strings.HasPrefix(hash, tc.mask) {
			t.Errorf("cres %q hash %q does not satisfy mask %q", cres, hash, tc.mask)
		}
	}

	// Challenge types the PoW worker cannot answer are refused with
	// auth_failed and point the caller at browser login.
	for _, ctype := range []int{1, 15, 511, 8191, 16383} {
		_, err := sess.Solve(ctx, Challenge{CType: ctype, MData: liveMD, PageType: omniPageLoginStart, Token: "@St.ott-v3.x"})
		assertShopErrorCode(t, err, shop.ErrAuthFailed)
		if !strings.Contains(err.Error(), "browser login") {
			t.Errorf("Solve(ctype=%d) error should suggest browser login: %v", ctype, err)
		}
	}

	// A PoW challenge without a decodable puzzle is a store error.
	_, err = sess.Solve(ctx, Challenge{CType: 127, PageType: omniPageLoginStart})
	assertShopErrorCode(t, err, shop.ErrStoreError)
	_, err = sess.Solve(ctx, Challenge{CType: 127, MData: `{"status":200,"body":{}}`, PageType: omniPageLoginStart})
	assertShopErrorCode(t, err, shop.ErrStoreError)

	// A cancelled context aborts before the brute force starts.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = sess.Solve(cancelled, Challenge{CType: 127, MData: liveMD, PageType: omniPageLoginStart})
	assertShopErrorCode(t, err, shop.ErrNetwork)
}

// TestChallengeProviderRegistration exercises both registration surfaces from
// auth_omni.go: the process-wide SetDefaultChallengeProvider and the per-store
// Store.SetChallengeProvider override, including the unset fallbacks.
func TestChallengeProviderRegistration(t *testing.T) {
	ctx := context.Background()

	newStore := func() *Store {
		t.Helper()
		s, err := New(t.TempDir(), nil)
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		return s
	}
	store, other := newStore(), newStore()

	// With nothing registered, password logins stay on the headless flow and
	// challenge sessions degrade to the no-solver default.
	if store.hasChallengeProvider() || other.hasChallengeProvider() {
		t.Fatal("no provider registered yet, hasChallengeProvider must be false")
	}
	sess, err := store.newChallengeSession(ctx, "tracking-id", omniUILocale)
	if err != nil {
		t.Fatalf("newChallengeSession: %v", err)
	}
	if _, ok := sess.(defaultChallengeSession); !ok {
		t.Fatalf("unset provider session = %T, want defaultChallengeSession", sess)
	}

	// A process-wide default serves every store (the CLI registration path).
	SetDefaultChallengeProvider(NewPowChallengeProvider())
	t.Cleanup(func() { SetDefaultChallengeProvider(nil) })
	if !store.hasChallengeProvider() || !other.hasChallengeProvider() {
		t.Fatal("process-wide default must make every store Omni-capable")
	}
	sess, err = store.newChallengeSession(ctx, "tracking-id", omniUILocale)
	if err != nil {
		t.Fatalf("newChallengeSession: %v", err)
	}
	if _, ok := sess.(*powChallengeSession); !ok {
		t.Fatalf("default provider session = %T, want *powChallengeSession", sess)
	}

	// A per-store provider overrides the process default for that store only.
	store.SetChallengeProvider(stubChallengeProvider{sess: stubChallengeSession{}})
	sess, _ = store.newChallengeSession(ctx, "tracking-id", omniUILocale)
	if _, ok := sess.(stubChallengeSession); !ok {
		t.Fatalf("per-store override session = %T, want stubChallengeSession", sess)
	}
	sess, _ = other.newChallengeSession(ctx, "tracking-id", omniUILocale)
	if _, ok := sess.(*powChallengeSession); !ok {
		t.Fatalf("other store session = %T, want the process default", sess)
	}

	// Clearing the per-store override falls back to the process default.
	store.SetChallengeProvider(nil)
	sess, _ = store.newChallengeSession(ctx, "tracking-id", omniUILocale)
	if _, ok := sess.(*powChallengeSession); !ok {
		t.Fatalf("cleared override session = %T, want the process default", sess)
	}

	// Provider errors abort the Omni login before any wire traffic, and a
	// provider returning a nil session degrades to the no-solver default.
	store.SetChallengeProvider(stubChallengeProvider{err: shop.Errorf(shop.ErrInternal, "solver offline")})
	if _, err := store.newChallengeSession(ctx, "tracking-id", omniUILocale); err == nil || !strings.Contains(err.Error(), "solver offline") {
		t.Fatalf("provider error = %v, want propagated solver offline", err)
	}
	store.SetChallengeProvider(stubChallengeProvider{})
	sess, _ = store.newChallengeSession(ctx, "tracking-id", omniUILocale)
	if _, ok := sess.(defaultChallengeSession); !ok {
		t.Fatalf("nil session fallback = %T, want defaultChallengeSession", sess)
	}
}

type stubChallengeProvider struct {
	sess ChallengeSession
	err  error
}

func (p stubChallengeProvider) NewSession(context.Context, string, string) (ChallengeSession, error) {
	return p.sess, p.err
}

type stubChallengeSession struct{}

func (stubChallengeSession) Rat() json.RawMessage                             { return nil }
func (stubChallengeSession) Bio() json.RawMessage                             { return nil }
func (stubChallengeSession) Solve(context.Context, Challenge) (string, error) { return "", nil }
func (stubChallengeSession) TelemetryPush(string) json.RawMessage             { return nil }

// TestOmniPasswordLoginFullFlow drives Store.Login(username, password) against
// a scripted Omni server twice: with the built-in PoW provider registered
// process-wide the login routes through loginWithOmni (browser-shaped JSON
// API traffic, provider-solved challenges, telemetry push, and OSSO/OSAT SSO
// cookies persisted for silent checkout); with the provider unset the same
// credentials route through the PR #10 headless flow, which persists no SSO
// cookies.
func TestOmniPasswordLoginFullFlow(t *testing.T) {
	const (
		username   = "user@example.com"
		password   = "hunter2"
		flowToken  = "@St.ott-v3.flow"
		trackingID = "0d7bd4a2-97de-4c62-b5ef-71a71fa56a99"
		stickyHdr  = "sticky-1"
		authCode   = "omni-auth-code"
		startMD    = `{"status":200,"body":{"mask":"6756","key":"bd","seed":4094747052}}`
		completeMD = `{"status":200,"body":{"mask":"c0de","key":"ff","seed":123456789}}`
	)
	startPuzzle := powChallenge{Mask: "6756", Key: "bd", Seed: 4094747052}

	var (
		mu               sync.Mutex
		flow             string // "omni" or "headless"
		oauthState       string
		gcMints          int
		omniStarts       int
		headlessStarts   int
		telemetryCid     string
		telemetryTrackID string
	)

	cdataFor := func(pageType string) string {
		return fmt.Sprintf(`{"status":200,"body":{"status":"OK","result":{"cid":"cid-%s","ctype":127,"ts":"now"}}}`, pageType)
	}

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		switch r.URL.Path {
		case "/sso/authorize":
			// Opens the OAuth session: ODID cookie, correlation ID, sticky route.
			w.Header().Set("Set-Cookie", "ODID=84e3c2bf-14f8-468a-99da-3150289c4d53; Path=/; HttpOnly")
			w.Header().Set("X-Correlation-ID", trackingID)
			w.Header().Set("X-Membership-Sticky", stickyHdr)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>login</html>"))

		case "/v2/login":
			var req struct {
				AuthorizeRequest struct {
					State string `json:"state"`
				} `json:"authorize_request"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode v2/login: %v", err)
			}
			mu.Lock()
			oauthState = req.AuthorizeRequest.State
			mu.Unlock()
			_, _ = w.Write([]byte(`{"token":"","agreement_links":{}}`))

		case "/util/gc":
			if r.URL.Query().Get("client_id") != clientID {
				t.Errorf("gc client_id = %q", r.URL.Query().Get("client_id"))
			}
			gotTracking := r.URL.Query().Get("tracking_id")
			mu.Lock()
			isOmni := flow == "omni"
			mu.Unlock()
			if gotTracking == "" {
				t.Error("gc tracking_id missing")
			}
			if isOmni && gotTracking != trackingID {
				t.Errorf("omni gc tracking_id = %q, want the absorbed %q", gotTracking, trackingID)
			}
			if !isOmni && !uuidV4Re.MatchString(gotTracking) {
				t.Errorf("headless gc tracking_id = %q, want a fresh UUID", gotTracking)
			}

			var req struct {
				PageType string     `json:"page_type"`
				Lang     string     `json:"lang"`
				Rat      ratPayload `json:"rat"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode gc: %v", err)
				return
			}
			wantLang := "en-US"
			if isOmni {
				wantLang = omniUILocale
			}
			if req.Lang != wantLang {
				t.Errorf("gc lang = %q, want %q", req.Lang, wantLang)
			}
			if len(req.Rat.Components.order) != 37 || !isHex32(req.Rat.Hash) {
				t.Errorf("gc rat malformed (components=%d hash=%q)", len(req.Rat.Components.order), req.Rat.Hash)
			}

			mu.Lock()
			gcMints++
			mu.Unlock()
			mdata := completeMD
			if req.PageType == omniPageLoginStart {
				mdata = startMD
			} else if req.PageType != omniPageLoginCompletePassword {
				t.Errorf("gc page_type = %q", req.PageType)
			}
			_ = json.NewEncoder(w).Encode(challengeResponse{
				CData: cdataFor(req.PageType), MData: mdata, Token: "@St.ott-v3.gc-" + req.PageType,
			})

		case "/v2/login/start":
			var req struct {
				UserID    string `json:"user_id"`
				Challenge struct {
					Cres  string `json:"cres"`
					Token string `json:"token"`
				} `json:"challenge"`
				Bio json.RawMessage `json:"bio"`
				Rat ratPayload      `json:"rat"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode start: %v", err)
				return
			}
			if req.UserID != username {
				t.Errorf("start user_id = %q", req.UserID)
			}
			if cres := req.Challenge.Cres; len(cres) != powCandidateLength || !strings.HasPrefix(cres, startPuzzle.Key) ||
				!strings.HasPrefix(powMurmurHash128(cres, startPuzzle.Seed), startPuzzle.Mask) {
				t.Errorf("start cres = %q, want a solved %q/%q puzzle", cres, startPuzzle.Mask, startPuzzle.Key)
			}
			if req.Challenge.Token != "@St.ott-v3.gc-"+omniPageLoginStart {
				t.Errorf("start challenge token = %q", req.Challenge.Token)
			}
			if len(req.Rat.Components.order) != 37 || !isHex32(req.Rat.HashesOther.HashHardware) {
				t.Errorf("start rat malformed: %+v", req.Rat)
			}
			if !json.Valid(req.Bio) || !strings.Contains(string(req.Bio), `"start_time":`) {
				t.Errorf("start bio = %s, want counters with start_time", req.Bio)
			}

			mu.Lock()
			isOmni := flow == "omni"
			if isOmni {
				omniStarts++
			} else {
				headlessStarts++
			}
			mu.Unlock()
			switch {
			case isOmni && r.Header.Get("Accept") != "application/json":
				t.Errorf("omni start Accept = %q, want application/json", r.Header.Get("Accept"))
			case !isOmni && r.Header.Get("Accept") != "*/*":
				t.Errorf("headless start Accept = %q, want */*", r.Header.Get("Accept"))
			}
			if isOmni {
				if r.Header.Get("Origin") != srv.URL || r.Header.Get("X-Membership-Sticky") != stickyHdr {
					t.Errorf("omni start Origin/Sticky = %q/%q", r.Header.Get("Origin"), r.Header.Get("X-Membership-Sticky"))
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"user_id": req.UserID, "token": flowToken, "type": "password", "types": []string{"password"},
			})

		case "/v1.0/p":
			var push pushRequest
			if err := json.NewDecoder(r.Body).Decode(&push); err != nil {
				t.Errorf("decode push: %v", err)
			}
			if push.CID != "cid-"+omniPageLoginStart {
				t.Errorf("push cid = %q, want the login/start challenge cid", push.CID)
			}
			if push.Bio.StartTime == 0 || push.BotD.IsBot {
				t.Errorf("push = %+v, want counters and a non-bot verdict", push)
			}
			if r.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
				t.Errorf("push content-type = %q", r.Header.Get("Content-Type"))
			}
			mu.Lock()
			telemetryCid, telemetryTrackID = push.CID, r.URL.Query().Get("tracking_id")
			mu.Unlock()
			w.WriteHeader(http.StatusOK)

		case "/v2/login/complete":
			var req struct {
				UserKey   string `json:"user_key"`
				Token     string `json:"token"`
				Challenge struct {
					Cres  string `json:"cres"`
					Token string `json:"token"`
				} `json:"challenge"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode complete: %v", err)
				return
			}
			if req.UserKey != password {
				t.Errorf("complete user_key = %q", req.UserKey)
			}
			if req.Token != flowToken {
				t.Errorf("complete token = %q", req.Token)
			}
			if cres := req.Challenge.Cres; len(cres) != powCandidateLength || !strings.HasPrefix(cres, "ff") ||
				!strings.HasPrefix(powMurmurHash128(cres, 123456789), "c0de") {
				t.Errorf("complete cres = %q, want a solved c0de/ff puzzle", cres)
			}
			if req.Challenge.Token != "@St.ott-v3.gc-"+omniPageLoginCompletePassword {
				t.Errorf("complete challenge token = %q", req.Challenge.Token)
			}
			// SSO cookies the Omni flow must capture and persist.
			w.Header().Add("Set-Cookie", "OSSO=osso-secret; Path=/")
			w.Header().Add("Set-Cookie", "OSAT=osat-secret; Path=/")
			mu.Lock()
			state := oauthState
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"redirect_uri": redirectURI + "?code=" + authCode + "&state=" + url.QueryEscape(state),
				"payload":      []string{"code=" + authCode, "state=" + state},
			})

		case "/sso/token":
			_ = r.ParseForm()
			_, _ = verifyDPoPWire(t, r, srv.URL+"/sso/token")
			switch r.Form.Get("grant_type") {
			case grantTypeAuthCode:
				if r.Form.Get("code") != authCode || r.Form.Get("code_verifier") == "" || r.Form.Get("r10_cepk") == "" {
					t.Errorf("auth_code form = %v", r.Form)
				}
				writeTokenJSON(w, http.StatusOK, "nonce-omni", tokenResponse{
					AccessToken: "at-omni", RefreshToken: "rt-omni", ExpiresIn: 300,
					IDToken: makeFakeIDToken(map[string]any{"sub": "omni-sub-1", "email": "omni@example.jp", "name": "Omni Taro"}),
				})
			case grantTypeTokenExchange:
				reqType := r.Form.Get("requested_token_type")
				writeTokenJSON(w, http.StatusOK, "nonce-omni-x", tokenResponse{
					AccessToken: "cookie-" + reqType, RefreshToken: "rt-omni-2", ExpiresIn: 86400,
				})
			default:
				t.Errorf("unexpected grant_type %q", r.Form.Get("grant_type"))
				w.WriteHeader(http.StatusBadRequest)
			}

		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	newFlowStore := func() *Store {
		t.Helper()
		s, err := New(t.TempDir(), srv.Client())
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		s.endpoints.authBaseURL = srv.URL
		s.endpoints.challengerAPIBaseURL = srv.URL + "/v1.0"
		return s
	}
	loginCreds := map[string]string{"username": username, "password": password}

	t.Run("registered provider routes through loginWithOmni and persists SSO cookies", func(t *testing.T) {
		SetDefaultChallengeProvider(NewPowChallengeProvider())
		t.Cleanup(func() { SetDefaultChallengeProvider(nil) })
		mu.Lock()
		flow, gcMints, omniStarts, headlessStarts, telemetryCid = "omni", 0, 0, 0, ""
		mu.Unlock()

		store := newFlowStore()
		res, err := store.Login(context.Background(), loginCreds)
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		if !res.Authenticated || res.Account == nil || res.Account.AccountID != "omni-sub-1" || res.Account.Email != "omni@example.jp" {
			t.Fatalf("LoginResult = %+v, want the authenticated Omni account", res)
		}

		auth, err := store.loadAuthenticatedAuth()
		if err != nil {
			t.Fatalf("loadAuthenticatedAuth: %v", err)
		}
		if !auth.hasFreshCookies(store.now()) {
			t.Errorf("expected minted Rz/Ra/Rb cookies, got %+v", auth)
		}
		if !auth.hasSSOCookies(time.Now()) {
			t.Fatalf("expected OSSO/OSAT SSO cookies for silent checkout, got %+v", auth.SSOCookies)
		}
		sso := map[string]string{}
		for _, c := range auth.SSOCookies {
			sso[c.Name] = c.Value
		}
		if sso["OSSO"] != "osso-secret" || sso["OSAT"] != "osat-secret" {
			t.Errorf("SSO cookies = %v, want the captured OSSO/OSAT values", sso)
		}

		mu.Lock()
		defer mu.Unlock()
		if omniStarts != 1 || headlessStarts != 0 {
			t.Errorf("login/start runs: omni=%d headless=%d, want 1/0", omniStarts, headlessStarts)
		}
		if gcMints != 2 {
			t.Errorf("challenge mints = %d, want 2 (LOGIN_START + LOGIN_COMPLETE_PASSWORD)", gcMints)
		}
		if telemetryCid == "" || telemetryTrackID != trackingID {
			t.Errorf("telemetry push = (cid=%q tracking=%q), want the login/start cid and absorbed tracking id", telemetryCid, telemetryTrackID)
		}
	})

	t.Run("unset provider keeps the PR #10 headless default", func(t *testing.T) {
		SetDefaultChallengeProvider(nil)
		mu.Lock()
		flow, gcMints, omniStarts, headlessStarts, telemetryCid = "headless", 0, 0, 0, ""
		mu.Unlock()

		store := newFlowStore()
		if store.hasChallengeProvider() {
			t.Fatal("no provider registered, hasChallengeProvider must be false")
		}
		res, err := store.Login(context.Background(), loginCreds)
		if err != nil {
			t.Fatalf("Login: %v", err)
		}
		if !res.Authenticated {
			t.Fatalf("LoginResult = %+v, want authenticated headless login", res)
		}

		auth, err := store.loadAuthenticatedAuth()
		if err != nil {
			t.Fatalf("loadAuthenticatedAuth: %v", err)
		}
		if len(auth.SSOCookies) != 0 {
			t.Errorf("headless flow must not persist SSO cookies, got %+v", auth.SSOCookies)
		}

		mu.Lock()
		defer mu.Unlock()
		if headlessStarts != 1 || omniStarts != 0 {
			t.Errorf("login/start runs: omni=%d headless=%d, want 0/1", omniStarts, headlessStarts)
		}
		if telemetryCid == "" {
			t.Error("headless flow should still fire the telemetry push")
		}
	})
}
