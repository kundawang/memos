// Package actionitem contains the transport-independent rules for extracting
// action items from a memo and appending a user-confirmed checklist.
//
// The AI protocol call lives in provider/ai; this package owns the bounded
// input, candidate validation and deduplication, the memo version fingerprint,
// and the Markdown checklist rendering. It has no HTTP or SQL dependencies.
package actionitem

import (
	"crypto/sha256"
	"encoding/hex"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/pkg/errors"
)

const (
	// MaxContentRunes bounds the memo body sent to the model. A meeting note
	// is far shorter; the cap keeps the request bounded regardless of the
	// instance's memo content limit.
	MaxContentRunes = 12000
	// MaxCandidates is the most candidates one preview may return.
	MaxCandidates = 10
	// MaxTextRunes bounds one action sentence.
	MaxTextRunes = 200
	// MaxSnippetRunes bounds one source excerpt shown to the user.
	MaxSnippetRunes = 300
	// MaxSelectedItems bounds how many candidates one confirmation appends.
	MaxSelectedItems = MaxCandidates

	// ChecklistHeading is the Markdown heading inserted above an appended
	// checklist. Memo content is user data in the memo's own language, so the
	// generated block uses the product's canonical English label rather than
	// guessing the caller's locale server-side.
	ChecklistHeading = "Action items"

	versionPrefix = "ai-action-v1:"
)

// Candidate is one validated, deduplicated action candidate with its source.
type Candidate struct {
	Text          string
	SourceSnippet string
}

// Draft is one model-returned item before domain validation. The provider
// package decodes the model JSON into this shape.
type Draft struct {
	Text          string
	SourceSnippet string
}

// Issue classifies a preview result the pipeline cannot serve. The API maps
// each issue to a distinct diagnosable error reason.
type Issue string

const (
	// IssueEmpty means the model returned no usable action item.
	IssueEmpty Issue = "empty"
	// IssueTooMany means the model returned more items than MaxCandidates.
	IssueTooMany Issue = "too_many"
	// IssueInvalid means an item violates the text bounds.
	IssueInvalid Issue = "invalid_item"
)

// ExtractionError is a diagnosable rejection of a model result. It never
// carries the provider's transport error; bad JSON is reported by the provider
// layer as a parse error.
type ExtractionError struct {
	Issue     Issue
	Message   string
	Received  int
	Limit     int
	ItemIndex int
}

// Error implements error.
func (e *ExtractionError) Error() string {
	if e == nil {
		return "action item extraction failed"
	}
	return e.Message
}

// leadingMarker matches a Markdown list/task marker a model may prefix to an
// action sentence despite being asked for plain text: "- [ ] ", "* [x] ",
// "1. ", or a bare "[ ]". The checkbox's trailing whitespace is optional so a
// marker-only item like "- [ ]" normalizes to empty.
var leadingMarker = regexp.MustCompile(`^(?:(?:[-*+]|\d{1,3}[.)])[ \t]+)?(?:\[[ xX]\][ \t]*)?`)

// BoundContent returns at most MaxContentRunes runes of content and reports
// whether the body was truncated to fit the bounded model input.
func BoundContent(content string) (bounded string, truncated bool) {
	if utf8.RuneCountInString(content) <= MaxContentRunes {
		return content, false
	}
	runes := []rune(content)
	return string(runes[:MaxContentRunes]), true
}

// NormalizeText turns a model-supplied action sentence into a single clean
// checklist line: whitespace is collapsed, a leading list/task marker is
// removed, and the result is trimmed.
func NormalizeText(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	text = leadingMarker.ReplaceAllString(text, "")
	return strings.TrimSpace(text)
}

// DedupeKey returns the comparison key for two action texts: case-folded,
// whitespace-collapsed, with trailing sentence punctuation ignored so
// "Back up Wednesday." and "back up Wednesday" are the same candidate.
func DedupeKey(text string) string {
	key := strings.ToLower(strings.Join(strings.Fields(text), " "))
	return strings.TrimRight(key, "。.!?！？；;，,、")
}

// BuildCandidates validates the parsed model drafts, drops blank items,
// enforces the count and text bounds, deduplicates by DedupeKey keeping the
// first occurrence, and resolves each source excerpt against the memo content.
//
// The over-count check runs on the raw draft count so a model that ignores the
// requested cap is diagnosed instead of silently truncated.
func BuildCandidates(content string, drafts []Draft) ([]Candidate, error) {
	if len(drafts) > MaxCandidates {
		return nil, &ExtractionError{
			Issue:    IssueTooMany,
			Message:  "the model returned more action items than the limit",
			Received: len(drafts),
			Limit:    MaxCandidates,
		}
	}

	candidates := make([]Candidate, 0, len(drafts))
	seen := make(map[string]struct{}, len(drafts))
	for index, draft := range drafts {
		text := NormalizeText(draft.Text)
		if text == "" {
			continue
		}
		if utf8.RuneCountInString(text) > MaxTextRunes {
			return nil, &ExtractionError{
				Issue:     IssueInvalid,
				Message:   "one action item exceeds the maximum length",
				ItemIndex: index,
				Limit:     MaxTextRunes,
			}
		}
		key := DedupeKey(text)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		candidates = append(candidates, Candidate{
			Text:          text,
			SourceSnippet: ResolveSnippet(content, draft.SourceSnippet, text),
		})
	}
	if len(candidates) == 0 {
		return nil, &ExtractionError{
			Issue:    IssueEmpty,
			Message:  "the model did not return any usable action items",
			Received: len(drafts),
			Limit:    MaxCandidates,
		}
	}
	return candidates, nil
}

// ResolveSnippet returns a bounded verbatim excerpt from content that supports
// the candidate. The model's quoted snippet wins when it occurs verbatim;
// otherwise the candidate text itself is located as a line; otherwise an empty
// string is returned so the UI hides the source line rather than showing a
// fabricated quote.
func ResolveSnippet(content, requested, actionText string) string {
	if snippet := strings.TrimSpace(requested); snippet != "" {
		if excerpt, ok := verbatimExcerpt(content, snippet); ok {
			return boundRunes(excerpt, MaxSnippetRunes)
		}
	}
	if actionText = strings.TrimSpace(actionText); actionText != "" {
		if excerpt, ok := lineExcerptForText(content, actionText); ok {
			return boundRunes(excerpt, MaxSnippetRunes)
		}
	}
	return ""
}

// verbatimExcerpt verifies the quoted snippet occurs in the content and returns
// it (trimmed of surrounding whitespace).
func verbatimExcerpt(content, snippet string) (string, bool) {
	if strings.Contains(content, snippet) {
		return strings.TrimSpace(snippet), true
	}
	// The model may have folded line wrapping or added indentation; compare
	// against the content with whitespace runs collapsed on both sides.
	collapsedContent := collapseWhitespace(content)
	collapsedSnippet := collapseWhitespace(snippet)
	if collapsedSnippet != "" && strings.Contains(collapsedContent, collapsedSnippet) {
		return collapsedSnippet, true
	}
	return "", false
}

// lineExcerptForText finds the content line carrying the strongest overlap with
// the candidate text and returns that line as the excerpt. It is a fallback for
// paraphrased quotes; the model is instructed to quote verbatim.
func lineExcerptForText(content, actionText string) (string, bool) {
	keyRunes := []rune(DedupeKey(actionText))
	if len(keyRunes) < 4 {
		return "", false
	}
	bestScore := 0
	bestLine := ""
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		score := overlapRuneCount(DedupeKey(trimmed), keyRunes)
		if score > bestScore {
			bestScore = score
			bestLine = trimmed
		}
	}
	// Require at least half of the candidate's runes to appear in the line so
	// an unrelated line is never attached as a source.
	if bestLine != "" && bestScore*2 >= len(keyRunes) {
		return bestLine, true
	}
	return "", false
}

// overlapRuneCount counts how many runes of key occur in text (multiset overlap,
// enough for a short excerpt match without a full sequence alignment).
func overlapRuneCount(text string, key []rune) int {
	counts := make(map[rune]int, len(key))
	for _, r := range key {
		counts[r]++
	}
	score := 0
	for _, r := range text {
		if counts[r] > 0 {
			counts[r]--
			score++
		}
	}
	return score
}

func collapseWhitespace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func boundRunes(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return string([]rune(s)[:maxRunes]) + "…"
}

// VersionFingerprint is the opaque version token a preview returns and a
// confirmation echoes. It fingerprints the exact memo content, so any edit —
// including two edits within the same second that share updated_ts — changes
// the token.
func VersionFingerprint(content string) string {
	sum := sha256.Sum256([]byte(content))
	return versionPrefix + hex.EncodeToString(sum[:16])
}

// VersionMatches reports whether the token was issued for the given content.
func VersionMatches(token, content string) bool {
	return token != "" && token == VersionFingerprint(content)
}

// AppendChecklist appends the confirmed items to content as a separate Markdown
// task-list section. The original content is preserved verbatim as the prefix;
// the returned string is the only thing the caller writes. Selected texts are
// normalized, validated and deduplicated defensively.
func AppendChecklist(content string, texts []string) (string, int, error) {
	if len(texts) == 0 {
		return "", 0, errors.New("at least one action item is required")
	}
	if len(texts) > MaxSelectedItems {
		return "", 0, &ExtractionError{
			Issue:    IssueTooMany,
			Message:  "at most 10 action items can be appended at once",
			Received: len(texts),
			Limit:    MaxSelectedItems,
		}
	}

	items := make([]string, 0, len(texts))
	seen := make(map[string]struct{}, len(texts))
	for index, raw := range texts {
		text := NormalizeText(raw)
		if text == "" {
			return "", 0, &ExtractionError{
				Issue:     IssueInvalid,
				Message:   "action item text must not be empty",
				ItemIndex: index,
			}
		}
		if utf8.RuneCountInString(text) > MaxTextRunes {
			return "", 0, &ExtractionError{
				Issue:     IssueInvalid,
				Message:   "one action item exceeds the maximum length",
				ItemIndex: index,
				Limit:     MaxTextRunes,
			}
		}
		key := DedupeKey(text)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		items = append(items, text)
	}
	if len(items) == 0 {
		return "", 0, &ExtractionError{Issue: IssueEmpty, Message: "no action items to append"}
	}

	var builder strings.Builder
	base := strings.TrimRight(content, "\r\n")
	if base == "" {
		builder.WriteString("## ")
		builder.WriteString(ChecklistHeading)
		builder.WriteString("\n\n")
	} else {
		builder.WriteString(base)
		builder.WriteString("\n\n## ")
		builder.WriteString(ChecklistHeading)
		builder.WriteString("\n\n")
	}
	for _, item := range items {
		builder.WriteString("- [ ] ")
		builder.WriteString(item)
		builder.WriteString("\n")
	}
	return builder.String(), len(items), nil
}
