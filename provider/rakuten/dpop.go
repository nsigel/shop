package rakuten

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"time"
)

// generateKeyPair generates a fresh 32-byte Ed25519 seed and its corresponding
// 32-byte public key.
func generateKeyPair() ([]byte, ed25519.PublicKey, error) {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return nil, nil, fmt.Errorf("generate ed25519 seed: %w", err)
	}

	priv := ed25519.NewKeyFromSeed(seed)
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return nil, nil, fmt.Errorf("unexpected ed25519 public key type")
	}

	return seed, pub, nil
}

// publicKeyExchangeFormat encodes pub in Rakuten RIAM's r10_cepk format:
// base64url(nopad) of the 3-byte prefix {'1', 'a', 0x00} followed by the
// 32-byte Ed25519 public key (35 raw bytes = 47 base64url characters).
func publicKeyExchangeFormat(pub ed25519.PublicKey) string {
	buf := make([]byte, 3+len(pub))
	buf[0] = '1'
	buf[1] = 'a'
	buf[2] = 0x00
	copy(buf[3:], pub)

	return base64.RawURLEncoding.EncodeToString(buf)
}

type dpopHeader struct {
	Typ string  `json:"typ"`
	Alg string  `json:"alg"`
	JWK dpopJWK `json:"jwk"`
}

type dpopJWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	X   string `json:"x"`
}

type dpopClaims struct {
	JTI   string `json:"jti"`
	HTM   string `json:"htm"`
	HTU   string `json:"htu"`
	IAT   int64  `json:"iat"`
	Nonce string `json:"nonce,omitempty"`
}

// buildDPoPProof creates an RFC 9449 EdDSA DPoP proof JWT signed by priv.
// Query strings and fragments are stripped from htu; nonce is omitted when
// empty; ath is never sent.
func buildDPoPProof(priv ed25519.PrivateKey, method, htu, nonce string, now time.Time) (string, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return "", fmt.Errorf("invalid ed25519 private key length %d", len(priv))
	}

	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return "", fmt.Errorf("unexpected ed25519 public key type")
	}

	cleanHTU, err := stripQueryFragment(htu)
	if err != nil {
		return "", fmt.Errorf("parse dpop htu: %w", err)
	}

	jti, err := newUUIDv4()
	if err != nil {
		return "", fmt.Errorf("generate dpop jti: %w", err)
	}

	hdrBytes, err := json.Marshal(dpopHeader{
		Typ: "dpop+jwt",
		Alg: "EdDSA",
		JWK: dpopJWK{
			Kty: "OKP",
			Crv: "Ed25519",
			X:   base64.RawURLEncoding.EncodeToString(pub),
		},
	})
	if err != nil {
		return "", fmt.Errorf("marshal dpop header: %w", err)
	}

	claimsBytes, err := json.Marshal(dpopClaims{
		JTI:   jti,
		HTM:   method,
		HTU:   cleanHTU,
		IAT:   now.Unix(),
		Nonce: nonce,
	})
	if err != nil {
		return "", fmt.Errorf("marshal dpop claims: %w", err)
	}

	signingInput := base64.RawURLEncoding.EncodeToString(hdrBytes) + "." +
		base64.RawURLEncoding.EncodeToString(claimsBytes)

	sig := ed25519.Sign(priv, []byte(signingInput))

	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// stripQueryFragment removes query parameters and fragments from rawURL per
// RFC 9449 Section 4.2.
func stripQueryFragment(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""

	return u.String(), nil
}

// generatePKCE produces a 32-byte random PKCE verifier and its S256 challenge.
func generatePKCE() (verifier, challenge string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("generate pkce verifier: %w", err)
	}

	verifier = base64.RawURLEncoding.EncodeToString(buf)

	return verifier, pkceChallenge(verifier), nil
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))

	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// generateState produces a 16-byte random OAuth state parameter.
func generateState() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate oauth state: %w", err)
	}

	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// newUUIDv4 generates a standard RFC 4122 version 4 UUID string.
func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate uuidv4: %w", err)
	}

	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80

	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
