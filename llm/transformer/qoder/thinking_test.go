package qoder

import (
	"encoding/json"
	"strings"
	"testing"
)

func joinSegments(segments []segment) (visible, reasoning string) {
	for _, seg := range segments {
		if seg.isReasoning {
			reasoning += seg.text
		} else {
			visible += seg.text
		}
	}

	return visible, reasoning
}

func TestThinkingParserSplitsInlineTags(t *testing.T) {
	tests := []struct {
		name          string
		chunks        []string
		wantVisible   string
		wantReasoning string
	}{
		{
			name:          "think tag",
			chunks:        []string{"<think>reasoning here</think>answer"},
			wantVisible:   "answer",
			wantReasoning: "reasoning here",
		},
		{
			name:          "thinking tag",
			chunks:        []string{"<thinking>reasoning here</thinking>answer"},
			wantVisible:   "answer",
			wantReasoning: "reasoning here",
		},
		{
			name:          "no tag is untouched",
			chunks:        []string{"plain answer"},
			wantVisible:   "plain answer",
			wantReasoning: "",
		},
		{
			name:          "text before and after",
			chunks:        []string{"before<think>inside</think>after"},
			wantVisible:   "beforeafter",
			wantReasoning: "inside",
		},
		{
			name:          "separator after the closing tag is trimmed",
			chunks:        []string{"<think>inside</think>\n\nanswer"},
			wantVisible:   "answer",
			wantReasoning: "inside",
		},
		{
			name:          "unclosed tag stays reasoning",
			chunks:        []string{"<think>never closed"},
			wantVisible:   "",
			wantReasoning: "never closed",
		},
		{
			name:          "stray closing tag is dropped",
			chunks:        []string{"answer</think>more"},
			wantVisible:   "answermore",
			wantReasoning: "",
		},
		{
			name:          "two blocks",
			chunks:        []string{"<think>a</think>x<think>b</think>y"},
			wantVisible:   "xy",
			wantReasoning: "ab",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			parser := newThinkingParser()

			var all []segment

			for _, chunk := range tc.chunks {
				all = append(all, parser.pushContent(chunk)...)
			}

			all = append(all, parser.finish()...)

			visible, reasoning := joinSegments(all)

			if visible != tc.wantVisible {
				t.Errorf("visible = %q, want %q", visible, tc.wantVisible)
			}

			if reasoning != tc.wantReasoning {
				t.Errorf("reasoning = %q, want %q", reasoning, tc.wantReasoning)
			}
		})
	}
}

func TestThinkingParserHandlesTagsSplitAcrossChunks(t *testing.T) {
	// The opening and closing markers arrive one byte at a time, which is what a
	// token stream actually looks like.
	stream := "before<think>inside</think>after"

	for split := 1; split < len(stream); split++ {
		parser := newThinkingParser()

		var all []segment

		all = append(all, parser.pushContent(stream[:split])...)
		all = append(all, parser.pushContent(stream[split:])...)
		all = append(all, parser.finish()...)

		visible, reasoning := joinSegments(all)

		if visible != "beforeafter" {
			t.Errorf("split at %d: visible = %q, want beforeafter", split, visible)
		}

		if reasoning != "inside" {
			t.Errorf("split at %d: reasoning = %q, want inside", split, reasoning)
		}
	}
}

func TestThinkingParserByteByByte(t *testing.T) {
	stream := "<think>abc</think>xyz"

	parser := newThinkingParser()

	var all []segment

	for i := range len(stream) {
		all = append(all, parser.pushContent(stream[i:i+1])...)
	}

	all = append(all, parser.finish()...)

	visible, reasoning := joinSegments(all)

	if visible != "xyz" || reasoning != "abc" {
		t.Errorf("byte-by-byte: visible=%q reasoning=%q, want xyz/abc", visible, reasoning)
	}
}

func TestThinkingParserStripsTagsFromNativeReasoning(t *testing.T) {
	parser := newThinkingParser()

	var all []segment

	all = append(all, parser.pushReasoning("<think>still tagged</think>real reasoning")...)
	all = append(all, parser.finish()...)

	visible, reasoning := joinSegments(all)

	if visible != "" {
		t.Errorf("visible = %q, want empty", visible)
	}

	if reasoning != "still taggedreal reasoning" {
		t.Errorf("reasoning = %q, want the tags removed", reasoning)
	}
}

func TestThinkingParserNativePrefixAcrossChunks(t *testing.T) {
	parser := newThinkingParser()

	var all []segment

	for _, chunk := range []string{"<thi", "nk>hidden</thi", "nk>kept"} {
		all = append(all, parser.pushReasoning(chunk)...)
	}

	all = append(all, parser.finish()...)

	_, reasoning := joinSegments(all)

	if reasoning != "hiddenkept" {
		t.Errorf("reasoning = %q, want hiddenkept", reasoning)
	}
}

func TestThinkingParserIdleFastPath(t *testing.T) {
	parser := newThinkingParser()

	if !parser.idle([]byte(`{"choices":[{"delta":{"content":"plain"}}]}`)) {
		t.Error("a chunk without '<' and an idle parser must take the fast path")
	}

	// Once the parser holds a possible prefix it must stop taking the fast path.
	parser.pushContent("<thi")

	if parser.idle([]byte(`{"choices":[{"delta":{"content":"nk>"}}]}`)) {
		t.Error("a parser holding a partial tag must not take the fast path")
	}
}

func TestApplyThinkingLeavesPlainChunksUntouched(t *testing.T) {
	raw := []byte(`{"id":"1","model":"auto","choices":[{"index":0,"delta":{"content":"hello"}}]}`)

	got := applyThinking(raw, newThinkingParser())

	if string(got) != string(raw) {
		t.Errorf("a chunk without tags must be forwarded byte-identical, got %s", got)
	}
}

func TestApplyThinkingRewritesTaggedChunk(t *testing.T) {
	raw := []byte(`{"id":"1","model":"auto","choices":[{"index":0,"delta":{"content":"<think>secret</think>visible"}}]}`)

	got := applyThinking(raw, newThinkingParser())

	var chunk struct {
		ID      string `json:"id"`
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
	}

	if err := json.Unmarshal(got, &chunk); err != nil {
		t.Fatalf("rewritten chunk is not JSON: %v", err)
	}

	if chunk.ID != "1" {
		t.Errorf("the chunk identity must survive, got %q", chunk.ID)
	}

	if len(chunk.Choices) != 1 {
		t.Fatalf("got %d choices, want 1", len(chunk.Choices))
	}

	if chunk.Choices[0].Delta.Content != "visible" {
		t.Errorf("content = %q, want visible", chunk.Choices[0].Delta.Content)
	}

	if chunk.Choices[0].Delta.ReasoningContent != "secret" {
		t.Errorf("reasoning_content = %q, want secret", chunk.Choices[0].Delta.ReasoningContent)
	}
}

func TestApplyThinkingKeepsMultimodalContent(t *testing.T) {
	raw := []byte(`{"choices":[{"index":0,"delta":{"content":[{"type":"text","text":"hi"}]}}]}`)

	got := applyThinking(raw, newThinkingParser())

	if string(got) != string(raw) {
		t.Errorf("an array content must be left untouched, got %s", got)
	}
}

func TestApplyThinkingMergesExistingReasoning(t *testing.T) {
	raw := []byte(`{"choices":[{"index":0,"delta":{"content":"<think>from content</think>visible","reasoning_content":"native"}}]}`)

	got := applyThinking(raw, newThinkingParser())

	var chunk struct {
		Choices []struct {
			Delta struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
	}

	if err := json.Unmarshal(got, &chunk); err != nil {
		t.Fatalf("rewritten chunk is not JSON: %v", err)
	}

	if chunk.Choices[0].Delta.Content != "visible" {
		t.Errorf("content = %q, want visible", chunk.Choices[0].Delta.Content)
	}

	if !strings.Contains(chunk.Choices[0].Delta.ReasoningContent, "native") ||
		!strings.Contains(chunk.Choices[0].Delta.ReasoningContent, "from content") {
		t.Errorf("reasoning_content = %q, want both sources", chunk.Choices[0].Delta.ReasoningContent)
	}
}

func TestUnclosedTagIsEmittedAsItArrives(t *testing.T) {
	parser := newThinkingParser()

	// An unclosed tag never waits for the end of the stream: its content is
	// reasoning as soon as it arrives, so nothing is lost if the stream stops.
	segments := parser.pushContent("<think>never closed")

	_, reasoning := joinSegments(segments)
	if reasoning != "never closed" {
		t.Errorf("reasoning = %q, want the unclosed content", reasoning)
	}

	if tail := flushThinking(parser, nil); tail != nil {
		t.Errorf("nothing is left to flush, got %s", tail)
	}
}

func TestFlushThinkingEmitsAPartialTag(t *testing.T) {
	parser := newThinkingParser()

	// A prefix that could still become a tag is held back until the stream ends.
	segments := parser.pushContent("answer<thi")
	if visible, _ := joinSegments(segments); visible != "answer" {
		t.Errorf("visible = %q, want answer", visible)
	}

	tail := flushThinking(parser, []byte(`{"id":"9","model":"auto"}`))
	if tail == nil {
		t.Fatal("a held partial tag must still be delivered")
	}

	var chunk struct {
		ID      string `json:"id"`
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
	}

	if err := json.Unmarshal(tail, &chunk); err != nil {
		t.Fatalf("tail is not JSON: %v", err)
	}

	if chunk.ID != "9" {
		t.Errorf("the tail must reuse the stream identity, got %q", chunk.ID)
	}

	if chunk.Choices[0].Delta.Content != "<thi" {
		t.Errorf("tail content = %q, want the held prefix", chunk.Choices[0].Delta.Content)
	}
}

func TestFlushThinkingIsQuietWhenNothingIsHeld(t *testing.T) {
	parser := newThinkingParser()
	parser.pushContent("plain")

	if tail := flushThinking(parser, nil); tail != nil {
		t.Errorf("a drained parser must not emit a tail, got %s", tail)
	}
}
