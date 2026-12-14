package biz

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"

	"github.com/looplj/axonhub/internal/authz"
	"github.com/looplj/axonhub/internal/ent"
)

// SystemKeyQoderGatewaySettings is the key used to store the Qoder gateway settings.
// The value is JSON-encoded QoderGatewaySettings.
const SystemKeyQoderGatewaySettings = "qoder_gateway_settings"

// DefaultQoderGatewayUpstream is the official Qoder gateway origin.
const DefaultQoderGatewayUpstream = "https://gateway.qoder.com.cn"

// QoderGatewaySettings configures the inbound Qoder-protocol endpoint.
//
// The QoderCN CLI cannot be pointed at a path prefix and always calls root-level
// paths, so the endpoint is selected by request Host instead: every request whose
// Host matches Domains is handled as Qoder ingress and never falls through to the
// other gateway routes.
//
// UpstreamKey and TokenSecret are write-only from the admin API: they are stored
// here but never returned to the UI.
type QoderGatewaySettings struct {
	// Enabled turns the endpoint on. When false no Host is claimed.
	Enabled bool `json:"enabled"`

	// Domains are the Host values (port optional) claimed by the Qoder endpoint.
	Domains []string `json:"domains"`

	// Upstream is the official Qoder gateway origin, e.g. https://gateway.qoder.com.cn.
	Upstream string `json:"upstream"`

	// UpstreamKey is the official Qoder service account key used for every session.
	// It never reaches the client.
	UpstreamKey string `json:"upstream_key"`

	// TokenSecret signs the gateway-minted sat- tokens. It must stay stable, otherwise
	// in-flight sessions are rejected after a restart or on another instance.
	TokenSecret string `json:"token_secret"`

	// AllowOptionalPaths passes the non-essential endpoints (endpoint discovery, i18n
	// texts, telemetry, usage reporting) through instead of refusing them.
	AllowOptionalPaths bool `json:"allow_optional_paths"`
}

// Normalize trims, lowercases and de-duplicates the configured domains and fills in
// the default upstream. It never fails; Validate reports the problems.
func (s QoderGatewaySettings) Normalize() QoderGatewaySettings {
	out := s

	seen := make(map[string]struct{}, len(s.Domains))
	domains := make([]string, 0, len(s.Domains))

	for _, domain := range s.Domains {
		domain = strings.ToLower(strings.TrimSpace(domain))
		domain = strings.TrimSuffix(domain, ".")
		if domain == "" {
			continue
		}

		if _, ok := seen[domain]; ok {
			continue
		}

		seen[domain] = struct{}{}
		domains = append(domains, domain)
	}

	out.Domains = domains
	out.Upstream = strings.TrimSpace(s.Upstream)

	if out.Upstream == "" {
		out.Upstream = DefaultQoderGatewayUpstream
	}

	return out
}

// Validate reports whether the settings can be served.
func (s QoderGatewaySettings) Validate() error {
	if !s.Enabled {
		return nil
	}

	if len(s.Domains) == 0 {
		return fmt.Errorf("at least one domain is required when the qoder gateway is enabled")
	}

	for _, domain := range s.Domains {
		if err := validateQoderGatewayDomain(domain); err != nil {
			return err
		}
	}

	parsed, err := url.Parse(s.Upstream)
	if err != nil {
		return fmt.Errorf("upstream %q is not a valid URL: %w", s.Upstream, err)
	}

	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("upstream %q must use http or https", s.Upstream)
	}

	if parsed.Host == "" {
		return fmt.Errorf("upstream %q must contain a host", s.Upstream)
	}

	if s.UpstreamKey == "" {
		return fmt.Errorf("upstream_key is required when the qoder gateway is enabled")
	}

	if !strings.HasPrefix(s.UpstreamKey, "sa-") {
		return fmt.Errorf("upstream_key must be a Qoder service account key starting with \"sa-\"")
	}

	if s.TokenSecret == "" {
		return fmt.Errorf("token_secret is required when the qoder gateway is enabled")
	}

	return nil
}

// validateQoderGatewayDomain rejects anything that is not a bare host[:port].
func validateQoderGatewayDomain(domain string) error {
	if strings.ContainsAny(domain, " \t/\\?#@") || strings.Contains(domain, "://") {
		return fmt.Errorf("domain %q must be a bare host, optionally with a port", domain)
	}

	parsed, err := url.Parse("http://" + domain)
	if err != nil {
		return fmt.Errorf("domain %q is not a valid host: %w", domain, err)
	}

	if parsed.Host != domain || parsed.Hostname() == "" {
		return fmt.Errorf("domain %q must be a bare host, optionally with a port", domain)
	}

	return nil
}

// QoderGatewaySettings retrieves the Qoder gateway settings.
//
// It reads with a system bypass because the inbound endpoint resolves the Host of
// requests that carry no axonhub principal.
func (s *SystemService) QoderGatewaySettings(ctx context.Context) (*QoderGatewaySettings, error) {
	value, err := authz.RunWithSystemBypass(ctx, "qoder-gateway-settings", func(bypassCtx context.Context) (string, error) {
		return s.getSystemValue(bypassCtx, SystemKeyQoderGatewaySettings)
	})
	if err != nil {
		if ent.IsNotFound(err) {
			return &QoderGatewaySettings{Upstream: DefaultQoderGatewayUpstream}, nil
		}

		return nil, fmt.Errorf("failed to get qoder gateway settings: %w", err)
	}

	var settings QoderGatewaySettings
	if err := json.Unmarshal([]byte(value), &settings); err != nil {
		return nil, fmt.Errorf("failed to unmarshal qoder gateway settings: %w", err)
	}

	normalized := settings.Normalize()

	return &normalized, nil
}

// SetQoderGatewaySettings validates and stores the Qoder gateway settings.
//
// An empty TokenSecret is replaced by a freshly generated one so a first save always
// produces a usable configuration; an empty UpstreamKey keeps the stored value, which
// lets the UI save the other fields without re-entering the official key.
func (s *SystemService) SetQoderGatewaySettings(ctx context.Context, settings QoderGatewaySettings) (*QoderGatewaySettings, error) {
	settings = settings.Normalize()

	if settings.UpstreamKey == "" {
		stored, err := s.QoderGatewaySettings(ctx)
		if err != nil {
			return nil, err
		}

		settings.UpstreamKey = stored.UpstreamKey
	}

	if settings.TokenSecret == "" {
		secret, err := generateQoderTokenSecret()
		if err != nil {
			return nil, err
		}

		settings.TokenSecret = secret
	}

	if err := settings.Validate(); err != nil {
		return nil, err
	}

	jsonBytes, err := json.Marshal(settings) //nolint:gosec // G117: the official key is stored internally and never returned to the API
	if err != nil {
		return nil, fmt.Errorf("failed to marshal qoder gateway settings: %w", err)
	}

	if err := s.setSystemValue(ctx, SystemKeyQoderGatewaySettings, string(jsonBytes)); err != nil {
		return nil, err
	}

	return &settings, nil
}

// generateQoderTokenSecret returns a 256-bit random secret encoded as hex.
func generateQoderTokenSecret() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("failed to generate qoder token secret: %w", err)
	}

	return hex.EncodeToString(buf), nil
}
