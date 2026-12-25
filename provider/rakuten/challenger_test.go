package rakuten

import (
	"bytes"
	"context"
	"encoding/json"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// The challenger regression fixtures were captured from a live Chrome session
// on login.account.rakuten.com (POST /util/gc, LOGIN_START) and cross-checked
// against the verbatim r10-challenger 0.2.1 worker code executed in Node.

func TestFPMurmurHash128KnownAnswers(t *testing.T) {
	// Vectors produced by executing the bundle's own implementations in Node:
	// fpMurmurHash128 matches the FingerprintJS murmurX64Hash128 used by
	// hashComponents; powMurmurHash128 matches the PoW worker's
	// Hash.x64hash128 (which breaks its tail switch instead of falling
	// through, so tails longer than one byte contribute nothing but length).
	fpCases := []struct {
		input string
		seed  uint32
		want  string
	}{
		{"", 0, "00000000000000000000000000000000"},
		{"", 4094747052, "6496630716c18cf751f9392acde9d302"},
		{"a", 0, "85555565f6597889e6b53a48510e895a"},
		{"ab", 0, "938b11ea16ed1b2ee65ea7019b52d4ad"},
		{"abc", 0, "b4963f3f3fad78673ba2744126ca2d52"},
		{"hello", 0, "cbd8a7b341bd9b025b1e906a48ae1d19"},
		{"0123456789abcdef", 0, "4be06d94cf4ad1a787c35b5c63a708da"},
		{"0123456789abcdef", 4094747052, "dc0b05271c985de44213f1277a7b7190"},
		// Tail length 11 exercises the h2 tail mixing path.
		{"The quick brown fox jumps over the lazy dog", 0, "e34bbc7bbc071b6c7a433ca9c49a9347"},
		{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", 0, "433af9e1c9dd593221302ab9a1a0be41"},
	}
	for _, tc := range fpCases {
		if got := fpMurmurHash128(tc.input, tc.seed); got != tc.want {
			t.Errorf("fpMurmurHash128(%q, %d) = %q, want %q", tc.input, tc.seed, got, tc.want)
		}
	}

	powCases := []struct {
		input string
		seed  uint32
		want  string
	}{
		{"", 0, "00000000000000000000000000000000"},
		{"", 4094747052, "6496630716c18cf751f9392acde9d302"},
		{"a", 0, "85555565f6597889e6b53a48510e895a"},
		// The worker's tail switch breaks per case, so these diverge from the
		// fpjs variant above.
		{"ab", 0, "3044b81a706c5de818f96bcc37e8a35b"},
		{"abc", 0, "79d54dd1bf7137480af5e7f1b766291d"},
		{"0123456789abcdef", 0, "4be06d94cf4ad1a787c35b5c63a708da"},
		{"0123456789abcdef", 4094747052, "dc0b05271c985de44213f1277a7b7190"},
		// The exact PoW challenge issued live on 2026-12-25 (mask 6756, key bd)
		// and its browser-produced solution.
		{"bdJGNfEaoXX9Yqef", 4094747052, "6756902df6a0ac3c335b472508cef3e9"},
	}
	for _, tc := range powCases {
		if got := powMurmurHash128(tc.input, tc.seed); got != tc.want {
			t.Errorf("powMurmurHash128(%q, %d) = %q, want %q", tc.input, tc.seed, got, tc.want)
		}
	}
}

// TestLiveRatHashHardwareRecomputed asserts that the Go port recomputes the
// exact hashHardware the real browser sent: the hash inputs are only the
// hardware components plus the reduced C_sensors value, serialized the
// FingerprintJS v3.4.2 way and hashed with seed 0.
func TestLiveRatHashHardwareRecomputed(t *testing.T) {
	raw, err := os.ReadFile("testdata/rakuten_gc_request_live.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var body struct {
		Rat ratPayload `json:"rat"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	rat := body.Rat

	if got, want := len(rat.Components.order), 37; got != want {
		t.Fatalf("fixture components = %d, want %d", got, want)
	}
	if _, ok := rat.Components.get("canvas"); ok {
		t.Fatal("wire payload must not carry canvas")
	}

	hardware := map[string]fpComponent{}
	for _, name := range []string{
		"audio", "osCpu", "deviceMemory", "hardwareConcurrency", "cpuClass",
		"platform", "touchSupport", "videoCard", "architecture",
	} {
		c, ok := rat.Components.get(name)
		if !ok {
			t.Fatalf("fixture missing component %s", name)
		}
		hardware[name] = c
	}
	sensors, ok := rat.Components.get("C_sensors")
	if !ok {
		t.Fatal("fixture missing C_sensors")
	}
	var reduced struct {
		HasOrientationAPI   bool `json:"hasOrientationApi"`
		HasAccelerometerAPI bool `json:"hasAccelerometerApi"`
	}
	if err := json.Unmarshal(sensors.Value, &reduced); err != nil {
		t.Fatalf("parse fixture sensors: %v", err)
	}
	reducedRaw, err := marshalFPJSON(reduced)
	if err != nil {
		t.Fatalf("marshal reduced sensors: %v", err)
	}
	hardware["C_sensors"] = fpComponent{Value: reducedRaw, Duration: sensors.Duration}

	got := fpHashComponents(hardware)
	want := rat.HashesOther.HashHardware
	if want == "" {
		t.Fatal("fixture has no hashHardware")
	}
	if got != want {
		t.Errorf("hashHardware = %q, want %q", got, want)
	}
}

// TestFpComponentsToString covers the serialization corner cases: sorted keys,
// escaping, error components, and the literal "undefined" for missing values.
func TestFpComponentsToString(t *testing.T) {
	comps := map[string]fpComponent{
		"b":        {Duration: 1}, // undefined value
		"a":        {Value: json.RawMessage(`[1,2]`), Duration: 2},
		"c:d|e\\f": {Value: json.RawMessage(`"x"`), Duration: 3},
		"z":        {Error: json.RawMessage(`{}`), Duration: 4},
	}
	got := fpComponentsToString(comps)
	want := `a:[1,2]|b:undefined|c\:d\|e\\f:"x"|z:error`
	if got != want {
		t.Errorf("fpComponentsToString = %q, want %q", got, want)
	}
}

// TestSolvePowLiveChallenge solves the exact challenge issued by the live
// server (mask "6756" over key "bd") and verifies the solution the same way
// the server does: murmur3 x64 128 with the issued seed must start with mask.
func TestSolvePowLiveChallenge(t *testing.T) {
	challenge := powChallenge{Mask: "6756", Key: "bd", Seed: 4094747052}
	solution, err := solvePow(challenge, rand.New(rand.NewSource(1)))
	if err != nil {
		t.Fatalf("solvePow: %v", err)
	}
	if len(solution.Cres) != powCandidateLength {
		t.Fatalf("solution length = %d, want %d", len(solution.Cres), powCandidateLength)
	}
	if !strings.HasPrefix(solution.Cres, challenge.Key) {
		t.Fatalf("solution %q does not start with key %q", solution.Cres, challenge.Key)
	}
	hash := fpMurmurHash128(solution.Cres, challenge.Seed)
	if !strings.HasPrefix(hash, challenge.Mask) {
		t.Fatalf("solution %q hash %q does not satisfy mask %q", solution.Cres, hash, challenge.Mask)
	}
}

// TestSolvePowRejectsDegenerateChallenges guards the solver's input checks.
func TestSolvePowRejectsDegenerateChallenges(t *testing.T) {
	if _, err := solvePow(powChallenge{Mask: "0", Seed: 1}, rand.New(rand.NewSource(1))); err == nil {
		t.Fatal("expected error for missing key")
	}
	if _, err := solvePow(powChallenge{Key: "0123456789abcdef0", Mask: "0", Seed: 1}, rand.New(rand.NewSource(1))); err == nil {
		t.Fatal("expected error for key that leaves no nonce room")
	}
}

// TestAndroidRatSynthesis verifies the synthesized rat matches the real
// client's wire contract: identical component set (minus canvas), FingerprintJS
// emission order, internally consistent hashes, and browser-shaped values.
func TestAndroidRatSynthesis(t *testing.T) {
	rat := androidRat(defaultAndroidProfile())

	if got, want := len(rat.Components.order), 37; got != want {
		t.Fatalf("wire components = %d, want %d", got, want)
	}
	if _, ok := rat.Components.get("canvas"); ok {
		t.Fatal("synthesized wire payload must not carry canvas")
	}
	if !strings.HasPrefix(rat.Components.order[0], "fonts") {
		t.Errorf("first component = %q, want fonts", rat.Components.order[0])
	}
	if got, want := rat.Components.order[len(rat.Components.order)-1], "C_sensors"; got != want {
		t.Errorf("last component = %q, want %q", got, want)
	}

	// The wire payload must round-trip and recompute hashHardware.
	raw, err := json.Marshal(rat)
	if err != nil {
		t.Fatalf("marshal rat: %v", err)
	}
	var reparsed ratPayload
	if err := json.Unmarshal(raw, &reparsed); err != nil {
		t.Fatalf("reparse synthesized rat: %v", err)
	}
	if len(reparsed.Components.order) != 37 {
		t.Fatalf("reparsed components = %d", len(reparsed.Components.order))
	}

	hardware := map[string]fpComponent{}
	for _, name := range []string{
		"audio", "osCpu", "deviceMemory", "hardwareConcurrency", "cpuClass",
		"platform", "touchSupport", "videoCard", "architecture",
	} {
		c, ok := reparsed.Components.get(name)
		if !ok {
			t.Fatalf("synthesized rat missing %s", name)
		}
		hardware[name] = c
	}
	sensors, _ := reparsed.Components.get("C_sensors")
	var reduced struct {
		HasOrientationAPI   bool `json:"hasOrientationApi"`
		HasAccelerometerAPI bool `json:"hasAccelerometerApi"`
	}
	if err := json.Unmarshal(sensors.Value, &reduced); err != nil {
		t.Fatalf("parse synthesized sensors: %v", err)
	}
	reducedRaw, _ := marshalFPJSON(reduced)
	hardware["C_sensors"] = fpComponent{Value: reducedRaw, Duration: sensors.Duration}

	if got, want := fpHashComponents(hardware), reparsed.HashesOther.HashHardware; got != want {
		t.Errorf("hashHardware not recomputable from wire payload: got %q, want %q", got, want)
	}

	if !isHex32(rat.Hash) {
		t.Errorf("rat hash %q is not 32 hex chars", rat.Hash)
	}

	// Component shapes must match the browser's: values first, then duration.
	var probe struct {
		Components map[string]json.RawMessage `json:"components"`
	}
	if err := json.Unmarshal(raw, &probe); err != nil {
		t.Fatalf("probe components: %v", err)
	}
	if v, ok := probe.Components["osCpu"]; !ok || string(v) != `{"duration":0}` {
		t.Errorf("osCpu shape = %s, want undefined-value component", v)
	}
	if v := probe.Components["C_codecs"]; !strings.Contains(string(v), `video/mp4; codecs=\"avc1.42E01E\"`) {
		t.Errorf("C_codecs missing expected codec entry: %s", v)
	}

	// The main hash must cover canvas even though canvas is not transmitted:
	// dropping it from the hashed set must change the hash.
	noCanvas := map[string]fpComponent{}
	for _, name := range reparsed.Components.order {
		noCanvas[name] = reparsed.Components.m[name]
	}
	if fpHashComponents(noCanvas) == reparsed.Hash {
		t.Error("rat hash must depend on the untransmitted canvas component")
	}
}

func TestIsPowCType(t *testing.T) {
	for _, ctype := range []int{127, 128, 129} {
		if !isPowCType(ctype) {
			t.Errorf("isPowCType(%d) = false, want true", ctype)
		}
	}
	for _, ctype := range []int{0, 1, 15, 255, 511, 8191, 16383} {
		if isPowCType(ctype) {
			t.Errorf("isPowCType(%d) = true, want false", ctype)
		}
	}
}

func TestGCRequestWireOrder(t *testing.T) {
	rat := androidRat(defaultAndroidProfile())
	body, err := marshalFPJSON(gcRequest{PageType: pageTypeLoginStart, Lang: "en-US", Rat: rat})
	if err != nil {
		t.Fatalf("marshal gc request: %v", err)
	}
	wire := string(body)
	for _, want := range []string{
		`{"page_type":"LOGIN_START","lang":"en-US","rat":{`,
		`"hash":`,
		`"components":{"fonts":`,
		`"hashesOther":{"hashHardware":`,
	} {
		if !strings.Contains(wire, want) {
			t.Errorf("gc request missing %q in wire order", want)
		}
	}
	if i, j := strings.Index(wire, `"cdata"`), strings.Index(wire, `"hash"`); i != -1 && j != -1 && i < j {
		t.Error("unexpected cdata in request")
	}
}

func newChallengerTestStore(t *testing.T) *Store {
	t.Helper()
	s, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s
}

func isHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune("0123456789abcdef", r) {
			return false
		}
	}
	return true
}

// TestGetChallengeParsesLiveResponse replays the exact /util/gc response
// captured from the live server (JWE cdata + mdata + token) through the
// parser used by the live flow.
func TestGetChallengeParsesLiveResponse(t *testing.T) {
	const cdata = `{"status":200,"body":{"status":"OK","result":{"cid":"eyJhbGciOiJBMjU2S1ciLCJlbmMiOiJBMjU2R0NNIn0.fG_NvjFlkwESthq1cfjUP1LjP6mW3pYa50-_UYFK3q6iMCSIOlPY0g.Lns4ErCszCEr2dzj.roNSm45nU16Cs2UBCkcUAMZuG9r4C2Gw9shEgaW94DMS2Sd1Tqj85VELZN5hu4w3J813Ubtk4UdpnZE2P01Y9ETksacWA-xRYRsERdwFIsksoSWlfuejV7USaR3x2j-MYVFmWtto0y_ihRXkdDkbeDHgoTbSI2FgPRVzBDPcVqsL5LBGHeyd-OodoEIAjDu5k898flk8ZrHlZVVSrDoSpSDtkUeO7CF-hAgKfGNcczHF8W_pUABCGXCozs6rj42wf_wxhK_fih-zxkxJ5PAIAnhg7IKGqmWu46845P4LU7oDqaNnCwdNSHMxvb14_msHuu4yFlr2EvnrEiwUMfWHMoY0UpaD-w.JyAjzjIif4m_WpycHtAU7Q","ctype":127,"ts":"2026-12-25T15:15:21.7942351Z"}}}`
	const mdata = `{"status":200,"body":{"mask":"6756","key":"bd","seed":4094747052}}`
	const token = "@St.ott-v3.IpQUXze7SertZZxDRqTf_lfSCRCKOLVh.Y45d9_dp_mnCExL-wjU4yKSu9ZOKzG_RueIBqkuKk1MCl5UCGcrsrJ2TlOQ59coQP0Scxx7MSJsWLHYnWumrqhnPAOYN7gIJWrA_yIg1rFkGgE5UkytTKCqU3uB82wN_kTeL-xwXZVJpmLu-gGZ46GL5JK639LN6dhM7klPiMnEjsecGs4cevDm9v1TFpRPx2rtRWhqHSXv1K9tJixb-P_ke6wPLQOk4qcOefl1f5R-BCLmQItCbg1Gv_cMhjIwunpL9TVdb-VrjYUZvcTzUcIn5yAyql7eAMevqTuBv8IL93NxGPHbLYqekrJ8InXMZBfY4ESwQSN77jhlTQ5NBPAHTlz3lSk82J8nKv4ZCgl6vUx7Uxlzff50dwjcFozY_UNXQnS_pwZ8WEpd2RvWY0smI0q_naoO7MaLTu9-dti9VIvF1jeP6Az5VOvTOh7TPMKAI1zn4iHS2Qyy8K7o8bwSZ_It7aNJiIYl6kXGD4jC2Kx50IrNEK-50ip0InKJaGAQyz7x1OG_BUE8X0FqQL5IbwdtU0V9jer1ONBsIGclJLWzl35KqQi89FlEMgJg7gxnMOjH6TvnBVZtyiiqRWTWxw_abAbHov6D6Rq9HX1wKERRO4B4fVpT1oqmUfh2aV1MID-LIiqPVljzDvuuUsXF5R3FLAOeFfzprKhqSVbHfdC18xAW0UD3HMZIRWme8xigdoI-cU_gYRPiyfG_B7q-LIUHVQUJTorwIoPvVtc5FeVl42vZEZQ3cuOYUUMMLKjU1r9gtDBFjD2uuff9WJDrpt277i6cePJgaVLhtUBrDG3ARJ-ANqxM9eFRjb8iczLDCJeH3OI5CLY-5AaUqnSN8nuwVHOK0qXe6W55BzbtJidc9hMf22-8ynQDUXl3yZst9lGaRZCnavzXZPbGiesHqaznMTTXzW9JuRk7xaJ9Ax89i_oEp5hx2pFmxaMn_r6W4bdMndGZSBTW0Z5QnX0eoc2UpzrD4CfvKY3Z_3UytBWWWQnvYxvF3k3Iew86RmAKRquBt3VmEWl6rguHk5PZfAhusdW2EVhGTuP8pIYYA1N3KtDD39xKGlFvkmBlwKc0Z0B4bgT1fx9KlSk4jmrXuTaLy3rB7tdBufCSS0cJbRmeYHvz7m_ieWxlfnFYOa943gsEi_j41qnKeoORMhQ"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/util/gc") {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if r.URL.Query().Get("client_id") != clientID {
			t.Errorf("client_id = %q", r.URL.Query().Get("client_id"))
		}
		if r.URL.Query().Get("tracking_id") == "" {
			t.Error("tracking_id missing")
		}
		var req gcRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if req.PageType != pageTypeLoginStart {
			t.Errorf("page_type = %q", req.PageType)
		}
		_ = json.NewEncoder(w).Encode(challengeResponse{CData: cdata, MData: mdata, Token: token})
	}))
	defer srv.Close()

	s := newChallengerTestStore(t)
	s.endpoints.authBaseURL = srv.URL

	issued, err := s.getChallenge(context.Background(), pageTypeLoginStart, "0d7bd4a2-97de-4c62-b5ef-71a71fa56a99", androidRat(defaultAndroidProfile()), nil)
	if err != nil {
		t.Fatalf("getChallenge: %v", err)
	}
	if issued.CData.Body.Result.CType != 127 {
		t.Errorf("ctype = %d, want 127", issued.CData.Body.Result.CType)
	}
	if issued.MData != (powChallenge{Mask: "6756", Key: "bd", Seed: 4094747052}) {
		t.Errorf("mdata = %+v", issued.MData)
	}
	if !strings.HasPrefix(issued.Token, "@St.ott-v3.") {
		t.Errorf("token = %q", issued.Token)
	}

	solution, err := s.solveChallenge(issued)
	if err != nil {
		t.Fatalf("solveChallenge: %v", err)
	}
	if !strings.HasPrefix(fpMurmurHash128(solution.Cres, issued.MData.Seed), issued.MData.Mask) {
		t.Errorf("solution %q fails the mask check", solution.Cres)
	}
}

// TestLoginCompleteRequestShape asserts the exact v2/login/complete body the
// flow submits: password as user_key, the login/start token, and the freshly
// solved challenge.
func TestLoginCompleteRequestShape(t *testing.T) {
	body := loginCompleteRequest{
		UserKey:   "secret-password",
		Token:     "@St.ott-v3.start",
		Challenge: challengeField{Cres: "bdJGNfEaoXX9Yqef", Token: "@St.ott-v3.gc"},
	}
	raw, err := marshalFPJSON(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `{"user_key":"secret-password","token":"@St.ott-v3.start","trust_device":false,"revoke_token":null,"challenge":{"cres":"bdJGNfEaoXX9Yqef","token":"@St.ott-v3.gc"},"passkey_creation_requested":false}`
	if string(raw) != want {
		t.Errorf("login/complete body = %s, want %s", raw, want)
	}
}

// TestCallbackFromPayload covers the login/complete redirect extraction.
func TestCallbackFromPayload(t *testing.T) {
	got := callbackFromPayload(json.RawMessage(`["code=abc123","state=st-9"]`))
	if got != redirectURI+"?code=abc123&state=st-9" {
		t.Errorf("callbackFromPayload(list) = %q", got)
	}
	got = callbackFromPayload(json.RawMessage(`{"code":"abc123","state":"st-9"}`))
	if got != redirectURI+"?code=abc123&state=st-9" {
		t.Errorf("callbackFromPayload(obj) = %q", got)
	}
	if got := callbackFromPayload(json.RawMessage(`[]`)); got != "" {
		t.Errorf("callbackFromPayload(empty) = %q, want empty", got)
	}
}

// TestRatMatchesBrowserComponentOrder compares the synthesized wire component
// order against the live browser fixture: both must enumerate the exact same
// component names in the exact same order.
func TestRatMatchesBrowserComponentOrder(t *testing.T) {
	raw, err := os.ReadFile("testdata/rakuten_gc_request_live.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var body struct {
		Rat ratPayload `json:"rat"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	browserOrder := body.Rat.Components.order

	synth := androidRat(defaultAndroidProfile())
	if len(synth.Components.order) != len(browserOrder) {
		t.Fatalf("component count mismatch: synth %d, browser %d", len(synth.Components.order), len(browserOrder))
	}
	for i, name := range browserOrder {
		if synth.Components.order[i] != name {
			t.Errorf("component %d: synth %q, browser %q", i, synth.Components.order[i], name)
		}
	}

	// Values that must be identical between the synthesized profile and a real
	// V8 browser (engine-stable, not device-specific).
	for _, name := range []string{"math", "audio", "architecture", "vendor", "cookiesEnabled"} {
		synthComp, ok1 := synth.Components.get(name)
		browserComp, ok2 := body.Rat.Components.get(name)
		if !ok1 || !ok2 {
			t.Fatalf("component %s missing (synth=%v browser=%v)", name, ok1, ok2)
		}
		if !bytes.Equal(synthComp.Value, browserComp.Value) {
			t.Errorf("component %s differs:\n synth:   %s\n browser: %s", name, synthComp.Value, browserComp.Value)
		}
	}
}

// TestLiveChallengeRoundTrip performs the live r10-challenger flow against
// login.account.rakuten.com with the synthesized rat and Go-implemented PoW
// solver, using the same mimic transport as the provider. It mints a real
// challenge, solves it, and submits v2/login/start exactly like the browser,
// asserting the same server-side acceptance (200 + password step) observed in
// real Chrome captures on this machine.
//
// Opt-in: SHOP_RAKUTEN_LIVE=1 go test -run TestLiveChallengeRoundTrip
func TestLiveChallengeRoundTrip(t *testing.T) {
	if os.Getenv("SHOP_RAKUTEN_LIVE") == "" {
		t.Skip("set SHOP_RAKUTEN_LIVE=1 to run the live Rakuten challenge round-trip")
	}

	s, err := New(t.TempDir(), nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.endpoints.authBaseURL != defaultEndpoints().authBaseURL {
		t.Fatalf("unexpected auth base %q", s.endpoints.authBaseURL)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	state, err := s.startHeadlessOAuthState()
	if err != nil {
		t.Fatalf("startHeadlessOAuthState: %v", err)
	}
	authorizeURL := s.buildAuthorizeURL(pkceChallenge(state.CodeVerifier), state.OAuthState)
	cookies, err := s.openAuthorizeSession(ctx, authorizeURL)
	if err != nil {
		t.Fatalf("openAuthorizeSession: %v", err)
	}
	t.Logf("authorize OK, cookies: %v", cookieNames(cookies))

	authReq := authorizeRequest{
		ClientID:            clientID,
		RedirectURI:         redirectURI,
		Scope:               riamScope,
		ResponseType:        "code",
		UILocales:           s.challengeLang(),
		State:               state.OAuthState,
		Display:             "page",
		CodeChallenge:       pkceChallenge(state.CodeVerifier),
		CodeChallengeMethod: "S256",
		R10DisableIntra:     true,
		R10ClientProfile:    riamProfile,
		Resource:            riamResource,
	}
	trackingID := newUUIDv4()
	if _, err := s.postLoginAPI(ctx, http.MethodPost, "/v2/login", loginAPIRequest{AuthorizeRequest: authReq}, trackingID, cookies); err != nil {
		t.Fatalf("v2/login init: %v", err)
	}
	t.Log("v2/login init OK")

	rat := androidRat(defaultAndroidProfile())
	startChallenge, err := s.getChallenge(ctx, pageTypeLoginStart, trackingID, rat, cookies)
	if err != nil {
		t.Fatalf("getChallenge: %v", err)
	}
	t.Logf("challenge issued: ctype=%d cid=%.24s... mask=%q key=%q seed=%d token=%.24s...",
		startChallenge.CData.Body.Result.CType, startChallenge.CData.Body.Result.CID,
		startChallenge.MData.Mask, startChallenge.MData.Key, startChallenge.MData.Seed, startChallenge.Token)
	if !isPowCType(startChallenge.CData.Body.Result.CType) {
		t.Fatalf("live server issued non-PoW challenge type %d (bot protection escalated)", startChallenge.CData.Body.Result.CType)
	}

	solution, err := s.solveChallenge(startChallenge)
	if err != nil {
		t.Fatalf("solveChallenge: %v", err)
	}
	t.Logf("pow solved: cres=%q iterations=%d in %.1fms",
		solution.Cres, solution.Iterations, solution.ExecutionMS)

	bio := newBioCounters(time.Now().UnixMilli())

	startResp := loginStartResponse{}
	err = s.postLoginAPIInto(ctx, "/v2/login/start", loginStartRequest{
		UserID:            "qa-bot-probe@rakuten.com",
		AuthorizeRequest:  authReq,
		Challenge:         challengeField{Cres: solution.Cres, Token: startChallenge.Token},
		Bio:               bio,
		Rat:               rat,
		WebAuthnSupported: false,
	}, trackingID, cookies, &startResp)
	if err != nil {
		t.Fatalf("v2/login/start: %v", err)
	}
	t.Logf("v2/login/start accepted: type=%q types=%v token=%.24s...",
		startResp.Type, startResp.Types, startResp.Token)

	// Telemetry push to the challenger API, like the browser's getData().
	if err := s.pushChallengeTelemetry(ctx, startChallenge.CData.Body.Result.CID, trackingID, bio); err != nil {
		t.Errorf("telemetry push /v1.0/p rejected: %v", err)
	} else {
		t.Log("challenger /v1.0/p push accepted")
	}

	// Server-side validation gate: an accepted challenge yields the password
	// step, exactly like the real browser session.
	if startResp.Type != "password" {
		t.Fatalf("live server did not accept the reversed challenge: type=%q", startResp.Type)
	}
}

func cookieNames(cookies map[string]string) []string {
	names := make([]string, 0, len(cookies))
	for name := range cookies {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// TestHeadlessLoginFullFlow drives the complete headless login against a
// scripted server that mimics the live endpoints, verifying the request
// sequence and challenge submission end-to-end.
func TestHeadlessLoginFullFlow(t *testing.T) {
	const completeToken = "@St.ott-v3.session-token"
	var sawChallengeRequests int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/sso/authorize"):
			w.Header().Set("Set-Cookie", "ODID=84e3c2bf-14f8-468a-99da-3150289c4d53; Path=/; Secure; HttpOnly")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("<html>login</html>"))
		case r.URL.Path == "/p" || strings.HasSuffix(r.URL.Path, "/v1.0/p"):
			var push pushRequest
			if err := json.NewDecoder(r.Body).Decode(&push); err != nil {
				t.Errorf("decode push: %v", err)
			}
			if !strings.HasPrefix(push.CID, "cid-LOGIN_START") {
				t.Errorf("push cid = %q, want the login/start challenge cid", push.CID)
			}
			if push.BotD.IsBot {
				t.Errorf("push botd = %+v, want non-bot", push.BotD)
			}
			if r.Header.Get("Content-Type") != "text/plain; charset=utf-8" {
				t.Errorf("push content-type = %q", r.Header.Get("Content-Type"))
			}
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/v2/login":
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "", "agreement_links": map[string]any{}})
		case r.URL.Path == "/util/gc":
			sawChallengeRequests++
			var req gcRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.PageType != pageTypeLoginStart && req.PageType != pageTypeLoginCompletePass {
				t.Errorf("gc page_type = %q", req.PageType)
			}
			if len(req.Rat.Components.order) != 37 {
				t.Errorf("gc rat components = %d", len(req.Rat.Components.order))
			}
			cdata := `{"status":200,"body":{"status":"OK","result":{"cid":"cid-` + req.PageType + `","ctype":127,"ts":"now"}}}`
			var mdata string
			if sawChallengeRequests == 1 {
				mdata = `{"status":200,"body":{"mask":"6756","key":"bd","seed":4094747052}}`
			} else {
				mdata = `{"status":200,"body":{"mask":"c0de","key":"ff","seed":123456789}}`
			}
			_ = json.NewEncoder(w).Encode(challengeResponse{CData: cdata, MData: mdata, Token: "@St.ott-v3.gc" + r.FormValue("tracking_id")})
		case r.URL.Path == "/v2/login/start":
			var req loginStartRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode start: %v", err)
			}
			if req.UserID != "user@example.com" {
				t.Errorf("start user_id = %q", req.UserID)
			}
			if !strings.HasPrefix(req.Challenge.Cres, "bd") || len(req.Challenge.Cres) != powCandidateLength {
				t.Errorf("start cres = %q", req.Challenge.Cres)
			}
			if !strings.HasPrefix(req.Challenge.Token, "@St.ott-v3.") {
				t.Errorf("start challenge token = %q", req.Challenge.Token)
			}
			if req.Type != nil {
				t.Errorf("start type should be null, got %q", *req.Type)
			}
			if req.Rat.Hash == "" || req.Rat.HashesOther.HashHardware == "" {
				t.Error("start rat missing hashes")
			}
			if req.Bio.StartTime == 0 {
				t.Error("start bio missing start_time")
			}
			if r.Header.Get("X-Correlation-ID") == "" {
				t.Error("start missing X-Correlation-ID")
			}
			_ = json.NewEncoder(w).Encode(loginStartResponse{UserID: req.UserID, Token: completeToken, Type: "password", Types: []string{"password"}})
		case r.URL.Path == "/v2/login/complete":
			var req loginCompleteRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Errorf("decode complete: %v", err)
			}
			if req.UserKey != "hunter2" {
				t.Errorf("complete user_key = %q", req.UserKey)
			}
			if req.Token != completeToken {
				t.Errorf("complete token = %q", req.Token)
			}
			if !strings.HasPrefix(req.Challenge.Cres, "ff") || len(req.Challenge.Cres) != powCandidateLength {
				t.Errorf("complete cres = %q", req.Challenge.Cres)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"redirect_uri": redirectURI + "?code=AUTHCODE&state=st-1",
				"payload":      []string{"code=AUTHCODE", "state=st-1"},
			})
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	s := newChallengerTestStore(t)
	s.endpoints.authBaseURL = srv.URL
	s.endpoints.challengerAPIBaseURL = srv.URL + "/v1.0"

	state, err := s.startHeadlessOAuthState()
	if err != nil {
		t.Fatalf("startHeadlessOAuthState: %v", err)
	}

	authorizeURL := s.buildAuthorizeURL(pkceChallenge(state.CodeVerifier), state.OAuthState)
	cookies, err := s.openAuthorizeSession(context.Background(), authorizeURL)
	if err != nil {
		t.Fatalf("openAuthorizeSession: %v", err)
	}
	if cookies["ODID"] == "" {
		t.Errorf("ODID cookie missing: %v", cookies)
	}

	// Run headlessLogin's transport steps against the scripted server, but
	// with a stand-in flow to avoid persisting real OAuth state.
	authReq := authorizeRequest{
		ClientID: clientID, RedirectURI: redirectURI, Scope: riamScope, ResponseType: "code",
		UILocales: "en-US", State: state.OAuthState, Display: "page",
		CodeChallenge: pkceChallenge(state.CodeVerifier), CodeChallengeMethod: "S256",
		R10GuestLogin: false, R10DisableIntra: true, R10ClientProfile: riamProfile, Resource: riamResource,
	}
	if _, err := s.postLoginAPI(context.Background(), http.MethodPost, "/v2/login", loginAPIRequest{AuthorizeRequest: authReq}, state.OAuthState, cookies); err != nil {
		t.Fatalf("v2/login: %v", err)
	}

	rat := androidRat(defaultAndroidProfile())
	bio := newBioCounters(1798212194156)

	startChallenge, err := s.getChallenge(context.Background(), pageTypeLoginStart, state.OAuthState, rat, cookies)
	if err != nil {
		t.Fatalf("getChallenge(start): %v", err)
	}
	startSolution, err := s.solveChallenge(startChallenge)
	if err != nil {
		t.Fatalf("solveChallenge(start): %v", err)
	}

	var startResp loginStartResponse
	if err := s.postLoginAPIInto(context.Background(), "/v2/login/start", loginStartRequest{
		UserID:           "user@example.com",
		AuthorizeRequest: authReq,
		Challenge:        challengeField{Cres: startSolution.Cres, Token: startChallenge.Token},
		Bio:              bio,
		Rat:              rat,
	}, state.OAuthState, cookies, &startResp); err != nil {
		t.Fatalf("v2/login/start: %v", err)
	}
	if startResp.Type != "password" || startResp.Token != completeToken {
		t.Fatalf("login/start response = %+v", startResp)
	}

	if err := s.pushChallengeTelemetry(context.Background(), startChallenge.CData.Body.Result.CID, state.OAuthState, bio); err != nil {
		t.Fatalf("telemetry push: %v", err)
	}

	completeChallenge, err := s.getChallenge(context.Background(), pageTypeLoginCompletePass, state.OAuthState, rat, cookies)
	if err != nil {
		t.Fatalf("getChallenge(complete): %v", err)
	}
	completeSolution, err := s.solveChallenge(completeChallenge)
	if err != nil {
		t.Fatalf("solveChallenge(complete): %v", err)
	}

	var completeResp loginCompleteResponse
	if err := s.postLoginAPIInto(context.Background(), "/v2/login/complete", loginCompleteRequest{
		UserKey:   "hunter2",
		Token:     startResp.Token,
		Challenge: challengeField{Cres: completeSolution.Cres, Token: completeChallenge.Token},
	}, state.OAuthState, cookies, &completeResp); err != nil {
		t.Fatalf("v2/login/complete: %v", err)
	}
	if completeResp.Error != nil {
		t.Fatalf("login/complete error: %+v", completeResp.Error)
	}
	if !strings.HasPrefix(completeResp.RedirectURI, redirectURI) || !strings.Contains(completeResp.RedirectURI, "code=AUTHCODE") {
		t.Fatalf("login/complete redirect = %q", completeResp.RedirectURI)
	}
	if sawChallengeRequests != 2 {
		t.Errorf("challenge requests = %d, want 2", sawChallengeRequests)
	}
}
