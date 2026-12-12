package qoder

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/streams"
	"github.com/looplj/axonhub/llm/transformer"
)

// identityServer is a fake Qoder identity service that records what it received.
type identityServer struct {
	*httptest.Server

	serviceTokenCalls atomic.Int64
	jobTokenCalls     atomic.Int64
	userInfoCalls     atomic.Int64

	mu               sync.Mutex
	lastServiceAuth  string
	lastServiceBody  map[string]any
	lastJobTokenBody map[string]any
	lastUserInfoAuth string

	// handlers can be replaced per test
	serviceToken func(w http.ResponseWriter, r *http.Request)
	jobToken     func(w http.ResponseWriter, r *http.Request)
	userInfo     func(w http.ResponseWriter, r *http.Request)
}

func newIdentityServer(t *testing.T) *identityServer {
	t.Helper()

	s := &identityServer{}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/serviceToken/exchange", func(w http.ResponseWriter, r *http.Request) {
		s.serviceTokenCalls.Add(1)

		s.mu.Lock()
		s.lastServiceAuth = r.Header.Get("Authorization")
		s.lastServiceBody = decodeBody(t, r)
		handler := s.serviceToken
		s.mu.Unlock()

		if handler != nil {
			handler(w, r)

			return
		}

		writeJSON(w, http.StatusOK, map[string]any{"access_token": "sat-token", "expires_in": 3600})
	})
	mux.HandleFunc("/api/v1/jobToken/exchange", func(w http.ResponseWriter, r *http.Request) {
		s.jobTokenCalls.Add(1)

		s.mu.Lock()
		s.lastJobTokenBody = decodeBody(t, r)
		handler := s.jobToken
		s.mu.Unlock()

		if handler != nil {
			handler(w, r)

			return
		}

		writeJSON(w, http.StatusOK, map[string]any{
			"token":      "job-token",
			"expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339),
		})
	})
	mux.HandleFunc("/api/v1/userinfo", func(w http.ResponseWriter, r *http.Request) {
		s.userInfoCalls.Add(1)

		s.mu.Lock()
		s.lastUserInfoAuth = r.Header.Get("Authorization")
		handler := s.userInfo
		s.mu.Unlock()

		if handler != nil {
			handler(w, r)

			return
		}

		writeJSON(w, http.StatusOK, map[string]any{"id": "user-1", "name": "Tester", "email": "t@example.com"})
	})

	s.Server = httptest.NewServer(mux)
	t.Cleanup(s.Close)

	return s
}

func decodeBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()

	var body map[string]any
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		t.Fatalf("failed to decode the identity request body: %v", err)
	}

	return body
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func newTestOutbound(t *testing.T, identity *identityServer, key string, credType CredentialType) transformer.Outbound {
	t.Helper()

	outbound, err := NewOutboundTransformerWithConfig(&Config{
		BaseURL:        "https://gateway.example.test",
		IdentityURL:    identity.URL,
		CredentialType: credType,
		APIKeyProvider: auth.NewStaticKeyProvider(key),
	})
	if err != nil {
		t.Fatalf("failed to build the transformer: %v", err)
	}

	return outbound
}

func testRequest(model string) *llm.Request {
	content := "hello"
	stream := true

	return &llm.Request{
		Model:  model,
		Stream: &stream,
		Messages: []llm.Message{
			{Role: "user", Content: llm.MessageContent{Content: &content}},
		},
	}
}

// ---------- credential exchange ----------

func TestTokenManagerServiceAccount(t *testing.T) {
	identity := newIdentityServer(t)
	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	token, err := manager.resolve(context.Background(), "sa-key")
	if err != nil {
		t.Fatalf("resolve returned error: %v", err)
	}

	if token.accessToken != "sat-token" {
		t.Errorf("accessToken = %q, want sat-token", token.accessToken)
	}

	if token.pat != nil {
		t.Error("a service account credential must not carry PAT material")
	}

	if got := identity.serviceTokenCalls.Load(); got != 1 {
		t.Errorf("service token calls = %d, want 1", got)
	}

	identity.mu.Lock()
	authHeader := identity.lastServiceAuth
	body := identity.lastServiceBody
	identity.mu.Unlock()

	if authHeader != "Bearer sa-key" {
		t.Errorf("Authorization = %q, want the raw service account key", authHeader)
	}

	if body["grant_type"] != "client_credentials" || body["audience"] != "qoder" {
		t.Errorf("unexpected exchange body: %v", body)
	}

	if scope, _ := body["scope"].(string); !strings.Contains(scope, "chat.completions") {
		t.Errorf("scope = %q, want it to include chat.completions", scope)
	}

	// A second resolve must be served from the cache.
	if _, err := manager.resolve(context.Background(), "sa-key"); err != nil {
		t.Fatalf("second resolve returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 1 {
		t.Errorf("service token calls after cache hit = %d, want 1", got)
	}
}

func TestTokenManagerServiceAccountRejectsResponseWithoutToken(t *testing.T) {
	identity := newIdentityServer(t)
	identity.serviceToken = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"expires_in": 3600})
	}

	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	if _, err := manager.resolve(context.Background(), "sa-key"); err == nil {
		t.Fatal("expected an error when the exchange returns no token")
	}
}

func TestTokenManagerSurfacesHTTPError(t *testing.T) {
	identity := newIdentityServer(t)
	identity.serviceToken = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"errorCode":"Unauthorized"}`))
	}

	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	_, err := manager.resolve(context.Background(), "sa-key")
	if err == nil {
		t.Fatal("expected an error for HTTP 401")
	}

	if !strings.Contains(err.Error(), "401") {
		t.Errorf("error must carry the status, got %v", err)
	}
}

func TestTokenManagerSurfacesNonJSONError(t *testing.T) {
	identity := newIdentityServer(t)
	identity.serviceToken = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte("upstream exploded"))
	}

	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	if _, err := manager.resolve(context.Background(), "sa-key"); err == nil {
		t.Fatal("expected an error for a non-JSON error body")
	}
}

func TestTokenManagerPersonalAccessToken(t *testing.T) {
	identity := newIdentityServer(t)
	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	token, err := manager.resolve(context.Background(), "pt-key")
	if err != nil {
		t.Fatalf("resolve returned error: %v", err)
	}

	if token.pat == nil {
		t.Fatal("a PAT credential must carry COSY material")
	}

	if token.pat.UserID != "user-1" || token.pat.JobToken != "job-token" {
		t.Errorf("pat = %+v, want user-1 and job-token", token.pat)
	}

	if token.pat.Name != "Tester" || token.pat.Email != "t@example.com" {
		t.Errorf("pat identity = %+v, want the user info fields", token.pat)
	}

	identity.mu.Lock()
	jobBody := identity.lastJobTokenBody
	userInfoAuth := identity.lastUserInfoAuth
	identity.mu.Unlock()

	if jobBody["personal_token"] != "pt-key" {
		t.Errorf("job token body = %v, want the PAT", jobBody)
	}

	if userInfoAuth != "Bearer job-token" {
		t.Errorf("user info Authorization = %q, want the job token", userInfoAuth)
	}

	if got := identity.serviceTokenCalls.Load(); got != 0 {
		t.Errorf("a PAT must not hit the service token endpoint, got %d calls", got)
	}

	if _, err := manager.resolve(context.Background(), "pt-key"); err != nil {
		t.Fatalf("second resolve returned error: %v", err)
	}

	if got := identity.jobTokenCalls.Load(); got != 1 {
		t.Errorf("job token calls after cache hit = %d, want 1", got)
	}
}

func TestTokenManagerPersonalAccessTokenRejectsMissingUserID(t *testing.T) {
	identity := newIdentityServer(t)
	identity.userInfo = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"name": "no id"})
	}

	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	if _, err := manager.resolve(context.Background(), "pt-key"); err == nil {
		t.Fatal("expected an error when the identity lookup returns no id")
	}
}

func TestTokenManagerUnknownPrefixUsesServiceAccountFlow(t *testing.T) {
	identity := newIdentityServer(t)
	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	if _, err := manager.resolve(context.Background(), "mystery-key"); err != nil {
		t.Fatalf("resolve returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 1 {
		t.Errorf("service token calls = %d, want 1", got)
	}

	if got := identity.jobTokenCalls.Load(); got != 0 {
		t.Errorf("job token calls = %d, want 0", got)
	}
}

func TestTokenManagerReExchangesExpiredCredential(t *testing.T) {
	identity := newIdentityServer(t)
	identity.serviceToken = func(w http.ResponseWriter, _ *http.Request) {
		// Inside the safety margin, so the cached entry is never considered valid.
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "sat-token", "expires_in": 30})
	}

	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	for range 2 {
		if _, err := manager.resolve(context.Background(), "sa-key"); err != nil {
			t.Fatalf("resolve returned error: %v", err)
		}
	}

	if got := identity.serviceTokenCalls.Load(); got != 2 {
		t.Errorf("service token calls = %d, want 2 (a short-lived token must be re-exchanged)", got)
	}
}

func TestTokenManagerInvalidateAllForcesReExchange(t *testing.T) {
	identity := newIdentityServer(t)
	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	if _, err := manager.resolve(context.Background(), "sa-key"); err != nil {
		t.Fatalf("resolve returned error: %v", err)
	}

	manager.invalidateAll()

	if _, err := manager.resolve(context.Background(), "sa-key"); err != nil {
		t.Fatalf("resolve after invalidate returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 2 {
		t.Errorf("service token calls = %d, want 2", got)
	}
}

func TestTokenManagerCollapsesConcurrentExchanges(t *testing.T) {
	identity := newIdentityServer(t)
	identity.serviceToken = func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "sat-token", "expires_in": 3600})
	}

	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	const callers = 8

	var wg sync.WaitGroup

	errs := make(chan error, callers)

	for range callers {
		wg.Add(1)

		go func() {
			defer wg.Done()

			if _, err := manager.resolve(context.Background(), "sa-key"); err != nil {
				errs <- err
			}
		}()
	}

	wg.Wait()
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent resolve returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 1 {
		t.Errorf("service token calls = %d, want 1 (concurrent exchanges must collapse)", got)
	}
}

func TestExpiryFrom(t *testing.T) {
	now := time.Now()

	seconds := now.Add(time.Hour).Unix()
	millis := seconds * 1000
	relative := int64(120)

	tests := []struct {
		name        string
		expiresAtS  *int64
		expireTime  *int64
		expiresIn   *int64
		ttlSeconds  *int64
		wantWithinS time.Duration
	}{
		{name: "absolute seconds", expiresAtS: &seconds, wantWithinS: time.Hour},
		{name: "absolute milliseconds", expireTime: &millis, wantWithinS: time.Hour},
		{name: "relative expires_in", expiresIn: &relative, wantWithinS: 2 * time.Minute},
		{name: "relative ttl", ttlSeconds: &relative, wantWithinS: 2 * time.Minute},
		{name: "fallback", wantWithinS: 30 * time.Minute},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := expiryFrom(tc.expiresAtS, tc.expireTime, tc.expiresIn, tc.ttlSeconds, 30*time.Minute)
			delta := got.Sub(now)

			if delta < tc.wantWithinS-time.Minute || delta > tc.wantWithinS+time.Minute {
				t.Errorf("expiry delta = %v, want about %v", delta, tc.wantWithinS)
			}
		})
	}
}

// ---------- request building ----------

func TestTransformRequestServiceAccountMode(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	req, err := outbound.TransformRequest(context.Background(), testRequest("fast"))
	if err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	if got := req.Headers.Get("Authorization"); got != "Bearer sat-token" {
		t.Errorf("Authorization = %q, want the exchanged bearer token", got)
	}

	if got := req.Headers.Get("Cosy-Key"); got != "" {
		t.Errorf("a service account request must not carry COSY headers, got Cosy-Key %q", got)
	}

	if got := req.Headers.Get("X-Model-Key"); got != "fast" {
		t.Errorf("X-Model-Key = %q, want fast", got)
	}

	if got := req.Headers.Get("Accept"); got != "text/event-stream" {
		t.Errorf("Accept = %q, want text/event-stream", got)
	}

	if req.Query.Get("FetchKeys") != chatFetchKeys || req.Query.Get("AgentId") != chatAgentID {
		t.Errorf("query = %v, want the agent chat parameters", req.Query)
	}

	if !strings.HasSuffix(req.URL, chatPath) {
		t.Errorf("URL = %q, want it to end with %q", req.URL, chatPath)
	}

	if !req.SkipInboundHeaderMerge || !req.SkipInboundQueryMerge || !req.PreserveAcceptHeader {
		t.Error("the request must opt out of inbound header/query merge and keep its Accept header")
	}
}

func TestTransformRequestPersonalTokenMode(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "pt-key", CredentialAuto)

	req, err := outbound.TransformRequest(context.Background(), testRequest("fast"))
	if err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	if got := req.Headers.Get("Authorization"); !strings.HasPrefix(got, "Bearer COSY.") {
		t.Errorf("Authorization = %q, want a COSY bearer", got)
	}

	if got := req.Headers.Get("Cosy-User"); got != "user-1" {
		t.Errorf("Cosy-User = %q, want user-1", got)
	}

	if got := req.Headers.Get("Cosy-Sigpath"); got != "/api/v2/service/pro/sse/agent_chat_generation" {
		t.Errorf("Cosy-Sigpath = %q", got)
	}
}

func TestTransformRequestRejectsInvalidRequests(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	if _, err := outbound.TransformRequest(context.Background(), nil); err == nil {
		t.Error("expected an error for a nil request")
	}

	noModel := testRequest("")
	if _, err := outbound.TransformRequest(context.Background(), noModel); err == nil {
		t.Error("expected an error for an empty model")
	}

	noMessages := &llm.Request{Model: "fast"}
	if _, err := outbound.TransformRequest(context.Background(), noMessages); err == nil {
		t.Error("expected an error for a request without messages")
	}
}

func TestTransformRequestSurfacesIdentityFailure(t *testing.T) {
	identity := newIdentityServer(t)
	identity.serviceToken = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}

	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err == nil {
		t.Fatal("expected an error when the identity exchange fails")
	}
}

func TestOutboundRejectsInvalidConfig(t *testing.T) {
	if _, err := NewOutboundTransformerWithConfig(nil); err == nil {
		t.Error("expected an error for a nil config")
	}

	if _, err := NewOutboundTransformerWithConfig(&Config{BaseURL: "https://x"}); err == nil {
		t.Error("expected an error for a missing API key provider")
	}

	if _, err := NewOutboundTransformerWithConfig(&Config{
		APIKeyProvider: auth.NewStaticKeyProvider("k"),
	}); err == nil {
		t.Error("expected an error for a missing base URL")
	}
}

// ---------- protocol header protection ----------

func TestInboundHeadersCannotOverrideProtocolHeaders(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "pt-key", CredentialAuto)

	req, err := outbound.TransformRequest(context.Background(), testRequest("fast"))
	if err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	inbound := &httpclient.Request{
		Headers: http.Header{
			"Accept":       []string{"application/json"},
			"Cosy-Key":     []string{"evil"},
			"Cosy-User":    []string{"evil"},
			"X-Model-Key":  []string{"evil"},
			"X-Request-Id": []string{"evil"},
		},
		Query: map[string][]string{"FetchKeys": {"evil"}},
	}

	merged := httpclient.MergeInboundRequest(req, inbound)

	if got := merged.Headers.Get("Accept"); got != "text/event-stream" {
		t.Errorf("Accept = %q, want the protocol value to survive", got)
	}

	if got := merged.Headers.Get("Cosy-Key"); got == "evil" {
		t.Error("an inbound request must not be able to replace the COSY key")
	}

	if got := merged.Headers.Get("Cosy-User"); got != "user-1" {
		t.Errorf("Cosy-User = %q, want the signed identity", got)
	}

	if got := merged.Headers.Get("X-Model-Key"); got != "fast" {
		t.Errorf("X-Model-Key = %q, want fast", got)
	}

	if got := merged.Query.Get("FetchKeys"); got != chatFetchKeys {
		t.Errorf("FetchKeys = %q, want the protocol value", got)
	}
}

func TestPreserveAcceptHeaderIsHonouredByTheRealClient(t *testing.T) {
	var seen atomic.Value

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Get("Accept"))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := httpclient.NewHttpClientWithClient(&http.Client{Timeout: 5 * time.Second})

	for _, tc := range []struct {
		name     string
		preserve bool
		want     string
	}{
		{name: "preserved", preserve: true, want: "text/event-stream"},
		{name: "default override", preserve: false, want: "application/json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := &httpclient.Request{
				Method: http.MethodPost,
				URL:    server.URL,
				Headers: http.Header{
					"Accept":       []string{"text/event-stream"},
					"Content-Type": []string{"application/json"},
				},
				Body:                 []byte(`{}`),
				PreserveAcceptHeader: tc.preserve,
			}

			resp, err := client.Do(context.Background(), req)
			if err != nil {
				t.Fatalf("Do returned error: %v", err)
			}

			_ = resp

			if got, _ := seen.Load().(string); got != tc.want {
				t.Errorf("upstream saw Accept %q, want %q", got, tc.want)
			}
		})
	}
}

// ---------- response handling ----------

// sseBody renders frames as a complete SSE body, adding the `data:` prefix each
// line needs on the wire. Stream-event tests pass the bare frame instead.
func sseBody(frames ...string) []byte {
	lines := make([]string, 0, len(frames))
	for _, frame := range frames {
		lines = append(lines, "data:"+frame)
	}

	return []byte(strings.Join(lines, "\n") + "\n")
}

func envelope(status int, body string) string {
	payload, _ := json.Marshal(map[string]any{"statusCodeValue": status, "body": body})

	return string(payload)
}

func chunk(content string) string {
	inner, _ := json.Marshal(map[string]any{
		"id":      "chat-1",
		"object":  "chat.completion.chunk",
		"model":   "auto",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": content}}},
	})

	return envelope(200, string(inner))
}

func TestTransformResponseAggregatesStream(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	body := sseBody(
		chunk("PO"),
		chunk("NG"),
		envelope(200, `{"choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`),
		doneMarker,
	)

	resp, err := outbound.TransformResponse(context.Background(), &httpclient.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	})
	if err != nil {
		t.Fatalf("TransformResponse returned error: %v", err)
	}

	if len(resp.Choices) != 1 {
		t.Fatalf("got %d choices, want 1", len(resp.Choices))
	}

	msg := resp.Choices[0].Message
	if msg == nil || msg.Content.Content == nil || *msg.Content.Content != "PONG" {
		t.Fatalf("aggregated content = %+v, want PONG", msg)
	}

	if resp.Usage == nil || resp.Usage.TotalTokens != 5 {
		t.Errorf("usage = %+v, want total 5", resp.Usage)
	}
}

func TestTransformResponseRejectsBadInputs(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	if _, err := outbound.TransformResponse(context.Background(), nil); err == nil {
		t.Error("expected an error for a nil response")
	}

	if _, err := outbound.TransformResponse(context.Background(), &httpclient.Response{StatusCode: 200}); err == nil {
		t.Error("expected an error for an empty body")
	}

	if _, err := outbound.TransformResponse(context.Background(), &httpclient.Response{
		StatusCode: 200,
		Body:       []byte("event: ping\n\n"),
	}); err == nil {
		t.Error("expected an error for a body without data frames")
	}
}

func TestTransformResponseEvictsCredentialOnAuthFailure(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	// Prime the credential cache.
	if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	_, err := outbound.TransformResponse(context.Background(), &httpclient.Response{
		StatusCode: http.StatusOK,
		Body:       sseBody(envelope(403, `{"code":"101","message":"Signature invalid"}`)),
	})
	if err == nil {
		t.Fatal("expected an error for a failing envelope")
	}

	// The next request must exchange a fresh credential.
	if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 2 {
		t.Errorf("service token calls = %d, want 2 (the rejected credential must be evicted)", got)
	}
}

func TestTransformResponseKeepsCredentialOnQuotaFailure(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	_, err := outbound.TransformResponse(context.Background(), &httpclient.Response{
		StatusCode: http.StatusOK,
		Body:       sseBody(envelope(403, `{"code":"112","message":"quota"}`)),
	})
	if err == nil {
		t.Fatal("expected an error for a failing envelope")
	}

	if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 1 {
		t.Errorf("service token calls = %d, want 1 (a quota failure must not evict a healthy credential)", got)
	}
}

func TestTransformErrorEvictsCredentialOnUnauthorized(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	if respErr := outbound.TransformError(context.Background(), &httpclient.Error{
		StatusCode: http.StatusUnauthorized,
		Body:       []byte(`{"errorCode":"Unauthorized"}`),
	}); respErr == nil {
		t.Fatal("TransformError must return a response error")
	}

	if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 2 {
		t.Errorf("service token calls = %d, want 2", got)
	}
}

func TestTransformErrorKeepsCredentialOnServerError(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	outbound.TransformError(context.Background(), &httpclient.Error{
		StatusCode: http.StatusBadGateway,
		Body:       []byte(`{"code":"101"}`),
	})

	if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 1 {
		t.Errorf("service token calls = %d, want 1 (a 5xx must not evict the credential)", got)
	}
}

// ---------- streaming ----------

func TestTransformStreamUnwrapsAndDropsNoise(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	events := []*httpclient.StreamEvent{
		{Data: []byte(chunk("PO"))},
		{Data: []byte(`{"firstTokenDuration":10,"totalDuration":20}`)},
		{Data: []byte(envelope(200, "[NOTIFICATIONS]#{}"))},
		{Data: []byte(chunk("NG"))},
		{Data: []byte(doneMarker)},
	}

	stream, err := outbound.TransformStream(context.Background(), streams.SliceStream(events))
	if err != nil {
		t.Fatalf("TransformStream returned error: %v", err)
	}

	var (
		text  strings.Builder
		seen  int
		done  bool
		empty int
	)

	for stream.Next() {
		resp := stream.Current()
		if resp == nil {
			t.Fatal("the stream must not yield a nil response")
		}

		if resp == llm.DoneResponse {
			done = true

			continue
		}

		seen++

		if len(resp.Choices) == 0 {
			empty++

			continue
		}

		if delta := resp.Choices[0].Delta; delta != nil && delta.Content.Content != nil {
			text.WriteString(*delta.Content.Content)
		}
	}

	if err := stream.Err(); err != nil {
		t.Fatalf("stream error: %v", err)
	}

	if text.String() != "PONG" {
		t.Errorf("streamed text = %q, want PONG", text.String())
	}

	if !done {
		t.Error("the stream must forward the [DONE] marker")
	}

	if empty != 0 {
		t.Errorf("noise frames produced %d empty responses, want 0", empty)
	}

	if seen != 2 {
		t.Errorf("got %d model chunks, want 2", seen)
	}
}

func TestTransformStreamReportsEnvelopeFailure(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	events := []*httpclient.StreamEvent{
		{Data: []byte(chunk("PO"))},
		{Data: []byte(envelope(403, `{"code":"101"}`))},
	}

	stream, err := outbound.TransformStream(context.Background(), streams.SliceStream(events))
	if err != nil {
		t.Fatalf("TransformStream returned error: %v", err)
	}

	for stream.Next() {
	}

	if err := stream.Err(); err == nil {
		t.Fatal("expected the stream to report the envelope failure")
	}
}

func TestAggregateStreamChunks(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	events := []*httpclient.StreamEvent{
		{Data: []byte(chunk("PO"))},
		{Data: []byte(chunk("NG"))},
		{Data: []byte(doneMarker)},
	}

	data, _, err := outbound.AggregateStreamChunks(context.Background(), events)
	if err != nil {
		t.Fatalf("AggregateStreamChunks returned error: %v", err)
	}

	var aggregated struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}

	if err := json.Unmarshal(data, &aggregated); err != nil {
		t.Fatalf("aggregated payload is not JSON: %v", err)
	}

	if len(aggregated.Choices) != 1 || aggregated.Choices[0].Message.Content != "PONG" {
		t.Errorf("aggregated = %+v, want PONG", aggregated.Choices)
	}
}

func TestAPIFormatIsOpenAIChatCompletion(t *testing.T) {
	identity := newIdentityServer(t)
	outbound, err := NewOutboundTransformerWithConfig(&Config{
		BaseURL:        "https://gateway.example.test",
		IdentityURL:    identity.URL,
		APIKeyProvider: auth.NewStaticKeyProvider("sa-key"),
	})
	if err != nil {
		t.Fatalf("failed to build the transformer: %v", err)
	}

	if got := outbound.APIFormat(); got != llm.APIFormatOpenAIChatCompletion {
		t.Errorf("APIFormat = %v, want %v", got, llm.APIFormatOpenAIChatCompletion)
	}
}
