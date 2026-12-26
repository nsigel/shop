package rakuten

import (
	"context"
	"encoding/json"
	mathrand "math/rand"
	"strings"
	"time"

	"github.com/saucesteals/shop"
)

// NewPowChallengeProvider returns the built-in ChallengeProvider for Rakuten's
// r10-challenger bot protection. Every NewSession synthesizes the Android
// Chrome FingerprintJS rat and bio counters from challenger.go and Solve
// brute-forces PoW challenges (ctype 127/128/129) exactly like the reversed
// web component, so an Omni password login needs no browser.
//
// Register it process-wide with SetDefaultChallengeProvider (what the shop CLI
// does) or per-store with Store.SetChallengeProvider; either routes
// Store.Login(username, password) through loginWithOmni, persisting the
// OSSO/OSAT SSO cookies captured along the way for silent checkout. EMPTY
// challenges (ctype 0) pass through unsolved; anything the PoW worker cannot
// answer (CAPTCHA, SMS, honeypot, ...) fails with ErrAuthFailed and callers
// should use browser login instead.
func NewPowChallengeProvider() ChallengeProvider {
	return powChallengeProvider{}
}

type powChallengeProvider struct{}

var (
	_ ChallengeProvider = powChallengeProvider{}
	_ ChallengeSession  = (*powChallengeSession)(nil)
)

// NewSession implements ChallengeProvider.NewSession. The session is
// self-contained: the Omni flow owns the tracking ID and locale on the wire,
// so the provider only has to mint a stable per-login identity.
func (powChallengeProvider) NewSession(_ context.Context, _, _ string) (ChallengeSession, error) {
	return &powChallengeSession{
		rat: androidRat(defaultAndroidProfile()),
		bio: newBioCounters(time.Now().UnixMilli()),
	}, nil
}

// powChallengeSession answers r10-challenger challenges for one Omni login.
// The rat and bio counters are minted once per session so every /util/gc mint
// and v2/login submission carries the same device identity, exactly like the
// Omni SPA reusing one r10-challenger element across the login lifecycle.
type powChallengeSession struct {
	rat ratPayload
	bio bioCounters
}

// Rat implements ChallengeSession.Rat.
func (s *powChallengeSession) Rat() json.RawMessage {
	raw, err := marshalFPJSON(s.rat)
	if err != nil {
		return nil
	}
	return raw
}

// Bio implements ChallengeSession.Bio.
func (s *powChallengeSession) Bio() json.RawMessage {
	raw, err := marshalFPJSON(s.bio)
	if err != nil {
		return nil
	}
	return raw
}

// Solve implements ChallengeSession.Solve. EMPTY challenges carry no answer;
// PoW challenges are brute-forced and self-checked against the issued mask
// before the cres is returned.
func (s *powChallengeSession) Solve(ctx context.Context, ch Challenge) (string, error) {
	if ch.CType == omniChallengeEmpty {
		return "", nil
	}
	if !isPowCType(ch.CType) {
		return "", shop.Errorf(
			shop.ErrAuthFailed,
			"rakuten r10-challenger issued %s challenge (ctype=%d) for %s; the PoW solver only answers EMPTY and POW challenges (use browser login)",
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
	solution, err := solvePow(pow, mathrand.New(mathrand.NewSource(newChallengeSeed())))
	if err != nil {
		return "", err
	}
	if hash := powMurmurHash128(solution.Cres, pow.Seed); !strings.HasPrefix(hash, pow.Mask) {
		return "", shop.Errorf(shop.ErrInternal, "rakuten pow self-check failed for %s", ch.PageType)
	}
	return solution.Cres, nil
}

// TelemetryPush implements ChallengeSession.TelemetryPush with the web
// component's getData() payload: bio counters in the push field order plus a
// non-bot BotD verdict. An empty cid skips the push, matching the browser.
func (s *powChallengeSession) TelemetryPush(cid string) json.RawMessage {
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
