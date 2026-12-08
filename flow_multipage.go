package gopdf

import (
	"fmt"
	"strings"
)

// Cross-page paragraph flowing & reflow.
//
// Document.FlowParagraphs flows multi-paragraph prose across as many pages as
// needed with automatic page breaks. Updater.ReplaceTextFlowAcrossPages
// replaces text inside a paragraph on an existing page, keeps as many lines
// as fit above the bottom margin, and automatically appends continuation
// page(s) for any overflow lines.

// FlowParagraphs lays out text starting at (x, topY) on the document's last
// page (adding one if the document has no pages), wrapping to width and
// automatically creating continuation pages whenever the next baseline would
// pass page.Height()-bottomMargin. Returns the pages written to.
func (d *Document) FlowParagraphs(x, topY, width, bottomMargin, lineHeight float64,
	font *Font, fontSize float64, text string) []*Page {

	if font == nil {
		font = Helvetica
	}
	if fontSize <= 0 {
		fontSize = 11
	}
	if lineHeight <= 0 {
		lineHeight = fontSize * 1.35
	}
	if len(d.pages) == 0 {
		d.AddPage()
	}
	p := d.pages[len(d.pages)-1]
	p.SetFont(font, fontSize)
	written := []*Page{p}
	y := topY

	nextPage := func() {
		p = d.AddPageSize(PageSize{W: p.w, H: p.h})
		p.SetFont(font, fontSize)
		written = append(written, p)
		y = topY
	}

	paragraphs := strings.Split(text, "\n")
	for pi, para := range paragraphs {
		words := strings.Fields(para)
		if len(words) == 0 {
			y += lineHeight
			if y > p.h-bottomMargin && pi < len(paragraphs)-1 {
				nextPage()
			}
			continue
		}
		line := words[0]
		emit := func(ln string) {
			if y > p.h-bottomMargin {
				nextPage()
			}
			p.Text(x, y, ln)
			y += lineHeight
		}
		for _, w := range words[1:] {
			if font.TextWidth(line+" "+w, fontSize) <= width {
				line += " " + w
			} else {
				emit(line)
				line = w
			}
		}
		emit(line)
	}
	return written
}

// FlowAcrossPagesOptions configures Updater.ReplaceTextFlowAcrossPages.
type FlowAcrossPagesOptions struct {
	// BottomMargin is the minimum distance from the bottom edge of the page
	// before overflowing to a continuation page (default 72 pt).
	BottomMargin float64
	// TopMargin is the starting baseline y on continuation pages (default 72 pt).
	TopMargin float64
	// Font is the font used to draw overflow lines on continuation pages
	// (default Helvetica).
	Font *Font
	// FontSize overrides the overflow font size (0 inherits the block's size).
	FontSize float64
	// LineHeight overrides the overflow line leading (0 inherits the block's leading).
	LineHeight float64
}

// ReplaceTextFlowAcrossPages replaces old with new inside the first matching
// paragraph block on page. Lines that fit above opts.BottomMargin stay on
// page (using in-place reflow); any overflow lines are laid out onto newly
// appended continuation page(s) inserted immediately after page.
//
// Returns the number of continuation pages inserted (0 if everything fit on
// page).
func (u *Updater) ReplaceTextFlowAcrossPages(page int, old, newText string, opts FlowAcrossPagesOptions) (int, error) {
	if old == "" {
		return 0, fmt.Errorf("gopdf: empty search string")
	}
	up, err := u.Page(page)
	if err != nil {
		return 0, err
	}
	blocks := up.Blocks()
	var target *TextBlock
	for _, b := range blocks {
		if strings.Contains(b.Text, old) {
			target = b
			break
		}
	}
	if target == nil {
		return 0, fmt.Errorf("gopdf: %q not found in any paragraph block on page %d", old, page)
	}

	bottomMargin := opts.BottomMargin
	if bottomMargin <= 0 {
		bottomMargin = 72
	}
	topMargin := opts.TopMargin
	if topMargin <= 0 {
		topMargin = 72
	}
	font := opts.Font
	if font == nil {
		font = Helvetica
	}
	fontSize := opts.FontSize
	if fontSize <= 0 {
		fontSize = target.FontSize
	}
	if fontSize <= 0 {
		fontSize = 11
	}
	lineHeight := opts.LineHeight
	if lineHeight <= 0 {
		lineHeight = target.LineHeight
	}
	if lineHeight <= 0 {
		lineHeight = fontSize * 1.35
	}
	if len(target.lines) > 0 && (target.leadingTS == 0 || opts.LineHeight > 0) {
		target.leadingTS = -lineHeight / textScale(target.lines[0])
	}

	mb := u.r.pages[page].mediaBox
	pageW := mb[2] - mb[0]
	pageH := mb[3] - mb[1]

	replaced := strings.Replace(target.Text, old, newText, 1)
	colW := target.Width
	if colW <= 0 {
		colW = pageW - 2*target.X
	}
	if colW < 40 {
		colW = 40
	}

	// Wrap replaced text into lines matching the block's column width.
	wrapped := wrapWordsToWidth(replaced, colW, font, fontSize)
	if len(wrapped) == 0 {
		wrapped = []string{""}
	}

	// Compute how many lines fit on the current page: existing lines plus any
	// extra lines down to pageH - bottomMargin.
	availLines := len(target.lines)
	lastY := target.Y + float64(len(target.lines)-1)*lineHeight
	extraOnPage := int((pageH - bottomMargin - lastY) / lineHeight)
	if extraOnPage < 0 {
		extraOnPage = 0
	}
	maxOnPage := availLines + extraOnPage

	if len(wrapped) <= maxOnPage {
		target.maxExtra = maxOnPage - availLines
		if err := target.SetText(replaced); err == nil {
			return 0, nil
		}
		// If width metric difference causes SetText to need more lines, fall
		// through to split conservatively at availLines.
		maxOnPage = availLines
	}

	// Place the prefix on the current page (within target's existing line budget).
	keepN := maxOnPage
	if keepN > len(wrapped) {
		keepN = len(wrapped)
	}
	// Try fitting keepN lines into target; trim one line at a time if the
	// source font is slightly wider than our fallback wrap font.
	for keepN > 1 {
		target.maxExtra = max(0, keepN-availLines)
		if err := target.SetText(strings.Join(wrapped[:keepN], " ")); err == nil {
			break
		}
		keepN--
	}
	if keepN == 1 {
		target.maxExtra = 0
		if err := target.SetText(wrapped[0]); err != nil {
			return 0, err
		}
	}
	overflow := wrapped[keepN:]
	if len(overflow) == 0 {
		return 0, nil
	}

	// Build continuation page(s) in u.res and splice them into the page tree.
	linesPerPage := int((pageH - bottomMargin - topMargin) / lineHeight)
	if linesPerPage < 1 {
		linesPerPage = 1
	}

	var newPageNums []int
	for pos := 0; pos < len(overflow); pos += linesPerPage {
		end := pos + linesPerPage
		if end > len(overflow) {
			end = len(overflow)
		}
		chunk := overflow[pos:end]
		if u.res == nil {
			u.res = New()
		}
		fontIdx := u.res.addFont(font)
		var content strings.Builder
		pdfX := mb[0] + target.X
		y := topMargin
		for _, ln := range chunk {
			pdfY := mb[3] - y
			fmt.Fprintf(&content, "BT /gopdfF%d %s Tf %s %s Td %s ET\n",
				fontIdx+1, fl(fontSize), fl(pdfX), fl(pdfY),
				encodeDocTextOp(u.res, font, fontIdx, ln))
			y += lineHeight
		}
		contentNum := u.add(&rawStream{dict: Dict{}, data: []byte(content.String())})
		// Build a fresh page dictionary whose /Resources will be populated
		// with u.res's font ref once resources are flushed.
		pageNum := u.add(Dict{
			"Type":     Name("Page"),
			"MediaBox": Array{mb[0], mb[1], mb[2], mb[3]},
			"Contents": Ref{Num: contentNum},
		})
		u.appendedPages = append(u.appendedPages, appendedPageRef{
			afterPage: page,
			pageNum:   pageNum,
			fontIdx:   fontIdx,
		})
		newPageNums = append(newPageNums, pageNum)
	}
	return len(newPageNums), nil
}

type appendedPageRef struct {
	afterPage int
	pageNum   int
	fontIdx   int
}

func wrapWordsToWidth(text string, width float64, font *Font, size float64) []string {
	var lines []string
	for _, para := range strings.Split(text, "\n") {
		words := strings.Fields(para)
		if len(words) == 0 {
			lines = append(lines, "")
			continue
		}
		cur := words[0]
		for _, w := range words[1:] {
			if font.TextWidth(cur+" "+w, size) <= width {
				cur += " " + w
			} else {
				lines = append(lines, cur)
				cur = w
			}
		}
		lines = append(lines, cur)
	}
	return lines
}
