package memopdf

import (
	"bytes"
	"encoding/hex"
	"strings"
	"unicode/utf16"
)

// decodeHex and decodeUTF16BE are test helpers mirroring the production
// encoder so a round-trip assertion needs no PDF library.
func decodeHex(payload []byte) ([]byte, error) {
	raw := make([]byte, hex.DecodedLen(len(payload)))
	_, err := hex.Decode(raw, payload)
	return raw, err
}

func decodeUTF16BE(raw []byte) string {
	units := make([]uint16, 0, len(raw)/2)
	for i := 0; i+1 < len(raw); i += 2 {
		units = append(units, uint16(raw[i])<<8|uint16(raw[i+1]))
	}
	return string(utf16.Decode(units))
}

// ExtractTextForTest decodes the UTF-16 hex strings from every page content
// stream, in page order. It is a test-only, deliberately small reader: it
// understands just the shape of files this package writes, enough to assert
// text content and page order without an external PDF tool.
func ExtractTextForTest(pdf []byte) []string {
	pages := splitPages(pdf)
	result := make([]string, 0, len(pages))
	for _, page := range pages {
		_, after, ok := bytes.Cut(page, []byte("stream\n"))
		if !ok {
			result = append(result, "")
			continue
		}
		body := after
		if end := bytes.Index(body, []byte("\nendstream")); end >= 0 {
			body = body[:end]
		}
		var builder strings.Builder
		for {
			open := bytes.IndexByte(body, '<')
			if open < 0 {
				break
			}
			close := bytes.IndexByte(body[open:], '>')
			if close < 0 {
				break
			}
			hexPayload := body[open+1 : open+close]
			raw := make([]byte, hex.DecodedLen(len(hexPayload)))
			if _, err := hex.Decode(raw, hexPayload); err != nil {
				panic(err)
			}
			units := make([]uint16, 0, len(raw)/2)
			for i := 0; i+1 < len(raw); i += 2 {
				units = append(units, uint16(raw[i])<<8|uint16(raw[i+1]))
			}
			builder.WriteString(string(utf16.Decode(units)))
			builder.WriteByte('\n')
			body = body[open+close+1:]
		}
		result = append(result, strings.TrimRight(builder.String(), "\n"))
	}
	return result
}

// splitPages cuts a serialized PDF into one chunk per page object, ordered by
// object number. Page objects are recognized by their "/Type /Page" marker.
func splitPages(pdf []byte) [][]byte {
	chunks := bytes.Split(pdf, []byte(" obj\n"))
	pages := make([][]byte, 0)
	for _, chunk := range chunks {
		if bytes.Contains(chunk, []byte("/Type /Page ")) && !bytes.Contains(chunk, []byte("/Type /Pages")) {
			pages = append(pages, chunk)
		}
	}
	return pages
}

// ExtractLinksForTest returns the URI strings carried by link annotations, in
// object order, so tests can assert source links and their targets.
func ExtractLinksForTest(pdf []byte) []string {
	links := make([]string, 0)
	rest := pdf
	for {
		idx := bytes.Index(rest, []byte("/Subtype /Link"))
		if idx < 0 {
			return links
		}
		uri := bytes.Index(rest[idx:], []byte("/URI ("))
		if uri < 0 {
			return links
		}
		start := idx + uri + len("/URI (")
		end := start
		for end < len(rest) && rest[end] != ')' {
			if rest[end] == '\\' {
				end++
			}
			end++
		}
		links = append(links, string(rest[start:end]))
		rest = rest[end:]
	}
}
