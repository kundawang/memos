package feed

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"html"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/pkg/errors"
	"github.com/yuin/goldmark"
	gast "github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	ghtml "github.com/yuin/goldmark/renderer/html"
	"github.com/yuin/goldmark/text"

	"github.com/usememos/memos/store"
)

// feedFormat selects the syndication dialect.
type feedFormat string

const (
	// formatRSS renders RSS 2.0 with the content:encoded module.
	formatRSS feedFormat = "rss"
	// formatAtom renders Atom 1.0.
	formatAtom feedFormat = "atom"
)

const (
	rssMediaType    = "application/rss+xml"
	atomMediaType   = "application/atom+xml"
	rssContentType  = rssMediaType + "; charset=utf-8"
	atomContentType = atomMediaType + "; charset=utf-8"

	// XML namespace identifiers are fixed canonical URIs; they are not fetched
	// and must stay exactly as the RSS/Atom specifications define them.
	atomXMLNamespace    = "http://www.w3.org/2005/Atom"              //nolint:revive // canonical XML namespace URI
	contentXMLNamespace = "http://purl.org/rss/1.0/modules/content/" //nolint:revive // canonical XML namespace URI

	// maxTitleRunes bounds the plain-text item title derived from the first line.
	maxTitleRunes = 100
	// maxSummaryRunes bounds the plain-text Atom summary.
	maxSummaryRunes = 240
)

// feedItem is one rendered feed entry.
type feedItem struct {
	// MemoUID is the stable public identifier embedded in the GUID and link.
	MemoUID string
	Title   string
	// HTML is the sanitized Markdown rendering embedded in the feed body.
	HTML string
	// Summary is a plain-text excerpt for Atom summaries.
	Summary string
	// AuthorName is the memo author's display name.
	AuthorName string
	CreatedTs  int64
	UpdatedTs  int64
}

// feedModel is the complete, request-independent input for one feed document.
type feedModel struct {
	Format           feedFormat
	BaseURL          string
	SelfURL          string
	OwnerName        string
	OwnerUsername    string
	InstanceTitle    string
	ChannelUpdatedTs int64
	Items            []*feedItem
}

// feedETag returns a strong validator over the exact serialized feed bytes.
// The feed body contains only stored timestamps and stable identities, so an
// unchanged feed produces the same ETag on every request and every replica.
func feedETag(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func contentTypeFor(format feedFormat) string {
	if format == formatAtom {
		return atomContentType
	}
	return rssContentType
}

// matchIfNoneMatch reports whether any comma-separated validator in the
// If-None-Match header equals the current strong ETag. Weak validators are
// accepted only when they match byte-for-byte after stripping the W/ prefix.
func matchIfNoneMatch(header, etag string) bool {
	if strings.TrimSpace(header) == "" {
		return false
	}
	for candidate := range strings.SplitSeq(header, ",") {
		candidate = strings.TrimSpace(candidate)
		candidate = strings.TrimPrefix(candidate, "W/")
		candidate = strings.TrimSpace(candidate)
		if candidate == "*" || candidate == etag {
			return true
		}
	}
	return false
}

// renderFeed serializes the model as deterministic RSS or Atom XML.
func renderFeed(model *feedModel) ([]byte, error) {
	var doc any
	switch model.Format {
	case formatAtom:
		doc = buildAtomDocument(model)
	default:
		doc = buildRSSDocument(model)
	}

	var buffer bytes.Buffer
	buffer.WriteString(xml.Header)
	buffer.WriteByte('\n')
	encoder := xml.NewEncoder(&buffer)
	encoder.Indent("", "  ")
	if err := encoder.Encode(doc); err != nil {
		return nil, errors.Wrapf(err, "encode %s feed", model.Format)
	}
	return buffer.Bytes(), nil
}

// rssDocument is the RSS 2.0 envelope.
type rssDocument struct {
	XMLName   xml.Name   `xml:"rss"`
	Version   string     `xml:"version,attr"`
	AtomNS    string     `xml:"xmlns:atom,attr"`
	ContentNS string     `xml:"xmlns:content,attr"`
	Channel   rssChannel `xml:"channel"`
}

type rssChannel struct {
	Title         string        `xml:"title"`
	Link          string        `xml:"link"`
	Description   string        `xml:"description"`
	Language      string        `xml:"language"`
	LastBuildDate string        `xml:"lastBuildDate,omitempty"`
	AtomSelf      []rssAtomLink `xml:"atom:link"`
	Items         []rssItem     `xml:"item"`
}

type rssAtomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr"`
	Type string `xml:"type,attr"`
}

type rssItem struct {
	Title          string  `xml:"title"`
	Link           string  `xml:"link"`
	GUID           rssGUID `xml:"guid"`
	PubDate        string  `xml:"pubDate"`
	Author         string  `xml:"author,omitempty"`
	Description    string  `xml:"description"`
	ContentEncoded string  `xml:"content:encoded"`
}

// rssGUID is the RSS guid element; isPermaLink is an attribute of guid itself.
type rssGUID struct {
	IsPermaLink string `xml:"isPermaLink,attr"`
	Value       string `xml:",chardata"`
}

func buildRSSDocument(model *feedModel) *rssDocument {
	channelTitle := feedChannelTitle(model)
	channel := rssChannel{
		Title:       channelTitle,
		Link:        model.BaseURL + "/",
		Description: feedChannelDescription(model),
		Language:    "en-us",
		AtomSelf: []rssAtomLink{{
			Href: model.SelfURL,
			Rel:  "self",
			Type: rssMediaType,
		}},
	}
	if model.ChannelUpdatedTs > 0 {
		channel.LastBuildDate = formatRFC1123(model.ChannelUpdatedTs)
	}
	channel.Items = make([]rssItem, 0, len(model.Items))
	for _, item := range model.Items {
		permalink := model.BaseURL + "/memos/" + item.MemoUID
		// pubDate carries the last modification time so an edited entry's date
		// changes while its GUID/link (the memo UID permalink) stays stable.
		channel.Items = append(channel.Items, rssItem{
			Title:          item.Title,
			Link:           permalink,
			GUID:           rssGUID{IsPermaLink: "true", Value: permalink},
			PubDate:        formatRFC1123(item.UpdatedTs),
			Author:         item.AuthorName,
			Description:    item.HTML,
			ContentEncoded: item.HTML,
		})
	}
	return &rssDocument{
		Version:   "2.0",
		AtomNS:    atomXMLNamespace,
		ContentNS: contentXMLNamespace,
		Channel:   channel,
	}
}

// atomDocument is the Atom 1.0 envelope in the default Atom namespace.
type atomDocument struct {
	XMLName xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	Title   string      `xml:"title"`
	Links   []atomLink  `xml:"link"`
	ID      string      `xml:"id"`
	Updated string      `xml:"updated"`
	Author  *atomAuthor `xml:"author,omitempty"`
	Entries []atomEntry `xml:"entry"`
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr,omitempty"`
	Type string `xml:"type,attr,omitempty"`
}

type atomAuthor struct {
	Name string `xml:"name"`
}

type atomEntry struct {
	Title     string      `xml:"title"`
	Link      atomLink    `xml:"link"`
	ID        string      `xml:"id"`
	Published string      `xml:"published"`
	Updated   string      `xml:"updated"`
	Author    *atomAuthor `xml:"author,omitempty"`
	Summary   string      `xml:"summary,omitempty"`
	Content   atomContent `xml:"content"`
}

type atomContent struct {
	Type string `xml:"type,attr"`
	Body string `xml:",chardata"`
}

func buildAtomDocument(model *feedModel) *atomDocument {
	updatedTs := model.ChannelUpdatedTs
	if updatedTs == 0 && len(model.Items) > 0 {
		updatedTs = model.Items[0].UpdatedTs
	}
	doc := &atomDocument{
		Title: feedChannelTitle(model),
		Links: []atomLink{
			{Href: model.SelfURL, Rel: "self", Type: atomMediaType},
			{Href: model.BaseURL + "/", Rel: "alternate", Type: "text/html"},
		},
		// The feed identity is the capability URL itself, which is stable for the
		// lifetime of one token and changes only on rotation/re-enable.
		ID:      model.SelfURL,
		Updated: formatRFC3339(updatedTs),
		Author:  &atomAuthor{Name: model.OwnerName},
		Entries: make([]atomEntry, 0, len(model.Items)),
	}
	for _, item := range model.Items {
		permalink := model.BaseURL + "/memos/" + item.MemoUID
		author := (*atomAuthor)(nil)
		if item.AuthorName != "" {
			author = &atomAuthor{Name: item.AuthorName}
		}
		doc.Entries = append(doc.Entries, atomEntry{
			Title:     item.Title,
			Link:      atomLink{Href: permalink, Rel: "alternate", Type: "text/html"},
			ID:        permalink,
			Published: formatRFC3339(item.CreatedTs),
			Updated:   formatRFC3339(item.UpdatedTs),
			Author:    author,
			Summary:   item.Summary,
			Content:   atomContent{Type: "html", Body: item.HTML},
		})
	}
	return doc
}

func feedChannelTitle(model *feedModel) string {
	// A per-author feed is named after the author; the instance title is kept
	// in the channel description so the dialect stays language-neutral.
	if model.OwnerName != "" {
		return model.OwnerName
	}
	return model.OwnerUsername
}

func feedChannelDescription(model *feedModel) string {
	owner := model.OwnerName
	if owner == "" {
		owner = model.OwnerUsername
	}
	if model.InstanceTitle != "" && model.InstanceTitle != defaultInstanceTitle {
		return "Public memos from " + owner + " on " + model.InstanceTitle
	}
	return "Public memos from " + owner
}

func formatRFC1123(unixSeconds int64) string {
	return time.Unix(unixSeconds, 0).UTC().Format(time.RFC1123)
}

func formatRFC3339(unixSeconds int64) string {
	return time.Unix(unixSeconds, 0).UTC().Format(time.RFC3339)
}

// itemTitle derives a plain-text title from the first non-empty content line,
// stripping Markdown heading markers and truncating on rune boundaries.
func itemTitle(content string) string {
	for line := range strings.SplitSeq(content, "\n") {
		title := strings.TrimSpace(line)
		if title == "" {
			continue
		}
		title = markdownHeadingPrefixRegexp.ReplaceAllString(title, "")
		title = strings.TrimSpace(title)
		if title != "" {
			return truncateRunes(title, maxTitleRunes)
		}
	}
	return "Memo"
}

var markdownHeadingPrefixRegexp = regexp.MustCompile(`^#{1,6}\s*`)

var htmlTagRegexp = regexp.MustCompile(`<[^>]*>`)

// htmlToPlainText turns rendered feed HTML into a whitespace-normalized plain
// text excerpt. Because the HTML was produced by the safe renderer and had
// unauthorized attachment destinations removed, the excerpt cannot carry a
// private attachment URL or executable markup.
func htmlToPlainText(renderedHTML string, maxRunes int) string {
	text := htmlTagRegexp.ReplaceAllString(renderedHTML, "")
	text = html.UnescapeString(text)
	text = strings.Join(strings.Fields(text), " ")
	return truncateRunes(text, maxRunes)
}

func truncateRunes(value string, maxRunes int) string {
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return string(runes[:maxRunes]) + "…"
}

// feedMarkdown is the goldmark instance used for feed bodies. It runs in
// goldmark's safe mode (Unsafe defaults to false): raw HTML blocks and inline
// HTML are omitted and dangerous URL schemes such as javascript: are neutralized.
var feedMarkdown = goldmark.New(
	goldmark.WithExtensions(extension.Table, extension.Strikethrough, extension.TaskList),
	goldmark.WithRendererOptions(ghtml.WithHardWraps()),
)

// renderMemoHTML converts memo Markdown into safe HTML for a feed entry.
// allowedAttachmentUIDs names the attachments currently bound to this memo;
// any managed attachment reference outside that set is stripped so a public
// memo cannot leak a link to a private or unrelated attachment. Relative
// links and allowed attachment URLs are absolutized against baseURL.
func renderMemoHTML(content, baseURL string, allowedAttachmentUIDs map[string]struct{}) (string, string, error) {
	document := feedMarkdown.Parser().Parse(text.NewReader([]byte(content)))

	removedImages := make([]*gast.Image, 0)
	err := gast.Walk(document, func(node gast.Node, entering bool) (gast.WalkStatus, error) {
		if !entering {
			return gast.WalkContinue, nil
		}
		switch typed := node.(type) {
		case *gast.Link:
			typed.Destination = rewriteFeedDestination(typed.Destination, baseURL, allowedAttachmentUIDs)
		case *gast.Image:
			destination, allowed := rewriteImageDestination(typed.Destination, baseURL, allowedAttachmentUIDs)
			if !allowed {
				removedImages = append(removedImages, typed)
			} else {
				typed.Destination = destination
			}
		default:
			// Other inline/block nodes carry no destination that needs filtering.
		}
		return gast.WalkContinue, nil
	})
	if err != nil {
		return "", "", err
	}
	for _, image := range removedImages {
		if parent := image.Parent(); parent != nil {
			parent.RemoveChild(parent, image)
		}
	}

	var rendered bytes.Buffer
	if err := feedMarkdown.Renderer().Render(&rendered, []byte(content), document); err != nil {
		return "", "", err
	}
	safeHTML := rendered.String()
	summary := htmlToPlainText(safeHTML, maxSummaryRunes)
	return safeHTML, summary, nil
}

// rewriteFeedDestination applies the attachment allow-list and absolutizes
// same-site relative destinations for links.
func rewriteFeedDestination(destination []byte, baseURL string, allowed map[string]struct{}) []byte {
	raw := string(destination)
	parsed, err := url.Parse(raw)
	if err != nil {
		return destination
	}
	if uid, managed := managedAttachmentUID(parsed); managed {
		if _, ok := allowed[uid]; !ok {
			// Replace the private/unavailable attachment URL with an empty
			// destination; the link text remains but no secret UID is emitted.
			return []byte("")
		}
		return []byte(baseURL + "/file/attachments/" + url.PathEscape(uid))
	}
	if !parsed.IsAbs() && parsed.Scheme == "" && strings.HasPrefix(parsed.Path, "/") {
		return []byte(baseURL + raw)
	}
	return destination
}

// rewriteImageDestination is rewriteFeedDestination for images, reporting
// whether the image may stay in the feed.
func rewriteImageDestination(destination []byte, baseURL string, allowed map[string]struct{}) ([]byte, bool) {
	raw := string(destination)
	parsed, err := url.Parse(raw)
	if err != nil {
		return destination, true
	}
	if uid, managed := managedAttachmentUID(parsed); managed {
		if _, ok := allowed[uid]; !ok {
			return nil, false
		}
		return []byte(baseURL + "/file/attachments/" + url.PathEscape(uid)), true
	}
	if !parsed.IsAbs() && parsed.Scheme == "" && strings.HasPrefix(parsed.Path, "/") {
		return []byte(baseURL + raw), true
	}
	return destination, true
}

// managedAttachmentUID extracts the attachment UID from a /file/attachments/
// {uid}[/{filename}] URL, including absolute URLs pointing at any host.
func managedAttachmentUID(parsed *url.URL) (string, bool) {
	const prefix = "/file/attachments/"
	if parsed.Path == "/file/attachments" || !strings.HasPrefix(parsed.Path, prefix) {
		return "", false
	}
	rest := strings.TrimPrefix(parsed.Path, prefix)
	segment, _, _ := strings.Cut(rest, "/")
	if segment == "" {
		return "", false
	}
	uid, err := url.PathUnescape(segment)
	if err != nil {
		uid = segment
	}
	return uid, true
}

// displayName returns the preferred public name for a user.
func displayName(user *store.User) string {
	if user == nil {
		return ""
	}
	if user.Nickname != "" {
		return user.Nickname
	}
	return user.Username
}
