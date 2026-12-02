package memopdf

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEncodeTextRoundTripsChineseAndLatin(t *testing.T) {
	text := "评审备忘录 Review 2026"
	encoded := EncodeText(text)
	require.NotEmpty(t, encoded.Hex)

	// Decode the hex payload back through UTF-16-BE.
	raw, err := decodeHex(encoded.Hex)
	require.NoError(t, err)
	require.Equal(t, text, decodeUTF16BE(raw))
}

func TestEncodeTextWidths(t *testing.T) {
	latin := EncodeText("ab")
	require.InDelta(t, 1000, latin.Advance, 0.01)

	chinese := EncodeText("评审")
	require.InDelta(t, 2000, chinese.Advance, 0.01)

	// A supplementary-plane character (emoji) counts as one full-width glyph.
	emoji := EncodeText("😀")
	require.InDelta(t, 1000, emoji.Advance, 0.01)
}

func TestWrapTextBreaksCJKAnywhereAndLatinAtWords(t *testing.T) {
	// Narrow line: two full-width glyphs fit.
	lines := wrapText("中文测试", 10, 20)
	require.Equal(t, []string{"中文", "测试"}, lines)

	// Latin words stay intact even when longer than the line.
	lines = wrapText("a internationalization b", 10, 55)
	require.Equal(t, []string{"a", "internationalization", "b"}, lines)

	// Explicit newlines, including CRLF, become line breaks.
	lines = wrapText("first\r\nsecond\n", 10.5, 400)
	require.Equal(t, []string{"first", "second", ""}, lines)
}

func TestWriteProducesPaginatedExtractableDocument(t *testing.T) {
	longParagraph := strings.Repeat("这是一段用于审阅的长段落。", 60)
	numerals := []string{"一", "二", "三", "四", "五", "六"}
	letters := []string{"A", "B", "C", "D", "E", "F"}
	// Repeat the long block so the document spans several pages.
	var blocks []Block
	for i := range 6 {
		blocks = append(blocks,
			Block{Kind: BlockTitle, Text: "备忘录 " + numerals[i] + " Memo " + letters[i], SpaceBefore: true},
			Block{Kind: BlockBody, Text: "正文内容 #标签 " + longParagraph},
			Block{Kind: BlockMeta, Text: "2026-03-02T14:05:11Z 来源: http://localhost:8080/memos/abc" + string(rune('0'+i)), Link: &Link{URL: "http://localhost:8080/memos/abc" + string(rune('0'+i))}},
		)
	}
	doc := &Document{
		Title:  "离线审阅 PDF Offline Review",
		Blocks: blocks,
	}

	var buffer bytes.Buffer
	require.NoError(t, Write(&buffer, doc))
	pdf := buffer.Bytes()
	require.True(t, bytes.HasPrefix(pdf, []byte("%PDF-1.4")))
	require.True(t, bytes.HasSuffix(bytes.TrimRight(pdf, "\n"), []byte("%%EOF")))

	pages := ExtractTextForTest(pdf)
	require.GreaterOrEqual(t, len(pages), 2)
	joined := strings.Join(pages, "\n")
	require.Contains(t, joined, "离线审阅 PDF Offline Review")
	require.Contains(t, joined, "备忘录 一 Memo A")
	require.Contains(t, joined, "正文内容 #标签")
	require.Contains(t, joined, "2026-03-02T14:05:11Z")
	require.Contains(t, joined, "备忘录 六 Memo F")
	// Heading on page one, first memo's distinct title there too: page order is stable.
	require.Contains(t, pages[0], "离线审阅 PDF Offline Review")
	require.Contains(t, pages[0], "备忘录 一 Memo A")

	links := ExtractLinksForTest(pdf)
	require.NotEmpty(t, links)
	require.Equal(t, "http://localhost:8080/memos/abc0", links[0])
}

func TestWriteEmptyDocumentStillValid(t *testing.T) {
	var buffer bytes.Buffer
	require.NoError(t, Write(&buffer, &Document{Title: "Empty"}))
	pages := ExtractTextForTest(buffer.Bytes())
	require.Len(t, pages, 1)
	require.Contains(t, pages[0], "Empty")
}

func TestWriteRejectsNilDocumentBeforeTouchingWriter(t *testing.T) {
	var buffer bytes.Buffer
	require.Error(t, Write(&buffer, nil))
	require.Zero(t, buffer.Len())
}
