package qoder

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// CredentialType selects which Qoder identity flow a configured key belongs to.
type CredentialType string

const (
	// CredentialAuto infers the flow from the key prefix (sa- / pt-).
	CredentialAuto CredentialType = "auto"
	// CredentialServiceAccount uses a service account key exchanged for a bearer access token.
	CredentialServiceAccount CredentialType = "service_account"
	// CredentialPersonalAccessToken uses a personal access token exchanged for a job token,
	// then signs every request with the COSY scheme.
	CredentialPersonalAccessToken CredentialType = "personal_access_token"
)

const (
	serviceAccountKeyPrefix = "sa-"
	personalTokenPrefix     = "pt-"

	defaultTokenTTL      = time.Hour
	defaultJobTokenTTL   = 24 * time.Hour
	expirySafetyMargin   = 5 * time.Minute
	identityHTTPTimeout  = 15 * time.Second
	maxIdentityBodyBytes = 1 << 20
)

// nowUnix is indirected so tests can pin the clock.
var nowUnix = func() int64 { return time.Now().Unix() }

// resolveCredentialType infers the credential flow when the channel leaves it on auto.
func resolveCredentialType(configured CredentialType, key string) CredentialType {
	switch configured {
	case CredentialServiceAccount, CredentialPersonalAccessToken:
		return configured
	case CredentialAuto:
	}

	trimmed := strings.TrimSpace(key)
	switch {
	case strings.HasPrefix(trimmed, serviceAccountKeyPrefix):
		return CredentialServiceAccount
	case strings.HasPrefix(trimmed, personalTokenPrefix):
		return CredentialPersonalAccessToken
	default:
		// Default to the service account flow: it needs no per-request signing and is the
		// flow Qoder documents for programmatic access.
		return CredentialServiceAccount
	}
}

// patCredentials is the identity material a COSY-signed request needs.
type patCredentials struct {
	UserID   string
	JobToken string
	Name     string
	Email    string
}

// cachedToken is one resolved credential with its expiry.
type cachedToken struct {
	accessToken string
	expiresAt   time.Time
	pat         *patCredentials
}

// tokenManager resolves and caches Qoder credentials per configured key.
type tokenManager struct {
	identityURL string
	httpClient  *http.Client
	credType    CredentialType

	// flight collapses concurrent exchanges of the same key into one call.
	// The upstream retires the previous job token when a new one is issued, so
	// two racing exchanges would invalidate each other's credential.
	flight singleflight.Group

	mu    sync.Mutex
	cache map[string]*cachedToken
}

func newTokenManager(identityURL string, credType CredentialType, client *http.Client) *tokenManager {
	if client == nil {
		client = &http.Client{Timeout: identityHTTPTimeout}
	}

	return &tokenManager{
		identityURL: strings.TrimSuffix(identityURL, "/"),
		httpClient:  client,
		credType:    credType,
		cache:       make(map[string]*cachedToken),
	}
}

// cached returns a still-valid credential for a key, or nil.
func (m *tokenManager) cached(key string) *cachedToken {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.cache[key]
	if ok && time.Now().Add(expirySafetyMargin).Before(entry.expiresAt) {
		return entry
	}

	return nil
}

// resolve returns the authorization material for one configured key.
func (m *tokenManager) resolve(ctx context.Context, key string) (*cachedToken, error) {
	if entry := m.cached(key); entry != nil {
		return entry, nil
	}

	kind := resolveCredentialType(m.credType, key)

	value, err, _ := m.flight.Do(key, func() (any, error) {
		// Another caller may have filled the cache while this one waited.
		if entry := m.cached(key); entry != nil {
			return entry, nil
		}

		var (
			fresh *cachedToken
			err   error
		)

		switch kind {
		case CredentialServiceAccount:
			fresh, err = m.exchangeServiceAccount(ctx, key)
		case CredentialPersonalAccessToken:
			fresh, err = m.exchangePersonalToken(ctx, key)
		default:
			return nil, fmt.Errorf("qoder: unsupported credential type %q", kind)
		}

		if err != nil {
			return nil, err
		}

		m.mu.Lock()
		m.cache[key] = fresh
		m.mu.Unlock()

		return fresh, nil
	})
	if err != nil {
		return nil, err
	}

	token, ok := value.(*cachedToken)
	if !ok {
		return nil, fmt.Errorf("qoder: credential exchange returned an unexpected type %T", value)
	}

	return token, nil
}

// invalidateAll drops every cached credential so the next request re-exchanges.
//
// It is deliberately not per key: the transformer does not retain which key a
// failed request used, and re-exchanging is cheap compared with leaving a revoked
// credential cached until it expires.
func (m *tokenManager) invalidateAll() {
	m.mu.Lock()
	clear(m.cache)
	m.mu.Unlock()
}

type serviceTokenResponse struct {
	AccessToken   string `json:"access_token"`
	Token         string `json:"token"`
	ExpiresAtS    *int64 `json:"expires_at_s"`
	ExpireTime    *int64 `json:"expire_time"`
	ExpiresIn     *int64 `json:"expires_in"`
	TTLSeconds    *int64 `json:"ttl_seconds"`
	PrincipalID   string `json:"principal_id"`
	PrincipalType string `json:"principal_type"`
}

func (m *tokenManager) exchangeServiceAccount(ctx context.Context, key string) (*cachedToken, error) {
	payload := map[string]any{
		"grant_type":  "client_credentials",
		"audience":    "qoder",
		"scope":       "models.read chat.completions",
		"ttl_seconds": int64(defaultTokenTTL.Seconds()),
	}

	body, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to marshal service token request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.identityURL+"/api/v1/serviceToken/exchange", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to build service token request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	var parsed serviceTokenResponse
	if err := m.doJSON(req, &parsed); err != nil {
		return nil, err
	}

	token := parsed.AccessToken
	if token == "" {
		token = parsed.Token
	}

	if token == "" {
		return nil, fmt.Errorf("qoder: service token exchange returned no access token")
	}

	return &cachedToken{
		accessToken: token,
		expiresAt:   expiryFrom(parsed.ExpiresAtS, parsed.ExpireTime, parsed.ExpiresIn, parsed.TTLSeconds, defaultTokenTTL),
	}, nil
}

type jobTokenResponse struct {
	Token       string `json:"token"`
	AccessToken string `json:"access_token"`
	ExpiresAt   string `json:"expires_at"`
	ExpiresIn   *int64 `json:"expires_in"`
}

type userInfoResponse struct {
	ID       string `json:"id"`
	UserID   string `json:"user_id"`
	UID      string `json:"uid"`
	Name     string `json:"name"`
	UserName string `json:"username"`
	Email    string `json:"email"`
}

func (m *tokenManager) exchangePersonalToken(ctx context.Context, key string) (*cachedToken, error) {
	body, err := json.Marshal(map[string]string{"personal_token": key})
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to marshal job token request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.identityURL+"/api/v1/jobToken/exchange", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to build job token request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")

	var job jobTokenResponse
	if err := m.doJSON(req, &job); err != nil {
		return nil, err
	}

	jobToken := job.Token
	if jobToken == "" {
		jobToken = job.AccessToken
	}

	if jobToken == "" {
		return nil, fmt.Errorf("qoder: job token exchange returned no token")
	}

	info, err := m.fetchUserInfo(ctx, jobToken)
	if err != nil {
		return nil, err
	}

	uid := firstNonEmpty(info.ID, info.UserID, info.UID)
	if uid == "" {
		return nil, fmt.Errorf("qoder: identity lookup returned no user id")
	}

	expiresAt := time.Now().Add(defaultJobTokenTTL)
	if job.ExpiresAt != "" {
		if parsed, parseErr := time.Parse(time.RFC3339, job.ExpiresAt); parseErr == nil {
			expiresAt = parsed
		}
	} else if job.ExpiresIn != nil && *job.ExpiresIn > 0 {
		expiresAt = time.Now().Add(time.Duration(*job.ExpiresIn) * time.Second)
	}

	return &cachedToken{
		expiresAt: expiresAt,
		pat: &patCredentials{
			UserID:   uid,
			JobToken: jobToken,
			Name:     firstNonEmpty(info.Name, info.UserName),
			Email:    info.Email,
		},
	}, nil
}

func (m *tokenManager) fetchUserInfo(ctx context.Context, jobToken string) (*userInfoResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.identityURL+"/api/v1/userinfo", nil)
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to build user info request: %w", err)
	}

	req.Header.Set("Authorization", "Bearer "+jobToken)
	req.Header.Set("Accept", "application/json")

	var info userInfoResponse
	if err := m.doJSON(req, &info); err != nil {
		return nil, err
	}

	return &info, nil
}

// doJSON performs an identity request and decodes the JSON body, turning non-2xx into an error.
func (m *tokenManager) doJSON(req *http.Request, out any) error {
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("qoder: identity request to %s failed: %w", req.URL.Path, err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxIdentityBodyBytes))
	if err != nil {
		return fmt.Errorf("qoder: failed to read identity response from %s: %w", req.URL.Path, err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("qoder: identity request %s returned HTTP %d: %s",
			req.URL.Path, resp.StatusCode, truncateForError(raw))
	}

	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("qoder: failed to decode identity response from %s: %w", req.URL.Path, err)
	}

	return nil
}

func expiryFrom(expiresAtS, expireTime, expiresIn, ttlSeconds *int64, fallback time.Duration) time.Time {
	for _, candidate := range []*int64{expiresAtS, expireTime} {
		if candidate != nil && *candidate > 0 {
			seconds := *candidate
			if seconds > 1e10 { // milliseconds
				seconds /= 1000
			}

			return time.Unix(seconds, 0)
		}
	}

	for _, candidate := range []*int64{expiresIn, ttlSeconds} {
		if candidate != nil && *candidate > 0 {
			return time.Now().Add(time.Duration(*candidate) * time.Second)
		}
	}

	return time.Now().Add(fallback)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}

	return ""
}

func truncateForError(raw []byte) string {
	const limit = 512

	if len(raw) <= limit {
		return string(raw)
	}

	return string(raw[:limit]) + "...(truncated)"
}
