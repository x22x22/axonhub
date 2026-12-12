package qoder

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5" //nolint:gosec // verifying the protocol's MD5 signature.
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

func strPtr(s string) *string { return &s }

func strPtrInt64(v int64) *int64 { return &v }

func testTask() taskIdentity {
	return taskIdentity{
		SessionID:    "11111111-1111-4111-a111-111111111111",
		RequestSetID: "22222222-2222-4222-a222-222222222222",
		BusinessID:   "33333333-3333-4333-a333-333333333333",
		BeginAt:      1700000000000,
	}
}

func decodeRequestBody(t *testing.T, raw []byte) requestBody {
	t.Helper()

	var body requestBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("body is not valid JSON: %v", err)
	}

	return body
}

func TestBuildRequestBodyShape(t *testing.T) {
	content := "hello qoder"
	oaiReq := &openai.Request{
		Model: "fast",
		Messages: []openai.Message{
			{Role: "system", Content: openai.MessageContent{Content: strPtr("be terse")}},
			{Role: "user", Content: openai.MessageContent{Content: &content}},
		},
		Tools: []openai.Tool{{Type: "function"}},
	}

	task := testTask()

	raw, err := buildRequestBody(oaiReq, nil, task)
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("body is not valid JSON: %v", err)
	}

	for _, key := range []string{
		"request_id", "chat_record_id", "request_set_id", "session_id",
		"stream", "chat_task", "is_reply", "is_retry", "source", "version",
		"session_type", "agent_id", "task_id", "messages", "tools",
		"parameters", "chat_context", "model_config", "business",
	} {
		if _, ok := body[key]; !ok {
			t.Errorf("body is missing required field %q", key)
		}
	}

	parsed := decodeRequestBody(t, raw)

	if !parsed.Stream {
		t.Error("stream must be true")
	}

	if parsed.SessionType != sessionTypeCLI {
		t.Errorf("session_type = %q, want %q", parsed.SessionType, sessionTypeCLI)
	}

	// The task identity must survive, while the per-call ids stay fresh.
	if parsed.SessionID != task.SessionID || parsed.RequestSetID != task.RequestSetID {
		t.Errorf("task identity lost: session=%q set=%q", parsed.SessionID, parsed.RequestSetID)
	}

	if parsed.Business.ID != task.BusinessID || parsed.Business.BeginAt != task.BeginAt {
		t.Errorf("business identity lost: %+v", parsed.Business)
	}

	if parsed.RequestID == "" || parsed.ChatRecordID == "" {
		t.Error("per-call ids must be set")
	}

	if parsed.RequestID == parsed.SessionID || parsed.ChatRecordID == parsed.RequestSetID {
		t.Error("per-call ids must not reuse the task identity")
	}

	if parsed.ModelConfig.Key != "fast" || parsed.ModelConfig.Source != "system" {
		t.Errorf("model_config = %+v, want fast/system", parsed.ModelConfig)
	}

	if parsed.ChatContext.Text != content {
		t.Errorf("chat_context.text = %q, want %q", parsed.ChatContext.Text, content)
	}

	if len(parsed.Tools) == 0 || string(parsed.Tools) == "[]" {
		t.Error("tools must be carried through")
	}
}

func TestBuildRequestBodyUsesCatalogModel(t *testing.T) {
	oaiReq := &openai.Request{
		Model:    "fast",
		Messages: []openai.Message{{Role: "user", Content: openai.MessageContent{Content: strPtr("hi")}}},
	}

	model := &CatalogModel{
		ID:              "fast",
		Source:          "app",
		IsReasoning:     true,
		MaxOutputTokens: 4096,
		ContextOptions: map[string]ContextOption{
			"200K": {TokenCount: 200000, IsDefault: true},
			"1M":   {TokenCount: 1000000},
		},
	}

	raw, err := buildRequestBody(oaiReq, model, testTask())
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	body := decodeRequestBody(t, raw)

	if body.ModelConfig.Source != "app" {
		t.Errorf("model_config.source = %q, want app", body.ModelConfig.Source)
	}

	if !body.ModelConfig.IsReasoning {
		t.Error("a reasoning model must be marked as reasoning even without an explicit effort")
	}

	if got := body.Parameters["max_tokens"]; got != float64(4096) {
		t.Errorf("max_tokens = %v, want the catalog bound 4096", got)
	}

	if body.ModelConfig.ContextConfig == nil {
		t.Fatal("context_config must be written when exactly one tier is default")
	}

	// A request asking for more than the model can produce is clamped.
	oaiReq.MaxCompletionTokens = strPtrInt64(100000)

	raw, err = buildRequestBody(oaiReq, model, testTask())
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	if got := decodeRequestBody(t, raw).Parameters["max_tokens"]; got != float64(4096) {
		t.Errorf("max_tokens = %v, want it clamped to 4096", got)
	}
}

func TestBuildRequestBodyOmitsAmbiguousContextConfig(t *testing.T) {
	oaiReq := &openai.Request{
		Model:    "fast",
		Messages: []openai.Message{{Role: "user"}},
	}

	model := &CatalogModel{
		ID: "fast",
		ContextOptions: map[string]ContextOption{
			"200K": {TokenCount: 200000, IsDefault: true},
			"400K": {TokenCount: 400000, IsDefault: true},
		},
	}

	raw, err := buildRequestBody(oaiReq, model, testTask())
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	if got := decodeRequestBody(t, raw).ModelConfig.ContextConfig; got != nil {
		t.Errorf("context_config = %v, want it omitted when two tiers are default", got)
	}
}

func TestBuildRequestBodyParameters(t *testing.T) {
	temperature := 0.25
	topP := 0.9

	tests := []struct {
		name       string
		req        *openai.Request
		model      *CatalogModel
		wantMax    float64
		wantReason string
	}{
		{
			name:    "default max tokens",
			req:     &openai.Request{Model: "fast", Messages: []openai.Message{{Role: "user"}}},
			wantMax: defaultMaxToken,
		},
		{
			name: "max completion tokens wins over max tokens",
			req: &openai.Request{
				Model:               "fast",
				Messages:            []openai.Message{{Role: "user"}},
				MaxCompletionTokens: strPtrInt64(4096),
				MaxTokens:           strPtrInt64(1024),
			},
			wantMax: 4096,
		},
		{
			name: "reasoning effort marks the request as reasoning",
			req: &openai.Request{
				Model:           "fast",
				Messages:        []openai.Message{{Role: "user"}},
				ReasoningEffort: "high",
			},
			wantMax:    defaultMaxToken,
			wantReason: "high",
		},
		{
			name: "reasoning effort none disables reasoning",
			req: &openai.Request{
				Model:           "fast",
				Messages:        []openai.Message{{Role: "user"}},
				ReasoningEffort: "none",
			},
			model:      &CatalogModel{ID: "fast", IsReasoning: true},
			wantMax:    defaultMaxToken,
			wantReason: "none",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Temperature = &temperature
			tc.req.TopP = &topP

			raw, err := buildRequestBody(tc.req, tc.model, testTask())
			if err != nil {
				t.Fatalf("buildRequestBody returned error: %v", err)
			}

			body := decodeRequestBody(t, raw)

			if got := body.Parameters["max_tokens"]; got != tc.wantMax {
				t.Errorf("max_tokens = %v, want %v", got, tc.wantMax)
			}

			if body.Parameters["temperature"] != temperature {
				t.Errorf("temperature = %v, want %v", body.Parameters["temperature"], temperature)
			}

			if body.Parameters["top_p"] != topP {
				t.Errorf("top_p = %v, want %v", body.Parameters["top_p"], topP)
			}

			effort, _ := body.Parameters["reasoning_effort"].(string)
			if effort != tc.wantReason {
				t.Errorf("reasoning_effort = %q, want %q", effort, tc.wantReason)
			}

			wantReasoning := tc.wantReason != "none" && (tc.wantReason != "" || (tc.model != nil && tc.model.IsReasoning))
			if body.ModelConfig.IsReasoning != wantReasoning {
				t.Errorf("model_config.is_reasoning = %v, want %v", body.ModelConfig.IsReasoning, wantReasoning)
			}
		})
	}
}

func TestBuildRequestBodyStopAndModelFallback(t *testing.T) {
	single := "STOP"
	req := &openai.Request{
		Messages: []openai.Message{{Role: "user"}},
		Stop:     &openai.Stop{Stop: &single},
	}

	raw, err := buildRequestBody(req, nil, testTask())
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	body := decodeRequestBody(t, raw)

	if body.ModelConfig.Key != "auto" {
		t.Errorf("empty model must fall back to auto, got %q", body.ModelConfig.Key)
	}

	stop, ok := body.Parameters["stop"].([]any)
	if !ok || len(stop) != 1 || stop[0] != single {
		t.Errorf("stop = %v, want [%q]", body.Parameters["stop"], single)
	}

	multi := &openai.Request{
		Model:    "fast",
		Messages: []openai.Message{{Role: "user"}},
		Stop:     &openai.Stop{MultipleStop: []string{"a", "b"}},
	}

	raw, err = buildRequestBody(multi, nil, testTask())
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	stop, ok = decodeRequestBody(t, raw).Parameters["stop"].([]any)
	if !ok || len(stop) != 2 {
		t.Errorf("stop = %v, want two entries", stop)
	}
}

func TestBuildRequestBodyBoundsTheContextEcho(t *testing.T) {
	content := strings.Repeat("中", contextEchoMaxRunes+500)
	req := &openai.Request{
		Model:    "fast",
		Messages: []openai.Message{{Role: "user", Content: openai.MessageContent{Content: &content}}},
	}

	raw, err := buildRequestBody(req, nil, testTask())
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	body := decodeRequestBody(t, raw)

	if got := len([]rune(body.ChatContext.Text)); got != contextEchoMaxRunes {
		t.Errorf("chat_context.text has %d runes, want %d", got, contextEchoMaxRunes)
	}

	if got := len([]rune(body.ChatContext.Extra.OriginalContent)); got != contextEchoMaxRunes {
		t.Errorf("originalContent has %d runes, want %d", got, contextEchoMaxRunes)
	}

	if got := len([]rune(body.Business.Name)); got != businessNameMax {
		t.Errorf("business.name has %d runes, want %d", got, businessNameMax)
	}

	if !json.Valid(raw) {
		t.Error("body must stay valid JSON")
	}
}

func TestBuildRequestBodyRejectsNil(t *testing.T) {
	if _, err := buildRequestBody(nil, nil, testTask()); err == nil {
		t.Fatal("expected an error for a nil request")
	}
}

func TestLastAndOpeningUserText(t *testing.T) {
	first := "hello "
	second := "world"
	req := &openai.Request{
		Model: "fast",
		Messages: []openai.Message{
			{Role: "system", Content: openai.MessageContent{Content: strPtr("system")}},
			{Role: "user", Content: openai.MessageContent{Content: strPtr("opening question")}},
			{Role: "assistant", Content: openai.MessageContent{Content: strPtr("assistant")}},
			{Role: "user", Content: openai.MessageContent{MultipleContent: []openai.MessageContentPart{
				{Type: "text", Text: &first},
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: "https://example.com/a.png"}},
				{Type: "text", Text: &second},
			}}},
		},
	}

	if got := lastUserText(req); got != "hello world" {
		t.Errorf("lastUserText = %q, want %q", got, "hello world")
	}

	if got := openingUserText(req); got != "opening question" {
		t.Errorf("openingUserText = %q, want %q", got, "opening question")
	}

	empty := &openai.Request{Model: "fast", Messages: []openai.Message{{Role: "assistant"}}}
	if got := lastUserText(empty); got != "" {
		t.Errorf("lastUserText = %q, want empty", got)
	}

	if got := openingUserText(empty); got != "" {
		t.Errorf("openingUserText = %q, want empty", got)
	}
}

func TestUnwrapEnvelope(t *testing.T) {
	tests := []struct {
		name    string
		data    string
		want    string
		wantErr bool
		skip    bool
	}{
		{
			name: "inner payload",
			data: `{"statusCodeValue":200,"body":"{\"choices\":[]}"}`,
			want: `{"choices":[]}`,
		},
		{
			name: "done marker passthrough",
			data: `[DONE]`,
			want: `[DONE]`,
		},
		{
			name: "done marker inside envelope",
			data: `{"statusCodeValue":200,"body":"[DONE]"}`,
			want: `[DONE]`,
		},
		{
			name: "empty body is skipped",
			data: `{"statusCodeValue":200,"body":"  "}`,
			skip: true,
		},
		{
			name:    "upstream error status",
			data:    `{"statusCodeValue":403,"body":"{\"code\":\"101\"}"}`,
			wantErr: true,
		},
		{
			name:    "string status is still an error",
			data:    `{"statusCodeValue":"403","body":"{\"code\":\"101\"}"}`,
			wantErr: true,
		},
		{
			name: "non envelope frame passthrough",
			data: `{"choices":[]}`,
			want: `{"choices":[]}`,
		},
		{
			name: "usage only frame passthrough",
			data: `{"usage":{"prompt_tokens":1}}`,
			want: `{"usage":{"prompt_tokens":1}}`,
		},
		{
			name: "timing metadata frame is dropped",
			data: `{"firstTokenDuration":12,"totalDuration":34,"serverDuration":56}`,
			skip: true,
		},
		{
			name: "notification body is dropped",
			data: `{"statusCodeValue":200,"body":"[NOTIFICATIONS]#{\"notifications\":[]}"}`,
			skip: true,
		},
		{
			name: "not-exceed-quota marker is dropped",
			data: `{"statusCodeValue":200,"body":"[NOT_EXCEED_QUOTA]"}`,
			skip: true,
		},
		{
			name:    "exceed-quota marker is a failure",
			data:    `{"statusCodeValue":200,"body":"[EXCEED_QUOTA] daily limit"}`,
			wantErr: true,
		},
		{
			name: "envelope wrapping a non chunk json body is dropped",
			data: `{"statusCodeValue":200,"body":"{\"notifications\":[]}"}`,
			skip: true,
		},
		{
			name:    "inner frame with only a code is a failure",
			data:    `{"statusCodeValue":200,"body":"{\"code\":10605,\"message\":\"queued\"}"}`,
			wantErr: true,
		},
		{
			name:    "inner frame with errorCode is a failure",
			data:    `{"statusCodeValue":200,"body":"{\"errorCode\":\"110\",\"message\":\"daily cap\"}"}`,
			wantErr: true,
		},
		{
			name: "inner frame with a zero code is dropped",
			data: `{"statusCodeValue":200,"body":"{\"code\":0,\"message\":\"ok\"}"}`,
			skip: true,
		},
		{
			name: "inner completion frame with a code stays a chunk",
			data: `{"statusCodeValue":200,"body":"{\"code\":0,\"choices\":[]}"}`,
			want: `{"code":0,"choices":[]}`,
		},
		{
			name: "non json frame is dropped",
			data: `ping`,
			skip: true,
		},
		{
			name: "empty frame is dropped",
			data: `   `,
			skip: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := unwrapEnvelope([]byte(tc.data))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}

				return
			}

			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}

			if tc.skip {
				if len(got) != 0 {
					t.Fatalf("expected the frame to be skipped, got %q", got)
				}

				return
			}

			if string(got) != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestUnwrapEnvelopeStripsFalsyErrorSentinel(t *testing.T) {
	got, err := unwrapEnvelope([]byte(`{"choices":[{"index":0}],"error":false}`))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if bytesContain(got, []byte(`"error"`)) {
		t.Errorf("the falsy error sentinel must be stripped, got %q", got)
	}

	if !bytesContain(got, []byte(`"choices"`)) {
		t.Errorf("the chunk content must survive, got %q", got)
	}
}

func TestUnwrapEnvelopeNormalizesCacheWriteUsage(t *testing.T) {
	frame := `{"choices":[],"usage":{"prompt_tokens":10,"prompt_tokens_details":{"cached_tokens":2,"cache_write_tokens":3}}}`

	got, err := unwrapEnvelope([]byte(frame))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if bytesContain(got, []byte(cacheWriteField)) {
		t.Errorf("the Qoder spelling must be renamed, got %q", got)
	}

	if !bytesContain(got, []byte("write_cached_tokens")) {
		t.Errorf("the decoder spelling must be present, got %q", got)
	}
}

func TestUpstreamErrorClassification(t *testing.T) {
	tests := []struct {
		name       string
		status     int
		body       string
		wantKind   failureKind
		wantStatus int
		wantAuth   bool
	}{
		{"401 is auth", 401, `{}`, failureAuth, 401, true},
		{"signature invalid is auth", 403, `{"code":"101"}`, failureAuth, 401, true},
		{"auth code is auth", 403, `{"code":"105"}`, failureAuth, 401, true},
		{"session expired is auth", 200, `{"code":"12153"}`, failureAuth, 401, true},
		{"queue is throttle", 403, `{"code":"10605","isQueued":true}`, failureThrottle, 429, false},
		{"queue markers are throttle", 200, `{"message":"{\"queueCount\":12}"}`, failureThrottle, 429, false},
		{"429 is throttle", 429, `{}`, failureThrottle, 429, false},
		{"daily cap is quota", 403, `{"code":"110"}`, failureQuota, 402, false},
		{"quota exhausted is quota", 403, `{"code":"112"}`, failureQuota, 402, false},
		{"provider failure is transient", 418, `{}`, failureTransient, 502, false},
		{"server error is transient", 503, `{}`, failureTransient, 502, false},
		{"bad request stays", 400, `{"code":"406"}`, failureOther, 400, false},
		{"inner failure becomes a gateway error", 200, `{"code":"999"}`, failureOther, 502, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := &upstreamError{status: tc.status, body: tc.body}

			if got := err.kind(); got != tc.wantKind {
				t.Errorf("kind = %v, want %v", got, tc.wantKind)
			}

			if got := err.mappedStatus(); got != tc.wantStatus {
				t.Errorf("mappedStatus = %d, want %d", got, tc.wantStatus)
			}

			if got := err.isAuthFailure(); got != tc.wantAuth {
				t.Errorf("isAuthFailure = %v, want %v", got, tc.wantAuth)
			}

			if got := isAuthStatus(tc.status, []byte(tc.body)); got != tc.wantAuth {
				t.Errorf("isAuthStatus = %v, want %v", got, tc.wantAuth)
			}
		})
	}
}

func TestUpstreamErrorRetryAfter(t *testing.T) {
	err := &upstreamError{status: 403, body: `{"code":"10605","message":"{\"retryAfterSeconds\":30}"}`}

	if got := err.retryAfterSeconds(); got != 30 {
		t.Errorf("retryAfterSeconds = %d, want 30", got)
	}

	if got := (&upstreamError{status: 403, body: `{}`}).retryAfterSeconds(); got != 0 {
		t.Errorf("retryAfterSeconds = %d, want 0", got)
	}
}

func TestUpstreamErrorMessage(t *testing.T) {
	err := &upstreamError{status: 403, body: strings.Repeat("x", 2000)}
	msg := err.Error()

	if !strings.Contains(msg, "403") {
		t.Errorf("message must carry the status, got %q", msg)
	}

	if !strings.Contains(msg, "truncated") {
		t.Errorf("long bodies must be truncated, got %d chars", len(msg))
	}
}

func TestQoderEncodeRoundTrip(t *testing.T) {
	for _, plain := range []string{"", "a", "ab", "abc", strings.Repeat("hello qoder ", 100), "中文内容"} {
		encoded := qoderEncode([]byte(plain))

		if len(encoded) == 0 && plain != "" {
			t.Fatalf("encoding of %q produced no output", plain)
		}

		decoded, err := qoderDecode(encoded)
		if err != nil {
			t.Fatalf("qoderDecode failed for %q: %v", plain, err)
		}

		if string(decoded) != plain {
			t.Errorf("round trip = %q, want %q", decoded, plain)
		}
	}
}

func TestQoderEncodeUsesCustomAlphabet(t *testing.T) {
	encoded := qoderEncode([]byte("hello"))

	for _, c := range encoded {
		if !strings.ContainsRune(customAlphabet+string(customPad), rune(c)) {
			t.Fatalf("encoded output contains %q, which is outside the custom alphabet", c)
		}
	}
}

func TestQoderDecodeRejectsForeignInput(t *testing.T) {
	if _, err := qoderDecode([]byte("!!!not encoded!!!")); err == nil {
		t.Fatal("expected an error for input outside the custom alphabet")
	}
}

func TestParseCatalog(t *testing.T) {
	payload := []byte(`{
	  "assistant": [
	    {"key":"fast","enable":true,"display_name":"Fast","source":"system","is_reasoning":true,
	     "max_input_tokens":200000,"max_output_tokens":4096,"is_vl":true,
	     "context_config":{"200K":{"token_count":200000,"is_default":true},"1M":{"token_count":1000000}}},
	    {"key":"disabled","enable":false}
	  ],
	  "app": [
	    {"key":"fast","enable":true,"source":"app"},
	    {"key":"appmodel","enable":true,"source":"app","thinking_config":{"disabled":{"is_default":true}}}
	  ],
	  "service_account": [{"key":"ignored","enable":true}]
	}`)

	models, err := parseCatalog(payload)
	if err != nil {
		t.Fatalf("parseCatalog returned error: %v", err)
	}

	if len(models) != 2 {
		t.Fatalf("got %d models, want 2", len(models))
	}

	fast := models[0]
	if fast.ID != "fast" || fast.Source != "system" || fast.DisplayName != "Fast" {
		t.Errorf("first model = %+v, want the assistant entry", fast)
	}

	if !fast.IsReasoning || !fast.SupportsImages || fast.MaxOutputTokens != 4096 {
		t.Errorf("fast metadata = %+v", fast)
	}

	if len(fast.ContextOptions) != 2 || !fast.ContextOptions["200K"].IsDefault {
		t.Errorf("context options = %+v", fast.ContextOptions)
	}

	// The app copy must not overwrite the assistant entry, and a new app-only
	// model must still be discovered.
	if models[1].ID != "appmodel" || models[1].Source != "app" {
		t.Errorf("second model = %+v, want the app-only entry", models[1])
	}

	if models[1].IsReasoning {
		t.Error("a thinking_config that defaults to disabled must clear the reasoning flag")
	}
}

func TestParseCatalogRejectsUnusablePayloads(t *testing.T) {
	if _, err := parseCatalog([]byte("not json")); err == nil {
		t.Error("expected an error for a non-JSON payload")
	}

	if _, err := parseCatalog([]byte(`{"assistant":[{"key":"fast","enable":false}]}`)); err == nil {
		t.Error("expected an error when no model is enabled")
	}
}

func TestTaskRegistryGroupsATurn(t *testing.T) {
	registry := newTaskRegistry()

	first := registry.resolve("cred-1", "fast", "opening question")
	second := registry.resolve("cred-1", "fast", "opening question")

	if first != second {
		t.Errorf("a tool loop must reuse one identity, got %+v then %+v", first, second)
	}

	if first.SessionID == "" || first.RequestSetID == "" || first.BusinessID == "" || first.BeginAt == 0 {
		t.Errorf("identity is incomplete: %+v", first)
	}

	if other := registry.resolve("cred-1", "fast", "another question"); other.SessionID == first.SessionID {
		t.Error("a different conversation must get its own identity")
	}

	if other := registry.resolve("cred-2", "fast", "opening question"); other.SessionID == first.SessionID {
		t.Error("a different credential must get its own identity")
	}

	if other := registry.resolve("cred-1", "auto", "opening question"); other.SessionID == first.SessionID {
		t.Error("a different model must get its own identity")
	}
}

func TestTaskRegistryStaysBounded(t *testing.T) {
	registry := newTaskRegistry()

	for i := range taskRegistryMax + 10 {
		registry.resolve("cred", "fast", fmt.Sprintf("question %d", i))
	}

	registry.mu.Lock()
	size := len(registry.entries)
	registry.mu.Unlock()

	if size > taskRegistryMax {
		t.Errorf("registry holds %d entries, want at most %d", size, taskRegistryMax)
	}
}

func TestParseSSEBody(t *testing.T) {
	raw := "data:{\"statusCodeValue\":200,\"body\":\"{}\"}\n\ndata: [DONE]\n"

	events, err := parseSSEBody([]byte(raw))
	if err != nil {
		t.Fatalf("parseSSEBody returned error: %v", err)
	}

	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}

	if string(events[1].Data) != "[DONE]" {
		t.Errorf("second event = %q, want [DONE]", events[1].Data)
	}

	if !hasDoneMarker(events) {
		t.Error("hasDoneMarker must see the terminator")
	}
}

func TestParseSSEBodyHandlesCRLFAndSkipsNoise(t *testing.T) {
	raw := "event: message\r\ndata:{\"choices\":[]}\r\n\r\n: comment\r\ndata:\r\ndata: [DONE]\r\n"

	events, err := parseSSEBody([]byte(raw))
	if err != nil {
		t.Fatalf("parseSSEBody returned error: %v", err)
	}

	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}

	for _, event := range events {
		if strings.HasSuffix(string(event.Data), "\r") {
			t.Errorf("event data must not keep a carriage return: %q", event.Data)
		}
	}
}

func TestParseSSEBodyRejectsEmpty(t *testing.T) {
	if _, err := parseSSEBody([]byte("event: ping\n\n")); err == nil {
		t.Fatal("expected an error for a body without data frames")
	}
}

func TestHasDoneMarker(t *testing.T) {
	if hasDoneMarker([]*httpclient.StreamEvent{{Data: []byte(`{"choices":[]}`)}}) {
		t.Error("a stream without the terminator must not report one")
	}

	if !hasDoneMarker([]*httpclient.StreamEvent{nil, {Data: []byte(" [DONE] ")}}) {
		t.Error("the terminator must be detected even with padding")
	}
}

func TestSignaturePath(t *testing.T) {
	tests := map[string]string{
		"https://gateway.qoder.com.cn/algo/api/v2/service/pro/sse/agent_chat_generation": "/api/v2/service/pro/sse/agent_chat_generation",
		"https://gateway.qoder.com.cn/algo/api/v2/model/list?Encode=1":                   "/api/v2/model/list",
		"https://gateway.qoder.com.cn/api/v2/model/list":                                 "/api/v2/model/list",
		"https://gateway.qoder.com.cn":                                                   "/",
		"https://gateway.qoder.com.cn/":                                                  "/",
		"://bad url":                                                                     "/",
	}

	for input, want := range tests {
		if got := signaturePath(input); got != want {
			t.Errorf("signaturePath(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestBuildCosyHeaders(t *testing.T) {
	creds := &patCredentials{UserID: "user-1", JobToken: "job-token", Name: "Tester", Email: "t@example.com"}
	body := []byte(`{"request_id":"x"}`)
	rawURL := "https://gateway.qoder.com.cn/algo/api/v2/service/pro/sse/agent_chat_generation"

	headers, err := buildCosyHeaders(body, rawURL, creds, true)
	if err != nil {
		t.Fatalf("buildCosyHeaders returned error: %v", err)
	}

	auth := headers.Get("Authorization")
	if !strings.HasPrefix(auth, "Bearer COSY.") {
		t.Fatalf("Authorization = %q, want a COSY bearer", auth)
	}

	parts := strings.Split(strings.TrimPrefix(auth, "Bearer "), ".")
	if len(parts) != 3 {
		t.Fatalf("COSY bearer must carry 3 segments, got %d", len(parts))
	}

	if headers.Get("Cosy-User") != creds.UserID {
		t.Errorf("Cosy-User = %q, want %q", headers.Get("Cosy-User"), creds.UserID)
	}

	if headers.Get("Cosy-Sigpath") != "/api/v2/service/pro/sse/agent_chat_generation" {
		t.Errorf("Cosy-Sigpath = %q", headers.Get("Cosy-Sigpath"))
	}

	if headers.Get("Cosy-Bodylength") != "18" {
		t.Errorf("Cosy-Bodylength = %q, want 18", headers.Get("Cosy-Bodylength"))
	}

	if headers.Get("Cosy-Machinehostname") == "" {
		t.Error("the inference request must carry Cosy-Machinehostname")
	}

	if headers.Get("Cosy-Machineid") != headers.Get("Cosy-Machinetoken") {
		t.Error("machine id and token must be presented as a pair")
	}

	// The signature must be reproducible from the headers the request actually carries.
	payloadB64 := parts[1]
	want := md5Hex(
		payloadB64, "\n",
		headers.Get("Cosy-Key"), "\n",
		headers.Get("Cosy-Date"), "\n",
		string(body), "\n",
		headers.Get("Cosy-Sigpath"),
	)

	if parts[2] != want {
		t.Errorf("signature = %q, want %q", parts[2], want)
	}

	payloadJSON, err := base64.StdEncoding.DecodeString(payloadB64)
	if err != nil {
		t.Fatalf("payload is not base64: %v", err)
	}

	var payload cosyPayload
	if err := json.Unmarshal(payloadJSON, &payload); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}

	if payload.Version != cosyPayloadVer || payload.CosyVersion != cosyVersion || payload.RequestID == "" {
		t.Errorf("payload = %+v", payload)
	}

	infoBytes, err := base64.StdEncoding.DecodeString(payload.Info)
	if err != nil {
		t.Fatalf("payload.info is not base64: %v", err)
	}

	if len(infoBytes) == 0 || len(infoBytes)%aes.BlockSize != 0 {
		t.Errorf("payload.info ciphertext length %d is not a positive block multiple", len(infoBytes))
	}

	if _, err := base64.StdEncoding.DecodeString(headers.Get("Cosy-Key")); err != nil {
		t.Errorf("Cosy-Key is not base64: %v", err)
	}
}

func TestBuildCosyHeadersOmitsHostnameForNonInference(t *testing.T) {
	creds := &patCredentials{UserID: "user-1", JobToken: "job-token"}
	rawURL := "https://gateway.qoder.com.cn/algo/api/v2/model/list"

	headers, err := buildCosyHeaders(nil, rawURL, creds, false)
	if err != nil {
		t.Fatalf("buildCosyHeaders returned error: %v", err)
	}

	if got := headers.Get("Cosy-Machinehostname"); got != "" {
		t.Errorf("Cosy-Machinehostname = %q, want it absent outside the inference stream", got)
	}

	if got := headers.Get("Cosy-Bodylength"); got != "0" {
		t.Errorf("Cosy-Bodylength = %q, want 0 for an empty body", got)
	}
}

func TestBuildCosyHeadersUsesFreshMaterialEachCall(t *testing.T) {
	creds := &patCredentials{UserID: "user-1", JobToken: "job-token"}
	body := []byte(`{}`)
	rawURL := "https://gateway.qoder.com.cn/algo/api/v2/service/pro/sse/agent_chat_generation"

	first, err := buildCosyHeaders(body, rawURL, creds, true)
	if err != nil {
		t.Fatalf("first call failed: %v", err)
	}

	second, err := buildCosyHeaders(body, rawURL, creds, true)
	if err != nil {
		t.Fatalf("second call failed: %v", err)
	}

	if first.Get("Cosy-Key") == second.Get("Cosy-Key") {
		t.Error("each request must use a fresh AES key")
	}

	if first.Get("X-Request-Id") == second.Get("X-Request-Id") {
		t.Error("each request must use a fresh request id")
	}
}

func TestBuildCosyHeadersRejectsIncompleteCredentials(t *testing.T) {
	rawURL := "https://gateway.qoder.com.cn/algo/api/v2/service/pro/sse/agent_chat_generation"

	if _, err := buildCosyHeaders([]byte("{}"), rawURL, nil, true); err == nil {
		t.Error("expected an error for nil credentials")
	}

	if _, err := buildCosyHeaders([]byte("{}"), rawURL, &patCredentials{JobToken: "t"}, true); err == nil {
		t.Error("expected an error for an empty user id")
	}

	if _, err := buildCosyHeaders([]byte("{}"), rawURL, &patCredentials{UserID: "u"}, true); err == nil {
		t.Error("expected an error for an empty job token")
	}
}

func TestDeriveIDShape(t *testing.T) {
	uuidV4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-a[0-9a-f]{3}-[0-9a-f]{12}$`)

	for _, uid := range []string{"user-1", "", "01a26a10-70ed-79e7-8a68-3b74c2c6e1d4"} {
		got := deriveID(uid, cosyMachineSalt)
		if !uuidV4.MatchString(got) {
			t.Errorf("deriveID(%q) = %q, want a v4-shaped uuid", uid, got)
		}

		if again := deriveID(uid, cosyMachineSalt); again != got {
			t.Errorf("deriveID(%q) must be stable, got %q then %q", uid, got, again)
		}
	}

	if deriveID("u", "machine") == deriveID("u", "hostname") {
		t.Error("different salts must produce different ids")
	}
}

func TestDeriveMachineHostname(t *testing.T) {
	got := deriveMachineHostname("user-1")
	if !regexp.MustCompile(`^DESKTOP-[0-9A-F]{7}$`).MatchString(got) {
		t.Errorf("deriveMachineHostname = %q, want DESKTOP-<7 hex upper>", got)
	}

	if deriveMachineHostname("") == "" {
		t.Error("an anonymous uid must still yield a hostname")
	}
}

func TestRandomHelpers(t *testing.T) {
	uuid := randomUUID()
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(uuid) {
		t.Errorf("randomUUID = %q, want an RFC 4122 v4 uuid", uuid)
	}

	if randomUUID() == uuid {
		t.Error("randomUUID must not repeat")
	}

	key := randomHex(8)
	if len(key) != 16 {
		t.Errorf("randomHex(8) = %q, want 16 hex chars", key)
	}

	if _, err := hex.DecodeString(key); err != nil {
		t.Errorf("randomHex must return hex: %v", err)
	}
}

func TestAESEncryptRoundTrip(t *testing.T) {
	key := "0123456789abcdef"
	plaintext := `{"uid":"u","security_oauth_token":"t"}`

	encoded, err := aesEncryptCBCBase64(plaintext, key)
	if err != nil {
		t.Fatalf("aesEncryptCBCBase64 returned error: %v", err)
	}

	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("ciphertext is not base64: %v", err)
	}

	if len(raw)%aes.BlockSize != 0 {
		t.Fatalf("ciphertext length %d is not a block multiple", len(raw))
	}

	decrypted, err := aesDecryptForTest(raw, key)
	if err != nil {
		t.Fatalf("failed to decrypt: %v", err)
	}

	if string(decrypted) != plaintext {
		t.Errorf("round trip = %q, want %q", decrypted, plaintext)
	}
}

func TestAESEncryptRejectsBadKey(t *testing.T) {
	if _, err := aesEncryptCBCBase64("x", "short"); err == nil {
		t.Fatal("expected an error for a key that is not 16 bytes")
	}
}

func TestPKCS7Pad(t *testing.T) {
	tests := []struct {
		input     string
		blockSize int
		wantLen   int
		wantPad   byte
	}{
		{"", 16, 16, 16},
		{"a", 16, 16, 15},
		{strings.Repeat("a", 15), 16, 16, 1},
		{strings.Repeat("a", 16), 16, 32, 16},
	}

	for _, tc := range tests {
		got := pkcs7Pad([]byte(tc.input), tc.blockSize)
		if len(got) != tc.wantLen {
			t.Errorf("pkcs7Pad(%d bytes) length = %d, want %d", len(tc.input), len(got), tc.wantLen)
		}

		if got[len(got)-1] != tc.wantPad {
			t.Errorf("pkcs7Pad(%d bytes) pad byte = %d, want %d", len(tc.input), got[len(got)-1], tc.wantPad)
		}
	}
}

func TestMachineOSFor(t *testing.T) {
	tests := map[string]string{
		"darwin/arm64":  "aarch64_darwin",
		"darwin/amd64":  "x86_64_darwin",
		"linux/arm64":   "aarch64_linux",
		"linux/amd64":   "x86_64_linux",
		"windows/amd64": "x86_64_win32",
		"windows/arm64": "x86_64_win32",
	}

	for input, want := range tests {
		parts := strings.Split(input, "/")
		if got := machineOSFor(parts[0], parts[1]); got != want {
			t.Errorf("machineOSFor(%q) = %q, want %q", input, got, want)
		}
	}

	if machineOS() == "" {
		t.Error("machineOS must describe this host")
	}
}

func TestResolveCredentialType(t *testing.T) {
	tests := []struct {
		name       string
		configured CredentialType
		key        string
		want       CredentialType
	}{
		{"auto service account", CredentialAuto, "sa-abc", CredentialServiceAccount},
		{"auto personal token", CredentialAuto, "pt-abc", CredentialPersonalAccessToken},
		{"auto unknown defaults to service account", CredentialAuto, "zzz", CredentialServiceAccount},
		{"auto empty defaults to service account", CredentialAuto, "", CredentialServiceAccount},
		{"auto trims whitespace", CredentialAuto, "  sa-abc  ", CredentialServiceAccount},
		{"explicit overrides prefix", CredentialPersonalAccessToken, "sa-abc", CredentialPersonalAccessToken},
		{"explicit service account", CredentialServiceAccount, "pt-abc", CredentialServiceAccount},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveCredentialType(tc.configured, tc.key); got != tc.want {
				t.Errorf("resolveCredentialType = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCredentialIDHidesTheKey(t *testing.T) {
	id := credentialID("sa-super-secret")

	if strings.Contains(id, "secret") {
		t.Error("the credential id must not contain the key")
	}

	if len(id) != 64 {
		t.Errorf("credential id length = %d, want 64 hex chars", len(id))
	}

	if credentialID("sa-super-secret") != id {
		t.Error("the credential id must be stable")
	}

	if credentialID("sa-other") == id {
		t.Error("different keys must get different ids")
	}
}

func TestDeriveIdentityURL(t *testing.T) {
	tests := map[string]string{
		"https://gateway.qoder.com.cn":            "https://openapi.qoder.com.cn",
		"https://gateway.qoder.com.cn/":           "https://openapi.qoder.com.cn",
		"https://gateway.qoder.com.cn/algo/":      "https://openapi.qoder.com.cn",
		"https://api3.qoder.sh":                   "https://openapi.qoder.sh",
		"https://api.qoder.sh":                    "https://openapi.qoder.sh",
		"https://gateway.qoder.com.cn:8443":       "https://openapi.qoder.com.cn:8443",
		"https://my-gateway.vpc.qoder.com.cn":     "https://openapi.qoder.com.cn",
		"https://proxy.internal.example.com:9000": "https://proxy.internal.example.com:9000",
	}

	for input, want := range tests {
		if got := DeriveIdentityURL(input); got != want {
			t.Errorf("DeriveIdentityURL(%q) = %q, want %q", input, got, want)
		}
	}
}

func TestUnwrapEventsDropsEmptyFrames(t *testing.T) {
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"statusCodeValue":200,"body":"{\"choices\":[]}"}`)},
		{Data: []byte(`{"statusCodeValue":200,"body":""}`)},
		nil,
		{Data: []byte(doneMarker)},
	}

	got, err := unwrapEvents(events)
	if err != nil {
		t.Fatalf("unwrapEvents returned error: %v", err)
	}

	if len(got) != 2 {
		t.Fatalf("got %d events, want 2", len(got))
	}
}

func TestUnwrapEventsPropagatesUpstreamError(t *testing.T) {
	events := []*httpclient.StreamEvent{
		{Data: []byte(`{"statusCodeValue":403,"body":"{\"code\":\"101\"}"}`)},
	}

	_, err := unwrapEvents(events)
	if err == nil {
		t.Fatal("expected an error for a failing envelope")
	}

	var upstream *upstreamError
	if !errors.As(err, &upstream) {
		t.Fatalf("error must be an upstreamError, got %T", err)
	}

	if !upstream.isAuthFailure() {
		t.Error("code 101 must classify as an auth failure")
	}
}

func TestTruncateForError(t *testing.T) {
	if got := truncateForError([]byte("short")); got != "short" {
		t.Errorf("short input = %q, want unchanged", got)
	}

	long := strings.Repeat("x", 1000)
	got := truncateForError([]byte(long))

	if len(got) >= len(long) {
		t.Error("long input must be truncated")
	}

	if !strings.Contains(got, "truncated") {
		t.Error("truncated output must say so")
	}
}

func TestFirstNonEmpty(t *testing.T) {
	if got := firstNonEmpty("", "", "b", "c"); got != "b" {
		t.Errorf("firstNonEmpty = %q, want b", got)
	}

	if got := firstNonEmpty(); got != "" {
		t.Errorf("firstNonEmpty() = %q, want empty", got)
	}
}

func TestMD5HexIsChunked(t *testing.T) {
	parts := []string{"a", "\n", "b", "\n", "c"}
	joined := strings.Join(parts, "")

	sum := md5.Sum([]byte(joined)) //nolint:gosec // protocol requirement.
	if got := md5Hex(parts...); got != hex.EncodeToString(sum[:]) {
		t.Errorf("md5Hex = %q, want the digest of the concatenation", got)
	}
}

func TestExpiryFrom(t *testing.T) {
	now := time.Now()

	seconds := now.Add(time.Hour).Unix()
	millis := seconds * 1000
	relative := int64(120)

	tests := []struct {
		name       string
		expiresAtS *int64
		expireTime *int64
		expiresIn  *int64
		ttlSeconds *int64
		want       time.Duration
	}{
		{name: "absolute seconds", expiresAtS: &seconds, want: time.Hour},
		{name: "absolute milliseconds", expireTime: &millis, want: time.Hour},
		{name: "relative expires_in", expiresIn: &relative, want: 2 * time.Minute},
		{name: "relative ttl", ttlSeconds: &relative, want: 2 * time.Minute},
		{name: "fallback", want: 30 * time.Minute},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := expiryFrom(tc.expiresAtS, tc.expireTime, tc.expiresIn, tc.ttlSeconds, 30*time.Minute)
			delta := got.Sub(now)

			if delta < tc.want-time.Minute || delta > tc.want+time.Minute {
				t.Errorf("expiry delta = %v, want about %v", delta, tc.want)
			}
		})
	}
}

// bytesContain is a tiny helper so the tests read cleanly.
func bytesContain(haystack, needle []byte) bool {
	return strings.Contains(string(haystack), string(needle))
}

// aesDecryptForTest reverses aesEncryptCBCBase64 for verification.
func aesDecryptForTest(ciphertext []byte, key string) ([]byte, error) {
	block, err := aes.NewCipher([]byte(key))
	if err != nil {
		return nil, fmt.Errorf("invalid key: %w", err)
	}

	if len(ciphertext)%block.BlockSize() != 0 {
		return nil, fmt.Errorf("ciphertext is not a block multiple")
	}

	out := make([]byte, len(ciphertext))
	cipher.NewCBCDecrypter(block, []byte(key)).CryptBlocks(out, ciphertext)

	pad := int(out[len(out)-1])
	if pad == 0 || pad > block.BlockSize() || pad > len(out) {
		return nil, fmt.Errorf("invalid padding %d", pad)
	}

	return out[:len(out)-pad], nil
}

func TestValidateImageBudget(t *testing.T) {
	image := func(url string) openai.Message {
		return openai.Message{
			Role: "user",
			Content: openai.MessageContent{MultipleContent: []openai.MessageContentPart{
				{Type: "image_url", ImageURL: &openai.ImageURL{URL: url}},
			}},
		}
	}

	remote := &openai.Request{Model: "fast", Messages: []openai.Message{
		image("https://example.com/a.png"),
	}}
	if err := validateImageBudget(remote); err != nil {
		t.Errorf("a remote image must not count against the inline budget, got %v", err)
	}

	many := &openai.Request{Model: "fast"}
	for range maxImagesPerRequest + 1 {
		many.Messages = append(many.Messages, image("data:image/png;base64,AAAA"))
	}

	if err := validateImageBudget(many); err == nil {
		t.Error("expected an error when the image count exceeds the budget")
	}

	huge := &openai.Request{Model: "fast", Messages: []openai.Message{
		image("data:image/png;base64," + strings.Repeat("A", maxImageBytesPerRequest*4/3+16)),
	}}

	if err := validateImageBudget(huge); err == nil {
		t.Error("expected an error when the inline image bytes exceed the budget")
	}
}

func TestDataURLBytes(t *testing.T) {
	if got := dataURLBytes("https://example.com/a.png"); got != 0 {
		t.Errorf("a remote URL must not count as inline bytes, got %d", got)
	}

	if got := dataURLBytes("data:image/png;base64,AAAAAAAA"); got != 6 {
		t.Errorf("dataURLBytes = %d, want 6", got)
	}
}
