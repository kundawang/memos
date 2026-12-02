// Package tagsuggestion builds the candidate vocabulary for
// AIService.SuggestTags from the tags of the memos a caller is authorized to
// read.
//
// The read scope is supplied by the transport layer as the same typed predicate
// a memo collection uses, and the store applies it in SQL before any tag is
// aggregated. A memo the caller cannot read — another user's private memo, or a
// memo in a Space the caller has not joined — can therefore never contribute a
// candidate.
package tagsuggestion

import (
	"context"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/pkg/errors"

	"github.com/usememos/memos/markdown/parser"
	"github.com/usememos/memos/store"
)

const (
	// MaxCandidateCount is the fixed maximum number of derived tags sent to the
	// model regardless of how large the caller's vocabulary is.
	MaxCandidateCount = 32
	// MaxCandidateTokens is the fixed rough-token budget for the derived candidate
	// list. Four bytes count as one token, the usual approximation for mixed
	// Latin/CJK tag values.
	MaxCandidateTokens = 1024
	// scanPageSize is the page size while collecting tags from readable memos.
	scanPageSize = 1000
	// scanMemoLimit bounds how many normal, readable memos one suggestion scans.
	// Ranking and the budget already bound what reaches the model; this keeps a
	// very large account from making one suggestion request unbounded.
	scanMemoLimit = 5000
)

// Collector derives ranked tag candidates from one reader's readable memos.
type Collector struct {
	Store *store.Store
}

// NewCollector returns a Collector backed by the given store.
func NewCollector(storeInstance *store.Store) *Collector {
	return &Collector{Store: storeInstance}
}

// Candidates returns the reader's existing tags ranked by relevance to the
// draft, then by how many readable memos use each tag, then alphabetically.
// Tags already present in the draft and values the tag grammar rejects are
// excluded; repeated spellings are merged into one candidate. The result is
// trimmed to MaxCandidateCount and MaxCandidateTokens.
//
// scope is the caller's memo read predicate (see server/api.newMemoAccessScope).
// existing are the tags already extracted from the draft.
func (c *Collector) Candidates(ctx context.Context, scope *store.MemoAccessScope, draft string, existing []string) ([]string, error) {
	if c == nil || c.Store == nil {
		return nil, errors.New("tagsuggestion: a store is required")
	}
	if scope == nil {
		// Fail closed: without a scope there is no authorization predicate, so
		// no tag may be collected.
		return nil, errors.New("tagsuggestion: a memo read scope is required")
	}
	stats, err := c.collect(ctx, scope)
	if err != nil {
		return nil, err
	}
	ranked := rank(stats, existing, strings.ToLower(draft))
	return trimBudget(ranked), nil
}

// collect aggregates every valid tag of the reader's normal, readable memos.
// Each tag counts once per memo that carries it, so memoCount is a usage
// frequency rather than an occurrence count. Scanning stops at scanMemoLimit.
func (c *Collector) collect(ctx context.Context, scope *store.MemoAccessScope) ([]tagStat, error) {
	normal := store.Normal
	counts := make(map[string]*tagStat)
	scanned := 0
	offset := 0
	for scanned < scanMemoLimit {
		limit := min(scanPageSize, scanMemoLimit-scanned)
		memos, err := c.Store.ListMemos(ctx, &store.FindMemo{
			RowStatus:        &normal,
			Access:           scope,
			ExcludeContent:   true,
			Limit:            &limit,
			Offset:           &offset,
			OrderByUpdatedTs: true,
		})
		if err != nil {
			return nil, errors.Wrap(err, "list readable memos for tag candidates")
		}
		if len(memos) == 0 {
			break
		}
		scanned += len(memos)
		offset += len(memos)
		for _, memo := range memos {
			// Payload tags are the markdown engine's canonical extraction and are
			// the same counts UserStats exposes. Deduplicate within one memo so a
			// repeated hashtag does not inflate usage.
			seenInMemo := make(map[string]struct{}, len(memo.Payload.GetTags()))
			for _, tag := range memo.Payload.GetTags() {
				if !ValidTag(tag) {
					continue
				}
				if _, ok := seenInMemo[tag]; ok {
					continue
				}
				seenInMemo[tag] = struct{}{}
				stat := counts[tag]
				if stat == nil {
					stat = &tagStat{spelling: tag}
					counts[tag] = stat
				}
				stat.memoCount++
			}
		}
		if len(memos) < limit {
			break
		}
	}
	stats := make([]tagStat, 0, len(counts))
	for _, stat := range counts {
		stats = append(stats, *stat)
	}
	return stats, nil
}

type tagStat struct {
	spelling  string
	memoCount int
}

type rankedTag struct {
	spelling  string
	relevance int
	memoCount int
}

// rank orders candidates by how strongly the draft names the tag, then by usage
// frequency, then by spelling. Frequency alone is not relevance: a tag used in
// every memo still trails a tag the draft explicitly names.
func rank(stats []tagStat, existing []string, draftLower string) []string {
	existingSet := make(map[string]struct{}, len(existing))
	for _, tag := range existing {
		existingSet[tag] = struct{}{}
	}
	ranked := make([]rankedTag, 0, len(stats))
	for _, stat := range stats {
		if _, ok := existingSet[stat.spelling]; ok {
			continue
		}
		ranked = append(ranked, rankedTag{
			spelling:  stat.spelling,
			relevance: relevance(stat.spelling, draftLower),
			memoCount: stat.memoCount,
		})
	}
	slices.SortFunc(ranked, func(a, b rankedTag) int {
		if a.relevance != b.relevance {
			return b.relevance - a.relevance
		}
		if a.memoCount != b.memoCount {
			return b.memoCount - a.memoCount
		}
		return strings.Compare(a.spelling, b.spelling)
	})
	out := make([]string, 0, len(ranked))
	for _, entry := range ranked {
		out = append(out, entry.spelling)
	}
	return out
}

// relevance scores how well one tag fits the draft text (already lower-cased).
// A tag spelling that occurs as a complete term in the draft scores four; for a
// hierarchical tag (containing "/"), each of its segments that occurs scores
// one. Segments shorter than two runes are ignored so a one-letter segment
// cannot match by coincidence. ASCII terms require word boundaries, so "go"
// does not match "going"; non-ASCII text such as Chinese matches by substring.
func relevance(tag, draftLower string) int {
	lowerTag := strings.ToLower(tag)
	score := 0
	if containsTerm(draftLower, lowerTag) {
		score += 4
	}
	if strings.Contains(lowerTag, "/") {
		for segment := range strings.SplitSeq(lowerTag, "/") {
			if utf8.RuneCountInString(segment) < 2 {
				continue
			}
			if containsTerm(draftLower, segment) {
				score++
			}
		}
	}
	return score
}

// containsTerm reports whether needle occurs in haystack. Pure ASCII
// alphanumeric/underscore needles must be bounded by non-word bytes; any other
// needle (for example a CJK segment or a hyphenated spelling) uses substring
// matching.
func containsTerm(haystack, needle string) bool {
	if needle == "" {
		return false
	}
	if isASCIIWord(needle) {
		return containsWordBounded(haystack, needle)
	}
	return strings.Contains(haystack, needle)
}

func isASCIIWord(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b == '_' || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') {
			continue
		}
		return false
	}
	return true
}

func containsWordBounded(haystack, needle string) bool {
	start := 0
	for {
		index := strings.Index(haystack[start:], needle)
		if index < 0 {
			return false
		}
		at := start + index
		beforeOK := at == 0 || !isWordByte(haystack[at-1])
		after := at + len(needle)
		afterOK := after >= len(haystack) || !isWordByte(haystack[after])
		if beforeOK && afterOK {
			return true
		}
		start = at + 1
	}
}

func isWordByte(b byte) bool {
	return b == '_' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// trimBudget cuts the ranked list at MaxCandidateCount and at
// MaxCandidateTokens, whichever binds first. It never splits a tag; an entry
// that does not fit the remaining token budget is skipped so a single long tag
// cannot end the list early and later shorter tags still fill it.
func trimBudget(tags []string) []string {
	out := make([]string, 0, min(len(tags), MaxCandidateCount))
	tokens := 0
	for _, tag := range tags {
		if len(out) >= MaxCandidateCount {
			break
		}
		cost := tokenCost(tag)
		if tokens+cost > MaxCandidateTokens {
			continue
		}
		tokens += cost
		out = append(out, tag)
	}
	return out
}

// tokenCost is the rough token cost of one tag value as it reaches the model.
func tokenCost(tag string) int {
	return (len(tag) + 3) / 4
}

// ValidTag reports whether tag is a complete value the Memos tag grammar
// accepts: non-empty, at most 256 bytes, and the whole "#"+tag source is one
// tag match whose value equals tag. This is the same gate the SuggestTags
// handler applies to request and response tags.
func ValidTag(tag string) bool {
	if len(tag) == 0 || len(tag) > 256 {
		return false
	}
	source := []byte("#" + tag)
	matches := parser.FindTagMatches(source)
	return len(matches) == 1 && matches[0].Start == 0 && matches[0].End == len(source) && string(matches[0].Value) == tag
}
