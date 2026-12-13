package qoder

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/looplj/axonhub/llm"
	"github.com/looplj/axonhub/llm/auth"
	"github.com/looplj/axonhub/llm/httpclient"
	"github.com/looplj/axonhub/llm/transformer"
)

// The live tests exercise the same path production uses: the request is built by
// the transformer, passed through MergeInboundRequest like the pipeline does, and
// executed by the real httpclient (whose Do/DoStream set their own Accept header).
//
// They are opt-in: set QODER_LIVE_TEST=1 together with QODERCN_SERVICE_ACCOUNT_KEY
// (or QODER_PAT). Without those they are skipped so the package stays offline-safe.

func liveSetup(t *testing.T) (transformer.Outbound, *httpclient.HttpClient) {
	t.Helper()

	if os.Getenv("QODER_LIVE_TEST") != "1" {
		t.Skip("set QODER_LIVE_TEST=1 to run the live Qoder tests")
	}

	key := os.Getenv("QODERCN_SERVICE_ACCOUNT_KEY")
	if key == "" {
		key = os.Getenv("QODER_PAT")
	}

	if key == "" {
		t.Skip("no QODERCN_SERVICE_ACCOUNT_KEY or QODER_PAT in the environment")
	}

	baseURL := os.Getenv("QODER_BASE_URL")
	if baseURL == "" {
		baseURL = "https://gateway.qoder.com.cn"
	}

	outbound, err := NewOutboundTransformerWithConfig(&Config{
		BaseURL:        baseURL,
		CredentialType: CredentialAuto,
		APIKeyProvider: auth.NewStaticKeyProvider(key),
	})
	if err != nil {
		t.Fatalf("failed to build the transformer: %v", err)
	}

	client := httpclient.NewHttpClientWithClient(&http.Client{Timeout: 90 * time.Second})

	return outbound, client
}

func liveModel() string {
	if model := os.Getenv("QODER_LIVE_MODEL"); model != "" {
		return model
	}

	return "fast"
}

func liveContext(t *testing.T) context.Context {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	t.Cleanup(cancel)

	return ctx
}

// applyInboundHeaders reproduces the pipeline step that merges the client's headers
// into the outbound request, so the live run proves they cannot break the protocol.
func applyInboundHeaders(req *httpclient.Request) *httpclient.Request {
	inbound := &httpclient.Request{
		Headers: http.Header{
			"Accept":      []string{"application/json"},
			"Cosy-Key":    []string{"injected"},
			"X-Model-Key": []string{"injected"},
		},
		Query: map[string][]string{"FetchKeys": {"injected"}},
	}

	return httpclient.MergeInboundRequest(req, inbound)
}

func TestLiveNonStreamingThroughRealClient(t *testing.T) {
	outbound, client := liveSetup(t)
	ctx := liveContext(t)

	content := "Reply with exactly one word: PONG"
	llmReq := &llm.Request{
		Model: liveModel(),
		Messages: []llm.Message{
			{Role: "user", Content: llm.MessageContent{Content: &content}},
		},
	}

	req, err := outbound.TransformRequest(ctx, llmReq)
	if err != nil {
		t.Fatalf("TransformRequest failed: %v", err)
	}

	req = applyInboundHeaders(req)

	resp, err := client.Do(ctx, req)
	if err != nil {
		t.Fatalf("live non-streaming request failed: %v", err)
	}

	llmResp, err := outbound.TransformResponse(ctx, resp)
	if err != nil {
		t.Fatalf("TransformResponse failed: %v", err)
	}

	if len(llmResp.Choices) == 0 {
		t.Fatal("aggregated response carried no choices")
	}

	msg := llmResp.Choices[0].Message
	if msg == nil {
		t.Fatal("aggregated response carried no message")
	}

	text := ""
	if msg.Content.Content != nil {
		text = *msg.Content.Content
	}

	t.Logf("model=%s text=%q toolCalls=%d", llmResp.Model, text, len(msg.ToolCalls))

	if text == "" && len(msg.ToolCalls) == 0 {
		t.Fatal("aggregated response carried no content")
	}
}

func TestLiveStreamingThroughRealClient(t *testing.T) {
	outbound, client := liveSetup(t)
	ctx := liveContext(t)

	content := "Reply with exactly one word: PONG"
	stream := true
	llmReq := &llm.Request{
		Model:  liveModel(),
		Stream: &stream,
		Messages: []llm.Message{
			{Role: "user", Content: llm.MessageContent{Content: &content}},
		},
	}

	req, err := outbound.TransformRequest(ctx, llmReq)
	if err != nil {
		t.Fatalf("TransformRequest failed: %v", err)
	}

	req = applyInboundHeaders(req)

	events, err := client.DoStream(ctx, req)
	if err != nil {
		t.Fatalf("live streaming request failed: %v", err)
	}

	llmStream, err := outbound.TransformStream(ctx, events)
	if err != nil {
		t.Fatalf("TransformStream failed: %v", err)
	}

	var (
		text         strings.Builder
		reasoning    strings.Builder
		chunks       int
		finishReason string
		usage        *llm.Usage
	)

	for llmStream.Next() {
		resp := llmStream.Current()
		if resp == nil || resp == llm.DoneResponse {
			continue
		}

		chunks++

		if resp.Usage != nil {
			usage = resp.Usage
		}

		for _, choice := range resp.Choices {
			if choice.FinishReason != nil {
				finishReason = *choice.FinishReason
			}

			if choice.Delta == nil {
				continue
			}

			if choice.Delta.Content.Content != nil {
				text.WriteString(*choice.Delta.Content.Content)
			}

			if choice.Delta.ReasoningContent != nil {
				reasoning.WriteString(*choice.Delta.ReasoningContent)
			}
		}
	}

	if err := llmStream.Err(); err != nil {
		t.Fatalf("stream error: %v", err)
	}

	t.Logf("chunks=%d text=%q reasoning=%q finish=%q", chunks, text.String(), truncateRunes(reasoning.String(), 60), finishReason)

	if usage != nil {
		t.Logf("usage: prompt=%d completion=%d total=%d", usage.PromptTokens, usage.CompletionTokens, usage.TotalTokens)
	}

	if text.Len() == 0 && reasoning.Len() == 0 {
		t.Fatal("the live stream carried no content")
	}
}

func TestLiveToolCallsThroughRealClient(t *testing.T) {
	outbound, client := liveSetup(t)
	ctx := liveContext(t)

	content := "What is the weather in Paris? Use the get_weather tool."
	stream := true
	llmReq := &llm.Request{
		Model:  liveModel(),
		Stream: &stream,
		Messages: []llm.Message{
			{Role: "user", Content: llm.MessageContent{Content: &content}},
		},
		Tools: []llm.Tool{
			{
				Type: "function",
				Function: llm.Function{
					Name:        "get_weather",
					Description: "Get the weather for a city",
					Parameters: json.RawMessage(
						`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`,
					),
				},
			},
		},
	}

	req, err := outbound.TransformRequest(ctx, llmReq)
	if err != nil {
		t.Fatalf("TransformRequest failed: %v", err)
	}

	req = applyInboundHeaders(req)

	events, err := client.DoStream(ctx, req)
	if err != nil {
		t.Fatalf("live tool-call request failed: %v", err)
	}

	llmStream, err := outbound.TransformStream(ctx, events)
	if err != nil {
		t.Fatalf("TransformStream failed: %v", err)
	}

	var (
		toolName     string
		toolArgs     strings.Builder
		finishReason string
	)

	for llmStream.Next() {
		resp := llmStream.Current()
		if resp == nil || resp == llm.DoneResponse {
			continue
		}

		for _, choice := range resp.Choices {
			if choice.FinishReason != nil {
				finishReason = *choice.FinishReason
			}

			if choice.Delta == nil {
				continue
			}

			for _, call := range choice.Delta.ToolCalls {
				if call.Function.Name != "" {
					toolName = call.Function.Name
				}

				toolArgs.WriteString(call.Function.Arguments)
			}
		}
	}

	if err := llmStream.Err(); err != nil {
		t.Fatalf("stream error: %v", err)
	}

	t.Logf("tool=%q args=%q finish=%q", toolName, toolArgs.String(), finishReason)

	if toolName != "get_weather" {
		t.Fatalf("expected a get_weather tool call, got %q", toolName)
	}

	if !json.Valid([]byte(toolArgs.String())) {
		t.Fatalf("tool arguments are not valid JSON: %q", toolArgs.String())
	}
}

// TestLiveThinkingTagsAreSplit verifies that inline reasoning tags leave the
// visible content on a real response.
func TestLiveThinkingTagsAreSplit(t *testing.T) {
	outbound, client := liveSetup(t)
	ctx := liveContext(t)

	// This prompt makes the model write its reasoning into the content with tags,
	// which is the shape the parser exists for.
	content := "Think step by step, then answer. Format: <think>reasoning</think> then ANSWER: <word>. Question: 2+2?"
	stream := true
	llmReq := &llm.Request{
		Model:  liveModel(),
		Stream: &stream,
		Messages: []llm.Message{
			{Role: "user", Content: llm.MessageContent{Content: &content}},
		},
	}

	req, err := outbound.TransformRequest(ctx, llmReq)
	if err != nil {
		t.Fatalf("TransformRequest failed: %v", err)
	}

	req = applyInboundHeaders(req)

	events, err := client.DoStream(ctx, req)
	if err != nil {
		t.Fatalf("live request failed: %v", err)
	}

	llmStream, err := outbound.TransformStream(ctx, events)
	if err != nil {
		t.Fatalf("TransformStream failed: %v", err)
	}

	var text, reasoning strings.Builder

	for llmStream.Next() {
		resp := llmStream.Current()
		if resp == nil || resp == llm.DoneResponse {
			continue
		}

		for _, choice := range resp.Choices {
			if choice.Delta == nil {
				continue
			}

			if choice.Delta.Content.Content != nil {
				text.WriteString(*choice.Delta.Content.Content)
			}

			if choice.Delta.ReasoningContent != nil {
				reasoning.WriteString(*choice.Delta.ReasoningContent)
			}
		}
	}

	if err := llmStream.Err(); err != nil {
		t.Fatalf("stream error: %v", err)
	}

	t.Logf("content=%q", text.String())
	t.Logf("reasoning(120)=%q", truncateRunes(reasoning.String(), 120))

	if strings.Contains(text.String(), "<think>") || strings.Contains(text.String(), "</think>") {
		t.Errorf("the visible content must not carry reasoning tags, got %q", text.String())
	}

	if text.Len() == 0 && reasoning.Len() == 0 {
		t.Fatal("the response carried no content")
	}
}

// TestLiveDisplayNameAndEffort verifies the two behaviours the channel adds on top
// of the raw upstream: a model addressed by its display name, and a reasoning
// tier mapped onto one the model actually accepts.
func TestLiveDisplayNameAndEffort(t *testing.T) {
	outbound, client := liveSetup(t)
	ctx := liveContext(t)

	cases := []struct {
		name    string
		model   string
		effort  string
		wantErr bool
	}{
		{name: "by key", model: "dfmodel"},
		{name: "by display name", model: "DeepSeek-Flash"},
		{name: "display name case-insensitive", model: "deepseek-flash"},
		{name: "key with supported tier", model: "dfmodel", effort: "low"},
		{name: "display name with tier", model: "DeepSeek-Flash", effort: "high"},
		{name: "unsupported tier maps to default", model: "dfmodel", effort: "medium"},
		{name: "none disables thinking", model: "dfmodel", effort: "none"},
		{name: "unknown model is rejected", model: "no-such-model", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			content := "What is 17*23?"
			stream := true
			llmReq := &llm.Request{
				Model:  tc.model,
				Stream: &stream,
				Messages: []llm.Message{
					{Role: "user", Content: llm.MessageContent{Content: &content}},
				},
			}

			if tc.effort != "" {
				llmReq.ReasoningEffort = tc.effort
			}

			req, err := outbound.TransformRequest(ctx, llmReq)
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected the request to be rejected")
				}

				t.Logf("rejected as expected: %v", err)

				return
			}

			if err != nil {
				t.Fatalf("TransformRequest failed: %v", err)
			}

			// The upstream only understands its own key, whatever the client asked for.
			if got := req.Headers.Get("X-Model-Key"); got != "dfmodel" {
				t.Errorf("X-Model-Key = %q, want the resolved key dfmodel", got)
			}

			events, err := client.DoStream(ctx, req)
			if err != nil {
				t.Fatalf("live request failed: %v", err)
			}

			llmStream, err := outbound.TransformStream(ctx, events)
			if err != nil {
				t.Fatalf("TransformStream failed: %v", err)
			}

			var text, reasoning strings.Builder

			for llmStream.Next() {
				resp := llmStream.Current()
				if resp == nil || resp == llm.DoneResponse {
					continue
				}

				for _, choice := range resp.Choices {
					if choice.Delta == nil {
						continue
					}

					if choice.Delta.Content.Content != nil {
						text.WriteString(*choice.Delta.Content.Content)
					}

					if choice.Delta.ReasoningContent != nil {
						reasoning.WriteString(*choice.Delta.ReasoningContent)
					}
				}
			}

			if err := llmStream.Err(); err != nil {
				t.Fatalf("stream error: %v", err)
			}

			t.Logf("model=%q effort=%q → text=%d字 reasoning=%d字",
				tc.model, tc.effort, text.Len(), reasoning.Len())

			if text.Len() == 0 && reasoning.Len() == 0 {
				t.Fatal("the response carried no content")
			}
		})
	}
}
