package rakuten

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/saucesteals/shop"
)

const (
	clientID           = "ichiba_android_long"
	redirectURI        = "jp.co.rakuten.android://localhost/oauth-callback"
	riamResource       = "urn:r10:riam:resource:ichiba_bff"
	riamScope          = "openid ichiba_mobile_app"
	riamProfile        = "riam-2025"
	idSDKUserAgent     = "idsdk5.0.0-e0be755/ichiba_android_long"
	ichibaAppUserAgent = "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/126.0.0.0 Mobile Safari/537.36 IchibaApp-jp.co.rakuten.android/15.2.0"

	maxErrorBodyLen = 256
	maxResponseSize = 16 << 20
)

type bffCommon struct {
	Include []string       `json:"include,omitempty"`
	Exclude []string       `json:"exclude,omitempty"`
	Params  map[string]any `json:"params,omitempty"`
}

type bffFeatureRequest struct {
	Params any `json:"params,omitempty"`
}

type bffEnvelopeRequest struct {
	Common   bffCommon                    `json:"common,omitzero"`
	Features map[string]bffFeatureRequest `json:"features,omitempty"`
}

type bffEnvelopeResponse struct {
	Status string                        `json:"status"`
	Body   map[string]bffFeatureResponse `json:"body"`
}

type bffFeatureResponse struct {
	Data  json.RawMessage `json:"data,omitempty"`
	Error *bffError       `json:"error,omitempty"`
}

type bffError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Detail  string `json:"detail,omitempty"`
}

// doBFFGuestEnvelope sends an unauthenticated mobile BFF POST request to the
// guest gateway and returns the full parsed BFF envelope, allowing callers to
// inspect required and best-effort features independently (e.g. on HTTP 207).
func (s *Store) doBFFGuestEnvelope(ctx context.Context, path string, reqBody any) (*bffEnvelopeResponse, error) {
	return s.doBFFEnvelope(ctx, s.endpoints.guestBFFBaseURL, path, "", reqBody)
}

// doBFFGuest sends an unauthenticated mobile BFF POST request to the guest
// gateway and unmarshals the requested feature's data payload into dest.
func (s *Store) doBFFGuest(ctx context.Context, path string, reqBody any, featureKey string, dest any) error {
	return s.doBFF(ctx, s.endpoints.guestBFFBaseURL, path, "", reqBody, featureKey, dest)
}

// doBFFAuthed sends an authenticated mobile BFF POST request with a Bearer
// token. If the BFF rejects the token with HTTP 401/403 (or a feature-level
// 401/403 error), it forces a single token refresh and retries once.
func (s *Store) doBFFAuthed(ctx context.Context, path string, reqBody any, featureKey string, dest any) error {
	token, err := s.ensureAccessToken(ctx, "")
	if err != nil {
		return err
	}

	err = s.doBFF(ctx, s.endpoints.authedBFFBaseURL, path, token, reqBody, featureKey, dest)
	if !shop.IsAuthExpired(err) {
		return err
	}

	token, refreshErr := s.ensureAccessToken(ctx, token)
	if refreshErr != nil {
		return refreshErr
	}

	return s.doBFF(ctx, s.endpoints.authedBFFBaseURL, path, token, reqBody, featureKey, dest)
}

func (s *Store) doBFF(ctx context.Context, baseURL, path, bearerToken string, reqBody any, featureKey string, dest any) error {
	envelope, err := s.doBFFEnvelope(ctx, baseURL, path, bearerToken, reqBody)
	if err != nil {
		return err
	}

	return decodeBFFFeature(envelope, featureKey, bearerToken != "", dest)
}

func (s *Store) doBFFEnvelope(ctx context.Context, baseURL, path, bearerToken string, reqBody any) (*bffEnvelopeResponse, error) {
	var payload []byte
	var err error
	if reqBody == nil {
		payload = []byte("{}")
	} else {
		payload, err = json.Marshal(reqBody)
		if err != nil {
			return nil, shop.Errorf(shop.ErrInternal, "marshal rakuten bff request: %v", err)
		}
	}

	rawURL := joinURL(baseURL, path)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(payload))
	if err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "build rakuten bff request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("x-clientid", clientID)
	req.Header.Set("Accept-Language", "ja-JP")
	req.Header.Set("User-Agent", ichibaAppUserAgent)
	if bearerToken != "" {
		req.Header.Set("Authorization", "Bearer "+bearerToken)
	}

	resp, err := s.client.Do(req)
	if err != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "rakuten bff request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := readResponseBody(resp, "rakuten bff")
	if err != nil {
		return nil, err
	}

	authed := bearerToken != ""

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusMultiStatus {
		return nil, mapBFFHTTPStatusError(resp.StatusCode, body, authed)
	}

	var envelope bffEnvelopeResponse
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, shop.Errorf(shop.ErrInternal, "parse rakuten bff envelope: %v", err)
	}

	return &envelope, nil
}

func decodeBFFFeature(envelope *bffEnvelopeResponse, featureKey string, authed bool, dest any) error {
	if envelope == nil {
		return shop.Errorf(shop.ErrStoreError, "rakuten bff response envelope is empty")
	}

	feature, ok := envelope.Body[featureKey]
	if !ok {
		return shop.Errorf(shop.ErrStoreError, "rakuten bff response missing feature %q", featureKey)
	}

	if feature.Error != nil {
		return mapBFFFeatureError(featureKey, feature.Error, authed)
	}

	if dest != nil {
		trimmed := bytes.TrimSpace(feature.Data)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return shop.Errorf(shop.ErrStoreError, "rakuten bff feature %q returned empty data", featureKey)
		}
		if err := json.Unmarshal(trimmed, dest); err != nil {
			return shop.Errorf(shop.ErrInternal, "parse rakuten bff feature %q: %v", featureKey, err)
		}
	}

	return nil
}

func readResponseBody(resp *http.Response, label string) ([]byte, error) {
	var reader io.Reader = resp.Body
	switch strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding"))) {
	case "", "identity":
	case "gzip":
		gz, err := gzip.NewReader(resp.Body)
		if err != nil {
			return nil, shop.Errorf(shop.ErrNetwork, "decode gzip %s response: %v", label, err)
		}
		defer func() { _ = gz.Close() }()
		reader = gz
	default:
		return nil, shop.Errorf(shop.ErrStoreError, "unsupported %s content encoding %q", label, resp.Header.Get("Content-Encoding"))
	}

	body, err := io.ReadAll(io.LimitReader(reader, maxResponseSize+1))
	if err != nil {
		return nil, shop.Errorf(shop.ErrNetwork, "read %s response: %v", label, err)
	}
	if len(body) > maxResponseSize {
		return nil, shop.Errorf(shop.ErrStoreError, "%s response exceeds size limit", label)
	}

	return body, nil
}

func mapBFFHTTPStatusError(statusCode int, body []byte, authed bool) *shop.Error {
	switch {
	case statusCode == http.StatusUnauthorized:
		if authed {
			return shop.Errorf(shop.ErrAuthExpired, "rakuten bff auth expired (%d)", statusCode)
		}
		return shop.Errorf(shop.ErrAuthRequired, "rakuten bff auth required (%d)", statusCode)
	case statusCode == http.StatusForbidden:
		if authed {
			return shop.Errorf(shop.ErrAuthExpired, "rakuten bff auth expired (%d)", statusCode)
		}
		return shop.Errorf(shop.ErrStoreError, "rakuten bff access forbidden (%d)", statusCode)
	case statusCode == http.StatusNotFound:
		return shop.Errorf(shop.ErrNotFound, "rakuten bff resource not found (%d)", statusCode)
	case statusCode == http.StatusTooManyRequests:
		return shop.Errorf(shop.ErrRateLimited, "rakuten bff rate limited (%d)", statusCode)
	case statusCode == http.StatusBadRequest:
		return shop.Errorf(shop.ErrInvalidInput, "rakuten bff bad request (%d): %s", statusCode, truncateBody(body))
	case statusCode >= 500:
		return shop.Errorf(shop.ErrStoreError, "rakuten bff server error (%d): %s", statusCode, truncateBody(body))
	default:
		return shop.Errorf(shop.ErrStoreError, "rakuten bff unexpected status (%d): %s", statusCode, truncateBody(body))
	}
}

func mapBFFFeatureError(featureKey string, bffErr *bffError, authed bool) *shop.Error {
	msg := bffErr.Message
	if bffErr.Detail != "" {
		if msg != "" {
			msg += ": " + bffErr.Detail
		} else {
			msg = bffErr.Detail
		}
	}
	if msg == "" {
		msg = "unknown feature error"
	}

	switch {
	case bffErr.Code == http.StatusUnauthorized:
		if authed {
			return shop.Errorf(shop.ErrAuthExpired, "rakuten bff %s auth expired (%d)", featureKey, bffErr.Code)
		}
		return shop.Errorf(shop.ErrAuthRequired, "rakuten bff %s auth required (%d)", featureKey, bffErr.Code)
	case bffErr.Code == http.StatusForbidden:
		if authed {
			return shop.Errorf(shop.ErrAuthExpired, "rakuten bff %s auth expired (%d)", featureKey, bffErr.Code)
		}
		return shop.Errorf(shop.ErrStoreError, "rakuten bff %s forbidden (%d): %s", featureKey, bffErr.Code, msg)
	case bffErr.Code == http.StatusNotFound:
		return shop.Errorf(shop.ErrNotFound, "rakuten bff %s not found (%d): %s", featureKey, bffErr.Code, msg)
	case bffErr.Code == http.StatusTooManyRequests:
		return shop.Errorf(shop.ErrRateLimited, "rakuten bff %s rate limited (%d): %s", featureKey, bffErr.Code, msg)
	case bffErr.Code == http.StatusBadRequest:
		return shop.Errorf(shop.ErrInvalidInput, "rakuten bff %s bad request (%d): %s", featureKey, bffErr.Code, msg)
	case bffErr.Code >= 500:
		return shop.Errorf(shop.ErrStoreError, "rakuten bff %s server error (%d): %s", featureKey, bffErr.Code, msg)
	default:
		return shop.Errorf(shop.ErrStoreError, "rakuten bff %s error (%d): %s", featureKey, bffErr.Code, msg)
	}
}

func joinURL(base, path string) string {
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(path, "/")
}

// truncateBody caps response body text for inclusion in error messages without
// bisecting multi-byte UTF-8 runes.
func truncateBody(b []byte) string {
	if len(b) <= maxErrorBodyLen {
		return string(b)
	}

	cut := maxErrorBodyLen
	for cut > 0 && !utf8.RuneStart(b[cut]) {
		cut--
	}

	return string(b[:cut]) + "...(truncated)"
}
