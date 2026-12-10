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
	// Trapped is the optional prepress trapping status ("True", "False", or "Unknown", ISO 32000-1 §14.11.6).
	Trapped string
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
	// and also supports encrypted documents (ISO 32000-1 §7.5.7, §7.6.1).
	CompressObjects bool

	// Linearize writes the document as a Fast Web View (ISO 32000-1 Annex F)
	// linearized PDF, supporting both unencrypted and encrypted documents
	// (including ISO/TS 32004 MAC protection).
	Linearize bool

	// UseUTF8Strings writes non-ASCII text strings as PDF 2.0 UTF-8 with BOM
	// instead of UTF-16BE (enabled automatically by SetPDF20).
	UseUTF8Strings bool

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
	encryptMAC   MACAlgorithm // optional ISO/TS 32004:2024 encrypted PDF MAC
	lastCrypt    *stdCrypt

	// editables are pages imported with EditPage; their pending text
	// edits are materialized when the document is written.
	editables []*EditablePage

	// pdfa is the archival conformance level asked for, if any.
	pdfa PDFAConformance
	// pdfx is the prepress conformance level asked for, if any.
	pdfx          PDFXConformance
	pdfxCondition string
	// pdfua is the accessibility conformance level asked for, if any.
	pdfua PDFUAConformance
	// pdfvt is the ISO 16612-2 PDF/VT variable/transactional printing level.
	pdfvt PDFVTConformance
	// outputIntentICC optionally overrides the auto-generated ICC profile
	// embedded as /DestOutputProfile on PDF/A or PDF/X OutputIntents.
	outputIntentICC []byte
	outputIntentN   int
	// pdfVersion overrides the default PDF header version (e.g. "2.0").
	pdfVersion string

	// wantXMP asks for a metadata packet describing the document.
	wantXMP bool

	// layers are the optional-content groups declared by AddLayer, and
	// layerUsed / layerMemUsed those a page actually drew on, in resource order.
	layers       []*Layer
	layerUsed    []*Layer
	layerMemUsed []*LayerMembership
	ocConfigs    []OCConfig
	ocDefaultAS  []OCUsageApp
	legal        *LegalAttestation

	// extensions are developer extensions in /Catalog /Extensions (§7.12).
	extensions []DeveloperExtension

	// requirements are document requirements in /Catalog /Requirements (§12.10).
	requirements []Requirement

	// Multimedia catalog name trees (§13.2, §13.5).
	renditions       []namedRendition
	altPresentations []namedAltPres

	// Document interchange metadata (§14.5, §14.10).
	pieceInfo  map[string]PieceData
	webCapture *WebCaptureInfo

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
	calcOrder  []string // /AcroForm /CO field names in calculation order (§12.7.2)

	// fontNums holds the font object numbers during serialization, so
	// authored appearance streams can reference them.
	fontNums []int

	// Interactive & document-level navigation state (§12.2–12.6).
	namedDests     []namedDest
	viewerPrefs    *ViewerPreferences
	pageLayout     string
	pageMode       string
	openAction     *Action
	catalogActions *CatalogActions
	collection     *Collection
	articles       []Article

	// Tagged PDF & PDF/UA structure tree authoring (§14.7–14.8).
	tagged     bool
	lang       string
	structRoot *StructTag
	roleMap    map[string]string
	classMap   map[string]StructAttr
	namespaces []string

	// Graphics write parity resources (§8.6.5–8.6.6, §8.7.3–8.7.4).
	patterns        []*TilingPattern
	shadingPatterns []*ShadingPattern
	spotColors      []*SpotColor
	iccSpaces       []*ICCColorSpace
	customCS        []*CustomColorSpace

	// PDF 2.0 additions (§14.11.5–14.13).
	associatedFiles []pendingAssociated
	outputIntents   []OutputIntent
	dparts          []DPart
}

// alphaState is an ExtGState entry (fill/stroke opacity, blend mode, black
// point compensation, overprint, scan conversion, transfer/BG/UCR, halftones,
// and PDF 2.0 halftone origin).
type alphaState struct {
	fill, stroke  float64
	blend         BlendMode
	blackPtComp   string
	hasOP         bool
	opFill        bool
	opStroke      bool
	opMode        int
	hasSmoothness bool
	smoothness    float64
	hasStrokeAdj  bool
	strokeAdj     bool
	hasTR         bool
	trGamma       float64
	hasBG         bool
	bgGamma       float64
	hasUCR        bool
	ucrGamma      float64
	htRawRef      int // 0 = unset; >0 = rawRef(htRawRef-1) in d.raw
	hasHTO        bool
	htoX, htoY    float64
	smaskMode     int // 0=unset, -1=/None, 1=Luminosity, 2=Alpha
	smaskXOIdx    int
	smaskHasBC    bool
	smaskBC       Color
	smaskTRGamma  float64
	hasAIS        bool
	ais           bool
	hasTK         bool
	tk            bool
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
	return d.addExtGState(alphaState{fill: fill, stroke: stroke})
}

func (d *Document) addExtGState(s alphaState) int {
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
	color    *Color
	bold     bool
	italic   bool
	closed   bool
	action   *Action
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

// Save writes the document to a file.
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
