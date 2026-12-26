package rakuten

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	randv2 "math/rand/v2"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/saucesteals/shop"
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
		if len(tc.input) == powCandidateLength && isASCII(tc.input) {
			var b [powCandidateLength]byte
			copy(b[:], tc.input)
			h1, h2 := powMurmurHash128Block16(b, tc.seed)
			var out [16]byte
			binary.BigEndian.PutUint64(out[0:8], h1)
			binary.BigEndian.PutUint64(out[8:16], h2)
			if got := hex.EncodeToString(out[:]); got != tc.want {
				t.Errorf("powMurmurHash128Block16(%q, %d) = %q, want %q", tc.input, tc.seed, got, tc.want)
			}
		}
	}

	// Non-ASCII UTF-16 parity: low byte of each UTF-16 code unit must match
	// an ASCII string with the same low bytes (e.g., U+3042 'あ' has low byte 0x42 'B').
	if got, want := fpMurmurHash128("あ", 0), fpMurmurHash128("B", 0); got != want {
		t.Errorf("non-ASCII fpMurmurHash128(\"あ\", 0) = %q, want %q (same low byte 0x42)", got, want)
	}
	if got, want := powMurmurHash128("あいう", 0), powMurmurHash128("BDF", 0); got != want {
		t.Errorf("non-ASCII powMurmurHash128(\"あいう\", 0) = %q, want %q", got, want)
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
	cres, err := solvePow(context.Background(), challenge, randv2.New(randv2.NewPCG(1, 2)))
	if err != nil {
		t.Fatalf("solvePow: %v", err)
	}
	if len(cres) != powCandidateLength {
		t.Fatalf("solution length = %d, want %d", len(cres), powCandidateLength)
	}
	if !strings.HasPrefix(cres, challenge.Key) {
		t.Fatalf("solution %q does not start with key %q", cres, challenge.Key)
	}
	hash := fpMurmurHash128(cres, challenge.Seed)
	if !strings.HasPrefix(hash, challenge.Mask) {
		t.Fatalf("solution %q hash %q does not satisfy mask %q", cres, hash, challenge.Mask)
	}
}

// TestSolvePowRejectsDegenerateChallenges guards the solver's input checks
// and context cancellation.
func TestSolvePowRejectsDegenerateChallenges(t *testing.T) {
	rng := randv2.New(randv2.NewPCG(1, 2))
	if _, err := solvePow(context.Background(), powChallenge{Mask: "0", Seed: 1}, rng); err == nil {
		t.Fatal("expected error for missing key")
	}
	if _, err := solvePow(context.Background(), powChallenge{Key: "0123456789abcdef", Mask: "0", Seed: 1}, rng); err == nil {
		t.Fatal("expected error for 16-byte key leaving no nonce room")
	}
	if _, err := solvePow(context.Background(), powChallenge{Key: "0123456789abcdef0", Mask: "0", Seed: 1}, rng); err == nil {
		t.Fatal("expected error for >16-byte key")
	}
	if _, err := solvePow(context.Background(), powChallenge{Key: "あ", Mask: "0", Seed: 1}, rng); err == nil {
		t.Fatal("expected error for non-ASCII key")
	}
	if _, err := solvePow(context.Background(), powChallenge{Key: "bd", Mask: "675A", Seed: 1}, rng); err == nil {
		t.Fatal("expected error for uppercase hex mask")
	}
	if _, err := solvePow(context.Background(), powChallenge{Key: "bd", Mask: "ZZZZ", Seed: 1}, rng); err == nil {
		t.Fatal("expected error for non-hex mask")
	}
	if _, err := solvePow(context.Background(), powChallenge{Key: "bd", Mask: strings.Repeat("0", 33), Seed: 1}, rng); err == nil {
		t.Fatal("expected error for mask longer than 32 hex chars")
	}

	// Verify ctx cancellation aborts mid-solve on an impossible mask.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	_, err := solvePow(ctx, powChallenge{Key: "bd", Mask: "00000000000000000000000000000000", Seed: 1}, rng)
	assertShopErrorCode(t, err, shop.ErrNetwork)
}

func TestPowMaskMatchesLongPrefix(t *testing.T) {
	// Live browser vector: "bdJGNfEaoXX9Yqef", seed 4094747052 -> "6756902df6a0ac3c335b472508cef3e9"
	var b [powCandidateLength]byte
	copy(b[:], "bdJGNfEaoXX9Yqef")
	h1, h2 := powMurmurHash128Block16(b, 4094747052)
	const fullHash = "6756902df6a0ac3c335b472508cef3e9"
	for n := 1; n <= len(fullHash); n++ {
		m, err := parsePowMask(fullHash[:n])
		if err != nil {
			t.Fatalf("parsePowMask(%q): %v", fullHash[:n], err)
		}
		if !m.matches(h1, h2) {
			t.Fatalf("mask %q failed to match hash %q", fullHash[:n], fullHash)
		}
	}
	m, _ := parsePowMask("6756902df6a0ac3c335b472508cef3e8")
	if m.matches(h1, h2) {
		t.Fatal("mismatched 32-char mask unexpectedly matched")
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
	ratRaw, err := marshalFPJSON(androidRat(defaultAndroidProfile()))
	if err != nil {
		t.Fatalf("marshal rat: %v", err)
	}
	body, err := marshalFPJSON(omniGCRequest{PageType: omniPageLoginStart, Lang: omniUILocale, Rat: ratRaw})
	if err != nil {
		t.Fatalf("marshal gc request: %v", err)
	}
	wire := string(body)
	for _, want := range []string{
		`{"page_type":"LOGIN_START","lang":"ja-JP","rat":{`,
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

// TestSolveStepChallengeParsesLiveResponse replays the exact /util/gc response
// captured from the live server (JWE cdata + mdata + token) through
// omniSession.solveStepChallenge.
func TestSolveStepChallengeParsesLiveResponse(t *testing.T) {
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
		var req omniGCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if req.PageType != omniPageLoginStart {
			t.Errorf("page_type = %q", req.PageType)
		}
		_ = json.NewEncoder(w).Encode(omniGCResponse{CData: cdata, MData: mdata, Token: token})
	}))
	defer srv.Close()

	s := newChallengerTestStore(t)
	s.endpoints.authBaseURL = srv.URL

	omni, err := s.newOmniSession()
	if err != nil {
		t.Fatalf("newOmniSession: %v", err)
	}
	omni.trackingID = "0d7bd4a2-97de-4c62-b5ef-71a71fa56a99"
	solver := newPowChallengeSession(time.Now().UnixMilli())

	ch, cres, err := omni.solveStepChallenge(context.Background(), solver, omniPageLoginStart)
	if err != nil {
		t.Fatalf("solveStepChallenge: %v", err)
	}
	if ch.CType != 127 {
		t.Errorf("ctype = %d, want 127", ch.CType)
	}
	if !strings.HasPrefix(ch.Token, "@St.ott-v3.") {
		t.Errorf("token = %q", ch.Token)
	}
	if !strings.HasPrefix(fpMurmurHash128(cres, 4094747052), "6756") {
		t.Errorf("solution %q fails the mask check", cres)
	}
}

// TestLoginCompleteRequestShape asserts the exact v2/login/complete body the
// flow submits: password as user_key, the login/start token, and the freshly
// solved challenge.
func TestLoginCompleteRequestShape(t *testing.T) {
	body := omniLoginCompleteRequest{
		UserKey:   "secret-password",
		Token:     "@St.ott-v3.start",
		Challenge: omniChallengeField{Cres: "bdJGNfEaoXX9Yqef", Token: "@St.ott-v3.gc"},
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
// login.account.rakuten.com through the unified omniSession + built-in PoW
// solver, using the same mimic transport as the provider. It mints a real
// challenge, solves it, submits v2/login/start, and sends the /v1.0/p
// telemetry push, asserting the same server-side acceptance (200 + password
// step) observed in real Chrome captures.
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

	verifier, _ := generatePKCE()
	oauthState := generateState()
	codeChallenge := pkceChallenge(verifier)
	authURL := s.buildAuthorizeURL(codeChallenge, oauthState)

	omni, err := s.newOmniSession()
	if err != nil {
		t.Fatalf("newOmniSession: %v", err)
	}
	if _, err := omni.bootstrapAuthorize(ctx, authURL); err != nil {
		t.Fatalf("bootstrapAuthorize: %v", err)
	}
	t.Logf("authorize OK, trackingID=%s cookies=%d", omni.trackingID, len(omni.cookies.exportCookies()))

	authReq := buildOmniAuthorizeRequest(codeChallenge, oauthState)
	if _, err := omni.postJSON(ctx, "/v2/login", omniLoginInitRequest{AuthorizeRequest: authReq}); err != nil {
		t.Fatalf("v2/login init: %v", err)
	}
	t.Log("v2/login init OK")

	solver := newPowChallengeSession(time.Now().UnixMilli())
	solveStart := time.Now()
	startCh, startCres, err := omni.solveStepChallenge(ctx, solver, omniPageLoginStart)
	if err != nil {
		t.Fatalf("solveStepChallenge: %v", err)
	}
	t.Logf("challenge solved: ctype=%d cid=%.24s... cres=%q elapsed=%s token=%.24s...",
		startCh.CType, startCh.CID, startCres, time.Since(solveStart).Round(time.Millisecond), startCh.Token)

	var startResp omniLoginStepResponse
	err = omni.postJSONInto(ctx, "/v2/login/start", omniLoginStartRequest{
		UserID:            "qa-bot-probe@rakuten.com",
		AuthorizeRequest:  authReq,
		Challenge:         omniChallengeField{Cres: startCres, Token: startCh.Token},
		Bio:               rawJSONOrNil(solver.bioJSON()),
		Rat:               rawJSONOrNil(solver.ratJSON()),
		WebAuthnSupported: false,
	}, &startResp)
	if err != nil {
		t.Fatalf("v2/login/start: %v", err)
	}
	t.Logf("v2/login/start accepted: type=%q types=%v token=%.24s...",
		startResp.Type, startResp.Types, startResp.Token)

	if payload := rawJSONOrNil(solver.telemetryPush(startCh.CID)); len(payload) > 0 {
		if err := omni.pushTelemetry(ctx, payload); err != nil {
			t.Errorf("telemetry push /v1.0/p rejected: %v", err)
		} else {
			t.Log("challenger /v1.0/p push accepted")
		}
	}

	if startResp.Type != "password" {
		t.Fatalf("live server did not accept the reversed challenge: type=%q", startResp.Type)
	}
}

func BenchmarkPowMurmurHash128(b *testing.B) {
	const input = "bdJGNfEaoXX9Yqef"
	const seed = 4094747052
	b.ReportAllocs()
	for b.Loop() {
		_ = powMurmurHash128(input, seed)
	}
}

func BenchmarkPowMurmurHash128Block16(b *testing.B) {
	var input [powCandidateLength]byte
	copy(input[:], "bdJGNfEaoXX9Yqef")
	const seed = 4094747052
	b.ReportAllocs()
	for b.Loop() {
		_, _ = powMurmurHash128Block16(input, seed)
	}
}

func BenchmarkSolvePow(b *testing.B) {
	ch := powChallenge{Mask: "6756", Key: "bd", Seed: 4094747052}
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		cres, err := solvePow(ctx, ch, randv2.New(randv2.NewPCG(1, 2)))
		if err != nil {
			b.Fatal(err)
		}
		_ = cres
	}
}

// TestPowChallengeSessionPayloads verifies the wire payloads a built-in PoW
// session hands to loginWithOmni: a browser-shaped rat that is stable for the
// whole login, bio counters in the login APIs' field order, and the telemetry
// push body in the web component's field order.
func TestPowChallengeSessionPayloads(t *testing.T) {
	sess := newPowChallengeSession(time.Now().UnixMilli())

	rat := sess.ratJSON()
	if len(rat) == 0 {
		t.Fatal("ratJSON() is empty")
	}
	if again := sess.ratJSON(); !bytes.Equal(rat, again) {
		t.Fatalf("ratJSON() not stable within a session")
	}
	want, err := marshalFPJSON(androidRat(defaultAndroidProfile()))
	if err != nil {
		t.Fatalf("marshal reference rat: %v", err)
	}
	if string(rat) != string(want) {
		t.Errorf("ratJSON() differs from androidRat(defaultAndroidProfile())")
	}
	var parsed ratPayload
	if err := json.Unmarshal(rat, &parsed); err != nil {
		t.Fatalf("reparse ratJSON(): %v", err)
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

	bio := string(sess.bioJSON())
	if !strings.HasPrefix(bio, `{"kp":`) ||
		strings.Index(bio, `"mc":`) < strings.Index(bio, `"kp":`) ||
		strings.Index(bio, `"mm":`) < strings.Index(bio, `"mc":`) ||
		strings.Index(bio, `"start_time":`) < strings.Index(bio, `"mm":`) ||
		!strings.HasSuffix(bio, `,"ts":2}`) {
		t.Errorf("bio field order = %s, want kp,mc,mm,start_time,ts", bio)
	}
	var bioCounters bioCounters
	if err := json.Unmarshal(sess.bioJSON(), &bioCounters); err != nil {
		t.Fatalf("reparse bioJSON(): %v", err)
	}
	if bioCounters.KP < 24 || bioCounters.MC != 4 || bioCounters.MM < 12 || bioCounters.StartTime <= 0 {
		t.Errorf("bio counters implausible: %+v", bioCounters)
	}

	if got := sess.telemetryPush(""); got != nil {
		t.Errorf(`telemetryPush("") = %s, want nil`, got)
	}
	push := sess.telemetryPush("cid-LOGIN_START")
	if !strings.HasPrefix(string(push), `{"cid":"cid-LOGIN_START","bio":{"start_time":`) {
		t.Errorf("push field order = %s, want cid then start_time-first bio", push)
	}
	if !strings.HasSuffix(string(push), `,"botd":{"isBot":false,"botType":""}}`) {
		t.Errorf("push botd = %s, want non-bot verdict", push)
	}
	var pushBody pushRequest
	if err := json.Unmarshal(push, &pushBody); err != nil {
		t.Fatalf("reparse telemetryPush(): %v", err)
	}
	if pushBody.CID != "cid-LOGIN_START" || pushBody.BotD.IsBot {
		t.Errorf("push = %+v, want cid-LOGIN_START and non-bot", pushBody)
	}
	if pushBody.Bio.KP != bioCounters.KP || pushBody.Bio.StartTime != bioCounters.StartTime ||
		pushBody.Bio.MC != bioCounters.MC || pushBody.Bio.MM != bioCounters.MM || pushBody.Bio.TS != bioCounters.TS {
		t.Errorf("push bio %+v does not mirror session bio %+v", pushBody.Bio, bioCounters)
	}
}

// TestPowChallengeSessionSolve covers EMPTY pass-through, PoW solving,
// non-PoW rejection, malformed mdata, and context cancellation.
func TestPowChallengeSessionSolve(t *testing.T) {
	const liveMD = `{"status":200,"body":{"mask":"6756","key":"bd","seed":4094747052}}`

	sess := newPowChallengeSession(time.Now().UnixMilli())
	ctx := context.Background()

	if cres, err := sess.solve(ctx, omniChallenge{CType: omniChallengeEmpty, PageType: omniPageLoginStart}); err != nil || cres != "" {
		t.Fatalf("solve(EMPTY) = (%q, %v), want empty pass-through", cres, err)
	}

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
		cres, err := sess.solve(ctx, omniChallenge{
			CType: tc.ctype, MData: tc.mdata, PageType: omniPageLoginCompletePassword,
			Token: "@St.ott-v3.gc", CID: "cid-1",
		})
		if err != nil {
			t.Fatalf("solve(ctype=%d): %v", tc.ctype, err)
		}
		if len(cres) != powCandidateLength || !strings.HasPrefix(cres, tc.key) {
			t.Errorf("solve(ctype=%d) cres = %q, want %d chars starting with %q", tc.ctype, cres, powCandidateLength, tc.key)
		}
		if hash := powMurmurHash128(cres, tc.seed); !strings.HasPrefix(hash, tc.mask) {
			t.Errorf("cres %q hash %q does not satisfy mask %q", cres, hash, tc.mask)
		}
	}

	for _, ctype := range []int{1, 15, 511, 8191, 16383} {
		_, err := sess.solve(ctx, omniChallenge{CType: ctype, MData: liveMD, PageType: omniPageLoginStart, Token: "@St.ott-v3.x"})
		assertShopErrorCode(t, err, shop.ErrAuthFailed)
	}

	_, err := sess.solve(ctx, omniChallenge{CType: 127, PageType: omniPageLoginStart})
	assertShopErrorCode(t, err, shop.ErrStoreError)
	_, err = sess.solve(ctx, omniChallenge{CType: 127, MData: `{"status":200,"body":{}}`, PageType: omniPageLoginStart})
	assertShopErrorCode(t, err, shop.ErrStoreError)

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = sess.solve(cancelled, omniChallenge{CType: 127, MData: liveMD, PageType: omniPageLoginStart})
	assertShopErrorCode(t, err, shop.ErrNetwork)
}

// TestOmniSolveStepChallengeRejectsMalformedCData ensures undecodable cdata
// from /util/gc surfaces an error instead of silently passing as EMPTY (ctype 0).
func TestOmniSolveStepChallengeRejectsMalformedCData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(omniGCResponse{CData: "{not-json", Token: "@St.ott-v3.x"})
	}))
	defer srv.Close()

	s := newChallengerTestStore(t)
	s.endpoints.authBaseURL = srv.URL
	omni, err := s.newOmniSession()
	if err != nil {
		t.Fatalf("newOmniSession: %v", err)
	}
	omni.trackingID = "tid-1"
	_, _, err = omni.solveStepChallenge(context.Background(), newPowChallengeSession(1), omniPageLoginStart)
	assertShopErrorCode(t, err, shop.ErrStoreError)
}

// TestOmniPasswordLoginFullFlow drives Store.Login(username, password) against
// a scripted Omni server with zero external wiring, verifying that passwords
// with leading/trailing spaces are preserved verbatim, PoW challenges are
// solved, telemetry is pushed, and OSSO/OSAT SSO cookies are persisted.
func TestOmniPasswordLoginFullFlow(t *testing.T) {
	const (
		username   = "user@example.com"
		password   = "  hunter2  "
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
		oauthState       string
		gcMints          int
		omniStarts       int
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
			if gotTracking := r.URL.Query().Get("tracking_id"); gotTracking != trackingID {
				t.Errorf("omni gc tracking_id = %q, want the absorbed %q", gotTracking, trackingID)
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
			if req.Lang != omniUILocale {
				t.Errorf("gc lang = %q, want %q", req.Lang, omniUILocale)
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
			_ = json.NewEncoder(w).Encode(omniGCResponse{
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
			if r.Header.Get("Accept") != "application/json" {
				t.Errorf("omni start Accept = %q, want application/json", r.Header.Get("Accept"))
			}
			if r.Header.Get("Origin") != srv.URL || r.Header.Get("X-Membership-Sticky") != stickyHdr {
				t.Errorf("omni start Origin/Sticky = %q/%q", r.Header.Get("Origin"), r.Header.Get("X-Membership-Sticky"))
			}

			mu.Lock()
			omniStarts++
			mu.Unlock()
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
				t.Errorf("complete user_key = %q, want %q", req.UserKey, password)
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

	store, err := New(t.TempDir(), srv.Client())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	store.endpoints.authBaseURL = srv.URL
	store.endpoints.challengerAPIBaseURL = srv.URL + "/v1.0"

	res, err := store.Login(context.Background(), map[string]string{"username": username, "password": password})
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
	if omniStarts != 1 {
		t.Errorf("omni login/start runs = %d, want 1", omniStarts)
	}
	if gcMints != 2 {
		t.Errorf("challenge mints = %d, want 2 (LOGIN_START + LOGIN_COMPLETE_PASSWORD)", gcMints)
	}
	if telemetryCid == "" || telemetryTrackID != trackingID {
		t.Errorf("telemetry push = (cid=%q tracking=%q), want the login/start cid and absorbed tracking id", telemetryCid, telemetryTrackID)
	}
}
