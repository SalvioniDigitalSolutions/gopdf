package gopdf

import (
	"bytes"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
)

// Mid-file per-page atomic checkpointing for ultra-large scanned PDF
// conversions. When ScanConvertOptions.CheckpointDir is set, each completed
// source page (including both halves of a split spread) is atomically saved
// under <CheckpointDir>/<doc-fingerprint>/src-<page>.gob so an interrupted
// conversion (crash, OOM, SIGINT, deadline) resumes from the exact unfinished
// page instead of restarting from page 1.

type scanCheckpointer struct {
	dir string
}

func newScanCheckpointer(baseDir string, r *Reader, pageIndices []int, opts ScanConvertOptions) (*scanCheckpointer, error) {
	if baseDir == "" {
		return nil, nil
	}
	fp := computeScanCheckpointFingerprint(r, pageIndices, opts)
	dir := filepath.Join(baseDir, "gopdf-chk-"+fp[:20])
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("gopdf: creating checkpoint dir %s: %w", dir, err)
	}
	return &scanCheckpointer{dir: dir}, nil
}

func computeScanCheckpointFingerprint(r *Reader, pageIndices []int, opts ScanConvertOptions) string {
	h := sha256.New()
	fmt.Fprintf(h, "v4|npages=%d|", r.NumPages())
	if len(r.data) > 0 {
		fmt.Fprintf(h, "len=%d|", len(r.data))
		_, _ = h.Write(r.data)
	}
	for _, idx := range pageIndices {
		fmt.Fprintf(h, "%d,", idx)
	}
	fmt.Fprintf(h, "|mode=%d|dpi=%.2f|bdpi=%.2f|bq=%d|mc=%.4f|rc=%.4f|lang=%s|pdfa=%s|pdfua=%v|pdfua2=%v|esd=%v|efig=%v|dw=%v|dc=%v|cb=%v|ss=%v|df=%v|hlc=%v|mrc=%v|jb2=%v|nill=%v|sbl=%v|dsh=%v|reocr=%v|odi=%v|ddt=%v|nvcjk=%v|be=%v|ocr=%T|ocrcfg=%q|nd=%v|nar=%v|nef=%v|npd=%v|ndt=%v|nt=%v|ndl=%v|nvm=%v|nph=%v|nrhf=%v|nkv=%v|ntd=%v|nbd=%v|nsw=%v|nbc=%v|nbar=%v|nm=%v|nfn=%v|npa=%v|ntoc=%v|nfnl=%v|mcmd=%s",
		opts.Mode, opts.DPI, opts.BackdropDPI, opts.BackgroundQuality,
		opts.MinConfidence, opts.ReviewConfidence, opts.Language,
		opts.PDFA, opts.PDFUA, opts.PDFUA2, opts.EmbedStructuredData, opts.ExtractFigures,
		opts.DewarpPerspective, opts.DewarpCurve,
		opts.CleanBorders, opts.SplitSpreads, opts.DetectForms,
		opts.HighlightLowConfidence, opts.MRC, opts.JBIG2,
		opts.NormalizeIllumination, opts.SuppressBleedThrough, opts.DescreenHalftone,
		opts.ReOCRWeakWords, opts.OCRDigitalImages, opts.DetectDiagonalText, opts.NoVerticalCJK,
		opts.BestEffort, opts.OCR, ocrConfigFingerprint(opts.OCR),
		opts.NoDeskew, opts.NoAutoRotate,
		opts.NoEmbedFonts, opts.NoPreserveDigital, opts.NoDetectTables,
		opts.NoTagPDF, opts.NoDetectLinks, opts.NoVerticalMargins,
		opts.NoPreserveHybridVectors, opts.NoRunningHeaderFooter,
		opts.NoExtractKeyValues, opts.NoTextDecorations, opts.NoBiDiShaping,
		opts.NoStripWatermarks, opts.NoBitonalCCITT, opts.NoDetectBarcodes,
		opts.NoDetectMath, opts.NoDetectFootnotes, opts.NoPreserveAnnotations,
		opts.NoToCLinks, opts.NoFootnoteLinks,
		opts.MathOCRCmd,
	)
	return hex.EncodeToString(h.Sum(nil))
}

func (c *scanCheckpointer) pagePath(srcPage int) string {
	return filepath.Join(c.dir, fmt.Sprintf("src-%06d.gob", srcPage))
}

func (c *scanCheckpointer) cleanup() {
	if c == nil || c.dir == "" {
		return
	}
	_ = os.RemoveAll(c.dir)
}

type chkFontStyle struct {
	Serif, Mono, Bold, Italic bool
	Face                      string
}

type chkSpan struct {
	Text  string
	Style chkFontStyle
	Color Color
	X0Pt  float64
	X1Pt  float64
}

type chkWord struct {
	Text  string
	Style chkFontStyle
	Fg    Color
}

type chkDecoration struct {
	WordIdx       int
	Underline     bool
	Strikethrough bool
	Superscript   bool
	Subscript     bool
	LineY0Pt      float64
	LineX0Pt      float64
	LineX1Pt      float64
	LineThickPt   float64
	LineColor     Color
}

type chkLine struct {
	Words       []chkWord
	Spans       []chkSpan
	Decorations []chkDecoration
	X0Pt, X1Pt  float64
	Y0Pt, Y1Pt  float64
	BaselinePt  float64
	FontSizePt  float64
	Dominant    chkFontStyle
	BlockID     int
	ParID       int
	InTable     bool
}

type chkParagraph struct {
	Lines        []chkLine
	XPt          float64
	RightPt      float64
	YPt          float64
	FontSizePt   float64
	LineHeightPt float64
	Align        Align
	Role         string
	InTable      bool
}

type chkTable struct {
	X0Pt, Y0Pt, X1Pt, Y1Pt float64
	Rows, Cols             int
	ColBounds              [][2]float64
	Cells                  [][]string
	Spans                  []TableCellSpan
}

type chkFormField struct {
	Name, Kind string
	X, Y, W, H float64
	Selected   bool
	Options    []string
	FormatHint string
}

type chkRule struct {
	X0, Y0, X1, Y1 int
	Thickness      int
	Color          Color
	Horizontal     bool
}

type chkFigure struct {
	PNG        []byte
	X, Y, W, H float64
}

type chkMarginText struct {
	Text       string
	X, Y, W, H float64
	BaselineX  float64
	BaselineY  float64
	AngleDeg   int
	FontSizePt float64
	Color      Color
	Style      chkFontStyle
}

type chkPageItem struct {
	Index               int
	Kind                PageKind
	InfoPageW           float64
	InfoPageH           float64
	Boxes               PageBoxes
	Rotate              int
	PreserveVector      bool
	UseHybridPreserve   bool
	PageW, PageH        float64
	BgColor             [3]uint8
	BackdropKind        string // "none", "jpeg", "bitonal", "gray", "nrgba", "mrc"
	BackdropData        []byte
	DHash               uint64
	HasRules            bool
	RulesW, RulesH      int
	HLines              []chkRule
	VLines              []chkRule
	Figures             []chkFigure
	MarginTexts         []chkMarginText
	DiagonalTexts       []ConvertedDiagonalText
	DigitalOverlayWords []OCRLayoutWord
	Paragraphs          []chkParagraph
	Tables              []chkTable
	FormFields          []chkFormField
	BodySizePt          float64
	Report              PageConvertReport
	FallbackErr         string
}

type chkSourceBundle struct {
	Items []chkPageItem
}

func encodeLosslessPNGBytes(img image.Image) ([]byte, error) {
	var buf bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.NoCompression}
	if err := enc.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeNRGBAPNGBytes(data []byte) (*image.NRGBA, error) {
	im, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	return toNRGBA(im), nil
}

func toChkPageItem(res convertedPageData) (chkPageItem, error) {
	item := chkPageItem{
		Index:               res.index,
		Kind:                res.info.kind,
		InfoPageW:           res.info.pageW,
		InfoPageH:           res.info.pageH,
		Boxes:               res.info.boxes,
		Rotate:              res.info.rotate,
		PreserveVector:      res.preserveVector,
		UseHybridPreserve:   res.useHybridPreserve,
		PageW:               res.pageW,
		PageH:               res.pageH,
		BgColor:             res.bgColor,
		BackdropKind:        "none",
		DHash:               res.dHash,
		DiagonalTexts:       append([]ConvertedDiagonalText(nil), res.diagonalTexts...),
		DigitalOverlayWords: append([]OCRLayoutWord(nil), res.digitalOverlayWords...),
		BodySizePt:          res.layout.bodySizePt,
		Report:              res.report,
	}
	if res.fallbackErr != nil {
		item.FallbackErr = res.fallbackErr.Error()
	}

	switch {
	case res.backdropMRCImg != nil:
		b, err := encodeLosslessPNGBytes(res.backdropMRCImg)
		if err != nil {
			return item, err
		}
		item.BackdropKind = "mrc"
		item.BackdropData = b
	case len(res.backdropJPEG) > 0:
		item.BackdropKind = "jpeg"
		item.BackdropData = res.backdropJPEG
	case res.backdropBitonal != nil:
		b, err := encodeLosslessPNGBytes(res.backdropBitonal)
		if err != nil {
			return item, err
		}
		item.BackdropKind = "bitonal"
		item.BackdropData = b
	case res.backdropGray != nil:
		b, err := encodeLosslessPNGBytes(res.backdropGray)
		if err != nil {
			return item, err
		}
		item.BackdropKind = "gray"
		item.BackdropData = b
	case res.backdropImg != nil:
		b, err := encodeLosslessPNGBytes(res.backdropImg)
		if err != nil {
			return item, err
		}
		item.BackdropKind = "nrgba"
		item.BackdropData = b
	}

	if res.rules != nil {
		item.HasRules = true
		item.RulesW = res.rules.w
		item.RulesH = res.rules.h
		for _, r := range res.rules.hLines {
			item.HLines = append(item.HLines, chkRule{r.x0, r.y0, r.x1, r.y1, r.thickness, r.color, r.horizontal})
		}
		for _, r := range res.rules.vLines {
			item.VLines = append(item.VLines, chkRule{r.x0, r.y0, r.x1, r.y1, r.thickness, r.color, r.horizontal})
		}
	}

	for _, fig := range res.figures {
		var pb []byte
		if fig.img != nil {
			var err error
			pb, err = encodeLosslessPNGBytes(fig.img)
			if err != nil {
				return item, err
			}
		}
		item.Figures = append(item.Figures, chkFigure{
			PNG: pb, X: fig.x, Y: fig.y, W: fig.w, H: fig.h,
		})
	}

	for _, mt := range res.marginTexts {
		item.MarginTexts = append(item.MarginTexts, chkMarginText{
			Text:       mt.Text,
			X:          mt.X,
			Y:          mt.Y,
			W:          mt.W,
			H:          mt.H,
			BaselineX:  mt.BaselineX,
			BaselineY:  mt.BaselineY,
			AngleDeg:   mt.AngleDeg,
			FontSizePt: mt.FontSizePt,
			Color:      mt.Color,
			Style:      chkFontStyle{mt.Style.serif, mt.Style.mono, mt.Style.bold, mt.Style.italic, mt.Style.face},
		})
	}

	for _, p := range res.layout.paragraphs {
		cp := chkParagraph{
			XPt:          p.xPt,
			RightPt:      p.rightPt,
			YPt:          p.yPt,
			FontSizePt:   p.fontSizePt,
			LineHeightPt: p.lineHeightPt,
			Align:        p.align,
			Role:         p.role,
			InTable:      p.inTable,
		}
		for _, l := range p.lines {
			cl := chkLine{
				X0Pt:       l.x0Pt,
				X1Pt:       l.x1Pt,
				Y0Pt:       l.y0Pt,
				Y1Pt:       l.y1Pt,
				BaselinePt: l.baselinePt,
				FontSizePt: l.fontSizePt,
				Dominant:   chkFontStyle{l.dominant.serif, l.dominant.mono, l.dominant.bold, l.dominant.italic, l.dominant.face},
				BlockID:    l.blockID,
				ParID:      l.parID,
				InTable:    l.inTable,
			}
			for _, w := range l.words {
				cl.Words = append(cl.Words, chkWord{
					Text:  w.text,
					Style: chkFontStyle{w.style.serif, w.style.mono, w.style.bold, w.style.italic, w.style.face},
					Fg:    w.fg,
				})
			}
			for _, s := range l.spans {
				cl.Spans = append(cl.Spans, chkSpan{
					Text:  s.text,
					Style: chkFontStyle{s.style.serif, s.style.mono, s.style.bold, s.style.italic, s.style.face},
					Color: s.color,
					X0Pt:  s.x0Pt,
					X1Pt:  s.x1Pt,
				})
			}
			for _, d := range l.decorations {
				cl.Decorations = append(cl.Decorations, chkDecoration{
					WordIdx:       d.wordIdx,
					Underline:     d.underline,
					Strikethrough: d.strikethrough,
					Superscript:   d.superscript,
					Subscript:     d.subscript,
					LineY0Pt:      d.lineY0Pt,
					LineX0Pt:      d.lineX0Pt,
					LineX1Pt:      d.lineX1Pt,
					LineThickPt:   d.lineThickPt,
					LineColor:     d.lineColor,
				})
			}
			cp.Lines = append(cp.Lines, cl)
		}
		item.Paragraphs = append(item.Paragraphs, cp)
	}

	for _, tb := range res.layout.tables {
		item.Tables = append(item.Tables, chkTable{
			X0Pt: tb.x0Pt, Y0Pt: tb.y0Pt, X1Pt: tb.x1Pt, Y1Pt: tb.y1Pt,
			Rows: tb.rows, Cols: tb.cols,
			ColBounds: tb.ColBounds, Cells: tb.Cells, Spans: tb.Spans,
		})
	}
	for _, ff := range res.layout.formFields {
		item.FormFields = append(item.FormFields, chkFormField{
			Name:       ff.name,
			Kind:       ff.kind,
			X:          ff.x,
			Y:          ff.y,
			W:          ff.w,
			H:          ff.h,
			Selected:   ff.selected,
			Options:    append([]string(nil), ff.options...),
			FormatHint: ff.formatHint,
		})
	}

	return item, nil
}

func fromChkPageItem(item chkPageItem) (convertedPageData, error) {
	res := convertedPageData{
		index: item.Index,
		info: pageClassInfo{
			kind:   item.Kind,
			pageW:  item.InfoPageW,
			pageH:  item.InfoPageH,
			boxes:  item.Boxes,
			rotate: item.Rotate,
		},
		preserveVector:      item.PreserveVector,
		useHybridPreserve:   item.UseHybridPreserve,
		pageW:               item.PageW,
		pageH:               item.PageH,
		bgColor:             item.BgColor,
		dHash:               item.DHash,
		diagonalTexts:       append([]ConvertedDiagonalText(nil), item.DiagonalTexts...),
		digitalOverlayWords: append([]OCRLayoutWord(nil), item.DigitalOverlayWords...),
		report:              item.Report,
		layout: pageLayoutPlan{
			bodySizePt: item.BodySizePt,
		},
	}
	if item.FallbackErr != "" {
		res.fallbackErr = fmt.Errorf("%s", item.FallbackErr)
	}

	switch item.BackdropKind {
	case "mrc":
		im, err := decodeNRGBAPNGBytes(item.BackdropData)
		if err != nil {
			return res, err
		}
		res.backdropMRCImg = im
	case "jpeg":
		res.backdropJPEG = item.BackdropData
	case "bitonal":
		im, err := decodeNRGBAPNGBytes(item.BackdropData)
		if err != nil {
			return res, err
		}
		res.backdropBitonal = im
	case "gray":
		im, err := png.Decode(bytes.NewReader(item.BackdropData))
		if err != nil {
			return res, err
		}
		if g, ok := im.(*image.Gray); ok {
			res.backdropGray = g
		} else {
			nrgba := toNRGBA(im)
			if g, ok := tryExtractGrayscale(nrgba); ok {
				res.backdropGray = g
			} else {
				res.backdropImg = nrgba
			}
		}
	case "nrgba":
		im, err := decodeNRGBAPNGBytes(item.BackdropData)
		if err != nil {
			return res, err
		}
		res.backdropImg = im
	}

	if item.HasRules {
		sl := &structuralLines{w: item.RulesW, h: item.RulesH}
		for _, r := range item.HLines {
			sl.hLines = append(sl.hLines, detectedRule{r.X0, r.Y0, r.X1, r.Y1, r.Thickness, r.Color, r.Horizontal})
		}
		for _, r := range item.VLines {
			sl.vLines = append(sl.vLines, detectedRule{r.X0, r.Y0, r.X1, r.Y1, r.Thickness, r.Color, r.Horizontal})
		}
		res.rules = sl
	}

	for _, cf := range item.Figures {
		ef := extractedFigure{x: cf.X, y: cf.Y, w: cf.W, h: cf.H}
		if len(cf.PNG) > 0 {
			im, err := decodeNRGBAPNGBytes(cf.PNG)
			if err != nil {
				return res, err
			}
			ef.img = im
		}
		res.figures = append(res.figures, ef)
	}

	for _, mt := range item.MarginTexts {
		res.marginTexts = append(res.marginTexts, verticalMarginText{
			Text:       mt.Text,
			X:          mt.X,
			Y:          mt.Y,
			W:          mt.W,
			H:          mt.H,
			BaselineX:  mt.BaselineX,
			BaselineY:  mt.BaselineY,
			AngleDeg:   mt.AngleDeg,
			FontSizePt: mt.FontSizePt,
			Color:      mt.Color,
			Style:      fontStyleKey{mt.Style.Serif, mt.Style.Mono, mt.Style.Bold, mt.Style.Italic, mt.Style.Face},
		})
	}

	for _, cp := range item.Paragraphs {
		p := convParagraph{
			xPt:          cp.XPt,
			rightPt:      cp.RightPt,
			yPt:          cp.YPt,
			fontSizePt:   cp.FontSizePt,
			lineHeightPt: cp.LineHeightPt,
			align:        cp.Align,
			role:         cp.Role,
			inTable:      cp.InTable,
		}
		for _, cl := range cp.Lines {
			l := convLine{
				x0Pt:       cl.X0Pt,
				x1Pt:       cl.X1Pt,
				y0Pt:       cl.Y0Pt,
				y1Pt:       cl.Y1Pt,
				baselinePt: cl.BaselinePt,
				fontSizePt: cl.FontSizePt,
				dominant:   fontStyleKey{cl.Dominant.Serif, cl.Dominant.Mono, cl.Dominant.Bold, cl.Dominant.Italic, cl.Dominant.Face},
				blockID:    cl.BlockID,
				parID:      cl.ParID,
				inTable:    cl.InTable,
			}
			for _, cw := range cl.Words {
				l.words = append(l.words, analyzedWord{
					text:  cw.Text,
					style: fontStyleKey{cw.Style.Serif, cw.Style.Mono, cw.Style.Bold, cw.Style.Italic, cw.Style.Face},
					fg:    cw.Fg,
				})
			}
			for _, cs := range cl.Spans {
				l.spans = append(l.spans, convSpan{
					text:  cs.Text,
					style: fontStyleKey{cs.Style.Serif, cs.Style.Mono, cs.Style.Bold, cs.Style.Italic, cs.Style.Face},
					color: cs.Color,
					x0Pt:  cs.X0Pt,
					x1Pt:  cs.X1Pt,
				})
			}
			for _, cd := range cl.Decorations {
				l.decorations = append(l.decorations, wordDecoration{
					wordIdx:       cd.WordIdx,
					underline:     cd.Underline,
					strikethrough: cd.Strikethrough,
					superscript:   cd.Superscript,
					subscript:     cd.Subscript,
					lineY0Pt:      cd.LineY0Pt,
					lineX0Pt:      cd.LineX0Pt,
					lineX1Pt:      cd.LineX1Pt,
					lineThickPt:   cd.LineThickPt,
					lineColor:     cd.LineColor,
				})
			}
			p.lines = append(p.lines, l)
		}
		res.layout.paragraphs = append(res.layout.paragraphs, p)
	}

	for _, ct := range item.Tables {
		res.layout.tables = append(res.layout.tables, detectedTable{
			x0Pt: ct.X0Pt, y0Pt: ct.Y0Pt, x1Pt: ct.X1Pt, y1Pt: ct.Y1Pt,
			rows: ct.Rows, cols: ct.Cols,
			ColBounds: ct.ColBounds, Cells: ct.Cells, Spans: ct.Spans,
		})
	}
	for _, cf := range item.FormFields {
		res.layout.formFields = append(res.layout.formFields, detectedFormField{
			name:       cf.Name,
			kind:       cf.Kind,
			x:          cf.X,
			y:          cf.Y,
			w:          cf.W,
			h:          cf.H,
			selected:   cf.Selected,
			options:    append([]string(nil), cf.Options...),
			formatHint: cf.FormatHint,
		})
	}

	return res, nil
}

func (c *scanCheckpointer) load(srcPage int) ([]convertedPageData, bool) {
	if c == nil {
		return nil, false
	}
	f, err := os.Open(c.pagePath(srcPage))
	if err != nil {
		return nil, false
	}
	defer f.Close()

	var bundle chkSourceBundle
	if err := gob.NewDecoder(f).Decode(&bundle); err != nil || len(bundle.Items) == 0 {
		return nil, false
	}
	out := make([]convertedPageData, 0, len(bundle.Items))
	for _, item := range bundle.Items {
		res, err := fromChkPageItem(item)
		if err != nil {
			return nil, false
		}
		out = append(out, res)
	}
	return out, true
}

func (c *scanCheckpointer) save(srcPage int, items []convertedPageData) error {
	if c == nil || len(items) == 0 {
		return nil
	}
	bundle := chkSourceBundle{Items: make([]chkPageItem, 0, len(items))}
	for _, it := range items {
		ci, err := toChkPageItem(it)
		if err != nil {
			return err
		}
		bundle.Items = append(bundle.Items, ci)
	}
	var buf bytes.Buffer
	if err := gob.NewEncoder(&buf).Encode(&bundle); err != nil {
		return err
	}
	dst := c.pagePath(srcPage)
	tmpFile, err := os.CreateTemp(c.dir, "src-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmpFile.Write(buf.Bytes()); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	renamed = true
	return nil
}
