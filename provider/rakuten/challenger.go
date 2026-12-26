package rakuten

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/bits"
	randv2 "math/rand/v2"
	"slices"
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
	var h1, h2 uint64
	if isASCII(input) {
		h1, h2 = murmurHash128Raw(input, seed, tailFallthrough)
	} else {
		units := utf16.Encode([]rune(input))
		lowBytes := make([]byte, len(units))
		for i, u := range units {
			lowBytes[i] = byte(u)
		}
		h1, h2 = murmurHash128Raw(lowBytes, seed, tailFallthrough)
	}
	var out [16]byte
	binary.BigEndian.PutUint64(out[0:8], h1)
	binary.BigEndian.PutUint64(out[8:16], h2)
	return hex.EncodeToString(out[:])
}

func isASCII(s string) bool {
	for i := range len(s) {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// powMurmurHash128Block16 hashes a 16-byte ASCII PoW candidate with zero
// allocations. Because 16 bytes is exactly one block with no tail, both the
// FingerprintJS and PoW-worker murmur3 x64 128 variants produce identical
// (h1, h2) output.
func powMurmurHash128Block16(b [powCandidateLength]byte, seed uint32) (uint64, uint64) {
	h1 := uint64(seed)
	h2 := uint64(seed)

	k1 := binary.LittleEndian.Uint64(b[0:8])
	k2 := binary.LittleEndian.Uint64(b[8:16])

	k1 = bits.RotateLeft64(k1*murmurC1, 31) * murmurC2
	h1 ^= k1
	h1 = bits.RotateLeft64(h1, 27) + h2
	h1 = h1*5 + 0x52dce729

	k2 = bits.RotateLeft64(k2*murmurC2, 33) * murmurC1
	h2 ^= k2
	h2 = bits.RotateLeft64(h2, 31) + h1
	h2 = h2*5 + 0x38495ab5

	return murmurFinalize(h1, h2, powCandidateLength)
}

func murmurHash128Raw[T ~string | ~[]byte](data T, seed uint32, tailFallthrough bool) (uint64, uint64) {
	n := len(data)
	blockCount := n / 16
	h1 := uint64(seed)
	h2 := uint64(seed)

	for b := range blockCount {
		l := b * 16
		k1 := uint64(data[l]) | uint64(data[l+1])<<8 | uint64(data[l+2])<<16 | uint64(data[l+3])<<24 |
			uint64(data[l+4])<<32 | uint64(data[l+5])<<40 | uint64(data[l+6])<<48 | uint64(data[l+7])<<56
		k2 := uint64(data[l+8]) | uint64(data[l+9])<<8 | uint64(data[l+10])<<16 | uint64(data[l+11])<<24 |
			uint64(data[l+12])<<32 | uint64(data[l+13])<<40 | uint64(data[l+14])<<48 | uint64(data[l+15])<<56

		k1 = bits.RotateLeft64(k1*murmurC1, 31) * murmurC2
		h1 ^= k1
		h1 = bits.RotateLeft64(h1, 27) + h2
		h1 = h1*5 + 0x52dce729

		k2 = bits.RotateLeft64(k2*murmurC2, 33) * murmurC1
		h2 ^= k2
		h2 = bits.RotateLeft64(h2, 31) + h1
		h2 = h2*5 + 0x38495ab5
	}

	tail := data[blockCount*16:]
	t := len(tail)
	var k1, k2 uint64
	if tailFallthrough {
		// Upstream FingerprintJS: the switch falls through every case below
		// the tail length, mixing the accumulated bytes at the end of each
		// 8-byte half.
		switch {
		case t > 14:
			k2 ^= uint64(tail[14]) << 48
			fallthrough
		case t > 13:
			k2 ^= uint64(tail[13]) << 40
			fallthrough
		case t > 12:
			k2 ^= uint64(tail[12]) << 32
			fallthrough
		case t > 11:
			k2 ^= uint64(tail[11]) << 24
			fallthrough
		case t > 10:
			k2 ^= uint64(tail[10]) << 16
			fallthrough
		case t > 9:
			k2 ^= uint64(tail[9]) << 8
			fallthrough
		case t > 8:
			k2 ^= uint64(tail[8])
			k2 = bits.RotateLeft64(k2*murmurC2, 33) * murmurC1
			h2 ^= k2
			fallthrough
		case t > 7:
			k1 ^= uint64(tail[7]) << 56
			fallthrough
		case t > 6:
			k1 ^= uint64(tail[6]) << 48
			fallthrough
		case t > 5:
			k1 ^= uint64(tail[5]) << 40
			fallthrough
		case t > 4:
			k1 ^= uint64(tail[4]) << 32
			fallthrough
		case t > 3:
			k1 ^= uint64(tail[3]) << 24
			fallthrough
		case t > 2:
			k1 ^= uint64(tail[2]) << 16
			fallthrough
		case t > 1:
			k1 ^= uint64(tail[1]) << 8
			fallthrough
		case t > 0:
			k1 ^= uint64(tail[0])
			k1 = bits.RotateLeft64(k1*murmurC1, 31) * murmurC2
			h1 ^= k1
		}
	} else {
		// PoW worker: the switch breaks after each case, so accumulated bytes
		// only reach the state for tail lengths of exactly 9 (into h2) or 1
		// (into h1); all other cases compute into locals that are discarded.
		switch t {
		case 9:
			k2 = uint64(tail[8])
			k2 = bits.RotateLeft64(k2*murmurC2, 33) * murmurC1
			h2 ^= k2
		case 1:
			k1 = uint64(tail[0])
			k1 = bits.RotateLeft64(k1*murmurC1, 31) * murmurC2
			h1 ^= k1
		}
	}

	return murmurFinalize(h1, h2, uint64(n))
}

func murmurFinalize(h1, h2, length uint64) (uint64, uint64) {
	h1 ^= length
	h2 ^= length
	h1 += h2
	h2 += h1
	h1 = fpMix64(h1)
	h2 = fpMix64(h2)
	h1 += h2
	h2 += h1
	return h1, h2
}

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
	slices.Sort(names)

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

type powMask struct {
	want1     uint64
	shift1    uint
	want2     uint64
	shift2    uint
	hasSecond bool
}

func parsePowMask(mask string) (powMask, error) {
	if len(mask) == 0 || len(mask) > 32 {
		return powMask{}, shop.Errorf(shop.ErrStoreError, "rakuten pow mask %q has invalid length %d", mask, len(mask))
	}
	var m powMask
	n1 := min(len(mask), 16)
	for i := range n1 {
		nib, ok := parseHexNibble(mask[i])
		if !ok {
			return powMask{}, shop.Errorf(shop.ErrStoreError, "rakuten pow mask %q contains non-lowercase-hex character", mask)
		}
		m.want1 = (m.want1 << 4) | uint64(nib)
	}
	m.shift1 = uint(64 - 4*n1)

	if len(mask) > 16 {
		m.hasSecond = true
		n2 := len(mask) - 16
		for i := range n2 {
			nib, ok := parseHexNibble(mask[16+i])
			if !ok {
				return powMask{}, shop.Errorf(shop.ErrStoreError, "rakuten pow mask %q contains non-lowercase-hex character", mask)
			}
			m.want2 = (m.want2 << 4) | uint64(nib)
		}
		m.shift2 = uint(64 - 4*n2)
	}
	return m, nil
}

func parseHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	default:
		return 0, false
	}
}

func (m powMask) matches(h1, h2 uint64) bool {
	if h1>>m.shift1 != m.want1 {
		return false
	}
	return !m.hasSecond || h2>>m.shift2 == m.want2
}

const powMaxIterations = 50_000_000

// solvePow brute-forces the r10-challenger PoW and returns the winning cres.
// Candidates are Key padded with random alphanumerics to powCandidateLength,
// matching Utils.randomStringGenerator in the web component.
func solvePow(ctx context.Context, challenge powChallenge, rng *randv2.Rand) (string, error) {
	if challenge.Key == "" || challenge.Mask == "" {
		return "", shop.Errorf(shop.ErrStoreError, "rakuten pow challenge is missing key or mask")
	}
	if !isASCII(challenge.Key) {
		return "", shop.Errorf(shop.ErrStoreError, "rakuten pow key %q contains non-ASCII characters", challenge.Key)
	}
	if len(challenge.Key) >= powCandidateLength {
		return "", shop.Errorf(shop.ErrStoreError, "rakuten pow key %q leaves no room for a nonce", challenge.Key)
	}
	mask, err := parsePowMask(challenge.Mask)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", shop.Errorf(shop.ErrNetwork, "rakuten pow solve cancelled: %v", err)
	}

	nonceStart := len(challenge.Key)
	var candidate [powCandidateLength]byte
	copy(candidate[:], challenge.Key)

	const alphabetLen = uint64(len(powAlphabet))

	for iterations := 1; ; iterations++ {
		if iterations&4095 == 0 {
			if err := ctx.Err(); err != nil {
				return "", shop.Errorf(shop.ErrNetwork, "rakuten pow solve cancelled: %v", err)
			}
		}
		i := nonceStart
		for ; i+1 < powCandidateLength; i += 2 {
			r := rng.Uint64()
			candidate[i] = powAlphabet[(uint64(uint32(r))*alphabetLen)>>32]
			candidate[i+1] = powAlphabet[(uint64(r>>32)*alphabetLen)>>32]
		}
		if i < powCandidateLength {
			candidate[i] = powAlphabet[rng.IntN(len(powAlphabet))]
		}
		h1, h2 := powMurmurHash128Block16(candidate, challenge.Seed)
		if mask.matches(h1, h2) {
			return string(candidate[:]), nil
		}
		if iterations == powMaxIterations {
			return "", shop.Errorf(shop.ErrStoreError, "rakuten pow challenge %q exceeded %d iterations", challenge.Mask, powMaxIterations)
		}
	}
}

// ---------------------------------------------------------------------------
// Challenge envelopes & built-in PoW session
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

// pushBioCounters mirrors the web component's ChallengerEventData field order
// (constructor order), which differs from the login APIs' bio encoding.
type pushBioCounters struct {
	StartTime int64 `json:"start_time"`
	MC        int   `json:"mc"`
	MM        int   `json:"mm"`
	KP        int   `json:"kp"`
	TS        int   `json:"ts"`
}

// pushBotD is the BotD verdict the web component collects and ships with the
// telemetry push.
type pushBotD struct {
	IsBot   bool   `json:"isBot"`
	BotType string `json:"botType"`
}

// pushRequest is the body the web component POSTs to {capi}/p through
// Utils.cFetch (text/plain content type).
type pushRequest struct {
	CID  string          `json:"cid"`
	Bio  pushBioCounters `json:"bio"`
	BotD pushBotD        `json:"botd"`
}

// powChallengeSession answers r10-challenger challenges for one Omni login.
// The rat and bio counters are minted once per session so every /util/gc mint
// and v2/login submission carries the same device identity, matching the Omni
// SPA reusing one <r10-challenger> element across the login lifecycle.
type powChallengeSession struct {
	rat    json.RawMessage
	bio    bioCounters
	bioRaw json.RawMessage
}

func newPowChallengeSession(startTimeMS int64) *powChallengeSession {
	bio := newBioCounters(startTimeMS)
	ratRaw, _ := marshalFPJSON(androidRat(defaultAndroidProfile()))
	bioRaw, _ := marshalFPJSON(bio)
	return &powChallengeSession{
		rat:    ratRaw,
		bio:    bio,
		bioRaw: bioRaw,
	}
}

func (s *powChallengeSession) ratJSON() json.RawMessage { return s.rat }
func (s *powChallengeSession) bioJSON() json.RawMessage { return s.bioRaw }

// solve resolves an Omni challenge: EMPTY (ctype 0) passes through unsolved,
// PoW (ctype 127/128/129) is brute-forced and self-checked against the mask,
// and interactive challenges (CAPTCHA, SMS, etc.) fail with ErrAuthFailed.
func (s *powChallengeSession) solve(ctx context.Context, ch omniChallenge) (string, error) {
	if ch.CType == omniChallengeEmpty {
		return "", nil
	}
	if !isPowCType(ch.CType) {
		return "", shop.Errorf(
			shop.ErrAuthFailed,
			"rakuten r10-challenger issued %s challenge (ctype=%d) for %s; the PoW solver only answers EMPTY and POW challenges (use OAuth callback login)",
			omniChallengeTypeName(ch.CType), ch.CType, ch.PageType,
		).WithDetails(map[string]any{
			"ctype":         ch.CType,
			"challengeType": omniChallengeTypeName(ch.CType),
			"pageType":      ch.PageType,
			"token":         ch.Token,
			"cid":           ch.CID,
		})
	}
	if err := ctx.Err(); err != nil {
		return "", shop.Errorf(shop.ErrNetwork, "rakuten pow solve for %s cancelled: %v", ch.PageType, err)
	}

	var mdata challengeMData
	if err := json.Unmarshal([]byte(ch.MData), &mdata); err != nil {
		return "", shop.Errorf(shop.ErrStoreError, "rakuten %s challenge (ctype=%d) carries undecodable mdata", ch.PageType, ch.CType)
	}
	if mdata.Body.Mask == "" || mdata.Body.Key == "" {
		return "", shop.Errorf(shop.ErrStoreError, "rakuten %s challenge (ctype=%d) is missing its mdata puzzle", ch.PageType, ch.CType)
	}

	pow := powChallenge{Mask: mdata.Body.Mask, Key: mdata.Body.Key, Seed: mdata.Body.Seed}
	cres, err := solvePow(ctx, pow, newChallengeRNG())
	if err != nil {
		return "", err
	}
	if hash := powMurmurHash128(cres, pow.Seed); !strings.HasPrefix(hash, pow.Mask) {
		return "", shop.Errorf(shop.ErrInternal, "rakuten pow self-check failed for %s", ch.PageType)
	}
	return cres, nil
}

// telemetryPush builds the web component's getData() payload (bio counters in
// push field order plus a non-bot BotD verdict). An empty cid skips the push.
func (s *powChallengeSession) telemetryPush(cid string) json.RawMessage {
	if cid == "" {
		return nil
	}
	raw, err := marshalFPJSON(pushRequest{
		CID: cid,
		Bio: pushBioCounters{
			StartTime: s.bio.StartTime, MC: s.bio.MC, MM: s.bio.MM, KP: s.bio.KP, TS: s.bio.TS,
		},
		BotD: pushBotD{IsBot: false, BotType: ""},
	})
	if err != nil {
		return nil
	}
	return raw
}

func newChallengeRNG() *randv2.Rand {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		now := uint64(time.Now().UnixNano())
		return randv2.New(randv2.NewPCG(now, now^0x9e3779b97f4a7c15))
	}
	return randv2.New(randv2.NewPCG(
		binary.LittleEndian.Uint64(b[0:8]),
		binary.LittleEndian.Uint64(b[8:16]),
	))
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
