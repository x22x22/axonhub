package api

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/looplj/axonhub/internal/contexts"
	"github.com/looplj/axonhub/internal/server/biz"
)

// newRefuseRouter wires the real serve() and records whether the handler marked
// its answer as an expected client error, which is what the access log reads.
func newRefuseRouter(t *testing.T, h *QoderGatewayHandlers, allowOptional bool) (*gin.Engine, *bool) {
	t.Helper()

	upstream, err := url.Parse("https://gateway.example.invalid")
	require.NoError(t, err)

	marked := new(bool)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Next()
		_, *marked = c.Get(contexts.GinKeyExpectedClientError)
	})
	router.Any("/*path", func(c *gin.Context) {
		h.serve(c, &biz.QoderGatewaySettings{AllowOptionalPaths: allowOptional}, upstream)
	})

	return router, marked
}

// TestQoderServe_MarksClientRefusalsAsExpected pins which answers are marked as the
// intended protocol response, so the access log keeps them out of the error stream.
func TestQoderServe_MarksClientRefusalsAsExpected(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := newTestQoderHandlers(t, []string{"qoder-gw.example.com"}, "secret")
	router, marked := newRefuseRouter(t, h, false)

	cases := []struct {
		name   string
		method string
		path   string
		auth   string
		want   int
	}{
		{"unproxied path", http.MethodGet, "/api/v1/userinfo", "", http.StatusForbidden},
		{"unknown path with token", http.MethodGet, "/sash/api/v1/x", "sat-bogus", http.StatusForbidden},
		{"session path without token", http.MethodGet, QoderModelListPath, "", http.StatusUnauthorized},
		{"session path with bad token", http.MethodGet, QoderChatPath, "sat-bogus", http.StatusUnauthorized},
		{"exchange without token", http.MethodPost, QoderExchangePath, "", http.StatusUnauthorized},
		{"exchange with non-sa key", http.MethodPost, QoderExchangePath, "Bearer nope", http.StatusUnauthorized},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			*marked = false

			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}

			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)

			require.Equal(t, tc.want, w.Code, "body: %s", w.Body.String())
			require.True(t, *marked,
				"a deliberate refusal must be marked as an expected client error")
		})
	}
}

// TestQoderProxy_OversizedBodyIsExpected proves the 413 is marked the same way.
func TestQoderProxy_OversizedBodyIsExpected(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := NewQoderGatewayHandlers(nil, nil, nil)
	upstream, err := url.Parse("https://gateway.example.invalid")
	require.NoError(t, err)

	marked := new(bool)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Next()
		_, *marked = c.Get(contexts.GinKeyExpectedClientError)
	})
	router.POST(QoderChatPath, func(c *gin.Context) {
		h.proxy(c, &biz.QoderGatewaySettings{}, upstream, qoderIdentity{APIKeyID: 1, ProjectID: 1})
	})

	req := httptest.NewRequest(http.MethodPost, QoderChatPath, strings.NewReader("x"))
	req.ContentLength = qoderGatewayMaxBodyBytes + 1

	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusRequestEntityTooLarge, w.Code, "body: %s", w.Body.String())
	require.True(t, *marked, "an oversized body is a deliberate refusal, not a gateway failure")
}

// TestQoderServe_RealErrorsAreNotMarked guards the other direction: a genuine
// gateway failure must stay in the error stream.
func TestQoderServe_RealErrorsAreNotMarked(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := newTestQoderHandlers(t, []string{"qoder-gw.example.com"}, "secret")
	router, marked := newRefuseRouter(t, h, true)

	// An allowed optional path without a token is proxied, which fails because the
	// handler has no upstream credential: that is a 502, not a client refusal.
	req := httptest.NewRequest(http.MethodGet, "/ide-text/latest", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadGateway, w.Code, "body: %s", w.Body.String())
	require.False(t, *marked, "an upstream failure must stay in the error stream")
}

func TestQoderRefuse_SetsTheExpectedMarker(t *testing.T) {
	gin.SetMode(gin.TestMode)

	h := newTestQoderHandlers(t, nil, "secret")

	marked := new(bool)

	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Next()
		_, *marked = c.Get(contexts.GinKeyExpectedClientError)
	})
	router.GET("/x", func(c *gin.Context) {
		h.refuse(c, http.StatusForbidden, "CODE", "message")
	})

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/x", nil))

	require.Equal(t, http.StatusForbidden, w.Code)
	require.Contains(t, w.Body.String(), `"code":"CODE"`)
	require.True(t, *marked)
}

// TestQoderExpectedMarkerKey pins the key the access log reads, so a rename cannot
// silently turn the demotion off.
func TestQoderExpectedMarkerKey(t *testing.T) {
	require.Equal(t, "axonhub.expected_client_error", contexts.GinKeyExpectedClientError)
}
