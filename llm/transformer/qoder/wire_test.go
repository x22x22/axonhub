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

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

func strPtr(s string) *string { return &s }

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

	raw, err := buildRequestBody(oaiReq)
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

	if body["stream"] != true {
		t.Errorf("stream = %v, want true", body["stream"])
	}

	if body["session_type"] != sessionTypeCLI {
		t.Errorf("session_type = %v, want %q", body["session_type"], sessionTypeCLI)
	}

	// The four ids must be identical: the gateway correlates the stream with them.
	requestID, _ := body["request_id"].(string)
	for _, key := range []string{"chat_record_id", "request_set_id", "session_id"} {
		if body[key] != requestID {
			t.Errorf("%s = %v, want the request_id %q", key, body[key], requestID)
		}
	}

	modelCfg, ok := body["model_config"].(map[string]any)
	if !ok {
		t.Fatalf("model_config is not an object")
	}

	if modelCfg["key"] != "fast" {
		t.Errorf("model_config.key = %v, want fast", modelCfg["key"])
	}

	if modelCfg["source"] != "system" {
		t.Errorf("model_config.source = %v, want system", modelCfg["source"])
	}

	chatCtx, ok := body["chat_context"].(map[string]any)
	if !ok {
		t.Fatalf("chat_context is not an object")
	}

	if chatCtx["text"] != content {
		t.Errorf("chat_context.text = %v, want %q", chatCtx["text"], content)
	}

	tools, ok := body["tools"].([]any)
	if !ok || len(tools) != 1 {
		t.Errorf("tools = %v, want one entry", body["tools"])
	}

	messages, ok := body["messages"].([]any)
	if !ok || len(messages) != 2 {
		t.Fatalf("messages = %v, want two entries", body["messages"])
	}
}

func TestBuildRequestBodyParameters(t *testing.T) {
	maxCompletion := int64(4096)
	temperature := 0.25
	topP := 0.9

	tests := []struct {
		name       string
		req        *openai.Request
		wantMax    float64
		wantReason string
	}{
		{
			name:    "default max tokens",
			req:     &openai.Request{Model: "fast", Messages: []openai.Message{{Role: "user"}}},
			wantMax: defaultMaxToken,
		},
		{
			name: "max completion tokens wins",
			req: &openai.Request{
				Model:               "fast",
				Messages:            []openai.Message{{Role: "user"}},
				MaxCompletionTokens: &maxCompletion,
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
			name: "reasoning effort none is not reasoning",
			req: &openai.Request{
				Model:           "fast",
				Messages:        []openai.Message{{Role: "user"}},
				ReasoningEffort: "none",
			},
			wantMax:    defaultMaxToken,
			wantReason: "none",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.Temperature = &temperature
			tc.req.TopP = &topP

			raw, err := buildRequestBody(tc.req)
			if err != nil {
				t.Fatalf("buildRequestBody returned error: %v", err)
			}

			var body requestBody
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatalf("failed to decode body: %v", err)
			}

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

			wantReasoning := tc.wantReason != "" && tc.wantReason != "none"
			if body.ModelConfig.IsReasoning != wantReasoning {
				t.Errorf("model_config.is_reasoning = %v, want %v", body.ModelConfig.IsReasoning, wantReasoning)
			}

			if body.ChatContext.Extra.ModelConfig.IsReasoning != wantReasoning {
				t.Errorf("chat_context modelConfig.is_reasoning = %v, want %v",
					body.ChatContext.Extra.ModelConfig.IsReasoning, wantReasoning)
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

	raw, err := buildRequestBody(req)
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	var body requestBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("failed to decode body: %v", err)
	}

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

	raw, err = buildRequestBody(multi)
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("failed to decode body: %v", err)
	}

	stop, ok = body.Parameters["stop"].([]any)
	if !ok || len(stop) != 2 {
		t.Errorf("stop = %v, want two entries", body.Parameters["stop"])
	}
}

func TestBuildRequestBodyBusinessNameTruncatesRunes(t *testing.T) {
	// 40 multi-byte runes: a byte-based cut would split a rune and emit invalid UTF-8.
	content := strings.Repeat("中", 40)
	req := &openai.Request{
		Model:    "fast",
		Messages: []openai.Message{{Role: "user", Content: openai.MessageContent{Content: &content}}},
	}

	raw, err := buildRequestBody(req)
	if err != nil {
		t.Fatalf("buildRequestBody returned error: %v", err)
	}

	var body requestBody
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("failed to decode body: %v", err)
	}

	if got := len([]rune(body.Business.Name)); got != businessNameMax {
		t.Errorf("business.name has %d runes, want %d", got, businessNameMax)
	}

	if !json.Valid(raw) {
		t.Error("body must stay valid JSON")
	}
}

func TestBuildRequestBodyRejectsNil(t *testing.T) {
	if _, err := buildRequestBody(nil); err == nil {
		t.Fatal("expected an error for a nil request")
	}
}

func TestLastUserTextFromMultipleContent(t *testing.T) {
	first := "hello "
	second := "world"
	req := &openai.Request{
		Model: "fast",
		Messages: []openai.Message{
			{Role: "user", Content: openai.MessageContent{Content: strPtr("ignored")}},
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

	empty := &openai.Request{Model: "fast", Messages: []openai.Message{{Role: "assistant"}}}
	if got := lastUserText(empty); got != "" {
		t.Errorf("lastUserText = %q, want empty", got)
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
			name: "quota marker body is dropped",
			data: `{"statusCodeValue":200,"body":"[EXCEED_QUOTA] daily limit"}`,
			skip: true,
		},
		{
			name: "envelope wrapping a non chunk json body is dropped",
			data: `{"statusCodeValue":200,"body":"{\"notifications\":[]}"}`,
			skip: true,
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

func TestUpstreamErrorAuthClassification(t *testing.T) {
	tests := []struct {
		name     string
		status   int
		body     string
		wantAuth bool
	}{
		{"401 always evicts", 401, `{}`, true},
		{"403 signature invalid evicts", 403, `{"code":"101","message":"Signature invalid"}`, true},
		{"403 auth code evicts", 403, `{"code":"105"}`, true},
		{"403 unauthorized code evicts", 403, `{"code":100401}`, true},
		{"403 quota must not evict", 403, `{"code":"112","message":"pricing"}`, false},
		{"403 queue must not evict", 403, `{"code":"10605","isQueued":true}`, false},
		{"403 unknown code must not evict", 403, `{"code":"999"}`, false},
		{"403 non json body must not evict", 403, `not json`, false},
		{"500 must not evict", 500, `{"code":"101"}`, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := &upstreamError{status: tc.status, body: tc.body}
			if got := err.isAuthFailure(); got != tc.wantAuth {
				t.Errorf("isAuthFailure = %v, want %v", got, tc.wantAuth)
			}

			if got := isAuthStatus(tc.status, []byte(tc.body)); got != tc.wantAuth {
				t.Errorf("isAuthStatus = %v, want %v", got, tc.wantAuth)
			}
		})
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

func TestSignaturePath(t *testing.T) {
	tests := map[string]string{
		"https://gateway.qoder.com.cn/algo/api/v2/service/pro/sse/agent_chat_generation": "/api/v2/service/pro/sse/agent_chat_generation",
		"https://gateway.qoder.com.cn/api/v2/model/list?Encode=1":                        "/api/v2/model/list",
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

	headers, err := buildCosyHeaders(body, rawURL, creds)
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
		t.Error("inference requests must carry Cosy-Machinehostname")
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

	// The payload must be a well-formed COSY envelope. The identity inside cannot be
	// decrypted here: it is sealed with the gateway's public key.
	payloadJSON, err := base64.StdEncoding.DecodeString(payloadB64)
	if err != nil {
		t.Fatalf("payload is not base64: %v", err)
	}

	var payload cosyPayload
	if err := json.Unmarshal(payloadJSON, &payload); err != nil {
		t.Fatalf("payload is not JSON: %v", err)
	}

	if payload.Version != cosyPayloadVer {
		t.Errorf("payload.version = %q, want %q", payload.Version, cosyPayloadVer)
	}

	if payload.CosyVersion != cosyVersion {
		t.Errorf("payload.cosyVersion = %q, want %q", payload.CosyVersion, cosyVersion)
	}

	if payload.RequestID == "" {
		t.Error("payload.requestId must be set")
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

func TestBuildCosyHeadersUsesFreshMaterialEachCall(t *testing.T) {
	creds := &patCredentials{UserID: "user-1", JobToken: "job-token"}
	body := []byte(`{}`)
	rawURL := "https://gateway.qoder.com.cn/algo/api/v2/service/pro/sse/agent_chat_generation"

	first, err := buildCosyHeaders(body, rawURL, creds)
	if err != nil {
		t.Fatalf("first call failed: %v", err)
	}

	second, err := buildCosyHeaders(body, rawURL, creds)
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

	if _, err := buildCosyHeaders([]byte("{}"), rawURL, nil); err == nil {
		t.Error("expected an error for nil credentials")
	}

	if _, err := buildCosyHeaders([]byte("{}"), rawURL, &patCredentials{JobToken: "t"}); err == nil {
		t.Error("expected an error for an empty user id")
	}

	if _, err := buildCosyHeaders([]byte("{}"), rawURL, &patCredentials{UserID: "u"}); err == nil {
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

func TestDeriveIdentityURL(t *testing.T) {
	tests := map[string]string{
		"https://gateway.qoder.com.cn":            "https://openapi.qoder.com.cn",
		"https://gateway.qoder.com.cn/":           "https://openapi.qoder.com.cn",
		"https://gateway.qoder.com.cn/algo/":      "https://openapi.qoder.com.cn",
		"https://api3.qoder.sh":                   "https://openapi.qoder.sh",
		"https://api.qoder.sh":                    "https://openapi.qoder.sh",
		"https://gateway.qoder.com.cn:8443":       "https://openapi.qoder.com.cn",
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
		{Data: []byte(`[DONE]`)},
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
	// The signature is built from several parts; the result must equal a single
	// digest over their concatenation.
	parts := []string{"a", "\n", "b", "\n", "c"}
	joined := strings.Join(parts, "")

	sum := md5.Sum([]byte(joined)) //nolint:gosec // protocol requirement.
	if got := md5Hex(parts...); got != hex.EncodeToString(sum[:]) {
		t.Errorf("md5Hex = %q, want the digest of the concatenation", got)
	}
}

func strPtrInt64(v int64) *int64 { return &v }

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
