package qoder

import "strings"

// thinkingTags are the inline markers some Qoder models write into the visible
// content instead of using the native reasoning field. Without splitting them the
// client receives the model's private reasoning as if it were the answer.
var thinkingTags = []struct{ open, close string }{
	{"<thinking>", "</thinking>"},
	{"<think>", "</think>"},
}

// allThinkingTags is every open and close marker, used by the prefix scans.
var allThinkingTags = func() []string {
	tags := make([]string, 0, len(thinkingTags)*2)
	for _, tag := range thinkingTags {
		tags = append(tags, tag.open, tag.close)
	}

	return tags
}()

// segment is one piece of model output, classified as visible text or reasoning.
type segment struct {
	isReasoning bool
	text        string
}

func textSegment(text string) segment      { return segment{isReasoning: false, text: text} }
func reasoningSegment(text string) segment { return segment{isReasoning: true, text: text} }

// trailingPrefixLength is how many bytes at the end of text could be the start of
// one of the candidates. Those bytes must be held back: the tag may complete in a
// later chunk.
func trailingPrefixLength(text string, candidates []string) int {
	best := 0

	for _, candidate := range candidates {
		limit := min(len(text), len(candidate)-1)
		for length := limit; length > best; length-- {
			if strings.HasSuffix(text, candidate[:length]) {
				best = length

				break
			}
		}
	}

	return best
}

// earliestTag finds the first occurrence of an open or close marker.
func earliestTag(text string, kind string) (int, int) {
	foundAt, foundTag := -1, -1

	for i, tag := range thinkingTags {
		marker := tag.open
		if kind == "close" {
			marker = tag.close
		}

		position := strings.Index(text, marker)
		if position != -1 && (foundAt == -1 || position < foundAt) {
			foundAt, foundTag = position, i
		}
	}

	return foundAt, foundTag
}

// trimSeparator drops the newline a model writes after a closing tag.
func trimSeparator(text string) string {
	if strings.HasPrefix(text, "\n\n") {
		return text[2:]
	}

	if strings.HasPrefix(text, "\n") {
		return text[1:]
	}

	return text
}

// nativeReasoningStripper removes inline tags from the native reasoning field,
// where a model sometimes repeats them.
type nativeReasoningStripper struct {
	buffer string
}

func (s *nativeReasoningStripper) push(chunk string) string {
	s.buffer += chunk

	var out strings.Builder

	for s.buffer != "" {
		firstAt, firstTag := -1, ""

		for _, tag := range allThinkingTags {
			if position := strings.Index(s.buffer, tag); position != -1 &&
				(firstAt == -1 || position < firstAt) {
				firstAt, firstTag = position, tag
			}
		}

		if firstAt != -1 {
			out.WriteString(s.buffer[:firstAt])
			s.buffer = s.buffer[firstAt+len(firstTag):]

			continue
		}

		held := trailingPrefixLength(s.buffer, allThinkingTags)
		out.WriteString(s.buffer[:len(s.buffer)-held])
		s.buffer = s.buffer[len(s.buffer)-held:]

		break
	}

	return out.String()
}

// finish flushes what is left, unless it is a partial tag that never completed.
func (s *nativeReasoningStripper) finish() string {
	out := s.buffer

	for _, tag := range allThinkingTags {
		if strings.HasPrefix(tag, s.buffer) {
			out = ""

			break
		}
	}

	s.buffer = ""

	return out
}

// thinkingParser splits a stream of content deltas into visible text and reasoning.
//
// It is per stream: a tag may straddle any number of chunks, so the parser holds
// the bytes that could still turn into one.
type thinkingParser struct {
	buffer     string
	inReason   bool
	closingTag string
	native     nativeReasoningStripper
}

func newThinkingParser() *thinkingParser {
	return &thinkingParser{closingTag: thinkingTags[0].close}
}

// idle reports whether the parser holds nothing that a later chunk could complete.
// A chunk with no '<' and an idle parser cannot contain a tag, so it can be
// forwarded untouched.
func (p *thinkingParser) idle(raw []byte) bool {
	return p.buffer == "" && p.native.buffer == "" && !strings.Contains(string(raw), "<")
}

// pushReasoning handles a delta from the native reasoning field.
func (p *thinkingParser) pushReasoning(chunk string) []segment {
	text := p.native.push(chunk)
	if text == "" {
		return nil
	}

	return []segment{reasoningSegment(text)}
}

// pushContent handles a delta from the visible content field.
func (p *thinkingParser) pushContent(chunk string) []segment {
	var out []segment

	if pending := p.native.finish(); pending != "" {
		out = append(out, reasoningSegment(pending))
	}

	p.buffer += chunk

	for p.buffer != "" {
		if p.inReason {
			if closeAt := strings.Index(p.buffer, p.closingTag); closeAt != -1 {
				if closeAt > 0 {
					out = append(out, reasoningSegment(p.buffer[:closeAt]))
				}

				p.buffer = trimSeparator(p.buffer[closeAt+len(p.closingTag):])
				p.inReason = false

				continue
			}

			held := trailingPrefixLength(p.buffer, []string{p.closingTag})
			safe := len(p.buffer) - held

			if safe > 0 {
				out = append(out, reasoningSegment(p.buffer[:safe]))
			}

			p.buffer = p.buffer[safe:]

			break
		}

		openAt, openTag := earliestTag(p.buffer, "open")
		closeAt, closeTag := earliestTag(p.buffer, "close")

		if openAt != -1 && (closeAt == -1 || openAt < closeAt) {
			if openAt > 0 {
				out = append(out, textSegment(p.buffer[:openAt]))
			}

			p.buffer = p.buffer[openAt+len(thinkingTags[openTag].open):]
			p.closingTag = thinkingTags[openTag].close
			p.inReason = true

			continue
		}

		if closeAt != -1 {
			if closeAt > 0 {
				out = append(out, textSegment(p.buffer[:closeAt]))
			}

			p.buffer = trimSeparator(p.buffer[closeAt+len(thinkingTags[closeTag].close):])

			continue
		}

		held := trailingPrefixLength(p.buffer, allThinkingTags)
		safe := len(p.buffer) - held

		if safe > 0 {
			out = append(out, textSegment(p.buffer[:safe]))
		}

		p.buffer = p.buffer[safe:]

		break
	}

	return out
}

// finish flushes whatever is still buffered at the end of a stream.
func (p *thinkingParser) finish() []segment {
	var out []segment

	if pending := p.native.finish(); pending != "" {
		out = append(out, reasoningSegment(pending))
	}

	if p.buffer != "" {
		out = append(out, segment{isReasoning: p.inReason, text: p.buffer})
	}

	p.buffer = ""

	return out
}
