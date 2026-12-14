package biz

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestQoderGatewaySettings_Normalize(t *testing.T) {
	settings := QoderGatewaySettings{
		Domains:  []string{" Qoder-GW.Example.com ", "qoder-gw.example.com.", "", "other.example.com:8443"},
		Upstream: "  ",
	}.Normalize()

	require.Equal(t, []string{"qoder-gw.example.com", "other.example.com:8443"}, settings.Domains)
	require.Equal(t, DefaultQoderGatewayUpstream, settings.Upstream)
}

func TestQoderGatewaySettings_Validate(t *testing.T) {
	valid := QoderGatewaySettings{
		Enabled:     true,
		Domains:     []string{"qoder-gw.example.com"},
		Upstream:    DefaultQoderGatewayUpstream,
		UpstreamKey: "sa-official-key",
		TokenSecret: "secret",
	}

	require.NoError(t, valid.Validate())

	t.Run("disabled skips validation", func(t *testing.T) {
		disabled := QoderGatewaySettings{Enabled: false}
		require.NoError(t, disabled.Validate())
	})

	t.Run("domains required", func(t *testing.T) {
		settings := valid
		settings.Domains = nil
		require.ErrorContains(t, settings.Validate(), "at least one domain")
	})

	t.Run("domain must be a bare host", func(t *testing.T) {
		for _, domain := range []string{
			"http://qoder-gw.example.com",
			"qoder-gw.example.com/path",
			"qoder gw.example.com",
			"user@qoder-gw.example.com",
		} {
			settings := valid
			settings.Domains = []string{domain}
			require.Error(t, settings.Validate(), "domain %q must be rejected", domain)
		}
	})

	t.Run("upstream must be http", func(t *testing.T) {
		settings := valid
		settings.Upstream = "ftp://gateway.qoder.com.cn"
		require.ErrorContains(t, settings.Validate(), "http or https")

		settings.Upstream = "gateway.qoder.com.cn"
		require.Error(t, settings.Validate())
	})

	t.Run("upstream key must be a service account key", func(t *testing.T) {
		settings := valid
		settings.UpstreamKey = ""
		require.ErrorContains(t, settings.Validate(), "upstream_key is required")

		settings.UpstreamKey = "pt-personal-token"
		require.ErrorContains(t, settings.Validate(), "sa-")
	})

	t.Run("token secret required", func(t *testing.T) {
		settings := valid
		settings.TokenSecret = ""
		require.ErrorContains(t, settings.Validate(), "token_secret is required")
	})
}
