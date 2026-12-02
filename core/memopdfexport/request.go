// Package memopdfexport builds filtered PDF review documents from the memos
// a caller is allowed to read. Unlike the full user archive, a review document
// narrows by time range, tag, and arbitrary CEL filter, then renders each memo
// as plain text with a source link for an offline reviewer.
package memopdfexport

import (
	"net/url"
	"strings"
	"time"

	"github.com/pkg/errors"

	"github.com/usememos/memos/store"
)

// MaxExportMemos bounds how many memos one review document may contain. It
// keeps the read phase and the in-memory document finite even when a broad
// filter matches a large history.
const MaxExportMemos = 2000

// MaxContentBytes bounds the rendered content of one memo. Longer memos are
// truncated with a marker rather than letting one note dominate the document.
const MaxContentBytes = 100 * 1024

// Request is the validated filter for one review document.
type Request struct {
	// Tag, when non-empty, keeps only memos carrying that exact tag.
	Tag string
	// From and To bracket the memo creation time by second. Both are optional;
	// nil leaves that end open. To is inclusive through the end of its second.
	From *time.Time
	To   *time.Time
	// Filter is an optional CEL expression in the memo filter language, the
	// same expression a ListMemos call accepts.
	Filter string
}

// ParseRequest parses the transport-level query values into a Request. Date
// values use RFC 3339 or the compact YYYY-MM-DD form; a bad value is an error
// so the caller gets a definite refusal instead of a silent empty document.
func ParseRequest(tag, from, to, filter string) (*Request, error) {
	request := &Request{Tag: strings.TrimSpace(tag), Filter: strings.TrimSpace(filter)}

	if from != "" {
		parsed, _, err := parseDateOrTimestamp(from)
		if err != nil {
			return nil, errors.Wrap(err, "invalid from date")
		}
		request.From = &parsed
	}
	if to != "" {
		parsed, isBareDate, err := parseDateOrTimestamp(to)
		if err != nil {
			return nil, errors.Wrap(err, "invalid to date")
		}
		if isBareDate {
			// A bare end date names the whole day, not its first second.
			parsed = parsed.Add(24*time.Hour - time.Second)
		}
		request.To = &parsed
	}
	if request.From != nil && request.To != nil && request.From.After(*request.To) {
		return nil, errors.New("from date must not be after to date")
	}
	return request, nil
}

// parseDateOrTimestamp accepts a full RFC 3339 instant or a calendar date.
// A bare date is taken as midnight UTC of that day; the boolean reports which
// form was supplied so an end-of-range date can be expanded to the full day.
func parseDateOrTimestamp(value string) (time.Time, bool, error) {
	value = strings.TrimSpace(value)
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed.UTC().Truncate(time.Second), false, nil
	}
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, false, errors.Errorf("expected RFC 3339 timestamp or YYYY-MM-DD date, got %q", value)
	}
	return parsed.UTC(), true, nil
}

// ToFindMemo translates the request into a store filter. accessScope carries
// the caller's read predicate; the drivers apply it together with the CEL
// conditions, so inaccessible memos are excluded at the database, including
// memos placed in Spaces the caller no longer belongs to.
func (r *Request) ToFindMemo(accessScope *store.MemoAccessScope) (*store.FindMemo, error) {
	limit := MaxExportMemos + 1
	find := &store.FindMemo{
		Access:         accessScope,
		OrderByTimeAsc: true,
		Limit:          &limit,
	}
	state := store.Normal
	find.RowStatus = &state

	conditions := make([]string, 0, 3)
	if r.Tag != "" {
		// The tag field is a JSON-list virtual alias; membership is the
		// supported comparison, equality is rejected by the filter engine.
		conditions = append(conditions, "tag in ["+quoteCEL(r.Tag)+"]")
	}
	if r.From != nil {
		conditions = append(conditions, "created_ts >= timestamp("+quoteCEL(r.From.Format(time.RFC3339))+")")
	}
	if r.To != nil {
		// The end instant is inclusive through its second; a bare date was
		// expanded to the end of its day during parsing.
		conditions = append(conditions, "created_ts <= timestamp("+quoteCEL(r.To.Format(time.RFC3339))+")")
	}
	if r.Filter != "" {
		conditions = append(conditions, "("+r.Filter+")")
	}
	if len(conditions) > 0 {
		find.Filters = []string{strings.Join(conditions, " && ")}
	}
	return find, nil
}

// quoteCEL renders a CEL double-quoted string literal.
func quoteCEL(value string) string {
	var builder strings.Builder
	builder.WriteByte('"')
	for _, r := range value {
		switch r {
		case '\\', '"':
			builder.WriteByte('\\')
			builder.WriteRune(r)
		case '\n':
			builder.WriteString(`\n`)
		case '\r':
			builder.WriteString(`\r`)
		case '\t':
			builder.WriteString(`\t`)
		default:
			builder.WriteRune(r)
		}
	}
	builder.WriteByte('"')
	return builder.String()
}

// sourceURL builds the absolute memo detail link from the instance base URL.
func sourceURL(instanceURL, uid string) string {
	base := strings.TrimRight(instanceURL, "/")
	return base + "/memos/" + url.PathEscape(uid)
}
