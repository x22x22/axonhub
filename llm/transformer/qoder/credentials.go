package qoder

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/looplj/axonhub/llm/httpclient"
)

// httpDoer is the subset of the axonhub HTTP client the identity calls need.
//
// Using it instead of a bare *http.Client keeps the channel proxy, TLS and
// connection-pool settings the rest of the request path already uses; a token
// exchange that bypassed the channel proxy would fail on exactly the networks
// that need one.
type httpDoer interface {
	Do(ctx context.Context, req *httpclient.Request) (*httpclient.Response, error)
}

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

	defaultTokenTTL    = time.Hour
	defaultJobTokenTTL = 24 * time.Hour
	// conservativeTokenTTL is used when the upstream states an expiry this client
	// cannot read. Caching a token for a day when it really lives for minutes
	// would replay an expired token on every request.
	conservativeTokenTTL = time.Hour
	expirySafetyMargin   = 5 * time.Minute
	identityHTTPTimeout  = 15 * time.Second
	maxIdentityBodyBytes = 1 << 20
)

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

// credentialID is the cache key for a configured credential.
//
// The raw key never leaves this package: requests carry only this digest, so a
// logged request cannot leak a service account key or a personal access token.
func credentialID(key string) string {
	sum := sha256.Sum256([]byte(key))

	return hex.EncodeToString(sum[:])
}

// tokenManager resolves and caches Qoder credentials per configured key.
type tokenManager struct {
	identityURL string
	credType    CredentialType

	clientMu sync.RWMutex
	client   httpDoer

	// flight collapses concurrent exchanges of the same credential into one call.
	// The upstream retires the previous job token when a new one is issued, so
	// two racing exchanges would invalidate each other's credential.
	flight singleflight.Group

	mu    sync.Mutex
	cache map[string]*cachedToken
	// gen counts invalidations per credential. An exchange that started before an
	// invalidation must not write its result back, or it would resurrect a
	// credential the upstream has already rejected.
	gen map[string]uint64

	catalogMu     sync.Mutex
	catalog       map[string]catalogSnapshot
	catalogFlight singleflight.Group
}

func newTokenManager(identityURL string, credType CredentialType, client *httpclient.HttpClient) *tokenManager {
	return &tokenManager{
		identityURL: strings.TrimSuffix(identityURL, "/"),
		credType:    credType,
		client:      doerOrDefault(client),
		cache:       make(map[string]*cachedToken),
		gen:         make(map[string]uint64),
		catalog:     make(map[string]catalogSnapshot),
	}
}

// doerOrDefault converts a possibly nil client into a usable doer.
//
// The parameter is the concrete type on purpose: a nil *httpclient.HttpClient
// stored in the httpDoer interface would compare unequal to nil and then panic on
// the first call.
func doerOrDefault(client *httpclient.HttpClient) httpDoer {
	if client == nil {
		return defaultDoer()
	}

	return client
}

// defaultDoer is the client used when a caller supplies none.
func defaultDoer() httpDoer {
	return httpclient.NewHttpClient()
}

// setClient swaps the client, so a channel that changed its proxy takes effect
// without discarding the cached credentials.
func (m *tokenManager) setClient(client *httpclient.HttpClient) {
	if client == nil {
		return
	}

	m.clientMu.Lock()
	m.client = client
	m.clientMu.Unlock()
}

func (m *tokenManager) doer() httpDoer {
	m.clientMu.RLock()
	defer m.clientMu.RUnlock()

	return m.client
}

// cached returns a still-valid credential for an id, or nil.
func (m *tokenManager) cached(id string) *cachedToken {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.cache[id]
	if ok && time.Now().Add(expirySafetyMargin).Before(entry.expiresAt) {
		return entry
	}

	return nil
}

// resolve returns the authorization material for one configured key.
func (m *tokenManager) resolve(ctx context.Context, key string) (*cachedToken, error) {
	id := credentialID(key)

	if entry := m.cached(id); entry != nil {
		return entry, nil
	}

	// A caller whose own context is already done must not join the flight.
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	kind := resolveCredentialType(m.credType, key)

	value, err, _ := m.flight.Do(id, func() (any, error) {
		// Another caller may have filled the cache while this one waited.
		if entry := m.cached(id); entry != nil {
			return entry, nil
		}

		m.mu.Lock()
		generation := m.gen[id]
		m.mu.Unlock()

		// The exchange is shared by every waiter, so it must not inherit the
		// cancellation of whichever caller happened to start it: a client that
		// disconnects mid-flight would otherwise fail every other waiter. It runs
		// on its own deadline instead.
		exchangeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), identityHTTPTimeout)
		defer cancel()

		var (
			fresh *cachedToken
			err   error
		)

		switch kind {
		case CredentialServiceAccount:
			fresh, err = m.exchangeServiceAccount(exchangeCtx, key)
		case CredentialPersonalAccessToken:
			fresh, err = m.exchangePersonalToken(exchangeCtx, key)
		default:
			return nil, fmt.Errorf("qoder: unsupported credential type %q", kind)
		}

		if err != nil {
			return nil, err
		}

		m.mu.Lock()
		// An invalidation that landed while this exchange was in flight means the
		// credential was rejected; caching it would resurrect a revoked token.
		if m.gen[id] == generation {
			m.cache[id] = fresh
		}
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

// invalidate drops one cached credential so the next request re-exchanges it.
//
// It is per credential on purpose: the upstream retires the previous job token
// when it issues a new one, so evicting every key because one was rejected would
// break the in-flight requests of the others.
func (m *tokenManager) invalidate(id string) {
	m.mu.Lock()
	delete(m.cache, id)
	m.gen[id]++
	m.mu.Unlock()

	// Waiters must not join an exchange that started before this invalidation.
	m.flight.Forget(id)
}

// invalidateAll drops every cached credential.
//
// It is used only where the failing credential cannot be identified (an error
// raised mid-stream), and it bumps every generation so no in-flight exchange
// writes back a credential that was just rejected.
func (m *tokenManager) invalidateAll() {
	m.mu.Lock()

	ids := make([]string, 0, len(m.cache)+len(m.gen))
	for id := range m.cache {
		ids = append(ids, id)
	}

	for id := range m.gen {
		ids = append(ids, id)
	}

	clear(m.cache)

	for _, id := range ids {
		m.gen[id]++
	}

	m.mu.Unlock()

	m.catalogMu.Lock()
	clear(m.catalog)
	m.catalogMu.Unlock()

	for _, id := range ids {
		m.flight.Forget(id)
	}
}

// sharedManagers keeps one token manager per identity endpoint and credential
// type for the whole process.
//
// Channels are rebuilt whenever any channel row changes, and a rebuild would
// otherwise discard the cached credentials: with a personal access token that
// means re-exchanging, which retires the job token the in-flight requests are
// still using.
var (
	sharedManagersMu sync.Mutex
	sharedManagers   = map[string]*tokenManager{}
)

func sharedTokenManager(identityURL string, credType CredentialType, client *httpclient.HttpClient) *tokenManager {
	key := identityURL + "\x00" + string(credType)

	sharedManagersMu.Lock()
	defer sharedManagersMu.Unlock()

	manager, ok := sharedManagers[key]
	if !ok {
		manager = newTokenManager(identityURL, credType, client)
		sharedManagers[key] = manager

		return manager
	}

	manager.setClient(client)

	return manager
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

	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+key)
	headers.Set("Content-Type", "application/json")

	var parsed serviceTokenResponse
	if err := m.doJSON(ctx, &httpclient.Request{
		Method:  http.MethodPost,
		URL:     m.identityURL + "/api/v1/serviceToken/exchange",
		Headers: headers,
		Body:    body,
	}, &parsed); err != nil {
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

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")

	var job jobTokenResponse
	if err := m.doJSON(ctx, &httpclient.Request{
		Method:  http.MethodPost,
		URL:     m.identityURL + "/api/v1/jobToken/exchange",
		Headers: headers,
		Body:    body,
	}, &job); err != nil {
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

	switch {
	case job.ExpiresAt != "":
		parsed, parseErr := time.Parse(time.RFC3339, job.ExpiresAt)
		if parseErr == nil {
			expiresAt = parsed
		} else {
			expiresAt = time.Now().Add(conservativeTokenTTL)
		}
	case job.ExpiresIn != nil && *job.ExpiresIn > 0:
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
	headers := make(http.Header)
	headers.Set("Authorization", "Bearer "+jobToken)

	var info userInfoResponse
	if err := m.doJSON(ctx, &httpclient.Request{
		Method:  http.MethodGet,
		URL:     m.identityURL + "/api/v1/userinfo",
		Headers: headers,
	}, &info); err != nil {
		return nil, err
	}

	return &info, nil
}

// doJSON performs an identity request and decodes the JSON body, turning non-2xx into an error.
func (m *tokenManager) doJSON(ctx context.Context, req *httpclient.Request, out any) error {
	resp, err := m.doer().Do(ctx, req)
	if err != nil {
		var httpErr *httpclient.Error
		if errors.As(err, &httpErr) {
			return fmt.Errorf("qoder: identity request %s returned HTTP %d: %s",
				req.URL, httpErr.StatusCode, truncateForError(httpErr.Body))
		}

		return fmt.Errorf("qoder: identity request to %s failed: %w", req.URL, err)
	}

	if len(resp.Body) > maxIdentityBodyBytes {
		return fmt.Errorf("qoder: identity response from %s exceeded its size limit", req.URL)
	}

	if err := json.Unmarshal(resp.Body, out); err != nil {
		return fmt.Errorf("qoder: failed to decode identity response from %s: %w", req.URL, err)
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
