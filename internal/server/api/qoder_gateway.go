package api

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/log"
	"github.com/looplj/axonhub/internal/server/biz"
)

// The Qoder protocol endpoints. The CLI calls these root-level paths and cannot be
// pointed at a prefix, so the whole Host is claimed by this handler instead.
const (
	// QoderExchangePath exchanges the issued key for an access token.
	QoderExchangePath = "/api/v1/serviceToken/exchange"
	// QoderModelListPath returns the model catalog; the CLI aborts when it fails.
	QoderModelListPath = "/algo/api/v2/model/list"
	// QoderChatPath is the SSE chat route, called once per conversation turn.
	QoderChatPath = "/algo/api/v2/service/pro/sse/agent_chat_generation"
	// QoderFinishPath reports the end of a session; it is optional.
	QoderFinishPath = "/algo/api/v2/service/business/finish"
)

// qoderSessionPaths require a gateway-minted token.
var qoderSessionPaths = map[string]struct{}{
	QoderModelListPath: {},
	QoderChatPath:      {},
	QoderFinishPath:    {},
}

// qoderOptionalPaths are the endpoints the CLI calls without a token (endpoint
// discovery and i18n texts). They are only proxied when allow_optional_paths is on.
var qoderOptionalPaths = map[string]struct{}{
	"/jarv/api/v1/endpoints/public/encoded":     {},
	"/jarv/api/v1/endpoints/enterprise/encoded": {},
	"/ide-text/latest":                          {},
	"/api/hello":                                {},
	"/algo/api/v1/ping":                         {},
}

const (
	qoderGatewayMaxBodyBytes = 32 << 20
	qoderGatewayBufferSize   = 32 << 10
	qoderIssuedKeyPrefix     = "sa-"
	qoderTokenPrefix         = "sat-"
	qoderTokenTTL            = time.Hour
	qoderUpstreamTokenMargin = 5 * time.Minute
	qoderSettingsTTL         = 3 * time.Second
	qoderMaxScanLineBytes    = 4 << 20
	// qoderSettingsFailureLogInterval bounds how often a settings read failure is
	// logged, because the middleware runs on every gateway request.
	qoderSettingsFailureLogInterval = 30 * time.Second
	// qoderUpstreamTokenTimeout bounds the upstream token exchange. It uses its own
	// client so the long-lived SSE client keeps no global timeout.
	qoderUpstreamTokenTimeout = 15 * time.Second
	// qoderSettingsLoadTimeout bounds the settings read shared by concurrent requests.
	qoderSettingsLoadTimeout = 5 * time.Second
)

// hopByHopHeaders are per-connection headers and must not be forwarded.
var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Trailers":            {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
	"Content-Length":      {},
	"Host":                {},
	"Accept-Encoding":     {},
}

// QoderUsage is the usage block the Qoder chat stream reports in its last chunk.
type QoderUsage struct {
	PromptTokens        int64   `json:"prompt_tokens"`
	CompletionTokens    int64   `json:"completion_tokens"`
	TotalTokens         int64   `json:"total_tokens"`
	Credits             float64 `json:"credits"`
	OriginalCredits     float64 `json:"original_credits"`
	Billable            bool    `json:"billable"`
	PromptTokensDetails *struct {
		CachedTokens int64 `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionTokensDetails *struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// qoderIdentity is the caller a session belongs to.
type qoderIdentity struct {
	APIKeyID  int
	ProjectID int
	Label     string
}

// qoderTokenClaims is the payload of a gateway-minted sat- token.
//
// The CLI validates the token structurally only (sat- prefix, compact JWT, and the
// claims below); it does not verify the signature, so the gateway signs the token
// itself and swaps it for its own upstream credential on every proxied call. That
// keeps attribution stateless and survives restarts.
type qoderTokenClaims struct {
	Iss             string `json:"iss"`
	Aud             string `json:"aud"`
	Sub             string `json:"sub"`
	OrganizationID  string `json:"organization_id"`
	PrincipalType   string `json:"principal_type"`
	PrincipalID     string `json:"principal_id"`
	KeyID           string `json:"key_id"`
	JTI             string `json:"jti"`
	Scope           string `json:"scope"`
	IssuedAt        int64  `json:"iat"`
	NotBefore       int64  `json:"nbf"`
	ExpiresAt       int64  `json:"exp"`
	GatewayAPIKeyID int    `json:"gx_api_key_id"`
	GatewayProject  int    `json:"gx_project_id"`
}

// QoderGatewayHandlers serves the inbound Qoder protocol on the configured domains.
type QoderGatewayHandlers struct {
	system    *biz.SystemService
	auth      *biz.AuthService
	usageLogs *biz.UsageLogService
	client    *http.Client
	// tokenClient has its own timeout: the streaming client must not have one.
	tokenClient *http.Client
	// usageQueue persists chat turns on a fixed set of workers.
	usageQueue *qoderUsageQueue
	// guard absorbs repeated failed key exchanges.
	guard *qoderExchangeGuard

	settingsMu  sync.RWMutex
	settings    *biz.QoderGatewaySettings
	settingsAt  time.Time
	upstream    *url.URL
	exactHosts  map[string]struct{}
	bareHosts   map[string]struct{}
	tokenSecret string
	upstreamKey string
	// settingsGroup collapses concurrent cache-miss refreshes into one read.
	settingsGroup singleflight.Group

	tokenMu    sync.Mutex
	tokenCache string
	tokenExp   time.Time
	tokenKey   string
	tokenGroup singleflight.Group

	failureMu          sync.Mutex
	lastFailureAt      time.Time
	suppressedFailures int
}

// NewQoderGatewayHandlers builds the endpoint handler.
func NewQoderGatewayHandlers(system *biz.SystemService, auth *biz.AuthService, usageLogs *biz.UsageLogService) *QoderGatewayHandlers {
	transport := &http.Transport{
		// The response payload is opaque to us, so it must not be re-encoded.
		DisableCompression:  true,
		MaxIdleConnsPerHost: 32,
		IdleConnTimeout:     90 * time.Second,
	}

	return &QoderGatewayHandlers{
		system:    system,
		auth:      auth,
		usageLogs: usageLogs,
		// No client timeout: the chat route is a long-lived SSE stream.
		client: &http.Client{Transport: transport},
		tokenClient: &http.Client{
			Transport: transport,
			Timeout:   qoderUpstreamTokenTimeout,
		},
		usageQueue: newQoderUsageQueue(),
		guard:      newQoderExchangeGuard(),
	}
}

// Close drains the queued usage records. It is wired to the fx shutdown hook so a
// graceful stop does not lose billing rows.
func (h *QoderGatewayHandlers) Close(ctx context.Context) {
	if h.usageQueue != nil {
		h.usageQueue.close(ctx)
	}
}

// Middleware claims every request whose Host belongs to a configured Qoder domain.
//
// It must be registered before the route groups: a claimed Host never reaches the
// OpenAI/Anthropic/Gemini routes or the SPA fallback, whatever path is requested.
func (h *QoderGatewayHandlers) Middleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		settings, upstream, err := h.currentSettings(c.Request.Context())
		if err != nil {
			// This middleware runs on every request of the whole gateway, so a
			// settings read failure must never abort unrelated traffic. A claimed
			// Host then falls through to the regular routes instead of being served
			// as Qoder, which is a visible misroute but not an outage.
			h.logSettingsFailure(c.Request.Context(), err)
			c.Next()

			return
		}

		if settings == nil || !settings.Enabled || !h.hostMatches(c.Request.Host) {
			c.Next()

			return
		}

		h.serve(c, settings, upstream)
		c.Abort()
	}
}

// logSettingsFailure rate-limits the settings read failure log so a database outage
// cannot flood the error stream with one line per request.
func (h *QoderGatewayHandlers) logSettingsFailure(ctx context.Context, err error) {
	h.failureMu.Lock()

	now := time.Now()
	shouldLog := now.Sub(h.lastFailureAt) >= qoderSettingsFailureLogInterval
	if shouldLog {
		h.lastFailureAt = now
		h.suppressedFailures = 0
	} else {
		h.suppressedFailures++
	}

	suppressed := h.suppressedFailures
	h.failureMu.Unlock()

	if !shouldLog {
		return
	}

	log.Error(ctx, "qoder gateway: failed to load settings; passing requests through",
		zap.Error(err), zap.Int("suppressed_since_last", suppressed))
}

// currentSettings returns the cached settings and parsed upstream, refreshing them at
// most once per qoderSettingsTTL so a UI change takes effect without a restart.
//
// The refresh goes through singleflight so a burst of concurrent requests that all
// miss the cache produces one database read instead of one per request.
func (h *QoderGatewayHandlers) currentSettings(ctx context.Context) (*biz.QoderGatewaySettings, *url.URL, error) {
	h.settingsMu.RLock()
	cached := h.settings
	cachedAt := h.settingsAt
	upstream := h.upstream
	h.settingsMu.RUnlock()

	if cached != nil && time.Since(cachedAt) < qoderSettingsTTL {
		return cached, upstream, nil
	}

	value, err, _ := h.settingsGroup.Do("settings", func() (any, error) {
		// Another caller may have refreshed while this one waited for the group.
		h.settingsMu.RLock()
		stillFresh := h.settings != nil && time.Since(h.settingsAt) < qoderSettingsTTL
		h.settingsMu.RUnlock()

		if stillFresh {
			return nil, nil
		}

		return h.refreshSettings(ctx)
	})
	if err != nil {
		return nil, nil, err
	}

	if value == nil {
		h.settingsMu.RLock()
		defer h.settingsMu.RUnlock()

		return h.settings, h.upstream, nil
	}

	refreshed, _ := value.(*biz.QoderGatewaySettings)

	return refreshed, h.currentUpstream(), nil
}

// currentUpstream returns the parsed upstream of the cached settings.
func (h *QoderGatewayHandlers) currentUpstream() *url.URL {
	h.settingsMu.RLock()
	defer h.settingsMu.RUnlock()

	return h.upstream
}

// refreshSettings loads the settings from the store and replaces the cached view.
//
// The read runs on a context detached from the caller and bounded by its own
// timeout, so one client disconnecting cannot fail the refresh shared by others.
func (h *QoderGatewayHandlers) refreshSettings(callerCtx context.Context) (*biz.QoderGatewaySettings, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(callerCtx), qoderSettingsLoadTimeout)
	defer cancel()

	settings, err := h.system.QoderGatewaySettings(ctx)
	if err != nil {
		return nil, err
	}

	if !settings.Enabled || len(settings.Domains) == 0 {
		h.settingsMu.Lock()
		h.settings = settings
		h.settingsAt = time.Now()
		h.upstream = nil
		h.exactHosts = nil
		h.bareHosts = nil
		h.settingsMu.Unlock()

		return settings, nil
	}

	parsed, err := url.Parse(settings.Upstream)
	if err != nil {
		return nil, fmt.Errorf("qoder gateway: invalid upstream %q: %w", settings.Upstream, err)
	}

	exact := make(map[string]struct{}, len(settings.Domains))
	bare := make(map[string]struct{}, len(settings.Domains))

	for _, domain := range settings.Domains {
		domain = strings.ToLower(strings.TrimSpace(domain))
		if domain == "" {
			continue
		}

		exact[domain] = struct{}{}

		// An entry with a port matches only that exact host:port; a bare host
		// matches any port of that host.
		if name, port := splitHostPort(domain); port == "" {
			bare[name] = struct{}{}
		}
	}

	h.settingsMu.Lock()
	h.settings = settings
	h.settingsAt = time.Now()
	h.upstream = parsed
	h.exactHosts = exact
	h.bareHosts = bare
	h.tokenSecret = settings.TokenSecret
	h.upstreamKey = settings.UpstreamKey
	h.settingsMu.Unlock()

	return settings, nil
}

// splitHostPort splits a request Host into its name and port.
//
// A bracketed IPv6 literal such as [::1]:8090 is handled explicitly; a bare IPv6
// literal without a port is returned as the name so it is not truncated at its own
// colons.
func splitHostPort(host string) (name, port string) {
	if strings.HasPrefix(host, "[") {
		if end := strings.LastIndex(host, "]"); end >= 0 {
			name = host[:end+1]
			if rest := host[end+1:]; strings.HasPrefix(rest, ":") {
				port = rest[1:]
			}

			return name, port
		}

		return host, ""
	}

	if idx := strings.LastIndex(host, ":"); idx > 0 && !strings.Contains(host[:idx], ":") {
		return host[:idx], host[idx+1:]
	}

	return host, ""
}

// hostMatches reports whether the request Host belongs to a configured domain.
//
// A configured entry without a port matches any port of that host; an entry with a
// port matches only that exact host:port.
func (h *QoderGatewayHandlers) hostMatches(requestHost string) bool {
	host := strings.ToLower(strings.TrimSpace(requestHost))
	if host == "" {
		return false
	}

	h.settingsMu.RLock()
	defer h.settingsMu.RUnlock()

	if _, ok := h.exactHosts[host]; ok {
		return true
	}

	name, port := splitHostPort(host)
	if port == "" {
		// A request without a port can only match a bare configured entry.
		_, ok := h.bareHosts[host]

		return ok
	}

	_, ok := h.bareHosts[name]

	return ok
}

// serve dispatches one Qoder request. No path falls through to the other routes.
func (h *QoderGatewayHandlers) serve(c *gin.Context, settings *biz.QoderGatewaySettings, upstream *url.URL) {
	path := c.Request.URL.Path

	if c.Request.Method == http.MethodPost && path == QoderExchangePath {
		h.exchange(c)

		return
	}

	// Only the endpoints the CLI actually needs are proxied. Without this check a
	// valid token would turn the gateway into an open relay to the whole upstream
	// API surface, billed to the official key.
	if !qoderPathAllowed(path, settings.AllowOptionalPaths) {
		h.refuse(c, http.StatusForbidden, "ENDPOINT_NOT_PROXIED",
			"this qoder endpoint is not proxied by the gateway")

		return
	}

	token := bearerToken(c.Request.Header.Get("Authorization"))

	if token != "" {
		claims, err := h.verifyToken(token)
		if err != nil {
			log.Warn(c.Request.Context(), "qoder gateway: token rejected", zap.Error(err))
			h.refuse(c, http.StatusUnauthorized, "TOKEN_INVALID", "invalid token")

			return
		}

		h.proxy(c, settings, upstream, qoderIdentity{
			APIKeyID:  claims.GatewayAPIKeyID,
			ProjectID: claims.GatewayProject,
			Label:     claims.KeyID,
		})

		return
	}

	if _, ok := qoderSessionPaths[path]; ok {
		h.refuse(c, http.StatusUnauthorized, "TOKEN_INVALID", "missing authorization token")

		return
	}

	// An allowed path without a token is an optional endpoint: the CLI probes those
	// before it has a session, so they are proxied anonymously.
	h.proxy(c, settings, upstream, qoderIdentity{})
}

// qoderPathAllowed reports whether the gateway forwards this path at all.
//
// Session paths always are; optional paths only when the operator enabled them.
func qoderPathAllowed(path string, allowOptional bool) bool {
	if _, ok := qoderSessionPaths[path]; ok {
		return true
	}

	if !allowOptional {
		return false
	}

	_, ok := qoderOptionalPaths[path]

	return ok
}

// exchange authenticates the issued key and returns a gateway-minted sat- token.
//
// The issued key is "sa-" followed by an axonhub API key: the CLI requires the "sa-"
// prefix and validates the key locally before any network call, and stripping the
// prefix lets the gateway reuse the existing key management (project, quota,
// revocation) and attribute usage per key.
func (h *QoderGatewayHandlers) exchange(c *gin.Context) {
	ctx := c.Request.Context()

	issued := bearerToken(c.Request.Header.Get("Authorization"))
	if issued == "" {
		h.refuse(c, http.StatusUnauthorized, "TOKEN_INVALID", "missing authorization token")

		return
	}

	clientIP := c.ClientIP()
	if !h.guard.allowIP(clientIP) {
		log.Warn(ctx, "qoder gateway: exchange rate limited", zap.String("client_ip", clientIP))
		h.refuse(c, http.StatusTooManyRequests, "RATE_LIMITED", "too many failed token exchanges")

		return
	}

	// A key that just failed is refused without a database lookup: retry storms on
	// one bad key used to reach the cache and the store on every attempt.
	keyHash := hashKey(issued)
	if h.guard.isRejected(keyHash) {
		h.guard.recordIPFailure(clientIP)
		log.Warn(ctx, "qoder gateway: issued key rejected (recently failed)",
			zap.String("client_ip", clientIP))
		h.refuse(c, http.StatusUnauthorized, "TOKEN_INVALID", "invalid token")

		return
	}

	identity, err := h.resolveIdentity(ctx, issued)
	if err != nil {
		// Only a definitive rejection is remembered. A transient store failure must
		// not lock a valid key out for the whole TTL.
		definitive := !strings.HasPrefix(issued, qoderIssuedKeyPrefix) ||
			errors.Is(err, biz.ErrInvalidAPIKey)

		if definitive {
			h.guard.reject(keyHash)
			h.guard.recordIPFailure(clientIP)
		}

		log.Warn(ctx, "qoder gateway: issued key rejected",
			zap.String("client_ip", clientIP),
			zap.Bool("cached", definitive), zap.Error(err))
		h.refuse(c, http.StatusUnauthorized, "TOKEN_INVALID", "invalid token")

		return
	}

	token, expiresAt, err := h.mintToken(identity)
	if err != nil {
		log.Error(ctx, "qoder gateway: failed to mint token", zap.Error(err))
		h.writeError(c, http.StatusInternalServerError, "TOKEN_ERROR", "failed to issue token")

		return
	}

	c.JSON(http.StatusOK, gin.H{
		"access_token": token,
		"token_type":   "Bearer",
		"expires_in":   int64(time.Until(expiresAt).Seconds()),
		"expires_at":   expiresAt.UTC().Format(time.RFC3339),
	})
}

// resolveIdentity maps an issued key to the axonhub API key that owns it.
func (h *QoderGatewayHandlers) resolveIdentity(ctx context.Context, issued string) (qoderIdentity, error) {
	if !strings.HasPrefix(issued, qoderIssuedKeyPrefix) {
		return qoderIdentity{}, fmt.Errorf("issued key must use the %q prefix", qoderIssuedKeyPrefix)
	}

	raw := strings.TrimPrefix(issued, qoderIssuedKeyPrefix)
	if raw == "" {
		return qoderIdentity{}, fmt.Errorf("issued key has no axonhub api key")
	}

	if h.auth == nil {
		return qoderIdentity{}, fmt.Errorf("api key authentication is not wired")
	}

	apiKey, err := h.auth.AuthenticateAPIKey(ctx, raw)
	if err != nil {
		return qoderIdentity{}, fmt.Errorf("invalid axonhub api key: %w", err)
	}

	return qoderIdentity{APIKeyID: apiKey.ID, ProjectID: apiKey.ProjectID, Label: apiKey.Name}, nil
}

// upstreamAccessToken returns the gateway's own Qoder access token, exchanging the
// official service account key when the cached one is about to expire.
//
// Concurrent callers share one exchange through singleflight, so a token refresh
// never serializes unrelated requests behind its network round trip.
func (h *QoderGatewayHandlers) upstreamAccessToken(ctx context.Context, settings *biz.QoderGatewaySettings, upstream *url.URL) (string, error) {
	if settings.UpstreamKey == "" {
		return "", fmt.Errorf("upstream_key is not configured")
	}

	cacheKey := settings.UpstreamKey + "|" + upstream.String()

	if token, ok := h.cachedUpstreamToken(cacheKey); ok {
		return token, nil
	}

	value, err, _ := h.tokenGroup.Do(cacheKey, func() (any, error) {
		// Another caller may have refreshed while this one was waiting for the group.
		if token, ok := h.cachedUpstreamToken(cacheKey); ok {
			return token, nil
		}

		token, expiresAt, err := h.exchangeUpstreamToken(settings.UpstreamKey, upstream)
		if err != nil {
			return "", err
		}

		h.tokenMu.Lock()
		h.tokenCache = token
		h.tokenKey = cacheKey
		h.tokenExp = expiresAt
		h.tokenMu.Unlock()

		return token, nil
	})
	if err != nil {
		return "", err
	}

	token, _ := value.(string)

	return token, nil
}

// cachedUpstreamToken returns the cached token when it belongs to the given
// configuration and is not about to expire.
func (h *QoderGatewayHandlers) cachedUpstreamToken(cacheKey string) (string, bool) {
	h.tokenMu.Lock()
	defer h.tokenMu.Unlock()

	if h.tokenCache == "" || h.tokenKey != cacheKey {
		return "", false
	}

	if !time.Now().Add(qoderUpstreamTokenMargin).Before(h.tokenExp) {
		return "", false
	}

	return h.tokenCache, true
}

// exchangeUpstreamToken performs the credential exchange with the official key.
//
// It runs on a context detached from the caller so one client disconnecting cannot
// fail every other request waiting on the same refresh, and it uses a client with
// its own timeout because the streaming client intentionally has none.
func (h *QoderGatewayHandlers) exchangeUpstreamToken(upstreamKey string, upstream *url.URL) (string, time.Time, error) {
	payload, err := json.Marshal(map[string]any{
		"grant_type":  "client_credentials",
		"audience":    "qoder",
		"scope":       "models.read chat.completions",
		"ttl_seconds": int(qoderTokenTTL.Seconds()),
	})
	if err != nil {
		return "", time.Time{}, err
	}

	target := *upstream
	target.Path = joinPath(upstream.Path, QoderExchangePath)

	ctx, cancel := context.WithTimeout(context.Background(), qoderUpstreamTokenTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(payload))
	if err != nil {
		return "", time.Time{}, err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+upstreamKey)
	req.Host = upstream.Host

	resp, err := h.tokenClient.Do(req)
	if err != nil {
		return "", time.Time{}, err
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, err
	}

	if resp.StatusCode != http.StatusOK {
		return "", time.Time{}, fmt.Errorf("upstream token exchange failed with status %d", resp.StatusCode)
	}

	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}

	if err := json.Unmarshal(raw, &body); err != nil {
		return "", time.Time{}, err
	}

	if body.AccessToken == "" {
		return "", time.Time{}, fmt.Errorf("upstream token exchange returned no access token")
	}

	ttl := time.Duration(body.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = qoderTokenTTL
	}

	return body.AccessToken, time.Now().Add(ttl), nil
}

// mintToken issues a gateway-signed sat- token for the caller.
func (h *QoderGatewayHandlers) mintToken(identity qoderIdentity) (string, time.Time, error) {
	secret := h.currentTokenSecret()
	if secret == "" {
		return "", time.Time{}, fmt.Errorf("token_secret is not configured")
	}

	now := time.Now()
	expiresAt := now.Add(qoderTokenTTL)

	claims := qoderTokenClaims{
		Iss:             "qoder",
		Aud:             "qoder",
		Sub:             "service_account:" + identity.Label,
		OrganizationID:  "gateway",
		PrincipalType:   "service_account",
		PrincipalID:     identity.Label,
		KeyID:           identity.Label,
		JTI:             strconv.FormatInt(now.UnixNano(), 10),
		Scope:           "chat.completions models.read",
		IssuedAt:        now.Unix(),
		NotBefore:       now.Unix(),
		ExpiresAt:       expiresAt.Unix(),
		GatewayAPIKeyID: identity.APIKeyID,
		GatewayProject:  identity.ProjectID,
	}

	header, err := json.Marshal(map[string]string{"alg": "HS256", "typ": "JWT"})
	if err != nil {
		return "", time.Time{}, err
	}

	payload, err := json.Marshal(claims)
	if err != nil {
		return "", time.Time{}, err
	}

	signingInput := base64.RawURLEncoding.EncodeToString(header) + "." +
		base64.RawURLEncoding.EncodeToString(payload)

	return qoderTokenPrefix + signingInput + "." + signToken(secret, signingInput), expiresAt, nil
}

// verifyToken checks a gateway-minted token and returns its claims.
func (h *QoderGatewayHandlers) verifyToken(token string) (*qoderTokenClaims, error) {
	secret := h.currentTokenSecret()
	if secret == "" {
		return nil, fmt.Errorf("token_secret is not configured")
	}

	if !strings.HasPrefix(token, qoderTokenPrefix) {
		return nil, fmt.Errorf("token must use the %q prefix", qoderTokenPrefix)
	}

	parts := strings.Split(strings.TrimPrefix(token, qoderTokenPrefix), ".")
	if len(parts) != 3 || parts[1] == "" {
		return nil, fmt.Errorf("token is not a compact JWT")
	}

	if !hmac.Equal([]byte(signToken(secret, parts[0]+"."+parts[1])), []byte(parts[2])) {
		return nil, fmt.Errorf("token signature is invalid")
	}

	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, fmt.Errorf("token payload is not base64url: %w", err)
	}

	var claims qoderTokenClaims
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("token payload is not a JSON object: %w", err)
	}

	if claims.Iss != "qoder" || claims.PrincipalType != "service_account" {
		return nil, fmt.Errorf("token claims are invalid")
	}

	if claims.ExpiresAt <= time.Now().Unix()-60 {
		return nil, fmt.Errorf("token has expired")
	}

	return &claims, nil
}

// currentTokenSecret returns the signing secret from the cached settings.
func (h *QoderGatewayHandlers) currentTokenSecret() string {
	h.settingsMu.RLock()
	defer h.settingsMu.RUnlock()

	return h.tokenSecret
}

// signToken computes the token signature.
func signToken(secret, input string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(input))

	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// proxy forwards the request upstream with the gateway's own credential and streams
// the response back.
func (h *QoderGatewayHandlers) proxy(c *gin.Context, settings *biz.QoderGatewaySettings, upstream *url.URL, identity qoderIdentity) {
	ctx := c.Request.Context()

	// A declared length over the limit is refused before any upstream work: no
	// token exchange, no body read.
	if c.Request.ContentLength > qoderGatewayMaxBodyBytes {
		log.Warn(ctx, "qoder gateway: request body exceeds the limit",
			zap.Int64("content_length", c.Request.ContentLength),
			zap.Int64("limit", qoderGatewayMaxBodyBytes))
		h.refuse(c, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "request body is too large")

		return
	}

	upstreamToken, err := h.upstreamAccessToken(ctx, settings, upstream)
	if err != nil {
		log.Error(ctx, "qoder gateway: upstream credential unavailable", zap.Error(err))
		h.writeError(c, http.StatusBadGateway, "UPSTREAM_ERROR", "upstream credential unavailable")

		return
	}

	// The body is never parsed here, so it is streamed straight through instead of
	// being buffered: a chat turn can carry hundreds of kilobytes.
	body := http.MaxBytesReader(c.Writer, c.Request.Body, qoderGatewayMaxBodyBytes)

	isChat := c.Request.URL.Path == QoderChatPath

	target := *upstream
	target.Path = joinPath(upstream.Path, c.Request.URL.Path)
	target.RawQuery = c.Request.URL.RawQuery

	req, err := http.NewRequestWithContext(ctx, c.Request.Method, target.String(), body)
	if err != nil {
		log.Error(ctx, "qoder gateway: failed to build upstream request", zap.Error(err))
		h.writeError(c, http.StatusBadGateway, "UPSTREAM_ERROR", "failed to build upstream request")

		return
	}

	// NewRequestWithContext cannot infer the length of an arbitrary reader, so the
	// declared length is carried over explicitly; -1 keeps chunked encoding.
	req.ContentLength = c.Request.ContentLength

	for key, values := range c.Request.Header {
		if _, hop := hopByHopHeaders[http.CanonicalHeaderKey(key)]; hop {
			continue
		}

		for _, value := range values {
			req.Header.Add(key, value)
		}
	}

	req.Header.Set("Authorization", "Bearer "+upstreamToken)

	// The usage block must stay parseable, so the chat stream is requested uncompressed.
	if isChat {
		req.Header.Set("Accept-Encoding", "identity")
	}

	// The upstream routes by Host and answers 404 for any other value.
	req.Host = upstream.Host

	started := time.Now()

	resp, err := h.client.Do(req)
	if err != nil {
		// A chunked upload that exceeded the limit fails while the transport is
		// reading the body; the response has not been written yet, so the correct
		// status can still be returned.
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			log.Warn(ctx, "qoder gateway: request body exceeded the limit while streaming",
				zap.Int64("limit", qoderGatewayMaxBodyBytes))
			h.refuse(c, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "request body is too large")

			return
		}

		log.Error(ctx, "qoder gateway: upstream request failed",
			zap.String("path", c.Request.URL.Path), zap.Error(err))
		h.writeError(c, http.StatusBadGateway, "UPSTREAM_ERROR", "upstream request failed")

		return
	}

	defer func() { _ = resp.Body.Close() }()

	header := c.Writer.Header()

	for key, values := range resp.Header {
		if _, hop := hopByHopHeaders[http.CanonicalHeaderKey(key)]; hop {
			continue
		}

		for _, value := range values {
			header.Add(key, value)
		}
	}

	c.Writer.WriteHeader(resp.StatusCode)

	var scanner *qoderUsageScanner
	if isChat && resp.StatusCode == http.StatusOK {
		scanner = newQoderUsageScanner()
	}

	// Recording runs on every exit path: when the client hangs up mid-stream the
	// upstream has already billed the tokens, so the usage must still be persisted.
	defer func() {
		if scanner == nil {
			return
		}

		result, ok := scanner.Result()
		if !ok {
			return
		}

		h.recordUsage(c, identity, result, time.Since(started))
	}()

	flusher, canFlush := c.Writer.(http.Flusher)
	buffer := make([]byte, qoderGatewayBufferSize)

	for {
		n, readErr := resp.Body.Read(buffer)
		if n > 0 {
			chunk := buffer[:n]

			if scanner != nil {
				scanner.Write(chunk)
			}

			if _, writeErr := c.Writer.Write(chunk); writeErr != nil {
				log.Warn(ctx, "qoder gateway: failed to write response", zap.Error(writeErr))

				return
			}

			// SSE must reach the client as it arrives.
			if canFlush {
				flusher.Flush()
			}
		}

		if readErr != nil {
			// The client may hang up mid-stream (for example when qodercn decides to
			// compact and abandons the in-flight turn). That is a normal control
			// flow, not a gateway failure, so it must not raise a warning.
			if readErr != io.EOF && !errors.Is(readErr, context.Canceled) && ctx.Err() == nil {
				log.Warn(ctx, "qoder gateway: upstream stream ended early", zap.Error(readErr))
			}

			break
		}
	}
}

// recordUsage queues one chat turn for persistence.
//
// The write is detached from the request so a slow database cannot hold the client
// connection open after the stream has already been delivered, and it goes through
// a bounded queue so a burst of turns cannot spawn an unbounded number of
// goroutines waiting on connection pool slots.
func (h *QoderGatewayHandlers) recordUsage(c *gin.Context, identity qoderIdentity, result qoderUsageResult, elapsed time.Duration) {
	if h.usageLogs == nil || identity.APIKeyID <= 0 || h.usageQueue == nil {
		return
	}

	record := biz.QoderGatewayUsage{
		APIKeyID:         identity.APIKeyID,
		ProjectID:        identity.ProjectID,
		Model:            result.Model,
		PromptTokens:     result.Usage.PromptTokens,
		CompletionTokens: result.Usage.CompletionTokens,
		TotalTokens:      result.Usage.TotalTokens,
		CachedTokens:     result.CachedTokens,
		ReasoningTokens:  result.ReasoningTokens,
		Credits:          result.Usage.Credits,
		ClientIP:         c.ClientIP(),
		DurationMs:       result.TotalDurationMs,
		FirstTokenMs:     result.FirstTokenMs,
	}

	if record.DurationMs <= 0 {
		record.DurationMs = elapsed.Milliseconds()
	}

	h.usageQueue.start(h.writeUsage)
	h.usageQueue.enqueue(qoderUsageTask{
		ctx:    context.WithoutCancel(c.Request.Context()),
		record: record,
	})
}

// writeUsage persists one queued record.
func (h *QoderGatewayHandlers) writeUsage(ctx context.Context, record biz.QoderGatewayUsage) error {
	_, err := h.usageLogs.RecordQoderGatewayUsage(ctx, record)

	return err
}

// qoderUsageResult is what the scanner extracted from one chat stream.
type qoderUsageResult struct {
	Usage           QoderUsage
	Model           string
	CachedTokens    int64
	ReasoningTokens int64
	FirstTokenMs    int64
	TotalDurationMs int64
}

// qoderUsageScanner extracts the usage block from a Qoder SSE stream while it is
// being forwarded, so the response is never buffered as a whole.
type qoderUsageScanner struct {
	buf     []byte
	usage   QoderUsage
	model   string
	found   bool
	firstMs int64
	totalMs int64
}

func newQoderUsageScanner() *qoderUsageScanner {
	return &qoderUsageScanner{}
}

// Write feeds streamed bytes into the scanner.
func (s *qoderUsageScanner) Write(chunk []byte) {
	s.buf = append(s.buf, chunk...)

	for {
		idx := bytes.IndexByte(s.buf, '\n')
		if idx < 0 {
			if len(s.buf) > qoderMaxScanLineBytes {
				s.buf = s.buf[len(s.buf)-qoderMaxScanLineBytes/2:]
			}

			return
		}

		line := strings.TrimSpace(string(s.buf[:idx]))
		s.buf = s.buf[idx+1:]

		s.inspect(line)
	}
}

func (s *qoderUsageScanner) inspect(line string) {
	if !strings.HasPrefix(line, "data:") {
		return
	}

	payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
	if payload == "" || payload == "[DONE]" {
		return
	}

	var envelope struct {
		Body               string `json:"body"`
		FirstTokenDuration int64  `json:"firstTokenDuration"`
		TotalDuration      int64  `json:"totalDuration"`
	}

	if err := json.Unmarshal([]byte(payload), &envelope); err != nil {
		return
	}

	// The trailing `event:finish` line carries the durations.
	if envelope.Body == "" {
		if envelope.FirstTokenDuration > 0 {
			s.firstMs = envelope.FirstTokenDuration
		}

		if envelope.TotalDuration > 0 {
			s.totalMs = envelope.TotalDuration
		}

		return
	}

	if envelope.Body == "[DONE]" {
		return
	}

	var inner struct {
		Model string      `json:"model"`
		Usage *QoderUsage `json:"usage"`
	}

	if err := json.Unmarshal([]byte(envelope.Body), &inner); err != nil {
		return
	}

	if inner.Model != "" {
		s.model = inner.Model
	}

	if inner.Usage != nil {
		s.usage = *inner.Usage
		s.found = true
	}
}

// Result returns what the scanner extracted.
func (s *qoderUsageScanner) Result() (qoderUsageResult, bool) {
	if !s.found {
		return qoderUsageResult{}, false
	}

	result := qoderUsageResult{
		Usage:           s.usage,
		Model:           s.model,
		FirstTokenMs:    s.firstMs,
		TotalDurationMs: s.totalMs,
	}

	if s.usage.PromptTokensDetails != nil {
		result.CachedTokens = s.usage.PromptTokensDetails.CachedTokens
	}

	if s.usage.CompletionTokensDetails != nil {
		result.ReasoningTokens = s.usage.CompletionTokensDetails.ReasoningTokens
	}

	return result, true
}

// writeError answers with the JSON error shape the Qoder gateway uses.
func (h *QoderGatewayHandlers) writeError(c *gin.Context, status int, code, message string) {
	c.AbortWithStatusJSON(status, gin.H{
		"code":      code,
		"message":   message,
		"timestamp": time.Now().UnixMilli(),
	})
}

// refuse answers a request the gateway declines on purpose.
//
// These are the intended protocol answers to a client that sent something the
// gateway refuses — a bad key, an invalid token, an unproxied path, an oversized
// body. They are marked as expected so the access log keeps them out of the error
// stream; without it a key enumeration attempt would fill the error log with one
// line per attempt. The handler still logs the detail at WARN.
func (h *QoderGatewayHandlers) refuse(c *gin.Context, status int, code, message string) {
	c.Set(contexts.GinKeyExpectedClientError, true)
	h.writeError(c, status, code, message)
}

// bearerToken extracts the token from an Authorization header.
func bearerToken(header string) string {
	const prefix = "bearer "

	if len(header) <= len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}

	return strings.TrimSpace(header[len(prefix):])
}

// joinPath joins the upstream base path with the request path.
func joinPath(base, path string) string {
	base = strings.TrimSuffix(base, "/")
	if path == "" {
		return base
	}

	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	return base + path
}
