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

// identityServer is a fake Qoder service that serves both the identity endpoints
// and the model catalog, and records what it received.
type identityServer struct {
	*httptest.Server

	serviceTokenCalls atomic.Int64
	jobTokenCalls     atomic.Int64
	userInfoCalls     atomic.Int64
	catalogCalls      atomic.Int64

	mu               sync.Mutex
	lastServiceAuth  string
	lastServiceBody  map[string]any
	lastJobTokenBody map[string]any
	lastUserInfoAuth string
	lastCatalogAuth  string

	serviceToken func(w http.ResponseWriter, r *http.Request)
	jobToken     func(w http.ResponseWriter, r *http.Request)
	userInfo     func(w http.ResponseWriter, r *http.Request)
	catalog      func(w http.ResponseWriter, r *http.Request)
}

const testCatalog = `{
  "assistant": [
    {"key":"fast","enable":true,"display_name":"Fast","source":"system","is_reasoning":true,
     "max_input_tokens":200000,"max_output_tokens":4096,"is_vl":true,
     "context_config":{"200K":{"token_count":200000,"is_default":true}}}
  ],
  "app": [
    {"key":"appmodel","enable":true,"source":"app","max_output_tokens":2048}
  ]
}`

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
	mux.HandleFunc(modelListPath, func(w http.ResponseWriter, r *http.Request) {
		s.catalogCalls.Add(1)

		s.mu.Lock()
		s.lastCatalogAuth = r.Header.Get("Authorization")
		handler := s.catalog
		s.mu.Unlock()

		if handler != nil {
			handler(w, r)

			return
		}

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(testCatalog))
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

// newTestOutbound builds a transformer with its own credential cache, so tests do
// not share the process-wide one.
func newTestOutbound(t *testing.T, identity *identityServer, key string, credType CredentialType) transformer.Outbound {
	t.Helper()

	outbound, err := NewOutboundTransformerWithConfig(&Config{
		BaseURL:        identity.URL,
		IdentityURL:    identity.URL,
		CredentialType: credType,
		APIKeyProvider: auth.NewStaticKeyProvider(key),
		tokenManager:   newTokenManager(identity.URL, credType, nil),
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

func finishChunk(reason string) string {
	inner, _ := json.Marshal(map[string]any{
		"id":      "chat-1",
		"object":  "chat.completion.chunk",
		"model":   "auto",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": reason}},
		"usage":   map[string]any{"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
	})

	return envelope(200, string(inner))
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

func TestTokenManagerInvalidateOneCredentialOnly(t *testing.T) {
	identity := newIdentityServer(t)
	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	for _, key := range []string{"sa-one", "sa-two"} {
		if _, err := manager.resolve(context.Background(), key); err != nil {
			t.Fatalf("resolve(%q) returned error: %v", key, err)
		}
	}

	manager.invalidate(credentialID("sa-one"))

	if _, err := manager.resolve(context.Background(), "sa-one"); err != nil {
		t.Fatalf("resolve after invalidate returned error: %v", err)
	}

	if _, err := manager.resolve(context.Background(), "sa-two"); err != nil {
		t.Fatalf("resolve of the untouched credential returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 3 {
		t.Errorf("service token calls = %d, want 3 (only the invalidated credential re-exchanges)", got)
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

func TestTokenManagerExchangeSurvivesCallerCancellation(t *testing.T) {
	identity := newIdentityServer(t)
	identity.serviceToken = func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "sat-token", "expires_in": 3600})
	}

	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	// The first caller starts the exchange and then goes away; a second caller must
	// still get a credential rather than inherit the cancellation.
	cancelled, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)

	go func() {
		_, err := manager.resolve(cancelled, "sa-key")
		done <- err
	}()

	time.Sleep(10 * time.Millisecond)
	cancel()

	if err := <-done; err != nil {
		t.Logf("the cancelled caller got %v (expected)", err)
	}

	token, err := manager.resolve(context.Background(), "sa-key")
	if err != nil {
		t.Fatalf("a later caller must still resolve, got %v", err)
	}

	if token.accessToken != "sat-token" {
		t.Errorf("accessToken = %q, want sat-token", token.accessToken)
	}
}

func TestTokenManagerRefusesCancelledCaller(t *testing.T) {
	identity := newIdentityServer(t)
	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := manager.resolve(ctx, "sa-key"); err == nil {
		t.Fatal("a caller whose context is already done must not start an exchange")
	}

	if got := identity.serviceTokenCalls.Load(); got != 0 {
		t.Errorf("service token calls = %d, want 0", got)
	}
}

func TestTokenManagerInvalidationBeatsInFlightExchange(t *testing.T) {
	identity := newIdentityServer(t)
	identity.serviceToken = func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(60 * time.Millisecond)
		writeJSON(w, http.StatusOK, map[string]any{"access_token": "sat-token", "expires_in": 3600})
	}

	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	done := make(chan struct{})

	go func() {
		defer close(done)

		_, _ = manager.resolve(context.Background(), "sa-key")
	}()

	time.Sleep(20 * time.Millisecond)
	manager.invalidate(credentialID("sa-key"))
	<-done

	if entry := manager.cached(credentialID("sa-key")); entry != nil {
		t.Error("an exchange that finished after an invalidation must not be cached")
	}
}

// ---------- catalog ----------

func TestFetchModels(t *testing.T) {
	identity := newIdentityServer(t)

	models, err := FetchModels(context.Background(), CatalogConfig{
		BaseURL:        identity.URL,
		IdentityURL:    identity.URL,
		CredentialType: CredentialAuto,
		APIKey:         "sa-key",
	})
	if err != nil {
		t.Fatalf("FetchModels returned error: %v", err)
	}

	if len(models) != 2 {
		t.Fatalf("got %d models, want 2", len(models))
	}

	identity.mu.Lock()
	auth := identity.lastCatalogAuth
	identity.mu.Unlock()

	if auth != "Bearer sat-token" {
		t.Errorf("catalog Authorization = %q, want the exchanged token", auth)
	}
}

func TestFetchModelsSignsPersonalToken(t *testing.T) {
	identity := newIdentityServer(t)

	if _, err := FetchModels(context.Background(), CatalogConfig{
		BaseURL:        identity.URL,
		IdentityURL:    identity.URL,
		CredentialType: CredentialAuto,
		APIKey:         "pt-key",
	}); err != nil {
		t.Fatalf("FetchModels returned error: %v", err)
	}

	identity.mu.Lock()
	auth := identity.lastCatalogAuth
	identity.mu.Unlock()

	if !strings.HasPrefix(auth, "Bearer COSY.") {
		t.Errorf("catalog Authorization = %q, want a COSY bearer", auth)
	}
}

func TestFetchModelsRequiresBaseURL(t *testing.T) {
	if _, err := FetchModels(context.Background(), CatalogConfig{APIKey: "sa-key"}); err == nil {
		t.Fatal("expected an error without a base URL")
	}
}

func TestCatalogIsCachedPerCredential(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	for range 3 {
		if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err != nil {
			t.Fatalf("TransformRequest returned error: %v", err)
		}
	}

	if got := identity.catalogCalls.Load(); got != 1 {
		t.Errorf("catalog calls = %d, want 1 (discovery must be cached)", got)
	}
}

func TestCatalogFailureDoesNotBlockRequests(t *testing.T) {
	identity := newIdentityServer(t)
	identity.catalog = func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}

	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	req, err := outbound.TransformRequest(context.Background(), testRequest("fast"))
	if err != nil {
		t.Fatalf("a catalog failure must not fail the request, got %v", err)
	}

	if req.Headers.Get("X-Model-Source") != "system" {
		t.Errorf("X-Model-Source = %q, want the default", req.Headers.Get("X-Model-Source"))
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

	if got := req.Headers.Get("X-Model-Source"); got != "system" {
		t.Errorf("X-Model-Source = %q, want the catalog source", got)
	}

	if got := req.Headers.Get("Accept"); got != "text/event-stream" {
		t.Errorf("Accept = %q, want text/event-stream", got)
	}

	if got := req.Headers.Get("Accept-Encoding"); got != "identity" {
		t.Errorf("Accept-Encoding = %q, want identity", got)
	}

	if req.Query.Get("FetchKeys") != chatFetchKeys || req.Query.Get("AgentId") != chatAgentID {
		t.Errorf("query = %v, want the agent chat parameters", req.Query)
	}

	if req.Query.Get("Encode") != "1" {
		t.Errorf("Encode = %q, want 1", req.Query.Get("Encode"))
	}

	if !strings.HasSuffix(req.URL, chatPath) {
		t.Errorf("URL = %q, want it to end with %q", req.URL, chatPath)
	}

	if !req.SkipInboundHeaderMerge || !req.SkipInboundQueryMerge ||
		!req.PreserveAcceptHeader || !req.PreserveAcceptEncoding {
		t.Error("the request must opt out of inbound merge and keep its Accept headers")
	}

	if got := req.Metadata[credentialMetadataKey]; got != credentialID("sa-key") {
		t.Errorf("metadata credential id = %q, want the digest of the key", got)
	}

	if strings.Contains(strings.Join(mapValues(req.Metadata), " "), "sa-key") {
		t.Error("the request metadata must not carry the raw key")
	}
}

func TestTransformRequestEncodesTheBody(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	req, err := outbound.TransformRequest(context.Background(), testRequest("fast"))
	if err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	decoded, err := qoderDecode(req.Body)
	if err != nil {
		t.Fatalf("the body must be in the custom Base64 alphabet: %v", err)
	}

	body := decodeRequestBody(t, decoded)

	if body.ModelConfig.Key != "fast" {
		t.Errorf("decoded model_config.key = %q, want fast", body.ModelConfig.Key)
	}

	// The catalog bounds the output tokens.
	if got := body.Parameters["max_tokens"]; got != float64(4096) {
		t.Errorf("max_tokens = %v, want the catalog bound 4096", got)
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

	if got := req.Headers.Get("Cosy-Machinehostname"); got == "" {
		t.Error("the inference request must carry Cosy-Machinehostname")
	}

	// The signature must cover the encoded body that is actually sent.
	parts := strings.Split(strings.TrimPrefix(req.Headers.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		t.Fatalf("COSY bearer must carry 3 segments, got %d", len(parts))
	}

	want := md5Hex(
		parts[1], "\n",
		req.Headers.Get("Cosy-Key"), "\n",
		req.Headers.Get("Cosy-Date"), "\n",
		string(req.Body), "\n",
		req.Headers.Get("Cosy-Sigpath"),
	)

	if parts[2] != want {
		t.Errorf("signature = %q, want it to cover the encoded body %q", parts[2], want)
	}
}

func TestTransformRequestReusesTaskIdentityAcrossATurn(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	first := testRequest("fast")
	second := testRequest("fast")
	second.Messages = append(second.Messages, llm.Message{
		Role:    "assistant",
		Content: llm.MessageContent{Content: strPtr("thinking")},
	}, llm.Message{Role: "user", Content: llm.MessageContent{Content: strPtr("next step")}})

	firstReq, err := outbound.TransformRequest(context.Background(), first)
	if err != nil {
		t.Fatalf("first TransformRequest returned error: %v", err)
	}

	secondReq, err := outbound.TransformRequest(context.Background(), second)
	if err != nil {
		t.Fatalf("second TransformRequest returned error: %v", err)
	}

	firstBody := decodeRequestBody(t, mustDecode(t, firstReq.Body))
	secondBody := decodeRequestBody(t, mustDecode(t, secondReq.Body))

	if firstBody.SessionID != secondBody.SessionID {
		t.Error("a tool loop must reuse one session")
	}

	if firstBody.RequestSetID != secondBody.RequestSetID {
		t.Error("a tool loop must reuse one request set")
	}

	if firstBody.Business.BeginAt != secondBody.Business.BeginAt {
		t.Error("a tool loop must reuse one business start time")
	}

	if firstBody.RequestID == secondBody.RequestID {
		t.Error("each call must still mint a fresh request id")
	}
}

func TestTransformRequestRejectsInvalidRequests(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	if _, err := outbound.TransformRequest(context.Background(), nil); err == nil {
		t.Error("expected an error for a nil request")
	}

	if _, err := outbound.TransformRequest(context.Background(), testRequest("")); err == nil {
		t.Error("expected an error for an empty model")
	}

	if _, err := outbound.TransformRequest(context.Background(), &llm.Request{Model: "fast"}); err == nil {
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
		Query: map[string][]string{"FetchKeys": {"evil"}, "Encode": {"0"}},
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

	if got := merged.Query.Get("Encode"); got != "1" {
		t.Errorf("Encode = %q, want the protocol value", got)
	}
}

func TestRealClientHonoursThePreserveFlags(t *testing.T) {
	var (
		mu       sync.Mutex
		seenAcc  string
		seenCode string
	)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenAcc = r.Header.Get("Accept")
		seenCode = r.Header.Get("Accept-Encoding")
		mu.Unlock()

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	client := httpclient.NewHttpClientWithClient(&http.Client{Timeout: 5 * time.Second})

	for _, tc := range []struct {
		name            string
		preserveAccept  bool
		preserveEncode  bool
		wantAccept      string
		wantEncodingSub string
	}{
		{name: "defaults", wantAccept: "application/json"},
		{name: "accept preserved", preserveAccept: true, wantAccept: "text/event-stream"},
		{name: "encoding preserved", preserveEncode: true, wantEncodingSub: "identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			seenAcc, seenCode = "", ""
			mu.Unlock()

			req := &httpclient.Request{
				Method: http.MethodPost,
				URL:    server.URL,
				Headers: http.Header{
					"Accept":          []string{"text/event-stream"},
					"Accept-Encoding": []string{"identity"},
					"Content-Type":    []string{"application/json"},
				},
				Body:                   []byte(`{}`),
				PreserveAcceptHeader:   tc.preserveAccept,
				PreserveAcceptEncoding: tc.preserveEncode,
			}

			if _, err := client.Do(context.Background(), req); err != nil {
				t.Fatalf("Do returned error: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()

			if tc.wantAccept != "" && seenAcc != tc.wantAccept {
				t.Errorf("upstream saw Accept %q, want %q", seenAcc, tc.wantAccept)
			}

			if tc.wantEncodingSub != "" && seenCode != tc.wantEncodingSub {
				t.Errorf("upstream saw Accept-Encoding %q, want %q", seenCode, tc.wantEncodingSub)
			}
		})
	}
}

// ---------- response handling ----------

func TestTransformResponseAggregatesStream(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	body := sseBody(chunk("PO"), chunk("NG"), finishChunk("stop"), doneMarker)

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

func TestTransformResponseAcceptsAFinishReasonWithoutTerminator(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	body := sseBody(chunk("PO"), finishChunk("stop"))

	if _, err := outbound.TransformResponse(context.Background(), &httpclient.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	}); err != nil {
		t.Fatalf("a stream that reported a finish reason must be accepted, got %v", err)
	}
}

func TestTransformResponseRejectsTruncatedStream(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	body := sseBody(chunk("PO"))

	_, err := outbound.TransformResponse(context.Background(), &httpclient.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	})
	if err == nil {
		t.Fatal("a stream without a terminator or finish reason must not be reported as a success")
	}

	var respErr *llm.ResponseError
	if !asResponseError(err, &respErr) || respErr.StatusCode != http.StatusBadGateway {
		t.Errorf("error = %v, want a 502 response error", err)
	}
}

func TestTransformResponseRejectsEmptyStream(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	body := sseBody(envelope(200, "[NOTIFICATIONS]#{}"), envelope(200, `{"notifications":[]}`))

	if _, err := outbound.TransformResponse(context.Background(), &httpclient.Response{
		StatusCode: http.StatusOK,
		Body:       body,
	}); err == nil {
		t.Fatal("a stream with no model chunks must not return an empty success")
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

func TestTransformResponseMapsEnvelopeFailures(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantStatus int
	}{
		{"queue", `{"code":"10605","isQueued":true}`, http.StatusTooManyRequests},
		{"daily cap", `{"code":"110"}`, http.StatusPaymentRequired},
		{"auth", `{"code":"101"}`, http.StatusUnauthorized},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			identity := newIdentityServer(t)
			outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

			_, err := outbound.TransformResponse(context.Background(), &httpclient.Response{
				StatusCode: http.StatusOK,
				Body:       sseBody(envelope(403, tc.body)),
			})
			if err == nil {
				t.Fatal("expected an error for a failing envelope")
			}

			var respErr *llm.ResponseError
			if !asResponseError(err, &respErr) {
				t.Fatalf("error must be a response error, got %T", err)
			}

			if respErr.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", respErr.StatusCode, tc.wantStatus)
			}
		})
	}
}

func TestTransformResponseEvictsCredentialOnAuthFailure(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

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

	if _, err := outbound.TransformResponse(context.Background(), &httpclient.Response{
		StatusCode: http.StatusOK,
		Body:       sseBody(envelope(403, `{"code":"112","message":"quota"}`)),
	}); err == nil {
		t.Fatal("expected an error for a failing envelope")
	}

	if _, err := outbound.TransformRequest(context.Background(), testRequest("fast")); err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 1 {
		t.Errorf("service token calls = %d, want 1 (a quota failure must not evict a healthy credential)", got)
	}
}

func TestTransformErrorEvictsOnlyTheFailingCredential(t *testing.T) {
	identity := newIdentityServer(t)

	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	outbound, err := NewOutboundTransformerWithConfig(&Config{
		BaseURL:        identity.URL,
		IdentityURL:    identity.URL,
		APIKeyProvider: auth.NewStaticKeyProvider("sa-one"),
		tokenManager:   manager,
	})
	if err != nil {
		t.Fatalf("failed to build the transformer: %v", err)
	}

	for _, key := range []string{"sa-one", "sa-two"} {
		if _, err := manager.resolve(context.Background(), key); err != nil {
			t.Fatalf("resolve(%q) returned error: %v", key, err)
		}
	}

	req, err := outbound.TransformRequest(context.Background(), testRequest("fast"))
	if err != nil {
		t.Fatalf("TransformRequest returned error: %v", err)
	}

	outbound.TransformError(context.Background(), &httpclient.Error{
		StatusCode: http.StatusUnauthorized,
		Body:       []byte(`{"errorCode":"Unauthorized"}`),
		Request:    req,
	})

	if _, err := manager.resolve(context.Background(), "sa-one"); err != nil {
		t.Fatalf("resolve returned error: %v", err)
	}

	if _, err := manager.resolve(context.Background(), "sa-two"); err != nil {
		t.Fatalf("resolve returned error: %v", err)
	}

	if got := identity.serviceTokenCalls.Load(); got != 3 {
		t.Errorf("service token calls = %d, want 3 (only the failing credential re-exchanges)", got)
	}
}

func TestTransformErrorMapsStatuses(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantStatus int
	}{
		{"queue becomes a throttle", 403, `{"code":"10605","isQueued":true}`, http.StatusTooManyRequests},
		{"quota becomes payment required", 403, `{"code":"112"}`, http.StatusPaymentRequired},
		{"provider failure becomes a gateway error", 418, `{}`, http.StatusBadGateway},
		{"auth stays unauthorized", 403, `{"code":"101"}`, http.StatusUnauthorized},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			identity := newIdentityServer(t)
			outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

			respErr := outbound.TransformError(context.Background(), &httpclient.Error{
				StatusCode: tc.status,
				Body:       []byte(tc.body),
			})
			if respErr == nil {
				t.Fatal("TransformError must return a response error")
			}

			if respErr.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", respErr.StatusCode, tc.wantStatus)
			}
		})
	}
}

func TestTransformErrorReportsTheUpstreamWait(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	respErr := outbound.TransformError(context.Background(), &httpclient.Error{
		StatusCode: http.StatusForbidden,
		Body:       []byte(`{"code":"10605","message":"{\"retryAfterSeconds\":30}"}`),
		Headers:    make(http.Header),
	})
	if respErr == nil {
		t.Fatal("TransformError must return a response error")
	}

	if !strings.Contains(respErr.Detail.Message, "30") {
		t.Errorf("message = %q, want it to name the upstream wait", respErr.Detail.Message)
	}

	if got := respErr.StatusCode; got != http.StatusTooManyRequests {
		t.Errorf("status = %d, want 429 so the pipeline retries", got)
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
		{Data: []byte(finishChunk("stop"))},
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

func TestTransformStreamReportsTruncation(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	events := []*httpclient.StreamEvent{{Data: []byte(chunk("PO"))}}

	stream, err := outbound.TransformStream(context.Background(), streams.SliceStream(events))
	if err != nil {
		t.Fatalf("TransformStream returned error: %v", err)
	}

	for stream.Next() {
	}

	if err := stream.Err(); err == nil {
		t.Fatal("a stream that ended without a terminator must report a failure")
	}
}

func TestAggregateStreamChunks(t *testing.T) {
	identity := newIdentityServer(t)
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	events := []*httpclient.StreamEvent{
		{Data: []byte(chunk("PO"))},
		{Data: []byte(chunk("NG"))},
		{Data: []byte(finishChunk("stop"))},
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
	outbound := newTestOutbound(t, identity, "sa-key", CredentialAuto)

	if got := outbound.APIFormat(); got != llm.APIFormatOpenAIChatCompletion {
		t.Errorf("APIFormat = %v, want %v", got, llm.APIFormatOpenAIChatCompletion)
	}
}

func mustDecode(t *testing.T, encoded []byte) []byte {
	t.Helper()

	decoded, err := qoderDecode(encoded)
	if err != nil {
		t.Fatalf("failed to decode the encoded body: %v", err)
	}

	return decoded
}

func mapValues(values map[string]string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		out = append(out, value)
	}

	return out
}

func asResponseError(err error, target **llm.ResponseError) bool {
	respErr, ok := err.(*llm.ResponseError)
	if ok {
		*target = respErr
	}

	return ok
}

func TestTokenManagerUsesConservativeExpiryForUnreadableExpiry(t *testing.T) {
	identity := newIdentityServer(t)
	identity.jobToken = func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"token": "job-token", "expires_at": "12/13/2026 20:00"})
	}

	manager := newTokenManager(identity.URL, CredentialAuto, nil)

	token, err := manager.resolve(context.Background(), "pt-key")
	if err != nil {
		t.Fatalf("resolve returned error: %v", err)
	}

	if until := time.Until(token.expiresAt); until > 2*time.Hour || until < 0 {
		t.Errorf("expiry is %v away, want about an hour", until)
	}
}
