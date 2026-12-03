package feed

import (
	"encoding/xml"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func sampleModel(format feedFormat) *feedModel {
	return &feedModel{
		Format:           format,
		BaseURL:          "http://example.test",
		SelfURL:          "http://example.test/u/alice/feed." + string(format) + "?key=tok",
		OwnerName:        "Alice",
		OwnerUsername:    "alice",
		InstanceTitle:    "Memos",
		ChannelUpdatedTs: 1700000100,
		Items: []*feedItem{{
			MemoUID:    "fixed-note-1",
			Title:      "Hello world",
			HTML:       "<p>Hello <strong>world</strong></p>",
			Summary:    "Hello world",
			AuthorName: "Alice",
			CreatedTs:  1700000000,
			UpdatedTs:  1700000100,
		}},
	}
}

func TestRenderRSSDocumentShapeAndStableGUID(t *testing.T) {
	body, err := renderFeed(sampleModel(formatRSS))
	require.NoError(t, err)
	raw := string(body)
	require.True(t, strings.HasPrefix(raw, `<?xml version="1.0" encoding="UTF-8"?>`), "xml header: %s", raw[:80])
	require.Contains(t, raw, `<rss version="2.0"`)
	require.Contains(t, raw, `xmlns:atom="http://www.w3.org/2005/Atom"`)
	require.Contains(t, raw, `xmlns:content="http://purl.org/rss/1.0/modules/content/"`)
	require.Contains(t, raw, `<title>Alice</title>`)
	require.Contains(t, raw, `<guid isPermaLink="true">http://example.test/memos/fixed-note-1</guid>`)

	var doc rssDocument
	require.NoError(t, xml.Unmarshal(body, &doc))
	require.Equal(t, "2.0", doc.Version)
	require.Len(t, doc.Channel.Items, 1)
	item := doc.Channel.Items[0]
	permalink := "http://example.test/memos/fixed-note-1"
	require.Equal(t, permalink, item.GUID.Value)
	require.Equal(t, "true", item.GUID.IsPermaLink)
	require.Equal(t, permalink, item.Link)
	// The update time is reflected in pubDate and changes on edit.
	require.Equal(t, formatRFC1123(1700000100), item.PubDate)
	// XML decoding unescapes the embedded HTML back to markup.
	require.Equal(t, "<p>Hello <strong>world</strong></p>", item.Description)
	// content:encoded carries the same escaped HTML in the wire document.
	require.Contains(t, raw, "<content:encoded>&lt;p&gt;Hello &lt;strong&gt;world&lt;/strong&gt;&lt;/p&gt;</content:encoded>")
	// The Atom self-link is a namespaced element; assert it on the wire bytes.
	require.Contains(t, raw, `<atom:link href="http://example.test/u/alice/feed.rss?key=tok" rel="self" type="application/rss+xml"></atom:link>`)

	// Editing the memo changes the body and ETag but not the GUID.
	edited := sampleModel(formatRSS)
	edited.Items[0].UpdatedTs = 1700000999
	edited.Items[0].HTML = "<p>edited body</p>"
	edited.Items[0].Title = "Hello edited"
	editedBody, err := renderFeed(edited)
	require.NoError(t, err)
	require.NotEqual(t, feedETag(body), feedETag(editedBody))
	var editedDoc rssDocument
	require.NoError(t, xml.Unmarshal(editedBody, &editedDoc))
	require.Equal(t, permalink, editedDoc.Channel.Items[0].GUID.Value, "GUID must stay stable across edits")
	require.Equal(t, formatRFC1123(1700000999), editedDoc.Channel.Items[0].PubDate)
}

func TestRenderAtomDocumentShapeAndUpdateTime(t *testing.T) {
	body, err := renderFeed(sampleModel(formatAtom))
	require.NoError(t, err)
	raw := string(body)
	require.Contains(t, raw, `<feed xmlns="http://www.w3.org/2005/Atom">`)

	var doc atomDocument
	require.NoError(t, xml.Unmarshal(body, &doc))
	require.Len(t, doc.Entries, 1)
	entry := doc.Entries[0]
	permalink := "http://example.test/memos/fixed-note-1"
	require.Equal(t, permalink, entry.ID, "Atom id is the stable memo permalink")
	require.Equal(t, permalink, entry.Link.Href)
	require.Equal(t, "text/html", entry.Link.Type)
	require.Equal(t, formatRFC3339(1700000000), entry.Published)
	require.Equal(t, formatRFC3339(1700000100), entry.Updated)
	require.Equal(t, "html", entry.Content.Type)
	require.Equal(t, "<p>Hello <strong>world</strong></p>", entry.Content.Body)
	require.Equal(t, "Alice", doc.Author.Name)
	require.Equal(t, formatRFC3339(1700000100), doc.Updated)
}

func TestFeedETagStableForIdenticalBody(t *testing.T) {
	first, err := renderFeed(sampleModel(formatRSS))
	require.NoError(t, err)
	second, err := renderFeed(sampleModel(formatRSS))
	require.NoError(t, err)
	require.Equal(t, string(first), string(second), "serialization must be deterministic")
	require.Equal(t, feedETag(first), feedETag(second))
	require.Regexp(t, `^"[0-9a-f]{32}"$`, feedETag(first))
}

func TestMatchIfNoneMatch(t *testing.T) {
	etag := `"abc123"`
	require.True(t, matchIfNoneMatch(etag, etag))
	require.True(t, matchIfNoneMatch(`W/"abc123"`, etag))
	require.True(t, matchIfNoneMatch(`"other", "abc123"`, etag))
	require.True(t, matchIfNoneMatch("*", etag))
	require.False(t, matchIfNoneMatch(`"nope"`, etag))
	require.False(t, matchIfNoneMatch("", etag))
}

func TestItemTitle(t *testing.T) {
	require.Equal(t, "First line", itemTitle("# First line\n\nbody"))
	require.Equal(t, "plain", itemTitle("plain"))
	require.Equal(t, "Memo", itemTitle("\n  \n"))
	long := strings.Repeat("好", 200)
	title := itemTitle(long)
	require.Len(t, []rune(title), maxTitleRunes+1) // truncated runes plus ellipsis
	require.True(t, strings.HasSuffix(title, "…"))
}

func TestRenderMemoHTMLRejectsScriptsAndPrivateAttachments(t *testing.T) {
	content := strings.Join([]string{
		"<script>alert('xss')</script>",
		"",
		"[evil scheme](javascript:alert(1))",
		"",
		"![private image](/file/attachments/private-uid-123)",
		"",
		"[private link](/file/attachments/private-link-456)",
		"",
		"![public image](/file/attachments/public-uid-789)",
		"",
		"[public link](/file/attachments/public-link-abc/photo.png)",
		"",
		"![external](https://cdn.example.com/a.png)",
		"",
		"[relative memo](/memos/another-note)",
	}, "\n")
	allowed := map[string]struct{}{
		"public-uid-789":  {},
		"public-link-abc": {},
	}

	renderedHTML, summary, err := renderMemoHTML(content, "http://feed.test", allowed)
	require.NoError(t, err)
	htmlLower := strings.ToLower(renderedHTML)

	// No executable markup or dangerous schemes survive.
	require.NotContains(t, htmlLower, "<script")
	require.NotContains(t, renderedHTML, "alert('xss')", "raw HTML block content must be omitted")
	require.NotContains(t, htmlLower, "javascript:")
	require.NotContains(t, htmlLower, "onerror=")

	// Private/unrelated attachment references are removed from href/src.
	require.NotContains(t, renderedHTML, "private-uid-123")
	require.NotContains(t, renderedHTML, "private-link-456")
	require.NotContains(t, summary, "private-uid-123")
	require.NotContains(t, summary, "private-link-456")

	// Bound attachments are kept and absolutized to canonical attachment URLs.
	require.Contains(t, renderedHTML, `src="http://feed.test/file/attachments/public-uid-789"`)
	require.Contains(t, renderedHTML, `href="http://feed.test/file/attachments/public-link-abc"`)
	// Other absolute and relative links keep working, with relatives absolutized.
	require.Contains(t, renderedHTML, `src="https://cdn.example.com/a.png"`)
	require.Contains(t, renderedHTML, `href="http://feed.test/memos/another-note"`)

	// The rendered HTML embedded in a feed document must not reintroduce the
	// private identifiers through XML escaping or any other field.
	model := sampleModel(formatRSS)
	model.Items[0].HTML = renderedHTML
	model.Items[0].Summary = summary
	body, err := renderFeed(model)
	require.NoError(t, err)
	require.NotContains(t, string(body), "private-uid-123")
	require.NotContains(t, string(body), "private-link-456")
	require.Contains(t, string(body), "public-uid-789")
}
