package qoder

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer/openai"
)

const (
	chatPath      = "/algo/api/v2/service/pro/sse/agent_chat_generation"
	chatFetchKeys = "llm_model_result"
	chatAgentID   = "agent_common"

	sessionTypeCLI  = "qodercli"
	chatTaskFree    = "FREE_INPUT"
	bodyVersion     = "3"
	defaultMaxToken = 32768
	businessNameMax = 30
	doneMarker      = "[DONE]"
)

// chatContext mirrors the chat_context envelope the Qoder agent route expects.
type chatContext struct {
	ChatPrompt string         `json:"chatPrompt"`
	ImageURLs  []string       `json:"imageUrls"`
	Extra      chatContextExt `json:"extra"`
	Features   []string       `json:"features"`
	Text       string         `json:"text"`
}

type chatContextExt struct {
	Context         []any        `json:"context"`
	ModelConfig     contextModel `json:"modelConfig"`
	OriginalContent string       `json:"originalContent"`
}

type contextModel struct {
	Key         string `json:"key"`
	IsReasoning bool   `json:"is_reasoning"`
}

type modelConfig struct {
	Key             string `json:"key"`
	IsReasoning     bool   `json:"is_reasoning"`
	MaxOutputTokens int64  `json:"max_output_tokens"`
	Source          string `json:"source"`
}

type business struct {
	Product string `json:"product"`
	Version string `json:"version"`
	Type    string `json:"type"`
	Stage   string `json:"stage"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	BeginAt int64  `json:"begin_at"`
}

// requestBody is the Qoder agent_chat_generation payload.
type requestBody struct {
	RequestID      string          `json:"request_id"`
	ChatRecordID   string          `json:"chat_record_id"`
	RequestSetID   string          `json:"request_set_id"`
	SessionID      string          `json:"session_id"`
	Stream         bool            `json:"stream"`
	ChatTask       string          `json:"chat_task"`
	IsReply        bool            `json:"is_reply"`
	IsRetry        bool            `json:"is_retry"`
	Source         int             `json:"source"`
	Version        string          `json:"version"`
	SessionType    string          `json:"session_type"`
	AgentID        string          `json:"agent_id"`
	TaskID         string          `json:"task_id"`
	CodeLanguage   string          `json:"code_language"`
	ChatPrompt     string          `json:"chat_prompt"`
	ImageURLs      []string        `json:"image_urls"`
	AliyunUserType string          `json:"aliyun_user_type"`
	System         string          `json:"system"`
	Messages       json.RawMessage `json:"messages"`
	Tools          json.RawMessage `json:"tools"`
	Parameters     map[string]any  `json:"parameters"`
	ChatContext    chatContext     `json:"chat_context"`
	ModelConfig    modelConfig     `json:"model_config"`
	Business       business        `json:"business"`
}

// buildRequestBody converts an OpenAI-shaped request into the Qoder agent payload.
func buildRequestBody(oaiReq *openai.Request) ([]byte, error) {
	if oaiReq == nil {
		return nil, fmt.Errorf("qoder: openai request is nil")
	}

	messages, err := json.Marshal(oaiReq.Messages)
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to marshal messages: %w", err)
	}

	tools := []byte("[]")
	if len(oaiReq.Tools) > 0 {
		tools, err = json.Marshal(oaiReq.Tools)
		if err != nil {
			return nil, fmt.Errorf("qoder: failed to marshal tools: %w", err)
		}
	}

	maxTokens := int64(defaultMaxToken)
	switch {
	case oaiReq.MaxCompletionTokens != nil && *oaiReq.MaxCompletionTokens > 0:
		maxTokens = *oaiReq.MaxCompletionTokens
	case oaiReq.MaxTokens != nil && *oaiReq.MaxTokens > 0:
		maxTokens = *oaiReq.MaxTokens
	}

	parameters := map[string]any{"max_tokens": maxTokens}

	if oaiReq.Temperature != nil {
		parameters["temperature"] = *oaiReq.Temperature
	}

	if oaiReq.TopP != nil {
		parameters["top_p"] = *oaiReq.TopP
	}

	if oaiReq.Stop != nil {
		if oaiReq.Stop.Stop != nil && *oaiReq.Stop.Stop != "" {
			parameters["stop"] = []string{*oaiReq.Stop.Stop}
		} else if len(oaiReq.Stop.MultipleStop) > 0 {
			parameters["stop"] = oaiReq.Stop.MultipleStop
		}
	}

	isReasoning := false
	if effort := oaiReq.ReasoningEffort; effort != "" {
		parameters["reasoning_effort"] = effort
		isReasoning = effort != "none"
	}

	modelKey := oaiReq.Model
	if modelKey == "" {
		modelKey = "auto"
	}

	lastUserText := lastUserText(oaiReq)
	requestID := randomUUID()

	body := requestBody{
		RequestID:      requestID,
		ChatRecordID:   requestID,
		RequestSetID:   requestID,
		SessionID:      requestID,
		Stream:         true,
		ChatTask:       chatTaskFree,
		IsReply:        true,
		IsRetry:        false,
		Source:         1,
		Version:        bodyVersion,
		SessionType:    sessionTypeCLI,
		AgentID:        chatAgentID,
		TaskID:         "common",
		CodeLanguage:   "",
		ChatPrompt:     "",
		ImageURLs:      nil,
		AliyunUserType: "",
		System:         "",
		Messages:       messages,
		Tools:          tools,
		Parameters:     parameters,
		ChatContext: chatContext{
			ChatPrompt: "",
			ImageURLs:  nil,
			Extra: chatContextExt{
				Context:         []any{},
				ModelConfig:     contextModel{Key: modelKey, IsReasoning: isReasoning},
				OriginalContent: lastUserText,
			},
			Features: []string{},
			Text:     lastUserText,
		},
		ModelConfig: modelConfig{
			Key:             modelKey,
			IsReasoning:     isReasoning,
			MaxOutputTokens: maxTokens,
			Source:          "system",
		},
		Business: business{
			Product: "cli",
			Version: "1.0.0",
			Type:    "agent",
			Stage:   "start",
			ID:      randomUUID(),
			Name:    truncateRunes(lastUserText, businessNameMax),
			BeginAt: time.Now().UnixMilli(),
		},
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to marshal request body: %w", err)
	}

	return encoded, nil
}

// lastUserText returns the text of the last user message, used for the chat_context echo.
func lastUserText(oaiReq *openai.Request) string {
	for i := len(oaiReq.Messages) - 1; i >= 0; i-- {
		msg := oaiReq.Messages[i]
		if msg.Role != "user" {
			continue
		}

		if msg.Content.Content != nil {
			return *msg.Content.Content
		}

		var parts []string

		for _, part := range msg.Content.MultipleContent {
			if part.Type == "text" && part.Text != nil {
				parts = append(parts, *part.Text)
			}
		}

		return strings.Join(parts, "")
	}

	return ""
}

func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}

	return string(runes[:max])
}

// unwrapEnvelope returns the inner model payload for one SSE frame.
//
// Qoder mixes three kinds of frames on the same stream: envelopes that wrap a
// model chunk, bare model chunks, and frames that carry nothing the OpenAI
// decoder can read (timing metadata, quota markers, notifications). A nil result
// with a nil error means the frame must be dropped.
func unwrapEnvelope(data []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, nil
	}

	if bytes.Equal(trimmed, []byte(doneMarker)) {
		return trimmed, nil
	}

	var frame map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &frame); err != nil {
		// Not JSON: nothing the OpenAI decoder can read, so drop it instead of
		// failing the whole stream.
		return nil, nil
	}

	if raw, ok := frame["statusCodeValue"]; ok {
		var status int
		if err := json.Unmarshal(raw, &status); err == nil && status != 200 {
			return nil, &upstreamError{status: status, body: string(rawBody(frame["body"]))}
		}
	}

	rawBody, hasBody := frame["body"]
	if !hasBody {
		// Not an envelope: forward only frames that look like model chunks.
		if isModelChunk(frame) {
			return trimmed, nil
		}

		return nil, nil
	}

	var body string
	if err := json.Unmarshal(rawBody, &body); err != nil {
		// A non-string body is not an envelope either; fall back to the chunk test.
		if isModelChunk(frame) {
			return trimmed, nil
		}

		return nil, nil
	}

	body = strings.TrimSpace(body)

	switch {
	case body == "":
		return nil, nil
	case body == doneMarker:
		return []byte(doneMarker), nil
	}

	var inner map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &inner); err != nil {
		// Quota markers and notification frames are not model payloads.
		return nil, nil
	}

	// An envelope may also wrap a frame that carries nothing the OpenAI decoder
	// reads (timing metadata, notifications). Forwarding it would inject an empty
	// response into the stream, so drop it the same way a bare frame is dropped.
	if !isModelChunk(inner) {
		return nil, nil
	}

	return []byte(body), nil
}

// upstreamError is a failure the Qoder gateway reported inside an otherwise
// successful stream envelope.
type upstreamError struct {
	status int
	body   string
}

func (e *upstreamError) Error() string {
	return fmt.Sprintf("qoder upstream returned status %d: %s", e.status, truncateForError([]byte(e.body)))
}

// authCodes are the upstream codes that mean the presented credential is no
// longer usable, so the cached one must be dropped and exchanged again.
var authCodes = map[string]bool{
	"101":    true, // signature invalid
	"105":    true, // auth
	"100401": true, // unauthorized
}

// isAuthFailure reports whether this failure should evict the cached credential.
//
// 403 is overloaded upstream: besides the auth codes it also carries 112 (quota
// exhausted) and 10605 (queued). Re-exchanging cannot fix either, and evicting on
// them would drop a healthy credential on every request.
func (e *upstreamError) isAuthFailure() bool {
	if e.status == http.StatusUnauthorized {
		return true
	}

	if e.status != http.StatusForbidden {
		return false
	}

	return authCodes[codeFromBody(e.body)]
}

// codeFromBody extracts the upstream business code from an error body.
func codeFromBody(body string) string {
	var payload struct {
		Code json.RawMessage `json:"code"`
	}

	if err := json.Unmarshal([]byte(body), &payload); err != nil || len(payload.Code) == 0 {
		return ""
	}

	var asString string
	if err := json.Unmarshal(payload.Code, &asString); err == nil {
		return asString
	}

	var asNumber json.Number
	if err := json.Unmarshal(payload.Code, &asNumber); err == nil {
		return asNumber.String()
	}

	return ""
}

// isAuthStatus reports whether an HTTP-level failure should evict the cached credential.
func isAuthStatus(status int, body []byte) bool {
	return (&upstreamError{status: status, body: string(body)}).isAuthFailure()
}

// isModelChunk reports whether a frame carries model output or an error.
func isModelChunk(frame map[string]json.RawMessage) bool {
	for _, key := range []string{"choices", "usage", "error"} {
		if _, ok := frame[key]; ok {
			return true
		}
	}

	return false
}

// rawBody renders a frame body for an error message, whether it is a string or not.
func rawBody(raw json.RawMessage) []byte {
	if len(raw) == 0 {
		return nil
	}

	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return []byte(asString)
	}

	return raw
}

// parseSSEBody splits a complete SSE body into stream events.
func parseSSEBody(raw []byte) ([]*httpclient.StreamEvent, error) {
	var events []*httpclient.StreamEvent

	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}

		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}

		events = append(events, &httpclient.StreamEvent{Data: []byte(payload)})
	}

	if len(events) == 0 {
		return nil, fmt.Errorf("qoder response carries no SSE data frames")
	}

	return events, nil
}
