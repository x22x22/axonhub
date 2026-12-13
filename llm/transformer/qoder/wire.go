package qoder

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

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

	// contextEchoMaxRunes bounds the two copies of the last user message the
	// envelope carries. The authoritative text is already in `messages`; these
	// fields are echoes, and the body is signed and encoded, so an unbounded copy
	// would inflate every request.
	contextEchoMaxRunes = 8192

	// The image budget mirrors the reference client: an inline image is carried
	// as a data URL, which inflates by 4/3 and is then encoded again, so an
	// unbounded request would be rejected by the gateway with no useful message.
	maxImagesPerRequest     = 50
	maxImageBytesPerRequest = 50 << 20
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
	Key             string         `json:"key"`
	IsReasoning     bool           `json:"is_reasoning"`
	MaxOutputTokens int64          `json:"max_output_tokens"`
	Source          string         `json:"source"`
	ContextConfig   map[string]any `json:"context_config,omitempty"`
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
//
// model may be nil when the catalog is unavailable; task carries the identity
// that keeps one agent turn grouped on the upstream side.
func buildRequestBody(oaiReq *openai.Request, model *CatalogModel, task taskIdentity) ([]byte, error) {
	if oaiReq == nil {
		return nil, fmt.Errorf("qoder: openai request is nil")
	}

	if err := validateImageBudget(oaiReq); err != nil {
		return nil, err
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

	modelMaxTokens := int64(defaultMaxToken)
	if model != nil && model.MaxOutputTokens > 0 {
		modelMaxTokens = model.MaxOutputTokens
	}

	// The request may ask for more than the model can produce; the gateway rejects
	// or silently truncates that, so the catalog bound wins.
	maxTokens := modelMaxTokens

	switch {
	case oaiReq.MaxCompletionTokens != nil && *oaiReq.MaxCompletionTokens > 0:
		maxTokens = min(*oaiReq.MaxCompletionTokens, modelMaxTokens)
	case oaiReq.MaxTokens != nil && *oaiReq.MaxTokens > 0:
		maxTokens = min(*oaiReq.MaxTokens, modelMaxTokens)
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

	modelKey := oaiReq.Model
	if model != nil && model.ID != "" {
		// The request may have named the model by its display name; the upstream
		// only understands the key.
		modelKey = model.ID
	}

	if modelKey == "" {
		modelKey = "auto"
	}

	isReasoning := model != nil && model.IsReasoning

	if effort := oaiReq.ReasoningEffort; effort != "" {
		if model != nil {
			mapped, enabled, _ := model.ResolveEffort(effort)
			isReasoning = enabled
			parameters["reasoning_effort"] = mapped
		} else {
			// No catalog, so the tier cannot be validated; pass it through.
			isReasoning = effort != effortNone
			parameters["reasoning_effort"] = effort
		}
	}

	source := "system"
	if model != nil && model.Source != "" {
		source = model.Source
	}

	echo := truncateRunes(lastUserText(oaiReq), contextEchoMaxRunes)

	body := requestBody{
		// Only these two are minted per call; the rest identify the task.
		RequestID:      randomUUID(),
		ChatRecordID:   randomUUID(),
		RequestSetID:   task.RequestSetID,
		SessionID:      task.SessionID,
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
				OriginalContent: echo,
			},
			Features: []string{},
			Text:     echo,
		},
		ModelConfig: modelConfig{
			Key:             modelKey,
			IsReasoning:     isReasoning,
			MaxOutputTokens: maxTokens,
			Source:          source,
			ContextConfig:   contextConfigFor(model),
		},
		Business: business{
			Product: "cli",
			Version: "1.0.0",
			Type:    "agent",
			Stage:   "start",
			ID:      task.BusinessID,
			Name:    truncateRunes(lastUserText(oaiReq), businessNameMax),
			BeginAt: task.BeginAt,
		},
	}

	encoded, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("qoder: failed to marshal request body: %w", err)
	}

	return encoded, nil
}

// validateImageBudget rejects a request whose inline images exceed what the
// gateway accepts, instead of letting it fail upstream with an opaque status.
func validateImageBudget(oaiReq *openai.Request) error {
	images := 0
	total := 0

	for _, msg := range oaiReq.Messages {
		for _, part := range msg.Content.MultipleContent {
			if part.Type != "image_url" || part.ImageURL == nil {
				continue
			}

			images++
			total += dataURLBytes(part.ImageURL.URL)
		}
	}

	if images > maxImagesPerRequest {
		return fmt.Errorf("qoder: request carries %d images, the limit is %d", images, maxImagesPerRequest)
	}

	if total > maxImageBytesPerRequest {
		return fmt.Errorf("qoder: request carries %d bytes of inline images, the limit is %d",
			total, maxImageBytesPerRequest)
	}

	return nil
}

// dataURLBytes is the decoded size of an inline image, or 0 for a remote URL.
func dataURLBytes(url string) int {
	const prefix = "base64,"

	index := strings.Index(url, prefix)
	if index < 0 {
		return 0
	}

	encoded := len(url) - index - len(prefix)

	return encoded / 4 * 3
}

// lastUserText returns the text of the last user message, used for the chat_context echo.
func lastUserText(oaiReq *openai.Request) string {
	for i := len(oaiReq.Messages) - 1; i >= 0; i-- {
		msg := oaiReq.Messages[i]
		if msg.Role != "user" {
			continue
		}

		return messageText(msg)
	}

	return ""
}

// openingUserText is the first user message, which identifies the conversation.
func openingUserText(oaiReq *openai.Request) string {
	for _, msg := range oaiReq.Messages {
		if msg.Role != "user" {
			continue
		}

		if text := messageText(msg); text != "" {
			return text
		}
	}

	return ""
}

func messageText(msg openai.Message) string {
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

func truncateRunes(s string, max int) string {
	runes := []rune(s)
	if len(runes) <= max {
		return s
	}

	return string(runes[:max])
}

// frameProbe reads the handful of fields that decide what a frame is.
//
// A struct with json.RawMessage fields is used instead of a map so the hot path
// does not allocate a map per frame: the stream carries one frame per token.
type frameProbe struct {
	StatusCodeValue json.RawMessage `json:"statusCodeValue"`
	Body            json.RawMessage `json:"body"`
	Choices         json.RawMessage `json:"choices"`
	Usage           json.RawMessage `json:"usage"`
	Error           json.RawMessage `json:"error"`
	ErrorCode       json.RawMessage `json:"errorCode"`
	Code            json.RawMessage `json:"code"`
}

// present reports whether a raw field carried a value.
func present(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

// hasRealError reports whether an `error` field carries an actual failure.
//
// Qoder uses a falsy sentinel (`error: false`, `error: {}`, `error: ""`) to say
// "no error", and the OpenAI decoder treats the mere presence of the key as a
// stream error, so the sentinel must not be forwarded as-is.
func hasRealError(raw json.RawMessage) bool {
	if !present(raw) {
		return false
	}

	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return strings.TrimSpace(asString) != ""
	}

	var asObject map[string]json.RawMessage
	if err := json.Unmarshal(raw, &asObject); err == nil {
		return len(asObject) > 0
	}

	return false
}

// isModelChunk reports whether a frame carries model output or an error.
func isModelChunk(probe *frameProbe) bool {
	return present(probe.Choices) || present(probe.Usage) || hasRealError(probe.Error)
}

// innerFailure reports whether a frame announces a failure without any model
// output: a 200 stream that carries only a business code and a message.
//
// A frame that still parses as a completion is never read as a failure.
func innerFailure(probe *frameProbe) bool {
	if present(probe.Choices) || present(probe.Usage) {
		return false
	}

	if hasRealError(probe.Error) {
		// Forwarded as-is; the OpenAI decoder turns it into a stream error.
		return false
	}

	code := rawCode(probe.ErrorCode)
	if code == "" {
		code = rawCode(probe.Code)
	}

	return code != "" && code != "0" && code != "200"
}

// rawCode renders a code field as a string, whether it is a number or a string.
func rawCode(raw json.RawMessage) string {
	if !present(raw) {
		return ""
	}

	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return strings.TrimSpace(asString)
	}

	var asNumber json.Number
	if err := json.Unmarshal(raw, &asNumber); err == nil {
		return asNumber.String()
	}

	return ""
}

// envelopeStatus reads statusCodeValue, which the gateway may send as a number or
// as a string. The second result is false when the field is absent.
func envelopeStatus(raw json.RawMessage) (int, bool) {
	if !present(raw) {
		return 0, false
	}

	var asInt int
	if err := json.Unmarshal(raw, &asInt); err == nil {
		return asInt, true
	}

	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		var parsed int
		if _, err := fmt.Sscanf(strings.TrimSpace(asString), "%d", &parsed); err == nil {
			return parsed, true
		}
	}

	// An unreadable status cannot be trusted: report it as a failure rather than
	// letting a rejection travel as a normal frame.
	return http.StatusBadGateway, true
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

	var outer frameProbe
	if err := json.Unmarshal(trimmed, &outer); err != nil {
		// Not JSON: nothing the OpenAI decoder can read, so drop it instead of
		// failing the whole stream.
		return nil, nil
	}

	if status, ok := envelopeStatus(outer.StatusCodeValue); ok && (status < 200 || status > 299) {
		return nil, &upstreamError{status: status, body: string(rawBody(outer.Body))}
	}

	if !present(outer.Body) {
		// Not an envelope: forward only frames that look like model chunks.
		return forwardChunk(trimmed, &outer)
	}

	var body string
	if err := json.Unmarshal(outer.Body, &body); err != nil {
		// A non-string body is not an envelope either; fall back to the chunk test.
		return forwardChunk(trimmed, &outer)
	}

	body = strings.TrimSpace(body)

	switch {
	case body == "":
		return nil, nil
	case body == doneMarker:
		return []byte(doneMarker), nil
	case strings.HasPrefix(body, "[EXCEED_QUOTA]"):
		// Quota exhaustion arrives as a marker, not as a model payload. Dropping it
		// would hand the client a silently truncated answer.
		return nil, &upstreamError{status: http.StatusOK, body: body}
	case strings.HasPrefix(body, "[NOT_EXCEED_QUOTA]"), strings.HasPrefix(body, "[NOTIFICATIONS]#"):
		return nil, nil
	}

	var inner frameProbe
	if err := json.Unmarshal([]byte(body), &inner); err != nil {
		// Quota markers and notification frames are not model payloads.
		return nil, nil
	}

	if innerFailure(&inner) {
		return nil, &upstreamError{status: http.StatusOK, body: body}
	}

	// An envelope may also wrap a frame that carries nothing the OpenAI decoder
	// reads (timing metadata, notifications). Forwarding it would inject an empty
	// response into the stream, so drop it the same way a bare frame is dropped.
	return forwardChunk([]byte(body), &inner)
}

// forwardChunk returns the payload to hand to the OpenAI decoder, or nil to drop it.
func forwardChunk(raw []byte, probe *frameProbe) ([]byte, error) {
	if !isModelChunk(probe) {
		return nil, nil
	}

	out := raw

	// A falsy error sentinel would be read as a stream error by the OpenAI decoder,
	// so strip the key. This is the only path that re-marshals, and it is rare.
	if present(probe.Error) && !hasRealError(probe.Error) {
		stripped, ok := stripErrorKey(out)
		if !ok {
			return nil, nil
		}

		out = stripped
	}

	return normalizeUsage(out), nil
}

// stripErrorKey removes the `error` key from a chunk that only carried a sentinel.
func stripErrorKey(raw []byte) ([]byte, bool) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, false
	}

	delete(fields, "error")

	out, err := json.Marshal(fields)
	if err != nil {
		return nil, false
	}

	return out, true
}

// cacheWriteField is the usage field Qoder reports for cache writes. The OpenAI
// decoder reads a different spelling, so it would otherwise be dropped and the
// cache-write cost would never be accounted.
const cacheWriteField = "cache_write_tokens"

// normalizeUsage renames Qoder's cache-write usage field onto the name the shared
// decoder reads. It only touches a frame that actually carries the field, which
// is one frame per stream.
func normalizeUsage(raw []byte) []byte {
	if !bytes.Contains(raw, []byte(cacheWriteField)) {
		return raw
	}

	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return raw
	}

	usageRaw, ok := fields["usage"]
	if !ok {
		return raw
	}

	var usage map[string]json.RawMessage
	if err := json.Unmarshal(usageRaw, &usage); err != nil {
		return raw
	}

	detailsRaw, ok := usage["prompt_tokens_details"]
	if !ok {
		return raw
	}

	var details map[string]json.RawMessage
	if err := json.Unmarshal(detailsRaw, &details); err != nil {
		return raw
	}

	writeRaw, ok := details[cacheWriteField]
	if !ok {
		return raw
	}

	if _, exists := details["write_cached_tokens"]; !exists {
		details["write_cached_tokens"] = writeRaw
	}

	delete(details, cacheWriteField)

	newDetails, err := json.Marshal(details)
	if err != nil {
		return raw
	}

	usage["prompt_tokens_details"] = newDetails

	newUsage, err := json.Marshal(usage)
	if err != nil {
		return raw
	}

	fields["usage"] = newUsage

	out, err := json.Marshal(fields)
	if err != nil {
		return raw
	}

	return out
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

// hasDoneMarker reports whether a frame set ended with the stream terminator.
func hasDoneMarker(events []*httpclient.StreamEvent) bool {
	for _, event := range events {
		if event == nil {
			continue
		}

		if bytes.Equal(bytes.TrimSpace(event.Data), []byte(doneMarker)) {
			return true
		}
	}

	return false
}
