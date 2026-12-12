package qoder

import (
	"encoding/json"
	"strings"

	"github.com/looplj/axonhub/llm/httpclient"
)

// applyThinking rewrites one OpenAI chunk so inline reasoning tags leave the
// visible content and join the reasoning field.
//
// The fast path matters: a stream carries one chunk per token, and a chunk with no
// '<' while the parser holds nothing cannot contain a tag, so it is forwarded
// untouched instead of being parsed and rebuilt.
func applyThinking(raw []byte, parser *thinkingParser) []byte {
	if parser.idle(raw) {
		return raw
	}

	var chunk map[string]json.RawMessage
	if err := json.Unmarshal(raw, &chunk); err != nil {
		return raw
	}

	choicesRaw, ok := chunk["choices"]
	if !ok {
		return raw
	}

	var choices []json.RawMessage
	if err := json.Unmarshal(choicesRaw, &choices); err != nil {
		return raw
	}

	changed := false

	for i, choiceRaw := range choices {
		var choice map[string]json.RawMessage
		if err := json.Unmarshal(choiceRaw, &choice); err != nil {
			continue
		}

		deltaRaw, ok := choice["delta"]
		if !ok {
			continue
		}

		var delta map[string]json.RawMessage
		if err := json.Unmarshal(deltaRaw, &delta); err != nil {
			continue
		}

		content, hasContent := stringField(delta, "content")
		reasoning, hasReasoning := stringField(delta, "reasoning_content")

		if !hasContent && !hasReasoning {
			continue
		}

		var segments []segment

		if hasReasoning {
			segments = append(segments, parser.pushReasoning(reasoning)...)
		}

		if hasContent {
			segments = append(segments, parser.pushContent(content)...)
		}

		var visible, hidden strings.Builder

		for _, seg := range segments {
			if seg.isReasoning {
				hidden.WriteString(seg.text)
			} else {
				visible.WriteString(seg.text)
			}
		}

		if hasContent {
			delta["content"] = mustMarshal(visible.String())
			changed = true
		}

		if hasReasoning || hidden.Len() > 0 {
			delta["reasoning_content"] = mustMarshal(hidden.String())
			changed = true
		}

		newDelta, err := json.Marshal(delta)
		if err != nil {
			continue
		}

		choice["delta"] = newDelta

		newChoice, err := json.Marshal(choice)
		if err != nil {
			continue
		}

		choices[i] = newChoice
	}

	if !changed {
		return raw
	}

	newChoices, err := json.Marshal(choices)
	if err != nil {
		return raw
	}

	chunk["choices"] = newChoices

	out, err := json.Marshal(chunk)
	if err != nil {
		return raw
	}

	return out
}

// flushThinking emits whatever the parser still holds once a stream is over.
//
// A tag that never closed leaves real content behind; dropping it would lose the
// tail of the answer, so it is carried in one last delta chunk.
func flushThinking(parser *thinkingParser, template []byte) []byte {
	segments := parser.finish()
	if len(segments) == 0 {
		return nil
	}

	var visible, hidden strings.Builder

	for _, seg := range segments {
		if seg.isReasoning {
			hidden.WriteString(seg.text)
		} else {
			visible.WriteString(seg.text)
		}
	}

	delta := map[string]any{}
	if visible.Len() > 0 {
		delta["content"] = visible.String()
	}

	if hidden.Len() > 0 {
		delta["reasoning_content"] = hidden.String()
	}

	if len(delta) == 0 {
		return nil
	}

	// Reuse the last chunk's identity so the tail belongs to the same response.
	chunk := map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": delta}},
	}

	if len(template) > 0 {
		var last map[string]json.RawMessage
		if err := json.Unmarshal(template, &last); err == nil {
			for _, key := range []string{"id", "model", "object", "created", "system_fingerprint"} {
				if value, ok := last[key]; ok {
					chunk[key] = value
				}
			}
		}
	}

	out, err := json.Marshal(chunk)
	if err != nil {
		return nil
	}

	return out
}

// applyThinkingToEvents runs the parser across a frame set and appends the tail.
func applyThinkingToEvents(events []*httpclient.StreamEvent) []*httpclient.StreamEvent {
	parser := newThinkingParser()
	out := make([]*httpclient.StreamEvent, 0, len(events)+1)

	var lastChunk []byte

	for _, event := range events {
		if event == nil {
			continue
		}

		rewritten := applyThinking(event.Data, parser)

		out = append(out, &httpclient.StreamEvent{
			LastEventID: event.LastEventID,
			Type:        event.Type,
			Data:        rewritten,
		})

		if len(rewritten) > 0 && rewritten[0] == '{' {
			lastChunk = rewritten
		}
	}

	if tail := flushThinking(parser, lastChunk); tail != nil {
		out = append(out, &httpclient.StreamEvent{Data: tail})
	}

	return out
}

// stringField reads a delta field only when it is a JSON string. A multimodal
// content array is left untouched.
func stringField(delta map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := delta[key]
	if !ok || len(raw) == 0 || string(raw) == "null" {
		return "", false
	}

	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return "", false
	}

	return value, true
}

func mustMarshal(value any) json.RawMessage {
	out, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage(`""`)
	}

	return out
}
