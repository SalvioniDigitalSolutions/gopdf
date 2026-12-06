// Package gopdf is a pure-Go PDF generation library with no dependencies
// outside the standard library.
//
// A minimal document:
//
//	doc := gopdf.New()
//	page := doc.AddPage()
//	page.SetFont(gopdf.Helvetica, 14)
//	page.Text(72, 72, "Hello, PDF!")
//	if err := doc.Save("hello.pdf"); err != nil {
//		log.Fatal(err)
//	}
//
// All coordinates use points (1/72 inch) with the origin at the top-left
// corner of the page. The Mm, Cm and Inch constants convert other units to
// points, e.g. 25*gopdf.Mm.
package gopdf

import (
	"bufio"
	"compress/zlib"
	"errors"
	"io"
	"os"
	"time"
)

// Unit conversion factors to points, e.g. 10*gopdf.Mm is ten millimeters.
const (
	Pt   = 1.0
	Inch = 72.0
	Cm   = 72.0 / 2.54
	Mm   = 72.0 / 25.4
)

// PageSize is a page size in points.
type PageSize struct {
	W, H float64
}

// Standard page sizes in portrait orientation.
var (
	A3     = PageSize{841.89, 1190.55}
	A4     = PageSize{595.28, 841.89}
	A5     = PageSize{419.53, 595.28}
	Letter = PageSize{612, 792}
	Legal  = PageSize{612, 1008}
)

// Landscape returns the size with the longer edge horizontal.
func (s PageSize) Landscape() PageSize {
	if s.W < s.H {
		return PageSize{s.H, s.W}
	}
	return s
}

// Portrait returns the size with the longer edge vertical.
func (s PageSize) Portrait() PageSize {
	if s.W > s.H {
		return PageSize{s.H, s.W}
	}
	return s
}

// Info holds document metadata written to the PDF information dictionary.
type Info struct {
	Title    string
	Author   string
	Subject  string
	Keywords string
	Creator  string
	Producer string
}

// Document is an in-progress PDF document. Create one with New, add pages
// and content, then call Save or WriteTo.
//
// A Document is not safe for concurrent use.
type Document struct {
	// Compress enables Flate compression of content streams, image data
	// and embedded fonts. It defaults to true; disable it to produce
	// human-readable output for debugging.
	Compress bool

	// CreationDate is stamped into the document metadata. It defaults to
	// the time New was called.
	CreationDate time.Time

	// CompressObjects packs the document's dictionaries into object
	// streams and writes a cross-reference stream, which makes files with
	// many small objects noticeably smaller. It requires PDF 1.5 readers
	// and is ignored for encrypted documents.
	CompressObjects bool

	info       Info
	pageSize   PageSize
	pages      []*Page
	fonts      []*Font
	fontIndex  map[*Font]int
	fontUsage  map[int]map[uint16]rune // font index -> glyph ID -> rune
	images     []*imageData
	alphas     []alphaState
	alphaIndex map[alphaState]int
	shadings   []*shading
	outlines   []*Outline

	// Imported-content state: form XObjects wrapping imported pages, the
	// raw parsed objects they reference, and per-Reader copy memos.
	xobjects    []*formXObject
	raw         []any
	importMemos map[*Reader]map[Ref]rawRef

	// encryptSetup is non-nil when Encrypt has been called.
	encryptSetup *encryptSetup

	// editables are pages imported with EditPage; their pending text
	// edits are materialized when the document is written.
	editables []*EditablePage

	// pdfa is the archival conformance level asked for, if any.
	pdfa PDFAConformance

	// pdfua enables PDF/UA-1 (ISO 14289-1) accessibility metadata on output.
	pdfua bool
	// pdfua2 enables PDF/UA-2 (ISO 14289-2, PDF 2.0) accessibility metadata on output.
	pdfua2 bool

	// wantXMP asks for a metadata packet describing the document.
	wantXMP bool

	// layers are the optional-content groups declared by AddLayer, and
	// layerUsed those a page actually drew on, in resource-name order.
	layers    []*Layer
	layerUsed []*Layer

	// pageLabels is the numbering scheme set by SetPageLabels.
	pageLabels []PageLabelRange

	// attachments are files to embed, added by Attach and written into
	// the catalog's name tree when the document is serialized.
	attachments []pendingAttachment

	// acroForm is an imported form definition, set by
	// FillFormInteractive; acroFields are fields authored through the
	// Page.Add*Field methods.
	acroForm   any
	acroFields []*acroField

	// fontNums holds the font object numbers during serialization, so
	// authored appearance streams can reference them.
	fontNums []int

	// Tagged PDF structure tree state (ISO 32000-1 §14.7).
	docLang     string
	structElems []docStructElem

	// mediaSpool stores encoded image streams on disk when EnableMediaSpool
	// has been called, keeping image RAM O(1) across large documents.
	mediaSpool *mediaSpooler
}

// mediaSpooler holds a temporary disk file that stores encoded image and soft
// mask streams so multi-thousand-page documents do not retain all image bytes
// in RAM simultaneously.
type mediaSpooler struct {
	file   *os.File
	path   string
	offset int64
}

// write appends data to the spool file at the current offset and returns its
// byte offset and length. If writing fails, offset is left unchanged so callers
// can safely fall back to keeping the image in memory.
func (s *mediaSpooler) write(data []byte) (off, length int64, err error) {
	if s == nil || s.file == nil {
		return 0, 0, errors.New("gopdf: media spool is closed")
	}
	if len(data) == 0 {
		return s.offset, 0, nil
	}
	off = s.offset
	n, err := s.file.WriteAt(data, off)
	if err != nil {
		return 0, 0, err
	}
	if n != len(data) {
		return 0, 0, io.ErrShortWrite
	}
	length = int64(n)
	s.offset += length
	return off, length, nil
}

type spoolAtWriter struct {
	f   *os.File
	pos int64
	n   int64
}

func (w *spoolAtWriter) Write(p []byte) (int, error) {
	n, err := w.f.WriteAt(p, w.pos)
	w.pos += int64(n)
	w.n += int64(n)
	return n, err
}

// writeFlate zlib-compresses data (matching FlateDecode / offsetWriter.writeStream)
// directly into the spool file and returns the compressed byte offset and length.
func (s *mediaSpooler) writeFlate(data []byte) (off, length int64, err error) {
	if s == nil || s.file == nil {
		return 0, 0, errors.New("gopdf: media spool is closed")
	}
	off = s.offset
	sw := &spoolAtWriter{f: s.file, pos: off}
	bw := bufio.NewWriterSize(sw, 32*1024)
	zw := zlib.NewWriter(bw)
	if _, err := zw.Write(data); err != nil {
		return 0, 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, 0, err
	}
	if err := bw.Flush(); err != nil {
		return 0, 0, err
	}
	length = sw.n
	s.offset += length
	return off, length, nil
}

// docStructElem is a logical structure element belonging to a page's marked
// content (MCID) or grouping child structure elements (e.g. Table -> TR ->
// TH/TD, L -> LI, Sect) for Tagged PDF output (ISO 32000-1 §14.7).
//
// When len(children) > 0, the element is serialized as a container whose /K
// entry is an array of child StructElem indirect references. When
// len(children) == 0, it is serialized as a leaf bound to page and mcid and
// registered in /StructTreeRoot /ParentTree.
type docStructElem struct {
	role       string // e.g. "H1", "H2", "P", "L", "LI", "Table", "TR", "TH", "TD", "Sect", "Figure"
	page       *Page
	mcid       int
	actualText string
	altText    string     // non-empty emits /Alt
	lang       string     // non-empty emits /Lang (BCP 47, ISO 32000-1 §14.9.2)
	bbox       [4]float64 // PDF user-space [x0 y0 x1 y1] when hasBBox is true
	hasBBox    bool       // emits /A << /O /Layout /BBox [x0 y0 x1 y1] >>
	colSpan    int        // > 1 emits /A << /O /Table /ColSpan N >>
	rowSpan    int        // > 1 emits /A << /O /Table /RowSpan M >>
	children   []docStructElem
}

// alphaState is a fill/stroke opacity pair backed by an ExtGState object.
type alphaState struct {
	fill, stroke float64
}

// New creates an empty document with A4 pages and compression enabled.
func New() *Document {
	return &Document{
		Compress:     true,
		CreationDate: time.Now(),
		pageSize:     A4,
		fontIndex:    make(map[*Font]int),
		fontUsage:    make(map[int]map[uint16]rune),
		alphaIndex:   make(map[alphaState]int),
		info:         Info{Producer: "gopdf"},
	}
}

// SetInfo sets the document metadata, exactly as given: empty fields are
// left out of the file, so SetInfo(Info{}) — with CreationDate set to the
// zero time — authors a document with no provenance metadata at all.
// Documents that never call SetInfo are stamped with Producer "gopdf".
func (d *Document) SetInfo(info Info) {
	d.info = info
}

// SetPageSize sets the default size used by AddPage.
func (d *Document) SetPageSize(s PageSize) {
	d.pageSize = s
}

// AddPage appends a new page of the document's default size.
func (d *Document) AddPage() *Page {
	return d.AddPageSize(d.pageSize)
}

// AddPageSize appends a new page of the given size.
func (d *Document) AddPageSize(s PageSize) *Page {
	p := &Page{doc: d, w: s.W, h: s.H, state: newGstate()}
	d.pages = append(d.pages, p)
	return p
}

// addFont registers a font with the document and returns its resource index.
func (d *Document) addFont(f *Font) int {
	if i, ok := d.fontIndex[f]; ok {
		return i
	}
	i := len(d.fonts)
	d.fonts = append(d.fonts, f)
	d.fontIndex[f] = i
	return i
}

// glyphUsage returns the used-glyph set of an embedded font, for subsetting
// and ToUnicode generation.
func (d *Document) glyphUsage(fontIdx int) map[uint16]rune {
	u, ok := d.fontUsage[fontIdx]
	if !ok {
		u = make(map[uint16]rune)
		d.fontUsage[fontIdx] = u
	}
	return u
}

// addAlpha registers a fill/stroke opacity pair and returns its ExtGState
// resource index.
func (d *Document) addAlpha(fill, stroke float64) int {
	s := alphaState{fill, stroke}
	if i, ok := d.alphaIndex[s]; ok {
		return i
	}
	i := len(d.alphas)
	d.alphas = append(d.alphas, s)
	d.alphaIndex[s] = i
	return i
}

// Outline is a bookmark in the document's outline tree, shown in the
// viewer's sidebar.
type Outline struct {
	title    string
	page     *Page
	y        float64
	children []*Outline
}

// AddOutline adds a bookmark that jumps to y points from the top of page.
// Pass parent nil for a top-level entry, or a previously returned Outline
// to nest.
func (d *Document) AddOutline(parent *Outline, title string, page *Page, y float64) *Outline {
	o := &Outline{title: title, page: page, y: y}
	if parent == nil {
		d.outlines = append(d.outlines, o)
	} else {
		parent.children = append(parent.children, o)
	}
	return o
}

// EnableMediaSpool enables disk-backed spooling for all subsequently added
// images (AddImage, AddImageReader, AddImageFile, AddImageBitonalCCITT) so
// large multi-thousand-page documents keep O(1) RAM for image payloads. tempDir is passed to
// os.CreateTemp (empty uses the default system temp directory). Calling
// EnableMediaSpool when spooling is already enabled is a no-op.
//
// Callers must call Close after Save or WriteTo completes to close and remove
// the temporary spool file.
func (d *Document) EnableMediaSpool(tempDir string) error {
	if d.mediaSpool != nil && d.mediaSpool.file != nil {
		return nil
	}
	f, err := os.CreateTemp(tempDir, "gopdf-spool-*")
	if err != nil {
		return err
	}
	d.mediaSpool = &mediaSpooler{
		file: f,
		path: f.Name(),
	}
	return nil
}

// Close closes and removes any temporary media spool file created by
// EnableMediaSpool. It is safe to call multiple times and is a no-op when
// spooling was not enabled. Call Close only after all Save or WriteTo calls on
// the document have completed.
func (d *Document) Close() error {
	if d.mediaSpool == nil {
		return nil
	}
	s := d.mediaSpool
	d.mediaSpool = nil
	var firstErr error
	if s.file != nil {
		if err := s.file.Close(); err != nil {
			firstErr = err
		}
		s.file = nil
	}
	if s.path != "" {
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) && firstErr == nil {
			firstErr = err
		}
		s.path = ""
	}
	return firstErr
}

// Save writes the document to a file. If EnableMediaSpool was called, call
// Close after Save (and any additional WriteTo calls) to delete the temporary
// spool file.
func (d *Document) Save(path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if _, err := d.WriteTo(f); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
