package memopdf

import (
	"bytes"
	"fmt"
)

// catalogObject is the document catalog pointing at the page tree.
type catalogObject struct {
	pagesTree int
}

func (o catalogObject) serialize(w *bytes.Buffer) {
	fmt.Fprintf(w, "<< /Type /Catalog /Pages %d 0 R >>", o.pagesTree)
}

func newCatalogObject(pagesTree int) pdfObject {
	return catalogObject{pagesTree: pagesTree}
}

// pagesTreeObject is the document page tree with one flat list of pages.
type pagesTreeObject struct {
	pageIDs []int
}

func (o pagesTreeObject) serialize(w *bytes.Buffer) {
	fmt.Fprint(w, "<< /Type /Pages /Kids [")
	for _, id := range o.pageIDs {
		fmt.Fprintf(w, " %d 0 R", id)
	}
	fmt.Fprintf(w, " ] /Count %d >>", len(o.pageIDs))
}

func newPagesTreeObject(pageIDs []int) pdfObject {
	return pagesTreeObject{pageIDs: pageIDs}
}

// pageObjectData is one page: media box, inherited resources, content stream
// and link annotations.
type pageObjectData struct {
	pagesTree int
	font      int
	annotIDs  []int
	content   []byte
}

func (o pageObjectData) serialize(w *bytes.Buffer) {
	fmt.Fprintf(w, "<< /Type /Page /Parent %d 0 R /MediaBox [0 0 %.2f %.2f] ", o.pagesTree, pageWidth, pageHeight)
	fmt.Fprintf(w, "/Resources << /Font << /F1 %d 0 R >> >> ", o.font)
	if len(o.annotIDs) > 0 {
		fmt.Fprint(w, "/Annots [")
		for _, id := range o.annotIDs {
			fmt.Fprintf(w, " %d 0 R", id)
		}
		fmt.Fprint(w, " ] ")
	}
	fmt.Fprintf(w, "/Contents << /Length %d >>\nstream\n", len(o.content))
	w.Write(o.content)
	fmt.Fprint(w, "\nendstream >>")
}

func newPageObject(pagesTree, font int, annotIDs []int, content []byte) pdfObject {
	return pageObjectData{pagesTree: pagesTree, font: font, annotIDs: annotIDs, content: content}
}

// linkAnnotObject is an invisible rectangle linking to an external URL.
type linkAnnotObject struct {
	rect linkRect
}

func (o linkAnnotObject) serialize(w *bytes.Buffer) {
	r := o.rect
	fmt.Fprintf(w, "<< /Type /Annot /Subtype /Link /Rect [%.2f %.2f %.2f %.2f] /Border [0 0 0] /A << /Type /Action /S /URI /URI (%s) >> >>",
		r.left, r.bottom, r.left+r.width, r.bottom+r.height, escapePDFString(r.url))
}

func newLinkAnnotObject(rect linkRect) pdfObject {
	return linkAnnotObject{rect: rect}
}

// fontObjectData is the Type0 composite font. The predefined UniGB-UTF16-H
// CMap maps UTF-16 code units to the Adobe-GB1 character collection, so no
// CMap stream needs to be embedded and no font program is required.
type fontObjectData struct {
	cidFont int
}

func (o fontObjectData) serialize(w *bytes.Buffer) {
	fmt.Fprintf(w, "<< /Type /Font /Subtype /Type0 /BaseFont /STSong-Light /Encoding /UniGB-UTF16-H /DescendantFonts [%d 0 R] >>", o.cidFont)
}

func newFontObject(cidFont int) pdfObject {
	return fontObjectData{cidFont: cidFont}
}

// cidFontObjectData is the CIDFont descendant keyed to Adobe-GB1. Its system
// info names the predefined ordering and supplement viewers resolve themselves.
type cidFontObjectData struct {
	descriptor int
}

func (o cidFontObjectData) serialize(w *bytes.Buffer) {
	fmt.Fprintf(w, "<< /Type /Font /Subtype /CIDFontType0 /BaseFont /STSong-Light /CIDSystemInfo << /Registry (Adobe) /Ordering (GB1) /Supplement 5 >> /FontDescriptor %d 0 R /DW 1000 >>", o.descriptor)
}

func newCIDFontObject(descriptor int) pdfObject {
	return cidFontObjectData{descriptor: descriptor}
}

// fontDescriptorObjectData carries the metrics required of a CIDFont
// descriptor. Without an embedded FontFile the viewer substitutes an Adobe-GB1
// font.
type fontDescriptorObjectData struct{}

func (fontDescriptorObjectData) serialize(w *bytes.Buffer) {
	fmt.Fprint(w, "<< /Type /FontDescriptor /FontName /STSong-Light /Flags 6 /FontBBox [0 -200 1000 900] /ItalicAngle 0 /Ascent 880 /Descent -120 /CapHeight 700 /StemV 80 >>")
}

func newFontDescriptorObject() pdfObject {
	return fontDescriptorObjectData{}
}

// escapePDFString escapes the characters PDF literal strings treat specially.
// Memo URLs are ASCII in practice; non-ASCII is percent-encoded upstream.
func escapePDFString(value string) string {
	var buffer bytes.Buffer
	for _, r := range value {
		switch r {
		case '\\', '(', ')':
			buffer.WriteByte('\\')
			buffer.WriteRune(r)
		case '\n':
			buffer.WriteString(`\n`)
		case '\r':
			buffer.WriteString(`\r`)
		case '\t':
			buffer.WriteString(`\t`)
		default:
			buffer.WriteRune(r)
		}
	}
	return buffer.String()
}
