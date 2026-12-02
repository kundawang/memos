// Package memopdf renders plain-text documents as minimal PDF 1.4 files.
//
// The writer targets offline review: it needs no font file because it uses
// the predefined Adobe-GB1 character collection with the UniGB-UTF16-H
// CMap, which every conforming PDF viewer ships. Text is encoded as UTF-16
// code units, so Chinese and Latin text share one composite font and every
// glyph round-trips through text extraction. The package deliberately covers
// only what memo review needs: wrapped text lines, headings, and link
// annotations.
package memopdf

import (
	"bytes"
	"strings"
	"unicode/utf16"
)

// EncodedText is a PDF hex-string payload (without delimiters) holding UTF-16
// big-endian code units for UniGB-UTF16-H.
type EncodedText struct {
	// Hex is the uppercase hexadecimal representation of the UTF-16-BE bytes.
	Hex []byte
	// Advance is the text width in thousandths of a text-space unit at the
	// font's natural 1000-unit em. Multiply by font size / 1000 for points.
	Advance float64
}

// EncodeText converts UTF-8 text to UTF-16-BE hexadecimal and estimates its
// advance width. The width estimate only drives line wrapping, so it stays
// conservative: full-width code points take one em, everything else half an
// em. Surrogate pairs count as one displayed glyph.
func EncodeText(text string) EncodedText {
	runes := []rune(text)
	units := utf16.Encode(runes)
	hex := make([]byte, 0, len(units)*4)
	const hexdigits = "0123456789ABCDEF"
	advance := 0.0
	for i, unit := range units {
		hex = append(hex, hexdigits[unit>>12], hexdigits[(unit>>8)&0x0F], hexdigits[(unit>>4)&0x0F], hexdigits[unit&0x0F])
		if utf16.IsSurrogate(rune(unit)) {
			// The low surrogate follows; the pair represents one full-width glyph.
			if i+1 < len(units) && utf16.IsSurrogate(rune(units[i+1])) {
				advance += 1000
			}
			continue
		}
		if isFullWidth(rune(unit)) {
			advance += 1000
		} else {
			advance += 500
		}
	}
	return EncodedText{Hex: hex, Advance: advance}
}

// isFullWidth reports whether r occupies a full-width em in a CJK text run.
// The ranges cover the CJK ideographs, kana, hangul, full-width forms, and
// common CJK punctuation an offline review document can contain.
func isFullWidth(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115F: // Hangul Jamo
		return true
	case r >= 0x2E80 && r <= 0x303E: // CJK radicals, Kangxi, CJK punctuation
		return true
	case r >= 0x3041 && r <= 0x33FF: // Hiragana, katakana, CJK symbols
		return true
	case r >= 0x3400 && r <= 0x4DBF: // CJK Extension A
		return true
	case r >= 0x4E00 && r <= 0x9FFF: // CJK Unified Ideographs
		return true
	case r >= 0xA000 && r <= 0xA4CF: // Yi syllables
		return true
	case r >= 0xAC00 && r <= 0xD7A3: // Hangul syllables
		return true
	case r >= 0xF900 && r <= 0xFAFF: // CJK compatibility ideographs
		return true
	case r >= 0xFE30 && r <= 0xFE4F: // CJK compatibility forms
		return true
	case r >= 0xFF01 && r <= 0xFF60: // Full-width ASCII and punctuation
		return true
	case r >= 0xFFE0 && r <= 0xFFE6: // Full-width currency signs
		return true
	case r >= 0x20000 && r <= 0x3FFFD: // CJK extensions B through F, supplements
		return true
	}
	return false
}

// wordBreaker splits text into wrap units. A CJK code point is its own unit
// because it may break between any two glyphs. Outside CJK runs, whitespace
// separates words and stays attached to the preceding word so a line break
// inherits its spacing.
type wordBreaker struct {
	runes []rune
	pos   int
}

func newWordBreaker(text string) *wordBreaker {
	return &wordBreaker{runes: []rune(text)}
}

func (b *wordBreaker) next() (string, bool) {
	if b.pos >= len(b.runes) {
		return "", false
	}
	start := b.pos
	first := b.runes[b.pos]
	if isFullWidth(first) {
		b.pos++
		return string(b.runes[start:b.pos]), true
	}
	for b.pos < len(b.runes) {
		r := b.runes[b.pos]
		if isFullWidth(r) {
			break
		}
		b.pos++
		if r == ' ' || r == '\t' {
			break
		}
	}
	return string(b.runes[start:b.pos]), true
}

// wrapText breaks text into lines no wider than maxWidth points at fontSize.
// Explicit newlines always break. A Latin word longer than the line starts
// its own line rather than being split.
func wrapText(text string, fontSize, maxWidth float64) []string {
	unitsPerPoint := 1000 / fontSize
	available := maxWidth * unitsPerPoint
	lines := make([]string, 0, 1)

	var line bytes.Buffer
	lineWidth := 0.0
	flush := func() {
		lines = append(lines, strings.TrimRight(line.String(), " \t"))
		line.Reset()
		lineWidth = 0
	}

	for _, paragraph := range splitLines(text) {
		if paragraph == "" {
			flush()
			continue
		}
		breaker := newWordBreaker(paragraph)
		for {
			word, ok := breaker.next()
			if !ok {
				break
			}
			width := EncodeText(word).Advance
			if line.Len() > 0 && lineWidth+width > available {
				flush()
				// A leading space belongs to the line the word left behind.
				word = strings.TrimLeft(word, " \t")
				width = EncodeText(word).Advance
			}
			line.WriteString(word)
			lineWidth += width
		}
		flush()
	}
	return lines
}

// splitLines splits on LF, treating a trailing CR and CRLF the same.
func splitLines(text string) []string {
	normalized := bytes.ReplaceAll([]byte(text), []byte("\r\n"), []byte("\n"))
	normalized = bytes.ReplaceAll(normalized, []byte("\r"), []byte("\n"))
	parts := bytes.Split(normalized, []byte("\n"))
	lines := make([]string, len(parts))
	for i, part := range parts {
		lines[i] = string(part)
	}
	return lines
}
