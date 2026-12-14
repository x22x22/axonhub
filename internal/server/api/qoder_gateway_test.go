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

		if !strings.Contains(domain, ":") {
			bare[domain] = struct{}{}
		}
	}

	h.exactHosts = exact
	h.bareHosts = bare
	h.tokenSecret = secret

	return h
}

func TestQoderGatewayHandlers_HostMatches(t *testing.T) {
	h := newTestQoderHandlers(t, []string{"qoder-gw.example.com", "qoder-gw2.example.com:8443"}, "secret")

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
		{"", false},
	}

	for _, tc := range cases {
		require.Equal(t, tc.want, h.hostMatches(tc.host), "host %q", tc.host)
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
