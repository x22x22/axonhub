package api

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// newTestQoderHandlers builds a handler with the settings fields populated directly,
// so the pure routing/token logic can be tested without a database.
func newTestQoderHandlers(t *testing.T, domains []string, secret string) *QoderGatewayHandlers {
	t.Helper()

	h := NewQoderGatewayHandlers(nil, nil, nil)

	exact := make(map[string]struct{}, len(domains))
	bare := make(map[string]struct{}, len(domains))

	for _, domain := range domains {
		exact[domain] = struct{}{}

		if name, port := splitHostPort(domain); port == "" {
			bare[name] = struct{}{}
		}
	}

	h.exactHosts = exact
	h.bareHosts = bare
	h.tokenSecret = secret

	return h
}

func TestQoderGatewayHandlers_HostMatches(t *testing.T) {
	h := newTestQoderHandlers(t, []string{
		"qoder-gw.example.com",
		"qoder-gw2.example.com:8443",
		"[2001:db8::1]",
		"[2001:db8::2]:9443",
	}, "secret")

	cases := []struct {
		host string
		want bool
	}{
		{"qoder-gw.example.com", true},
		{"QODER-GW.EXAMPLE.COM", true},
		{"qoder-gw.example.com:8090", true},
		{"qoder-gw2.example.com:8443", true},
		{"qoder-gw2.example.com", false},
		{"qoder-gw2.example.com:9000", false},
		{"api.example.com", false},
		// A bare IPv6 entry matches any port; a bracketed entry with a port matches
		// only that port. Neither may be truncated at the address' own colons.
		{"[2001:db8::1]", true},
		{"[2001:db8::1]:8090", true},
		{"[2001:db8::2]:9443", true},
		{"[2001:db8::2]", false},
		{"[2001:db8::2]:9000", false},
		{"2001:db8::1", false},
		{"", false},
	}

	for _, tc := range cases {
		require.Equal(t, tc.want, h.hostMatches(tc.host), "host %q", tc.host)
	}
}

func TestSplitHostPort(t *testing.T) {
	cases := []struct {
		host     string
		wantName string
		wantPort string
	}{
		{"example.com", "example.com", ""},
		{"example.com:8090", "example.com", "8090"},
		{"[2001:db8::1]", "[2001:db8::1]", ""},
		{"[2001:db8::1]:8090", "[2001:db8::1]", "8090"},
		{"2001:db8::1", "2001:db8::1", ""},
		{"", "", ""},
	}

	for _, tc := range cases {
		name, port := splitHostPort(tc.host)
		require.Equal(t, tc.wantName, name, "name of %q", tc.host)
		require.Equal(t, tc.wantPort, port, "port of %q", tc.host)
	}
}

// TestQoderPathAllowed pins the proxied surface: a valid token must not turn the
// gateway into a relay for the whole upstream API.
func TestQoderPathAllowed(t *testing.T) {
	cases := []struct {
		path          string
		allowOptional bool
		want          bool
	}{
		{QoderModelListPath, false, true},
		{QoderChatPath, false, true},
		{QoderFinishPath, false, true},
		// The exchange is dispatched before this check, so it is never reached here.
		{QoderExchangePath, false, false},
		{"/jarv/api/v1/endpoints/public/encoded", false, false},
		{"/jarv/api/v1/endpoints/public/encoded", true, true},
		{"/ide-text/latest", false, false},
		{"/ide-text/latest", true, true},
		// Anything outside the two lists is never proxied, with or without a token.
		{"/api/v1/userinfo", true, false},
		{"/api/v1/jobToken/exchange", true, false},
		{"/sash/api/v1/anything", true, false},
		{"/apphub/api/v1/anything", true, false},
		{"/otel/v1/logs", true, false},
		{"/admin/graphql", true, false},
		{"/v1/chat/completions", true, false},
		{"/", true, false},
		{"", true, false},
	}

	for _, tc := range cases {
		require.Equal(t, tc.want, qoderPathAllowed(tc.path, tc.allowOptional),
			"path %q allowOptional=%v", tc.path, tc.allowOptional)
	}
}

func TestQoderGatewayHandlers_MintAndVerifyToken(t *testing.T) {
	h := newTestQoderHandlers(t, nil, "test-secret")

	token, expiresAt, err := h.mintToken(qoderIdentity{APIKeyID: 42, ProjectID: 7, Label: "team-a"})
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(token, qoderTokenPrefix), "token must use the sat- prefix")
	require.WithinDuration(t, time.Now().Add(qoderTokenTTL), expiresAt, time.Minute)

	claims, err := h.verifyToken(token)
	require.NoError(t, err)
	require.Equal(t, "qoder", claims.Iss)
	require.Equal(t, "qoder", claims.Aud)
	require.Equal(t, "service_account", claims.PrincipalType)
	require.Equal(t, 42, claims.GatewayAPIKeyID)
	require.Equal(t, 7, claims.GatewayProject)
	require.Equal(t, "team-a", claims.KeyID)
	require.Contains(t, strings.Fields(claims.Scope), "models.read")
	require.Contains(t, strings.Fields(claims.Scope), "chat.completions")
}

func TestQoderGatewayHandlers_VerifyTokenRejects(t *testing.T) {
	h := newTestQoderHandlers(t, nil, "test-secret")

	token, _, err := h.mintToken(qoderIdentity{APIKeyID: 1, ProjectID: 1, Label: "k"})
	require.NoError(t, err)

	t.Run("tampered signature", func(t *testing.T) {
		parts := strings.Split(token, ".")
		parts[len(parts)-1] = "AAAA"
		_, err := h.verifyToken(strings.Join(parts, "."))
		require.Error(t, err)
	})

	t.Run("foreign token", func(t *testing.T) {
		other := newTestQoderHandlers(t, nil, "another-secret")
		_, err := other.verifyToken(token)
		require.Error(t, err)
	})

	t.Run("wrong prefix", func(t *testing.T) {
		_, err := h.verifyToken(strings.Replace(token, qoderTokenPrefix, "jt-", 1))
		require.Error(t, err)
	})

	t.Run("not a compact jwt", func(t *testing.T) {
		_, err := h.verifyToken(qoderTokenPrefix + "abc")
		require.Error(t, err)
	})
}

// TestQoderUsageScanner_RealStream feeds a stream captured from a live qoderclicn
// session, one small chunk at a time, so partial lines are exercised too.
func TestQoderUsageScanner_RealStream(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "qoder_chat_stream.sse"))
	require.NoError(t, err)

	scanner := newQoderUsageScanner()

	for offset := 0; offset < len(raw); offset += 37 {
		end := min(offset+37, len(raw))
		scanner.Write(raw[offset:end])
	}

	result, ok := scanner.Result()
	require.True(t, ok, "the captured stream carries a usage block")

	require.Equal(t, "auto", result.Model)
	require.Equal(t, int64(27602), result.Usage.PromptTokens)
	require.Equal(t, int64(17), result.Usage.CompletionTokens)
	require.Equal(t, int64(27619), result.Usage.TotalTokens)
	require.Equal(t, int64(2560), result.CachedTokens)
	require.Equal(t, int64(15), result.ReasoningTokens)
	require.InDelta(t, 0.559081864, result.Usage.Credits, 1e-9)
	require.True(t, result.Usage.Billable)
	require.Equal(t, int64(544), result.FirstTokenMs)
	require.Equal(t, int64(675), result.TotalDurationMs)
}

func TestQoderUsageScanner_NoUsage(t *testing.T) {
	scanner := newQoderUsageScanner()
	scanner.Write([]byte("data:{\"headers\":{},\"body\":\"{\\\"choices\\\":[]}\"}\n\n"))

	_, ok := scanner.Result()
	require.False(t, ok)
}

func TestBearerToken(t *testing.T) {
	require.Equal(t, "abc", bearerToken("Bearer abc"))
	require.Equal(t, "abc", bearerToken("bearer abc"))
	require.Equal(t, "", bearerToken("Basic abc"))
	require.Equal(t, "", bearerToken("Bearer "))
	require.Equal(t, "", bearerToken(""))
}

func TestJoinPath(t *testing.T) {
	require.Equal(t, "", joinPath("", ""))
	require.Equal(t, "/algo/api", joinPath("", "/algo/api"))
	require.Equal(t, "/base/algo/api", joinPath("/base", "/algo/api"))
	require.Equal(t, "/base/algo/api", joinPath("/base/", "algo/api"))
}
