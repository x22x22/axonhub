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

	settingsMu  sync.RWMutex
	settings    *biz.QoderGatewaySettings
	settingsAt  time.Time
	upstream    *url.URL
	exactHosts  map[string]struct{}
	bareHosts   map[string]struct{}
	tokenSecret string
	upstreamKey string

	tokenMu    sync.Mutex
	tokenCache string
	tokenExp   time.Time
	tokenKey   string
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
			log.Error(c.Request.Context(), "qoder gateway: failed to load settings", zap.Error(err))
			c.AbortWithStatus(http.StatusNotFound)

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

// currentSettings returns the cached settings and parsed upstream, refreshing them at
// most once per qoderSettingsTTL so a UI change takes effect without a restart.
func (h *QoderGatewayHandlers) currentSettings(ctx context.Context) (*biz.QoderGatewaySettings, *url.URL, error) {
	h.settingsMu.RLock()
	cached := h.settings
	cachedAt := h.settingsAt
	upstream := h.upstream
	h.settingsMu.RUnlock()

	if cached != nil && time.Since(cachedAt) < qoderSettingsTTL {
		return cached, upstream, nil
	}

	settings, err := h.system.QoderGatewaySettings(ctx)
	if err != nil {
		return nil, nil, err
	}

	if !settings.Enabled || len(settings.Domains) == 0 {
		h.settingsMu.Lock()
		h.settings = settings
		h.settingsAt = time.Now()
		h.upstream = nil
		h.exactHosts = nil
		h.bareHosts = nil
		h.settingsMu.Unlock()

		return settings, nil, nil
	}

	parsed, err := url.Parse(settings.Upstream)
	if err != nil {
		return nil, nil, fmt.Errorf("qoder gateway: invalid upstream %q: %w", settings.Upstream, err)
	}

	exact := make(map[string]struct{}, len(settings.Domains))
	bare := make(map[string]struct{}, len(settings.Domains))

	for _, domain := range settings.Domains {
		domain = strings.ToLower(strings.TrimSpace(domain))
		if domain == "" {
			continue
		}

		exact[domain] = struct{}{}

		if idx := strings.LastIndex(domain, ":"); idx > 0 {
			continue
		}

		bare[domain] = struct{}{}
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

	return settings, parsed, nil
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

	name := host
	if idx := strings.LastIndex(host, ":"); idx > 0 {
		name = host[:idx]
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

	token := bearerToken(c.Request.Header.Get("Authorization"))

	if token != "" {
		claims, err := h.verifyToken(token)
		if err != nil {
			log.Warn(c.Request.Context(), "qoder gateway: token rejected", zap.Error(err))
			h.writeError(c, http.StatusUnauthorized, "TOKEN_INVALID", "invalid token")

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
		h.writeError(c, http.StatusUnauthorized, "TOKEN_INVALID", "missing authorization token")

		return
	}

	if _, ok := qoderOptionalPaths[path]; ok && settings.AllowOptionalPaths {
		h.proxy(c, settings, upstream, qoderIdentity{})

		return
	}

	// Refusing an optional endpoint is the configured behaviour, not a gateway
	// failure, so the access log must not raise it as an error.
	c.Set(contexts.GinKeyExpectedClientError, true)

	h.writeError(c, http.StatusForbidden, "ENDPOINT_NOT_PROXIED",
		"this qoder endpoint is not proxied by the gateway")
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
		h.writeError(c, http.StatusUnauthorized, "TOKEN_INVALID", "missing authorization token")

		return
	}

	identity, err := h.resolveIdentity(ctx, issued)
	if err != nil {
		log.Warn(ctx, "qoder gateway: issued key rejected", zap.Error(err))
		h.writeError(c, http.StatusUnauthorized, "TOKEN_INVALID", "invalid token")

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
func (h *QoderGatewayHandlers) upstreamAccessToken(ctx context.Context, settings *biz.QoderGatewaySettings, upstream *url.URL) (string, error) {
	h.tokenMu.Lock()
	defer h.tokenMu.Unlock()

	if h.tokenCache != "" && h.tokenKey == settings.UpstreamKey &&
		time.Now().Add(qoderUpstreamTokenMargin).Before(h.tokenExp) {
		return h.tokenCache, nil
	}

	if settings.UpstreamKey == "" {
		return "", fmt.Errorf("upstream_key is not configured")
	}

	payload, err := json.Marshal(map[string]any{
		"grant_type":  "client_credentials",
		"audience":    "qoder",
		"scope":       "models.read chat.completions",
		"ttl_seconds": int(qoderTokenTTL.Seconds()),
	})
	if err != nil {
		return "", err
	}

	target := *upstream
	target.Path = joinPath(upstream.Path, QoderExchangePath)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.String(), bytes.NewReader(payload))
	if err != nil {
		return "", err
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+settings.UpstreamKey)
	req.Host = upstream.Host

	resp, err := h.client.Do(req)
	if err != nil {
		return "", err
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", err
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("upstream token exchange failed with status %d", resp.StatusCode)
	}

	var body struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int64  `json:"expires_in"`
	}

	if err := json.Unmarshal(raw, &body); err != nil {
		return "", err
	}

	if body.AccessToken == "" {
		return "", fmt.Errorf("upstream token exchange returned no access token")
	}

	ttl := time.Duration(body.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = qoderTokenTTL
	}

	h.tokenCache = body.AccessToken
	h.tokenKey = settings.UpstreamKey
	h.tokenExp = time.Now().Add(ttl)

	return h.tokenCache, nil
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

	upstreamToken, err := h.upstreamAccessToken(ctx, settings, upstream)
	if err != nil {
		log.Error(ctx, "qoder gateway: upstream credential unavailable", zap.Error(err))
		h.writeError(c, http.StatusBadGateway, "UPSTREAM_ERROR", "upstream credential unavailable")

		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, qoderGatewayMaxBodyBytes))
	if err != nil {
		log.Warn(ctx, "qoder gateway: failed to read request body", zap.Error(err))
		h.writeError(c, http.StatusRequestEntityTooLarge, "PAYLOAD_TOO_LARGE", "request body is too large")

		return
	}

	isChat := c.Request.URL.Path == QoderChatPath

	target := *upstream
	target.Path = joinPath(upstream.Path, c.Request.URL.Path)
	target.RawQuery = c.Request.URL.RawQuery

	req, err := http.NewRequestWithContext(ctx, c.Request.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		log.Error(ctx, "qoder gateway: failed to build upstream request", zap.Error(err))
		h.writeError(c, http.StatusBadGateway, "UPSTREAM_ERROR", "failed to build upstream request")

		return
	}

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

	if scanner == nil {
		return
	}

	result, ok := scanner.Result()
	if !ok {
		return
	}

	h.recordUsage(c, identity, result, time.Since(started))
}

// recordUsage persists the usage of one chat turn.
//
// It runs detached from the request so a slow database write cannot hold the client
// connection open after the stream has already been delivered.
func (h *QoderGatewayHandlers) recordUsage(c *gin.Context, identity qoderIdentity, result qoderUsageResult, elapsed time.Duration) {
	if h.usageLogs == nil || identity.APIKeyID <= 0 {
		return
	}

	ctx := context.WithoutCancel(c.Request.Context())
	clientIP := c.ClientIP()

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
		ClientIP:         clientIP,
		DurationMs:       result.TotalDurationMs,
		FirstTokenMs:     result.FirstTokenMs,
	}

	if record.DurationMs <= 0 {
		record.DurationMs = elapsed.Milliseconds()
	}

	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Error(ctx, "qoder gateway: panic while recording usage", zap.Any("panic", r))
			}
		}()

		if _, err := h.usageLogs.RecordQoderGatewayUsage(ctx, record); err != nil {
			log.Error(ctx, "qoder gateway: failed to record usage",
				zap.Int("api_key_id", record.APIKeyID), zap.Error(err))
		}
	}()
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
