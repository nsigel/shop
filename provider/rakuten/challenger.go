package rakuten

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	mathrand "math/rand"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/saucesteals/shop"
)

// r10-challenger is Rakuten's PoW bot protection mounted by the Omni login SPA
// (login.account.rakuten.com). The web component collects a FingerprintJS
// v3.4.2 based "rat" and asks the host page to mint a challenge via
// POST /util/gc. Responses with ctype 127 (POW) carry mdata
// {"mask","key","seed"}: a solution is a 16-character alphanumeric string
// starting with key whose FingerprintJS murmur3 x64 128 hash, seeded with
// seed, has the hexadecimal mask as its prefix. The solved string ("cres") plus
// the issued "@St.ott-v3" token are validated server-side by v2/login/start
// and v2/login/complete through the top-level challenge field.

const (
	// powCTypes are the ctypes served as proof-of-work (POW, POW_201, POW_301).
	powCT127 = 127
	powCT128 = 128
	powCT129 = 129

	// powCandidateLength is the fixed candidate length produced by the
	// r10-challenger worker (key padded with random alphanumerics to 16).
	powCandidateLength = 16

	powAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
)

// isPowCType reports whether a challenge ctype is a proof-of-work variant.
func isPowCType(ctype int) bool {
	return ctype == powCT127 || ctype == powCT128 || ctype == powCT129
}

// ---------------------------------------------------------------------------
// FingerprintJS murmur3 x64 128
// ---------------------------------------------------------------------------

const (
	murmurC1 uint64 = 0x87c37b91114253d5
	murmurC2 uint64 = 0x4cf5ad432745937f
)

// fpMurmurHash128 ports the FingerprintJS v3.4.2 murmur3 x64 128 used by
// hashComponents (bundle: fpjs murmurX64Hash128). Input is hashed over the low
// byte of each UTF-16 code unit; length is the number of code units.
func fpMurmurHash128(input string, seed uint32) string {
	return murmurHash128(input, seed, true)
}

// powMurmurHash128 ports the r10-challenger PoW worker's murmur3 x64 128
// (bundle: Hash.x64hash128). Its tail switch breaks after each case, so only
// tail lengths of exactly 1 or 9 mix a byte into the state; every other tail
// length contributes nothing but the length. Both variants agree on all
// 16-character PoW candidates (no tail), but the worker variant is what the
// server replays when verifying cres.
func powMurmurHash128(input string, seed uint32) string {
	return murmurHash128(input, seed, false)
}

func murmurHash128(input string, seed uint32, tailFallthrough bool) string {
	units := utf16.Encode([]rune(input))

	blockCount := len(units) / 16
	h1 := uint64(seed)
	h2 := uint64(seed)

	word := func(i int) uint64 {
		return uint64(units[i]&0xFF) | uint64(units[i+1]&0xFF)<<8 | uint64(units[i+2]&0xFF)<<16 | uint64(units[i+3]&0xFF)<<24
	}

	for b := 0; b < blockCount; b++ {
		l := b * 16
		k1 := word(l+4)<<32 | word(l)
		k2 := word(l+12)<<32 | word(l+8)

		k1 = rotl64(k1*murmurC1, 31) * murmurC2
		h1 ^= k1
		h1 = rotl64(h1, 27) + h2
		h1 = h1*5 + 0x52dce729

		k2 = rotl64(k2*murmurC2, 33) * murmurC1
		h2 ^= k2
		h2 = rotl64(h2, 31) + h1
		h2 = h2*5 + 0x38495ab5
	}

	tail := units[blockCount*16:]
	t := len(tail)
	k1 := uint64(0)
	k2 := uint64(0)
	if tailFallthrough {
		// Upstream FingerprintJS: the switch falls through every case below
		// the tail length, mixing the accumulated bytes at the end of each
		// 8-byte half.
		switch {
		case t > 14:
			k2 ^= uint64(tail[14]&0xFF) << 48
			fallthrough
		case t > 13:
			k2 ^= uint64(tail[13]&0xFF) << 40
			fallthrough
		case t > 12:
			k2 ^= uint64(tail[12]&0xFF) << 32
			fallthrough
		case t > 11:
			k2 ^= uint64(tail[11]&0xFF) << 24
			fallthrough
		case t > 10:
			k2 ^= uint64(tail[10]&0xFF) << 16
			fallthrough
		case t > 9:
			k2 ^= uint64(tail[9]&0xFF) << 8
			fallthrough
		case t > 8:
			k2 ^= uint64(tail[8] & 0xFF)
			k2 = rotl64(k2*murmurC2, 33) * murmurC1
			h2 ^= k2
			fallthrough
		case t > 7:
			k1 ^= uint64(tail[7]&0xFF) << 56
			fallthrough
		case t > 6:
			k1 ^= uint64(tail[6]&0xFF) << 48
			fallthrough
		case t > 5:
			k1 ^= uint64(tail[5]&0xFF) << 40
			fallthrough
		case t > 4:
			k1 ^= uint64(tail[4]&0xFF) << 32
			fallthrough
		case t > 3:
			k1 ^= uint64(tail[3]&0xFF) << 24
			fallthrough
		case t > 2:
			k1 ^= uint64(tail[2]&0xFF) << 16
			fallthrough
		case t > 1:
			k1 ^= uint64(tail[1]&0xFF) << 8
			fallthrough
		case t > 0:
			k1 ^= uint64(tail[0] & 0xFF)
			k1 = rotl64(k1*murmurC1, 31) * murmurC2
			h1 ^= k1
		}
	} else {
		// PoW worker: the switch breaks after each case, so accumulated bytes
		// only reach the state for tail lengths of exactly 9 (into h2) or 1
		// (into h1); all other cases compute into locals that are discarded.
		switch t {
		case 9:
			k2 = uint64(tail[8] & 0xFF)
			k2 = rotl64(k2*murmurC2, 33) * murmurC1
			h2 ^= k2
		case 1:
			k1 = uint64(tail[0] & 0xFF)
			k1 = rotl64(k1*murmurC1, 31) * murmurC2
			h1 ^= k1
		}
	}

	length := uint64(len(units))
	h1 ^= length
	h2 ^= length
	h1 += h2
	h2 += h1
	h1 = fpMix64(h1)
	h2 = fpMix64(h2)
	h1 += h2
	h2 += h1

	return fmt.Sprintf("%08x%08x%08x%08x", uint32(h1>>32), uint32(h1), uint32(h2>>32), uint32(h2))
}

func rotl64(v uint64, r uint) uint64 { return v<<r | v>>(64-r) }

func fpMix64(k uint64) uint64 {
	k ^= k >> 33
	k *= 0xff51afd7ed558ccd
	k ^= k >> 33
	k *= 0xc4ceb9fe1a85ec53
	k ^= k >> 33
	return k
}

// ---------------------------------------------------------------------------
// Component serialization (FingerprintJS hashComponents)
// ---------------------------------------------------------------------------

// fpComponent mirrors the wire shape r10-challenger emits for every
// FingerprintJS component: {"value":..., "duration":N}, {"error":...,
// "duration":N}, or just {"duration":N} when the value is undefined.
type fpComponent struct {
	Value    json.RawMessage `json:"value,omitempty"`
	Error    json.RawMessage `json:"error,omitempty"`
	Duration int             `json:"duration"`
}

// ratHashesOther carries the auxiliary hashes sent alongside the main hash.
type ratHashesOther struct {
	HashHardware string `json:"hashHardware"`
}

// ratPayload is the "rat" object posted to /util/gc and v2/login/*. The hash
// covers every component including canvas (which is stripped from the
// components map before sending, exactly like the web component does).
type ratPayload struct {
	Hash        string         `json:"hash"`
	Components  ratComponents  `json:"components"`
	HashesOther ratHashesOther `json:"hashesOther"`
}

// MarshalJSON emits fields in the web component's order.
func (r ratPayload) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(`{"hash":`)
	writeJSONString(&buf, r.Hash)
	buf.WriteString(`,"components":`)
	if err := r.Components.writeTo(&buf); err != nil {
		return nil, err
	}
	buf.WriteString(`,"hashesOther":{"hashHardware":`)
	writeJSONString(&buf, r.HashesOther.HashHardware)
	buf.WriteString("}}")
	return buf.Bytes(), nil
}

// UnmarshalJSON reads a rat payload preserving component order.
func (r *ratPayload) UnmarshalJSON(data []byte) error {
	var wire struct {
		Hash        string         `json:"hash"`
		Components  ratComponents  `json:"components"`
		HashesOther ratHashesOther `json:"hashesOther"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	*r = ratPayload(wire)
	return nil
}

// ratComponents is an insertion-ordered component map. The browser emits
// components in FingerprintJS collection order, so the ordered wire form keeps
// payloads byte-identical in shape to the real client.
type ratComponents struct {
	order []string
	m     map[string]fpComponent
}

func newRatComponents() *ratComponents {
	return &ratComponents{m: map[string]fpComponent{}}
}

func (rc *ratComponents) set(name string, value any, durationMS int) error {
	raw, err := marshalFPJSON(value)
	if err != nil {
		return err
	}
	rc.setComponent(name, fpComponent{Value: raw, Duration: durationMS})
	return nil
}

func (rc *ratComponents) setComponent(name string, comp fpComponent) {
	if _, exists := rc.m[name]; !exists {
		rc.order = append(rc.order, name)
	}
	rc.m[name] = comp
}

func (rc *ratComponents) get(name string) (fpComponent, bool) {
	c, ok := rc.m[name]
	return c, ok
}

func (rc *ratComponents) writeTo(w *bytes.Buffer) error {
	w.WriteByte('{')
	for i, name := range rc.order {
		if i > 0 {
			w.WriteByte(',')
		}
		writeJSONString(w, name)
		w.WriteByte(':')
		comp := rc.m[name]
		if len(comp.Value) == 0 && len(comp.Error) == 0 {
			fmt.Fprintf(w, `{"duration":%d}`, comp.Duration)
			continue
		}
		raw, err := marshalFPJSON(comp)
		if err != nil {
			return err
		}
		w.Write(raw)
	}
	w.WriteByte('}')
	return nil
}

// UnmarshalJSON reads components preserving document order.
func (rc *ratComponents) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := consumeToken(dec, json.Delim('{')); err != nil {
		return err
	}
	rc.m = map[string]fpComponent{}
	rc.order = nil
	for dec.More() {
		var name string
		if err := dec.Decode(&name); err != nil {
			return err
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return err
		}
		var comp fpComponent
		if err := json.Unmarshal(raw, &comp); err != nil {
			return fmt.Errorf("component %s: %w", name, err)
		}
		rc.order = append(rc.order, name)
		rc.m[name] = comp
	}
	return consumeToken(dec, json.Delim('}'))
}

func consumeToken(dec *json.Decoder, want json.Delim) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	if d, ok := tok.(json.Delim); !ok || d != want {
		return fmt.Errorf("unexpected token %v", tok)
	}
	return nil
}

// fpComponentsToString reproduces FingerprintJS v3.4.2 componentsToString:
// sorted component names joined with '|', each as `key:JSON.stringify(value)`
// with ':' '|' '\' escaped in keys, "error" for errored components, and the
// literal "undefined" for components without a value.
func fpComponentsToString(components map[string]fpComponent) string {
	names := make([]string, 0, len(components))
	for name := range components {
		names = append(names, name)
	}
	sort.Strings(names)

	var b strings.Builder
	for i, name := range names {
		if i > 0 {
			b.WriteByte('|')
		}
		for _, r := range name {
			if r == ':' || r == '|' || r == '\\' {
				b.WriteByte('\\')
			}
			b.WriteRune(r)
		}
		b.WriteByte(':')
		comp := components[name]
		switch {
		case len(comp.Error) > 0:
			b.WriteString("error")
		case len(comp.Value) > 0:
			b.Write(comp.Value)
		default:
			b.WriteString("undefined")
		}
	}
	return b.String()
}

// fpHashComponents hashes components the way FingerprintJS computes a
// visitorId: murmur3 x64 128 over fpComponentsToString with seed 0.
func fpHashComponents(components map[string]fpComponent) string {
	return fpMurmurHash128(fpComponentsToString(components), 0)
}

// marshalFPJSON marshals v with compact separators and no HTML escaping so the
// bytes match JS JSON.stringify output exactly.
func marshalFPJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func writeJSONString(w *bytes.Buffer, s string) {
	raw, err := marshalFPJSON(s)
	if err != nil {
		w.WriteString(`""`)
		return
	}
	w.Write(raw)
}

// ---------------------------------------------------------------------------
// PoW challenge types
// ---------------------------------------------------------------------------

// powChallenge is the mdata puzzle: find powCandidateLength chars starting with
// Key whose fpMurmurHash128(string, Seed) starts with Mask.
type powChallenge struct {
	Mask string `json:"mask"`
	Key  string `json:"key"`
	Seed uint32 `json:"seed"`
}

// powSolution is the worker result posted back as cres.
type powSolution struct {
	Cres        string  `json:"cres"`
	Iterations  int     `json:"iterations"`
	ExecutionMS float64 `json:"executionMs"`
}

// solvePow brute-forces the r10-challenger PoW. Candidates are Key padded
// with random alphanumerics to powCandidateLength, exactly like
// Utils.randomStringGenerator in the web component.
func solvePow(challenge powChallenge, rng *mathrand.Rand) (powSolution, error) {
	if challenge.Key == "" || challenge.Mask == "" {
		return powSolution{}, shop.Errorf(shop.ErrStoreError, "rakuten pow challenge is missing key or mask")
	}
	if len(challenge.Key) >= powCandidateLength {
		return powSolution{}, shop.Errorf(shop.ErrStoreError, "rakuten pow key %q leaves no room for a nonce", challenge.Key)
	}

	nonceStart := len(challenge.Key)
	start := time.Now()
	candidate := make([]byte, powCandidateLength)
	copy(candidate, challenge.Key)
	nonce := candidate[nonceStart:]

	for iterations := 1; ; iterations++ {
		for i := range nonce {
			nonce[i] = powAlphabet[rng.Intn(len(powAlphabet))]
		}
		hash := powMurmurHash128(string(candidate), challenge.Seed)
		if strings.HasPrefix(hash, challenge.Mask) {
			return powSolution{
				Cres:        string(candidate),
				Iterations:  iterations,
				ExecutionMS: float64(time.Since(start).Microseconds()) / 1000,
			}, nil
		}
		if iterations == 50_000_000 {
			return powSolution{}, shop.Errorf(shop.ErrStoreError, "rakuten pow challenge %q exceeded 50000000 iterations", challenge.Mask)
		}
	}
}

// ---------------------------------------------------------------------------
// Challenge issuance (/util/gc)
// ---------------------------------------------------------------------------

// challengeCData is the parsed cdata envelope returned by /util/gc.
type challengeCData struct {
	Status int `json:"status"`
	Body   struct {
		Status string `json:"status"`
		Result struct {
			CID   string `json:"cid"`
			CType int    `json:"ctype"`
			TS    string `json:"ts"`
		} `json:"result"`
	} `json:"body"`
}

// challengeMData is the parsed mdata envelope returned by /util/gc.
type challengeMData struct {
	Status int `json:"status"`
	Body   struct {
		Mask string `json:"mask"`
		Key  string `json:"key"`
		Seed uint32 `json:"seed"`
	} `json:"body"`
}

// issuedChallenge bundles everything needed to answer a challenge.
type issuedChallenge struct {
	CData challengeCData
	MData powChallenge
	Token string // "@St.ott-v3...."
}

// challengeResponse is the raw /util/gc response body.
type challengeResponse struct {
	CData string `json:"cdata"`
	MData string `json:"mdata"`
	Token string `json:"token"`
}

// gcRequest is the /util/gc request body.
type gcRequest struct {
	PageType string     `json:"page_type"`
	Lang     string     `json:"lang"`
	Rat      ratPayload `json:"rat"`
}

// pageType values observed in the Omni SPA for the password login lifecycle.
const (
	pageTypeLoginStart        = "LOGIN_START"
	pageTypeLoginCompletePass = "LOGIN_COMPLETE_PASSWORD"
)

// getChallenge mints a challenge via the Omni login proxy endpoint
// POST /util/gc?client_id=<id>&tracking_id=<correlationID>.
func (s *Store) getChallenge(ctx context.Context, pageType, trackingID string, rat ratPayload, cookies map[string]string) (*issuedChallenge, error) {
	base := strings.TrimRight(s.endpoints.authBaseURL, "/")
	endpoint := base + "/util/gc?client_id=" + url.QueryEscape(clientID) + "&tracking_id=" + url.QueryEscape(trackingID)

	body, err := marshalFPJSON(gcRequest{PageType: pageType, Lang: s.challengeLang(), Rat: rat})
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "marshal rakuten challenge request: %v", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "build rakuten challenge request: %v", err)
	}
	setLoginAPIHeaders(req, s.endpoints.authBaseURL, cookies)

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "rakuten challenge request: %v", err)
	}
	raw, readErr := readResponseBody(resp, "rakuten challenge")
	closeErr := resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "close rakuten challenge response: %v", closeErr)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, mapHTTPStatusError(resp.StatusCode, "rakuten challenge", truncateBody(raw), false)
	}

	var challengeRaw challengeResponse
	if err := json.Unmarshal(raw, &challengeRaw); err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "parse rakuten challenge response: %v", err)
	}

	var cdata challengeCData
	if err := json.Unmarshal([]byte(challengeRaw.CData), &cdata); err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "parse rakuten challenge cdata: %v", err)
	}
	if cdata.Body.Status != "OK" || cdata.Body.Result.CID == "" {
		return nil, shop.Errorf(shop.ErrStoreError, "rakuten challenge issuance failed (status %q)", cdata.Body.Status)
	}
	if !isPowCType(cdata.Body.Result.CType) {
		return nil, shop.Errorf(shop.ErrStoreError, "rakuten issued challenge type %d (expected PoW 127)", cdata.Body.Result.CType)
	}

	if challengeRaw.MData == "" {
		return nil, shop.Errorf(shop.ErrStoreError, "rakuten pow challenge missing mdata")
	}
	var mdata challengeMData
	if err := json.Unmarshal([]byte(challengeRaw.MData), &mdata); err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "parse rakuten challenge mdata: %v", err)
	}

	return &issuedChallenge{
		CData: cdata,
		MData: powChallenge{Mask: mdata.Body.Mask, Key: mdata.Body.Key, Seed: mdata.Body.Seed},
		Token: challengeRaw.Token,
	}, nil
}

// solveChallenge solves an issued PoW challenge and returns the cres answer
// after a defensive self-check against the mask.
func (s *Store) solveChallenge(challenge *issuedChallenge) (powSolution, error) {
	if challenge == nil {
		return powSolution{}, shop.Errorf(shop.ErrInternal, "no rakuten challenge to solve")
	}
	solution, err := solvePow(challenge.MData, mathrand.New(mathrand.NewSource(newChallengeSeed())))
	if err != nil {
		return powSolution{}, err
	}
	if hash := powMurmurHash128(solution.Cres, challenge.MData.Seed); !strings.HasPrefix(hash, challenge.MData.Mask) {
		return powSolution{}, shop.Errorf(shop.ErrInternal, "rakuten pow self-check failed")
	}
	return solution, nil
}

// challengeLang returns the locale code used in challenge and login requests.
func (s *Store) challengeLang() string { return "en-US" }

// setLoginAPIHeaders applies the header set the Omni SPA sends to its
// login-account endpoints. The mimic transport supplies the TLS fingerprint,
// HTTP/2 frame shape, header ordering, User-Agent, sec-ch-ua hints, and
// Accept-Encoding; everything else mirrors the captured browser requests.
func setLoginAPIHeaders(req *http.Request, authBaseURL string, cookies map[string]string) {
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US")
	req.Header.Set("Referer", strings.TrimRight(authBaseURL, "/")+"/")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	if len(cookies) > 0 {
		names := make([]string, 0, len(cookies))
		for name := range cookies {
			names = append(names, name)
		}
		sort.Strings(names)
		var parts []string
		for _, name := range names {
			parts = append(parts, name+"="+cookies[name])
		}
		req.Header.Set("Cookie", strings.Join(parts, "; "))
	}
}

func newChallengeSeed() int64 {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().UnixNano()
	}
	return int64(uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
		uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56)
}

// ---------------------------------------------------------------------------
// rat synthesis
// ---------------------------------------------------------------------------

// androidRat synthesizes the r10-challenger "rat" for an Android Chrome
// profile: the FingerprintJS v3.4.2 component set plus the three Rakuten
// custom components (C_webRTC, C_codecs, C_sensors), with internally
// consistent hash and hashHardware values. Canvas participates in the hash but
// is stripped from the wire payload, exactly like the real web component.
func androidRat(profile androidProfile) ratPayload {
	comps := newRatComponents()

	set := func(name string, value any, durationMS int) {
		_ = comps.set(name, value, durationMS)
	}

	set("fonts", profile.Fonts, 46)
	comps.setComponent("domBlockers", fpComponent{Duration: 42})
	set("fontPreferences", profile.FontPreferences, 44)
	set("audio", profile.Audio, 2)
	set("screenFrame", profile.ScreenFrame, 0)
	comps.setComponent("osCpu", fpComponent{Duration: 0})
	set("languages", profile.Languages, 0)
	set("colorDepth", profile.ColorDepth, 0)
	set("deviceMemory", profile.DeviceMemory, 0)
	set("screenResolution", profile.ScreenResolution, 0)
	set("hardwareConcurrency", profile.HardwareConcurrency, 0)
	set("timezone", profile.Timezone, 7)
	set("sessionStorage", true, 0)
	set("localStorage", true, 0)
	set("indexedDB", true, 0)
	set("openDatabase", false, 0)
	comps.setComponent("cpuClass", fpComponent{Duration: 0})
	set("platform", profile.Platform, 0)
	set("plugins", profile.Plugins, 0)
	set("touchSupport", profile.TouchSupport, 0)
	set("vendor", "Google Inc.", 0)
	set("vendorFlavors", []string{"chrome"}, 0)
	set("cookiesEnabled", true, 0)
	set("colorGamut", profile.ColorGamut, 1)
	comps.setComponent("invertedColors", fpComponent{Duration: 0})
	set("forcedColors", false, 0)
	set("monochrome", 0, 0)
	set("contrast", 0, 0)
	set("reducedMotion", false, 0)
	set("hdr", profile.HDR, 0)
	set("math", androidMathFingerprint(), 0)
	set("videoCard", profile.VideoCard, 16)
	set("pdfViewerEnabled", true, 0)
	set("architecture", 127, 0)
	set("C_webRTC", profile.WebRTC, 233)
	set("C_codecs", androidCodecList(), 0)
	set("C_sensors", profile.Sensors, 310)

	return buildRatPayload(comps, fpComponent{Value: mustMarshalFPJSON(profile.Canvas)})
}

// buildRatPayload computes the payload hashes over the full component set
// (including canvas) and returns the wire payload with canvas stripped.
func buildRatPayload(comps *ratComponents, withCanvas fpComponent) ratPayload {
	if len(withCanvas.Value) > 0 {
		comps.setComponent("canvas", withCanvas)
	}

	hashMain := fpHashComponents(comps.m)

	// hashHardware covers the stable hardware subset plus the reduced
	// C_sensors value the web component derives in GetFingerprint.
	hardware := map[string]fpComponent{}
	for _, name := range []string{
		"audio", "osCpu", "deviceMemory", "hardwareConcurrency", "cpuClass",
		"platform", "touchSupport", "videoCard", "architecture",
	} {
		if c, ok := comps.get(name); ok {
			hardware[name] = c
		}
	}
	if sensors, ok := comps.get("C_sensors"); ok {
		var reduced struct {
			HasOrientationAPI   bool `json:"hasOrientationApi"`
			HasAccelerometerAPI bool `json:"hasAccelerometerApi"`
		}
		if err := json.Unmarshal(sensors.Value, &reduced); err == nil {
			hardware["C_sensors"] = fpComponent{
				Value:    mustMarshalFPJSON(reduced),
				Duration: sensors.Duration,
			}
		}
	}

	wire := newRatComponents()
	for _, name := range comps.order {
		if name == "canvas" {
			continue
		}
		wire.setComponent(name, comps.m[name])
	}

	return ratPayload{
		Hash:        hashMain,
		Components:  *wire,
		HashesOther: ratHashesOther{HashHardware: fpHashComponents(hardware)},
	}
}

func mustMarshalFPJSON(v any) json.RawMessage {
	raw, err := marshalFPJSON(v)
	if err != nil {
		panic(fmt.Sprintf("rakuten: marshal fingerprint value: %v", err))
	}
	return raw
}

// androidProfile carries the device-specific values of the synthesized rat.
type androidProfile struct {
	Fonts               []string
	FontPreferences     fpFontPreferences
	Audio               float64
	ScreenFrame         [4]int
	Languages           [][]string
	ColorDepth          int
	DeviceMemory        int
	ScreenResolution    [2]int
	HardwareConcurrency int
	Timezone            string
	Platform            string
	Plugins             []androidPlugin
	TouchSupport        fpTouchSupport
	ColorGamut          string
	HDR                 bool
	VideoCard           fpVideoCard
	WebRTC              fpWebRTC
	Sensors             fpSensors
	Canvas              fpCanvas
}

// fpFontPreferences preserves the web component's key order.
type fpFontPreferences struct {
	Default float64 `json:"default"`
	Apple   float64 `json:"apple"`
	Serif   float64 `json:"serif"`
	Sans    float64 `json:"sans"`
	Mono    float64 `json:"mono"`
	Min     float64 `json:"min"`
	System  float64 `json:"system"`
}

type fpTouchSupport struct {
	MaxTouchPoints int  `json:"maxTouchPoints"`
	TouchEvent     bool `json:"touchEvent"`
	TouchStart     bool `json:"touchStart"`
}

type fpVideoCard struct {
	Vendor   string `json:"vendor"`
	Renderer string `json:"renderer"`
}

type fpSensors struct {
	HasOrientationAPI      bool `json:"hasOrientationApi"`
	HasAccelerometerAPI    bool `json:"hasAccelerometerApi"`
	HasOrientationChanged  bool `json:"hasOrientationChanged"`
	HasAccelerationChanged bool `json:"hasAccelerationChanged"`
}

type fpCanvas struct {
	Geometry string `json:"geometry"`
	Text     string `json:"text"`
}

type androidPlugin struct {
	Name        string            `json:"name"`
	Description string            `json:"description"`
	MimeTypes   []androidMimeType `json:"mimeTypes"`
}

type androidMimeType struct {
	Type     string `json:"type"`
	Suffixes string `json:"suffixes"`
}

type fpWebRTCMediaCapAudio struct {
	Channels        int      `json:"channels"`
	MimeType        string   `json:"mimeType"`
	ClockRates      []int    `json:"clockRates"`
	FeedbackSupport []string `json:"feedbackSupport,omitempty"`
	SdpFmtpLine     []string `json:"sdpFmtpLine,omitempty"`
}

type fpWebRTCMediaCapVideo struct {
	MimeType        string   `json:"mimeType"`
	ClockRates      []int    `json:"clockRates"`
	FeedbackSupport []string `json:"feedbackSupport,omitempty"`
}

type fpWebRTC struct {
	MediaDevices      []fpWebRTCDevice `json:"mediaDevices"`
	MediaCapabilities struct {
		Audio []fpWebRTCMediaCapAudio `json:"audio"`
		Video []fpWebRTCMediaCapVideo `json:"video"`
	} `json:"mediaCapabilities"`
}

type fpWebRTCDevice struct {
	Kind string `json:"kind"`
}

// fpMath preserves the web component's key order for the V8 math fingerprint.
type fpMath struct {
	ACos    float64 `json:"acos"`
	ACosh   float64 `json:"acosh"`
	ACoshPf float64 `json:"acoshPf"`
	ASin    float64 `json:"asin"`
	ASinh   float64 `json:"asinh"`
	ASinhPf float64 `json:"asinhPf"`
	ATanh   float64 `json:"atanh"`
	ATanhPf float64 `json:"atanhPf"`
	ATan    float64 `json:"atan"`
	Sin     float64 `json:"sin"`
	Sinh    float64 `json:"sinh"`
	SinhPf  float64 `json:"sinhPf"`
	Cos     float64 `json:"cos"`
	Cosh    float64 `json:"cosh"`
	CoshPf  float64 `json:"coshPf"`
	Tan     float64 `json:"tan"`
	Tanh    float64 `json:"tanh"`
	TanhPf  float64 `json:"tanhPf"`
	Exp     float64 `json:"exp"`
	Expm1   float64 `json:"expm1"`
	Expm1Pf float64 `json:"expm1Pf"`
	Log1p   float64 `json:"log1p"`
	Log1pPf float64 `json:"log1pPf"`
	PowPI   float64 `json:"powPI"`
}

// defaultAndroidProfile models a Pixel-class Android 14 Chrome 136 device in
// the JP locale. Component values mirror what FingerprintJS v3.4.2 reports on
// real hardware.
func defaultAndroidProfile() androidProfile {
	prof := androidProfile{
		Fonts: []string{
			"Droid Sans Mono", "Noto Color Emoji", "Noto Emoji", "Noto Naskh Arabic",
			"Noto Naskh Arabic UI", "Noto Sans Adlam", "Noto Sans Adlam Unjoined",
			"Noto Sans Armenian", "Noto Sans Balinese", "Noto Sans Bamum",
			"Noto Sans Batak", "Noto Sans Bengali", "Noto Sans Buginese",
			"Noto Sans Buhid", "Noto Sans Canadian Aboriginal",
			"Noto Sans Chakma", "Noto Sans Cham", "Noto Sans Cherokee",
			"Noto Sans Coptic", "Noto Sans Devanagari", "Noto Sans Ethiopic",
			"Noto Sans Georgian", "Noto Sans Gujarati", "Noto Sans Gurmukhi",
			"Noto Sans Hebrew", "Noto Sans Javanese", "Noto Sans Kannada",
			"Noto Sans Kayah Li", "Noto Sans Khmer", "Noto Sans Lao",
			"Noto Sans Lepcha", "Noto Sans Limbu", "Noto Sans Lisu",
			"Noto Sans Meetei Mayek", "Noto Sans Mongolian", "Noto Sans Myanmar",
			"Noto Sans New Tai Lue", "Noto Sans NKo", "Noto Sans Ol Chiki",
			"Noto Sans Oriya", "Noto Sans Osage", "Noto Sans Sinhala",
			"Noto Sans Sundanese", "Noto Sans Syriac", "Noto Sans Tagalog",
			"Noto Sans Tagbanwa", "Noto Sans Tai Le", "Noto Sans Tai Tham",
			"Noto Sans Tamil", "Noto Sans Telugu", "Noto Sans Thaana",
			"Noto Sans Thai", "Noto Sans Tibetan", "Noto Sans Tifinagh",
			"Noto Sans Vai", "Noto Sans Yi", "Noto Serif Armenian",
			"Noto Serif Bengali", "Noto Serif Devanagari", "Noto Serif Gujarati",
		},
		FontPreferences: fpFontPreferences{
			Default: 147.5625, Apple: 147.5625, Serif: 147.5625,
			Sans: 144.015625, Mono: 133.0625, Min: 9.234375, System: 146.09375,
		},
		Audio:               124.0434748024636,
		ScreenFrame:         [4]int{0, 0, 0, 0},
		Languages:           [][]string{{"ja-JP"}, {"en-US"}},
		ColorDepth:          24,
		DeviceMemory:        8,
		ScreenResolution:    [2]int{412, 915},
		HardwareConcurrency: 8,
		Timezone:            "Asia/Tokyo",
		Platform:            "Linux aarch64",
		TouchSupport:        fpTouchSupport{MaxTouchPoints: 5, TouchEvent: true, TouchStart: true},
		ColorGamut:          "srgb",
		HDR:                 false,
		VideoCard: fpVideoCard{
			Vendor:   "Google Inc. (Android)",
			Renderer: "ANGLE (Android, Adreno (TM) 740, OpenGL ES 3.2)",
		},
		Sensors: fpSensors{HasOrientationAPI: true, HasAccelerometerAPI: true},
		Plugins: []androidPlugin{
			{Name: "Chrome PDF Viewer", Description: "Portable Document Format", MimeTypes: []androidMimeType{{Type: "application/pdf", Suffixes: "pdf"}}},
			{Name: "Chrome PDF Viewer", Description: "Portable Document Format", MimeTypes: []androidMimeType{{Type: "text/pdf", Suffixes: "pdf"}}},
			{Name: "Chromium PDF Viewer", Description: "Portable Document Format", MimeTypes: []androidMimeType{{Type: "application/pdf", Suffixes: "pdf"}}},
			{Name: "Microsoft Edge PDF Viewer", Description: "Portable Document Format", MimeTypes: []androidMimeType{{Type: "application/pdf", Suffixes: "pdf"}}},
			{Name: "WebKit built-in PDF", Description: "Portable Document Format", MimeTypes: []androidMimeType{{Type: "application/pdf", Suffixes: "pdf"}}},
		},
		Canvas: fpCanvas{
			Geometry: "432, 602, 15, 25, 239, 602, 15, 118, 29, 602, 15, 122, 24, 602, 15, 118, 65, 602, 15, 140, 65, 602, 15, 140, 65, 602, 15, 140, 65, 602, 15, 140, 65, 602, 15, 140",
			Text:     "26.849999999999987, 22.849999999999987, 22.849999999999987, 25.849999999999987, 22.849999999999987, 15.849999999999987, 10.849999999999987, 15.849999999999987, 15.849999999999987, 25.849999999999987, 22.849999999999987, 15.849999999999987, 10.849999999999987, 15.849999999999987, 15.849999999999987, 25.849999999999987, 22.849999999999987, 15.849999999999987, 10.849999999999987, 15.849999999999987, 15.849999999999987, 25.849999999999987, 22.849999999999987, 15.849999999999987",
		},
	}

	prof.WebRTC = fpWebRTC{MediaDevices: []fpWebRTCDevice{
		{Kind: "audioinput"}, {Kind: "audiooutput"}, {Kind: "videoinput"},
	}}
	prof.WebRTC.MediaCapabilities.Audio = []fpWebRTCMediaCapAudio{
		{Channels: 1, MimeType: "audio/opus", ClockRates: []int{48000}},
		{Channels: 2, MimeType: "audio/ISAC", ClockRates: []int{16000, 32000}},
	}
	prof.WebRTC.MediaCapabilities.Video = []fpWebRTCMediaCapVideo{
		{MimeType: "video/VP8", ClockRates: []int{90000}},
		{MimeType: "video/rtx", ClockRates: []int{90000}},
		{MimeType: "video/ulpfec", ClockRates: []int{90000}},
		{MimeType: "video/flexfec-03", ClockRates: []int{90000}},
		{MimeType: "video/H264", ClockRates: []int{90000}},
	}

	return prof
}

// androidMathFingerprint returns V8's stable math component values, identical
// across modern Chrome versions (verified against a live Chrome capture).
func androidMathFingerprint() fpMath {
	return fpMath{
		ACos: 1.4473588658278522, ACosh: 709.889355822726, ACoshPf: 355.291251501643,
		ASin: 0.12343746096704435, ASinh: 0.881373587019543, ASinhPf: 0.8813735870195429,
		ATanh: 0.5493061443340549, ATanhPf: 0.5493061443340549, ATan: 0.4636476090008061,
		Sin: 0.8178819121159085, Sinh: 1.1752011936438014, SinhPf: 2.534342107873324,
		Cos: -0.8390715290095377, Cosh: 1.5430806348152437, CoshPf: 1.5430806348152437,
		Tan: -1.4214488238747245, Tanh: 0.7615941559557649, TanhPf: 0.7615941559557649,
		Exp: 2.718281828459045, Expm1: 1.7182818284590453, Expm1Pf: 1.718281828459045,
		Log1p: 2.3978952727983707, Log1pPf: 2.3978952727983707, PowPI: 1.9275814160560206e-50,
	}
}

// androidCodecList returns the MediaSource-supported codec strings Chrome
// reports on Android (subset of the r10-challenger probe list).
func androidCodecList() []string {
	var out []string
	for _, codec := range []string{"avc1.42E01E", "avc1.58A01E", "avc1.4D401E", "avc1.640028", "hev1.1.6.L93.B0", "hvc1.1.6.L93.B0", "av01.0.01M.08"} {
		out = append(out, `video/mp4; codecs="`+codec+`"`)
	}
	for _, codec := range []string{"vp8", "vp9", "av01.0.01M.08"} {
		out = append(out, `video/webm; codecs="`+codec+`"`)
	}
	for _, codec := range []string{"mp4a.40.2", "mp4a.40.5", "mp4a.67", "opus", "flac"} {
		out = append(out, `audio/mp4; codecs="`+codec+`"`)
	}
	for _, codec := range []string{"opus", "vorbis"} {
		out = append(out, `audio/webm; codecs="`+codec+`"`)
	}
	return out
}

// bioCounters mirrors the ChallengerEventData the web component attaches to
// getData() and the login APIs (field order matches live traffic).
type bioCounters struct {
	KP        int   `json:"kp"`
	MC        int   `json:"mc"`
	MM        int   `json:"mm"`
	StartTime int64 `json:"start_time"`
	TS        int   `json:"ts"`
}

// newBioCounters returns plausible interaction counters for a session that
// typed a username and password.
func newBioCounters(startTimeMS int64) bioCounters {
	return bioCounters{
		KP:        24 + int(startTimeMS%11),
		MC:        4,
		MM:        12 + int(startTimeMS%7),
		StartTime: startTimeMS,
		TS:        2,
	}
}
