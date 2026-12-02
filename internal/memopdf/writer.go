package memopdf

import (
	"bytes"
	"fmt"
	"io"

	"github.com/pkg/errors"
)

// Page geometry in PDF points. A4 portrait with uniform margins.
const (
	pageWidth     = 595.28
	pageHeight    = 841.89
	pageMargin    = 54.0
	contentTop    = pageHeight - pageMargin
	contentBottom = pageMargin
	lineLeading   = 1.35
)

// Font sizes in points.
const (
	fontSizeTitle = 16
	fontSizeBody  = 10.5
	fontSizeMeta  = 9
)

// BlockKind tells the renderer how to style a block.
type BlockKind int

const (
	// BlockTitle is a memo title: larger and bold-looking.
	BlockTitle BlockKind = iota
	// BlockBody is memo content, wrapped with paragraph breaks preserved.
	BlockBody
	// BlockMeta is the timestamp and source line under each memo.
	BlockMeta
)

// Link annotates a source URL on a block. Only BlockMeta blocks carry links;
// the link covers the whole rendered line rectangle.
type Link struct {
	URL string
}

// Block is one styled piece of the document. Blocks are laid out in order,
// starting a new page whenever the next line would leave the bottom margin.
type Block struct {
	Kind BlockKind
	Text string
	// Link, when non-nil, makes every line of this block clickable.
	Link *Link
	// SpaceBefore inserts one blank line before the first line of the block.
	SpaceBefore bool
}

// Document is the laid-out, link-annotated content written to a PDF.
type Document struct {
	// Title appears on the first page heading.
	Title string
	// Blocks hold the full body in render order.
	Blocks []Block
}

type renderedLine struct {
	text     string
	fontSize float64
	link     *Link
}

type renderedPage struct {
	lines []renderedLine
}

// linkRect is an annotation rectangle plus its target URL, collected during
// layout and attached to the page it lands on.
type linkRect struct {
	url    string
	left   float64
	bottom float64
	width  float64
	height float64
}

// Write renders doc to w as a complete PDF 1.4 file. Nothing is written until
// the whole document has been laid out, so a layout or encoding failure never
// delivers a partial file: the caller's writer stays untouched on error.
func Write(w io.Writer, doc *Document) error {
	pages, err := layout(doc)
	if err != nil {
		return err
	}

	var buffer bytes.Buffer
	writer := &pdfWriter{objects: []pdfObject{}}
	// Reserve the catalog and page tree so every later object can reference
	// their stable numbers 1 and 2.
	catalog := writer.reserve()
	pagesTree := writer.reserve()
	descriptor := writer.add(newFontDescriptorObject())
	cidFont := writer.add(newCIDFontObject(descriptor))
	font := writer.add(newFontObject(cidFont))

	pageObjects := make([]int, 0, len(pages))
	pageAnnots := make(map[int][]linkRect)
	contentStreams := make([][]byte, 0, len(pages))
	for _, page := range pages {
		stream, annots, err := renderPage(page)
		if err != nil {
			return err
		}
		contentStreams = append(contentStreams, stream)
		pageAnnots[len(contentStreams)-1] = annots
	}
	for pageIndex, stream := range contentStreams {
		annotObjects := make([]int, 0)
		for _, annot := range pageAnnots[pageIndex] {
			annotObjects = append(annotObjects, writer.add(newLinkAnnotObject(annot)))
		}
		pageObjects = append(pageObjects, writer.add(newPageObject(pagesTree, font, annotObjects, stream)))
	}

	writer.set(catalog, newCatalogObject(pagesTree))
	writer.set(pagesTree, newPagesTreeObject(pageObjects))

	if err := writer.serialize(&buffer); err != nil {
		return err
	}
	if _, err := w.Write(buffer.Bytes()); err != nil {
		return errors.Wrap(err, "failed to write PDF")
	}
	return nil
}

// layout paginates the document without touching any output writer.
func layout(doc *Document) ([]renderedPage, error) {
	if doc == nil {
		return nil, errors.New("document is required")
	}
	pages := []renderedPage{{}}
	y := contentTop
	needBlank := false

	advance := func(height float64) {
		if y-height < contentBottom {
			pages = append(pages, renderedPage{})
			y = contentTop
		}
		y -= height
	}

	headingLines := wrapText(doc.Title, fontSizeTitle, pageWidth-2*pageMargin)
	for _, line := range headingLines {
		advance(fontSizeTitle * lineLeading)
		pages[len(pages)-1].lines = append(pages[len(pages)-1].lines, renderedLine{text: line, fontSize: fontSizeTitle})
	}
	advance(fontSizeBody * lineLeading)

	for _, block := range doc.Blocks {
		if block.SpaceBefore && needBlank {
			advance(fontSizeBody * lineLeading)
		}
		fontSize := block.fontSize()
		lines := wrapText(block.Text, fontSize, pageWidth-2*pageMargin)
		for _, line := range lines {
			advance(fontSize * lineLeading)
			pages[len(pages)-1].lines = append(pages[len(pages)-1].lines, renderedLine{text: line, fontSize: fontSize, link: block.Link})
		}
		needBlank = true
	}
	return pages, nil
}

func (b Block) fontSize() float64 {
	switch b.Kind {
	case BlockTitle:
		return fontSizeTitle
	case BlockMeta:
		return fontSizeMeta
	default:
		return fontSizeBody
	}
}

// renderPage turns one laid-out page into a content stream and link rects.
func renderPage(page renderedPage) ([]byte, []linkRect, error) {
	var stream bytes.Buffer
	annots := make([]linkRect, 0)
	y := contentTop
	for _, line := range page.lines {
		leading := line.fontSize * lineLeading
		y -= leading
		baseline := y + leading*0.2
		encoded := EncodeText(line.text)
		if len(encoded.Hex) == 0 {
			continue
		}
		fmt.Fprintf(&stream, "BT /F1 %.2f Tf %.2f %.2f Td <%s> Tj ET\n", line.fontSize, pageMargin, baseline, encoded.Hex)
		if line.link != nil {
			width := encoded.Advance * line.fontSize / 1000
			annots = append(annots, linkRect{
				url:    line.link.URL,
				left:   pageMargin,
				bottom: baseline - 2,
				width:  width,
				height: line.fontSize + 4,
			})
		}
	}
	return stream.Bytes(), annots, nil
}

// pdfObject is one indirect object body. A nil entry reserves an object number
// until its forward references are known.
type pdfObject interface {
	serialize(w *bytes.Buffer)
}

type pdfWriter struct {
	objects []pdfObject
}

// reserve allocates an object number and leaves the body to be filled later.
func (w *pdfWriter) reserve() int {
	w.objects = append(w.objects, nil)
	return len(w.objects)
}

func (w *pdfWriter) add(object pdfObject) int {
	w.objects = append(w.objects, object)
	return len(w.objects)
}

func (w *pdfWriter) set(id int, object pdfObject) {
	w.objects[id-1] = object
}

func (w *pdfWriter) serialize(out *bytes.Buffer) error {
	offsets := make([]int, len(w.objects)+1)
	fmt.Fprintf(out, "%%PDF-1.4\n%%\xe2\xe3\xcf\xd3\n")
	for i, object := range w.objects {
		if object == nil {
			return errors.Errorf("pdf object %d was never filled", i+1)
		}
		offsets[i+1] = out.Len()
		fmt.Fprintf(out, "%d 0 obj\n", i+1)
		object.serialize(out)
		fmt.Fprint(out, "\nendobj\n")
	}
	xrefOffset := out.Len()
	fmt.Fprintf(out, "xref\n0 %d\n", len(w.objects)+1)
	fmt.Fprint(out, "0000000000 65535 f \n")
	for i := 1; i <= len(w.objects); i++ {
		fmt.Fprintf(out, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(out, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(w.objects)+1, xrefOffset)
	return nil
}
