package gopdf

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

// ErrSignedDocument is returned by ConvertScannedPDF* when the source PDF
// carries one or more cryptographic digital signatures and
// ScanConvertOptions.SkipSigned is true.
var ErrSignedDocument = errors.New("gopdf: source PDF carries digital signature(s)")

// ConvertMode selects how scanned PDF pages are transformed into usable,
// PC-editable PDF pages.
type ConvertMode int

const (
	// ConvertEditable (default) removes recognized text ink from the scanned
	// page via edge- and border-preserving local inpainting (leaving logos,
	// photos, colored banners, shaded cells, table rules, stamps, and
	// signatures pixel-intact) and places live, style-matched, paragraph-flowed
	// vector Unicode text on top.
	ConvertEditable ConvertMode = iota

	// ConvertSearchable leaves scanned pixels completely unmodified and adds
	// an accurately aligned invisible (render mode 3) selectable/searchable
	// text layer over the scan.
	ConvertSearchable

	// ConvertRebuild replaces the full-page scan backdrop with a clean solid
	// background, crisp vector rules/borders, cropped non-text visual figures
	// (logos, photos, stamps, signatures), and live styled vector text flows.
	ConvertRebuild
)

// ScanConvertOptions configures the local Scanned PDF to Editable PDF
// converter. The zero value (with OCR populated) uses recommended defaults:
// ConvertEditable mode, 300 DPI composite rendering, automatic deskew and
// orientation correction, full-repertoire embedded local fonts, lossless
// preservation of born-digital pages, table detection, Tagged PDF output,
// parallel workers, and read-back verification.
type ScanConvertOptions struct {
	// Mode selects Editable (default), Searchable, or Rebuild output.
	Mode ConvertMode

	// OCR is the local OCR engine (for example, github.com/SalvioniDigitalSolutions/gopdf/ocr/tesseract).
	// Required whenever the input contains scanned pages.
	OCR OCREngine

	// DPI is the rasterization DPI used for composite/multi-strip scans or
	// pages with vector overlays. Default: 300. Single full-page scan images
	// are decoded at their native resolution without resampling.
	DPI float64

	// MinConfidence ignores OCR words below this confidence in [0, 1].
	// Zero uses the default (0.25); set negative (e.g. -1) to keep all words.
	MinConfidence float64

	// BackgroundQuality sets JPEG quality (1..100) for the inpainted backdrop
	// when encoding photographic scans. Zero (default) selects automatically:
	// lossless Flate for crisp graphics/B&W scans and JPEG quality 90 for
	// continuous-tone color scans.
	BackgroundQuality int

	// Language is the BCP-47 language tag written to catalog /Lang when
	// tagging is enabled. Empty or "auto" (the default) uses the language
	// of the text read: the dominant script, or for Latin script English,
	// German, French, Spanish, Italian, Portuguese or Dutch by their
	// common words; "en" when the text does not tell.
	Language string

	// languageAuto records that Language was empty or "auto" before
	// normalization.
	languageAuto bool

	// typefaces is the conversion's set of typeface candidates, nil when
	// fonts are not embedded.
	typefaces *typefaceSet

	// FontResolver optionally overrides SystemFonts() for resolving local
	// TrueType/OpenType font bytes when embedding fonts.
	FontResolver func(FontRequest) []byte

	// Workers sets the number of pages processed concurrently. Zero defaults
	// to runtime.NumCPU().
	Workers int

	// PageRange optionally restricts conversion to a 1-based page selection
	// such as "1-5,8,12-" or "-3". Empty converts all pages.
	PageRange string

	// BestEffort prevents single-page codec, rendering, or OCR errors (and
	// unexpected panics) from aborting multi-page conversions. Failing pages
	// fall back to preserving the original page via ImportPage and record a
	// structured warning in PageConvertReport.Warnings.
	BestEffort bool

	// BatchSize bounds the number of source pages decoded and processed in
	// parallel per sliding batch so large documents (500–2,000+ pages) keep
	// peak uncompressed pixel memory bounded. Zero defaults to max(4, Workers*2).
	BatchSize int

	// GenerateOutlines builds clickable PDF bookmarks (/Outlines) from
	// detected H1/H2 headings whenever the source PDF has no existing outlines.
	GenerateOutlines bool

	// PDFA enables archival PDF/A conformance output (PDFA1b, PDFA2b, PDFA2u,
	// PDFA3b, PDFA3u, PDFA4, PDFA4f, or PDFA4e), forcing full font embedding,
	// XMP pdfaid metadata, sRGB OutputIntent, embedded form fonts, and
	// read-back CheckPDFA verification.
	PDFA PDFAConformance

	// PDFUA enables PDF/UA-1 (ISO 14289-1) accessibility conformance output,
	// emitting pdfuaid:part=1 XMP metadata, /ViewerPreferences /DisplayDocTitle,
	// page /Tabs /S, /Alt and /BBox layout attributes on figures/tables/formulas,
	// full font embedding, Tagged PDF structure, and read-back CheckPDFUA
	// verification. Can be combined freely with PDFA (PDF/A + PDF/UA dual output).
	PDFUA bool

	// PDFUA2 enables PDF/UA-2 (ISO 14289-2, PDF 2.0) accessibility conformance
	// output, emitting PDF 2.0, pdfuaid:part=2 + pdfuaid:rev=2024 XMP metadata,
	// /ViewerPreferences /DisplayDocTitle, /Tabs /S, Tagged PDF structure, and
	// read-back CheckPDFUA2 verification.
	PDFUA2 bool

	// Linearize optimizes output PDFs into ISO 32000-1 Annex F "Fast Web View"
	// byte layout (page 1 first with primary hint stream) via LinearizePDF.
	Linearize bool

	// MRC encodes complex/color page backdrops using 3-layer Mixed Raster
	// Content (crisp 1-bit foreground mask + low-DPI foreground & background
	// color layers) for dramatic compression on brochures, slides, and magazines.
	MRC bool

	// JBIG2 compresses 1-bit bitonal backdrops and MRC foreground masks using
	// pure-Go JBIG2 arithmetic (MQ) coding (/Filter /JBIG2Decode) instead of
	// CCITT Group 4.
	JBIG2 bool

	// DropBlankPages omits empty PDF pages and pixel-blank duplex ADF back-side
	// scans (ignoring dust speckles, binder punch holes, and faint edges) from
	// the output document while keeping at least one page if all pages are blank.
	DropBlankPages bool

	// DropDuplicatePages detects near-identical accidentally double-scanned
	// pages via 64-bit perceptual dHash and omits duplicates from output.
	DropDuplicatePages bool

	// NormalizeIllumination applies 2D rolling-ball/percentile background
	// surface flattening to remove uneven phone shadows and flash falloff.
	NormalizeIllumination bool

	// SuppressBleedThrough suppresses faint mirrored reverse-side show-through
	// ink on thin double-sided scans before OCR and backdrop encoding.
	SuppressBleedThrough bool

	// DescreenHalftone detects and smooths periodic halftone dot screening
	// zones to reduce moiré prior to OCR and compression.
	DescreenHalftone bool

	// ReOCRWeakWords performs a targeted 2nd-pass 2x-3x bicubic + Sauvola crop
	// re-OCR pass on low-confidence words (below ReviewConfidence) to recover
	// blurry digits, serial numbers, and faint text.
	ReOCRWeakWords bool

	// OCRDigitalImages detects significant embedded raster scans/screenshots
	// inside born-digital PageDigital pages and overlays invisible searchable
	// OCR text on top without modifying existing digital vectors or text.
	OCRDigitalImages bool

	// DetectDiagonalText detects arbitrary-angle (~15..75 deg) diagonal text,
	// stamps, and rotated labels, emitting rotated live vector text and
	// recording entries in PageConvertReport.DiagonalTexts.
	DetectDiagonalText bool

	// OutputEncryption, when non-nil, applies AES-128 or AES-256 encryption to
	// the converted output PDF while preserving bookmarks, tags, and forms.
	OutputEncryption *ScanEncryptionOptions

	// Sign, when non-nil, applies a cryptographic PKCS#7 / PAdES digital
	// signature to the finalized output PDF via gopdf.Sign.
	Sign *ScanSignOptions

	// PseudonymizePII, when non-nil, chains gopdf.Pseudonymize after conversion
	// to replace matching PII with reversible deterministic tokens (e.g. [SSN_1])
	// and populates ScanConvertReport.PseudonymMap.
	PseudonymizePII *PIIPseudonymizeOptions

	// MetadataOverride, when non-nil, overrides output PDF Info dictionary
	// fields (Title, Author, Subject, Keywords) before serialization.
	MetadataOverride *MetadataOverride

	// BackdropDPI optionally downsamples the empty inpainted paper backdrop to
	// this DPI (for example 150) while keeping OCR, layout, and vector text
	// emission at full crisp DPI (default 300), cutting file size 3x-4x.
	// Zero disables downsampling.
	BackdropDPI float64

	// StreamMedia enables disk-backed temporary spooling of compressed page
	// backdrops and Rebuild figures via Document.EnableMediaSpool so ultra-large
	// (10,000+ page) archives keep heap RAM bounded at O(1). Callers using
	// ConvertScannedPDF/ConvertScannedPDFContext directly should call doc.Close()
	// after WriteTo/Save; ConvertScannedBytes* and ConvertScannedFile* close it
	// automatically.
	StreamMedia bool

	// SpoolTempDir optionally sets the directory for the temporary media spool
	// file when StreamMedia is enabled (empty uses os.TempDir()).
	SpoolTempDir string

	// DewarpPerspective enables 4-point projective homography unwarping for
	// angled smartphone document photographs resting on a contrasting desk/mat.
	// Flat rectangular scans are automatically detected and left untouched.
	DewarpPerspective bool

	// DewarpCurve enables 3D cylindrical book-page baseline dewarping to
	// flatten arched text lines bending toward a thick open book spine.
	DewarpCurve bool

	// CleanBorders removes black flatbed scan edges, 2/3-hole binder punch
	// marks, and smooth book-spine/edge gutter shadows while preserving text
	// ink, banners, and dark-mode slides.
	CleanBorders bool

	// SplitSpreads automatically detects landscape 2-up scanned book/journal
	// spreads with a center spine/gutter and splits them into individual
	// upright half-pages before OCR.
	SplitSpreads bool

	// HighlightLowConfidence attaches translucent yellow PDF /Highlight review
	// annotations on words whose OCR confidence falls below ReviewConfidence.
	HighlightLowConfidence bool

	// ReviewConfidence sets the QA confidence threshold in (0, 1) below which
	// words are reported in PageConvertReport.LowConfidenceWords (and optionally
	// highlighted when HighlightLowConfidence is true). Zero defaults to 0.65.
	ReviewConfidence float64

	// DetectForms enables detection of scanned form controls (underlined
	// fill-in blanks, empty bordered boxes, and square checkboxes) and emits
	// interactive AcroForm fields on top of them.
	DetectForms bool

	// MathOCRCmd optionally names a local CLI command (e.g. "pix2tex") invoked
	// on cropped display formula regions to populate ConvertedFormula.LaTeX.
	// When empty, pure-Go Unicode-to-LaTeX normalization is used.
	MathOCRCmd string

	// SkipSigned refuses to convert source PDFs that carry cryptographic
	// digital signatures (/Sig / /DocMDP), returning ErrSignedDocument instead
	// of producing an unsigned copy.
	SkipSigned bool

	// CheckpointDir optionally enables atomic per-page checkpointing inside
	// this directory so an interrupted large-document conversion resumes from
	// the first unfinished page on retry and cleans up upon completion.
	CheckpointDir string

	// Password optionally decrypts a password-protected input PDF when calling
	// ConvertScannedBytes* or ConvertScannedFile*.
	Password string

	// EmbedStructuredData attaches the structured JSON conversion report
	// ("report.json") directly inside the output PDF as a PDF/A-3 Associated
	// File (/AF with /AFRelationship /Data and MIME application/json) so
	// downstream tools can read structured blocks, tables, key-values,
	// barcodes, and formulas straight out of the PDF itself.
	EmbedStructuredData bool

	// ExtractFigures crops non-text visual figures (logos, charts, diagrams,
	// photos, signatures) into PageConvertReport.FiguresDetail with PNG bytes
	// ready for DOCX and HTML5 embedding (always populated in ConvertRebuild).
	ExtractFigures bool

	// RedactPII, when non-nil, chains gopdf's verified Redact engine
	// immediately after conversion in ConvertScannedBytes*,
	// ConvertScannedFile*, ConvertScannedImageBytes*, and
	// ConvertScannedImageFiles* to permanently burn out matching PII.
	RedactPII *PIIRedactOptions

	// Opt-out toggles (all default to false = feature enabled).
	NoDeskew                bool
	NoAutoRotate            bool
	NoEmbedFonts            bool
	NoPreserveDigital       bool
	NoDetectTables          bool
	NoTagPDF                bool
	NoVerify                bool
	NoDetectLinks           bool
	NoVerticalMargins       bool
	NoPreserveHybridVectors bool
	NoRunningHeaderFooter   bool
	NoExtractKeyValues      bool
	NoTextDecorations       bool
	NoBiDiShaping           bool
	NoStripWatermarks       bool
	NoBitonalCCITT          bool
	NoDetectBarcodes        bool
	NoDetectMath            bool
	NoDetectFootnotes       bool
	NoPreserveAnnotations   bool
	NoToCLinks              bool
	NoFootnoteLinks         bool
	NoVerticalCJK           bool

	// Progress, if non-nil, is called after each page finishes processing.
	Progress func(pageIndex, totalPages int, report PageConvertReport)
}

// DefaultScanConvertOptions returns a ScanConvertOptions populated with
// explicit recommended defaults for the given local OCR engine.
func DefaultScanConvertOptions(ocr OCREngine) ScanConvertOptions {
	return ScanConvertOptions{
		Mode:          ConvertEditable,
		OCR:           ocr,
		DPI:           300,
		MinConfidence: 0.25,
		Language:      "auto",
	}
}

func (o ScanConvertOptions) normalized() ScanConvertOptions {
	out := o
	// NaN compares false with everything and slipped past every bound
	// below ("page 1 has no area"); it means unset.
	for _, f := range []*float64{&out.DPI, &out.MinConfidence, &out.ReviewConfidence, &out.BackdropDPI} {
		if math.IsNaN(*f) || math.IsInf(*f, 0) {
			*f = 0
		}
	}
	if out.DPI <= 0 {
		out.DPI = 300
	} else if out.DPI < 72 {
		out.DPI = 72
	} else if out.DPI > 600 {
		out.DPI = 600
	}
	if out.MinConfidence == 0 {
		out.MinConfidence = 0.25
	} else if out.MinConfidence < 0 {
		out.MinConfidence = 0
	}
	if out.ReviewConfidence <= 0 || out.ReviewConfidence > 1 {
		out.ReviewConfidence = 0.65
	}
	if out.Language == "" || strings.EqualFold(strings.TrimSpace(out.Language), "auto") {
		out.Language = "en"
		out.languageAuto = true
	}
	if out.Workers <= 0 {
		out.Workers = runtime.NumCPU()
		if out.Workers < 1 {
			out.Workers = 1
		}
	}
	if out.BatchSize <= 0 {
		out.BatchSize = max(4, out.Workers*2)
	}
	// PDF/A and PDF/UA strictly require embedded fonts (and PDF/A Level A and
	// PDF/UA strictly require Tagged PDF).
	if out.PDFA != "" {
		out.NoEmbedFonts = false
		if out.PDFA == PDFA2a || out.PDFA == PDFA3a {
			out.NoTagPDF = false
		}
	}
	if out.PDFUA || out.PDFUA2 {
		out.NoEmbedFonts = false
		out.NoTagPDF = false
	}
	if out.BackdropDPI > 0 && out.BackdropDPI < 36 {
		out.BackdropDPI = 36
	}
	return out
}

// PageConvertReport summarizes how one page was converted and exposes
// structured programmatic layout data (blocks, tables with cell grids,
// key-value pairs, low-confidence QA words, and detected form fields).
type PageConvertReport struct {
	Page                   int                     `json:"page"`
	Kind                   PageKind                `json:"kind"`
	PreservedDigital       bool                    `json:"preserved_digital,omitempty"`
	HybridPreserved        bool                    `json:"hybrid_preserved,omitempty"`
	FallbackPreserved      bool                    `json:"fallback_preserved,omitempty"`
	Dewarped               bool                    `json:"dewarped,omitempty"`
	CurveDewarped          bool                    `json:"curve_dewarped,omitempty"`
	WatermarkCleaned       bool                    `json:"watermark_cleaned,omitempty"`
	BitonalCCITT           bool                    `json:"bitonal_ccitt,omitempty"`
	JBIG2Applied           bool                    `json:"jbig2_applied,omitempty"`
	MRCApplied             bool                    `json:"mrc_applied,omitempty"`
	IlluminationNormalized bool                    `json:"illumination_normalized,omitempty"`
	BleedThroughCleaned    int                     `json:"bleed_through_cleaned,omitempty"`
	HalftoneDescreened     int                     `json:"halftone_descreened,omitempty"`
	ReOCRedWords           int                     `json:"reocred_words,omitempty"`
	DigitalImagesOCRed     int                     `json:"digital_images_ocred,omitempty"`
	VerticalCJK            bool                    `json:"vertical_cjk,omitempty"`
	VisuallyBlank          bool                    `json:"visually_blank,omitempty"`
	DuplicateOfPage        int                     `json:"duplicate_of_page,omitempty"`
	AnnotationsPreserved   int                     `json:"annotations_preserved,omitempty"`
	ArtifactsCleaned       int                     `json:"artifacts_cleaned,omitempty"`
	SpreadHalf             int                     `json:"spread_half,omitempty"` // 1 = left half, 2 = right half when split from a 2-up spread
	EffectiveDPI           float64                 `json:"effective_dpi,omitempty"`
	RotationCorrected      int                     `json:"rotation_corrected,omitempty"`
	SkewCorrectedDeg       float64                 `json:"skew_corrected_deg,omitempty"`
	DetectedScript         string                  `json:"detected_script,omitempty"`
	WordsConverted         int                     `json:"words_converted"`
	Paragraphs             int                     `json:"paragraphs"`
	Tables                 int                     `json:"tables"`
	FormFields             int                     `json:"form_fields"`
	LinksDetected          int                     `json:"links_detected,omitempty"`
	VerticalMargins        int                     `json:"vertical_margins,omitempty"`
	RunningHeadersFooters  int                     `json:"running_headers_footers,omitempty"`
	Figures                int                     `json:"figures,omitempty"`
	EditableFlows          int                     `json:"editable_flows"`
	ExtractedChars         int                     `json:"extracted_chars"`
	Blocks                 []ConvertedBlock        `json:"blocks,omitempty"`
	TablesDetail           []ConvertedTable        `json:"tables_detail,omitempty"`
	FormFieldsDetail       []ConvertedFormField    `json:"form_fields_detail,omitempty"`
	KeyValues              []ConvertedKeyValue     `json:"key_values,omitempty"`
	LowConfidenceWords     []LowConfidenceWord     `json:"low_confidence_words,omitempty"`
	Barcodes               []ConvertedBarcode      `json:"barcodes,omitempty"`
	Formulas               []ConvertedFormula      `json:"formulas,omitempty"`
	Footnotes              []ConvertedFootnote     `json:"footnotes,omitempty"`
	Captions               []ConvertedCaption      `json:"captions,omitempty"`
	FiguresDetail          []ConvertedFigure       `json:"figures_detail,omitempty"`
	ToCEntries             []ConvertedToCEntry     `json:"toc_entries,omitempty"`
	Words                  []ConvertedWord         `json:"words,omitempty"`
	DiagonalTexts          []ConvertedDiagonalText `json:"diagonal_texts,omitempty"`
	InternalLinks          int                     `json:"internal_links,omitempty"`
	Warnings               []string                `json:"warnings,omitempty"`
}

// ScanConvertReport summarizes a full document conversion.
type ScanConvertReport struct {
	// Language is the document language written to catalog /Lang: the
	// Language option, or the one detected when it is "auto".
	Language               string              `json:"language,omitempty"`
	TotalPages             int                 `json:"total_pages"`
	ScannedPages           int                 `json:"scanned_pages"`
	DigitalPages           int                 `json:"digital_pages"`
	HybridPages            int                 `json:"hybrid_pages"`
	BlankPages             int                 `json:"blank_pages"`
	BlankPagesDropped      int                 `json:"blank_pages_dropped,omitempty"`
	DuplicatePagesFound    int                 `json:"duplicate_pages_found,omitempty"`
	DuplicatePagesDropped  int                 `json:"duplicate_pages_dropped,omitempty"`
	SpreadsSplit           int                 `json:"spreads_split,omitempty"`
	TotalWords             int                 `json:"total_words"`
	TotalFlows             int                 `json:"total_flows"`
	TotalTables            int                 `json:"total_tables"`
	TotalForms             int                 `json:"total_forms"`
	TotalLinks             int                 `json:"total_links,omitempty"`
	TotalInternalLinks     int                 `json:"total_internal_links,omitempty"`
	TotalVerticalMargins   int                 `json:"total_vertical_margins,omitempty"`
	TotalKeyValues         int                 `json:"total_key_values,omitempty"`
	TotalLowConfidence     int                 `json:"total_low_confidence,omitempty"`
	TotalBarcodes          int                 `json:"total_barcodes,omitempty"`
	TotalFormulas          int                 `json:"total_formulas,omitempty"`
	TotalFootnotes         int                 `json:"total_footnotes,omitempty"`
	TotalCaptions          int                 `json:"total_captions,omitempty"`
	PIIRedactions          int                 `json:"pii_redactions,omitempty"`
	PseudonymCount         int                 `json:"pseudonym_count,omitempty"`
	PseudonymMap           map[string]string   `json:"-"`
	StructuredDataEmbedded bool                `json:"structured_data_embedded,omitempty"`
	PDFA                   PDFAConformance     `json:"pdfa,omitempty"`
	PDFAVerified           bool                `json:"pdfa_verified,omitempty"`
	PDFUA                  bool                `json:"pdfua,omitempty"`
	PDFUAVerified          bool                `json:"pdfua_verified,omitempty"`
	PDFUA2                 bool                `json:"pdfua2,omitempty"`
	PDFUA2Verified         bool                `json:"pdfua2_verified,omitempty"`
	Linearized             bool                `json:"linearized,omitempty"`
	Encrypted              bool                `json:"encrypted,omitempty"`
	Signed                 bool                `json:"signed,omitempty"`
	SourceSigned           bool                `json:"source_signed,omitempty"`
	SignatureNames         []string            `json:"signature_names,omitempty"`
	Warnings               []string            `json:"warnings,omitempty"`
	Verified               bool                `json:"verified"`
	Pages                  []PageConvertReport `json:"pages"`
	CrossPageLinks         []CrossPageLink     `json:"cross_page_links,omitempty"`
	MergedTables           []MergedTable       `json:"merged_tables,omitempty"`
}

// convertedPageData holds the immutable per-page result produced by a worker
// goroutine before deterministic Document assembly.
type convertedPageData struct {
	index               int
	info                pageClassInfo
	preserveVector      bool // true for PageVector diagrams where OCR found no text
	useHybridPreserve   bool // true when PageHybrid keeps original vectors/digital text live
	pageW, pageH        float64
	bgColor             [3]uint8
	backdropImg         *image.NRGBA // inpainted (Editable) or original (Searchable)
	backdropBitonal     *image.NRGBA // optional 1-bit CCITT Group 4 / JBIG2 candidate
	backdropMRCImg      *image.NRGBA // optional 3-layer MRC source image
	backdropJPEG        []byte       // optional pre-encoded JPEG backdrop
	backdropGray        *image.Gray  // optional compact grayscale backdrop
	backdropRef         *Image       // pre-registered compressed image handle on doc
	mrcLayers           *mrcBackdropLayers
	dHash               uint64
	rules               *structuralLines
	figures             []extractedFigure // populated in ConvertRebuild mode
	marginTexts         []verticalMarginText
	diagonalTexts       []ConvertedDiagonalText
	digitalOverlayWords []OCRLayoutWord
	layout              pageLayoutPlan
	report              PageConvertReport
	err                 error
	fallbackErr         error // populated in BestEffort mode when page falls back to original
}

// ConvertScannedPDF converts a parsed PDF Reader (scanned, hybrid, or mixed
// with born-digital pages) into a live, PC-editable *Document using only local
// processing.
func ConvertScannedPDF(r *Reader, opts ScanConvertOptions) (*Document, *ScanConvertReport, error) {
	return ConvertScannedPDFContext(context.Background(), r, opts)
}

// ConvertScannedPDFContext behaves like ConvertScannedPDF while honoring
// cancellation and deadlines on ctx across batch loops, parallel workers, and
// ContextOCREngine / ContextScriptOCREngine subprocesses.
func ConvertScannedPDFContext(ctx context.Context, r *Reader, opts ScanConvertOptions) (*Document, *ScanConvertReport, error) {
	doc, report, chk, err := convertScannedPDFContextWithCheckpointer(ctx, r, opts)
	if err != nil {
		return nil, nil, err
	}
	if chk != nil {
		chk.cleanup()
	}
	return doc, report, nil
}

func convertScannedPDFContextWithCheckpointer(ctx context.Context, r *Reader, opts ScanConvertOptions) (*Document, *ScanConvertReport, *scanCheckpointer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if r == nil {
		return nil, nil, nil, errors.New("gopdf: nil Reader")
	}
	nPages := r.NumPages()
	if nPages == 0 {
		return nil, nil, nil, errors.New("gopdf: source document has no pages")
	}
	opts = opts.normalized()
	if err := checkMetadataStripConformance(opts); err != nil {
		return nil, nil, nil, err
	}

	pageIndices, err := parsePageRanges(opts.PageRange, nPages)
	if err != nil {
		return nil, nil, nil, err
	}
	nSrc := len(pageIndices)
	if nSrc == 0 {
		return nil, nil, nil, errors.New("gopdf: page range selected zero pages")
	}

	// Detect cryptographic digital signatures before modifying any bytes.
	srcSigs := InspectDigitalSignatures(r)
	if len(srcSigs) > 0 && opts.SkipSigned {
		return nil, nil, nil, fmt.Errorf("%w: %s", ErrSignedDocument, strings.Join(srcSigs, ", "))
	}

	// Optional mid-file per-page atomic checkpointer for crash/SIGINT resume.
	chk, err := newScanCheckpointer(opts.CheckpointDir, r, pageIndices, opts)
	if err != nil {
		return nil, nil, nil, err
	}

	// Initialize output Document early so each sliding batch can register its
	// compressed backdrops onto doc and release raw uncompressed pixel buffers
	// immediately, keeping peak RAM bounded for very large documents.
	doc := New()
	doc.Compress = true
	doc.CompressObjects = true
	if !opts.NoTagPDF {
		doc.docLang = opts.Language
	}
	if opts.PDFA != "" {
		doc.SetPDFA(opts.PDFA)
	}
	if opts.PDFUA {
		doc.SetPDFUA1(true)
	}
	if opts.PDFUA2 {
		doc.SetPDFUA2(true)
	}
	// PDF/UA and PDF/A level A require a tagged document even when no page
	// yields text to tag (a blank or photo-only scan, or born-digital pages
	// kept as they are); tagging was only switched on by the first tagged
	// paragraph, and such documents always failed their verification.
	if !opts.NoTagPDF && (opts.PDFUA || opts.PDFUA2 || pdfaRequiresTags(opts.PDFA)) {
		doc.EnableTagging("")
	}
	if opts.StreamMedia {
		if err := doc.EnableMediaSpool(opts.SpoolTempDir); err != nil {
			return nil, nil, nil, fmt.Errorf("gopdf: enabling media spool: %w", err)
		}
	}
	// Clean up any temp spool file if conversion fails or is canceled before return.
	succeeded := false
	defer func() {
		if !succeeded {
			_ = doc.Close()
		}
	}()

	// Preserve source metadata and apply optional caller overrides.
	srcInfo := r.Info()
	if srcInfo.Creator == "" {
		srcInfo.Creator = "gopdf scan2pdf"
	}
	srcInfo.Producer = "gopdf"
	if opts.MetadataOverride != nil {
		srcInfo = applyMetadataOverride(srcInfo, *opts.MetadataOverride)
	}
	doc.SetInfo(srcInfo)

	fm := newScanFontManager(doc, !opts.NoEmbedFonts, opts.FontResolver)
	if !opts.NoEmbedFonts {
		opts.typefaces = newTypefaceSet(fm.resolver)
	}

	type pageWork struct {
		srcPage             int
		spreadHalf          int // 0 = normal, 1 = left half, 2 = right half
		info                pageClassInfo
		img                 *image.NRGBA
		effDPI              float64
		skipProcessing      bool
		hybridCandidate     bool
		digitalBoxes        []hybridDigitalBox
		digitalOverlayWords []OCRLayoutWord
		digitalImagesOCRed  int
		fallbackErr         error
		preloaded           *convertedPageData // restored directly from checkpoint
	}

	results := make([]convertedPageData, 0, nSrc)
	outSrcPages := make([]int, 0, nSrc)
	outSpreadHalves := make([]int, 0, nSrc)
	spreadsSplit := 0
	var chkWarnings []string
	var progMu sync.Mutex

	for bStart := 0; bStart < nSrc; bStart += opts.BatchSize {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}
		bEnd := min(nSrc, bStart+opts.BatchSize)
		bLen := bEnd - bStart
		work := make([]pageWork, 0, bLen)

		// Stage 1 (sequential on Reader for this batch only).
		for k := 0; k < bLen; k++ {
			if err := ctx.Err(); err != nil {
				return nil, nil, nil, err
			}
			srcPage := pageIndices[bStart+k]
			// Restore directly from per-page checkpoint if previously completed.
			if chk != nil {
				if cached, ok := chk.load(srcPage); ok && len(cached) > 0 {
					if len(cached) == 2 {
						spreadsSplit++
					}
					for ci := range cached {
						itemCopy := cached[ci]
						work = append(work, pageWork{
							srcPage:    srcPage,
							spreadHalf: itemCopy.report.SpreadHalf,
							info:       itemCopy.info,
							preloaded:  &itemCopy,
						})
					}
					continue
				}
			}

			pw := pageWork{srcPage: srcPage}
			var splitHalves []pageWork

			acquireOne := func() error {
				info := classifyPage(r, srcPage)
				pw.info = info
				if (info.kind == PageDigital && !opts.NoPreserveDigital) || info.kind == PageBlank {
					if info.kind == PageDigital && opts.OCRDigitalImages && opts.OCR != nil {
						pw.digitalOverlayWords, pw.digitalImagesOCRed = ocrDigitalPageEmbeddedImagesContext(ctx, r, srcPage, info, opts.OCR, opts.MinConfidence)
					}
					pw.skipProcessing = true
					return nil
				}
				if info.kind == PageVector && opts.OCR == nil {
					// Without an OCR engine, preserve vector-only pages losslessly.
					pw.skipProcessing = true
					return nil
				}
				if opts.OCR == nil {
					return fmt.Errorf("gopdf: converting page %d: OCR engine is required to convert scanned pages", srcPage+1)
				}

				if info.kind == PageHybrid && !opts.NoPreserveHybridVectors && opts.Mode != ConvertRebuild &&
					!opts.MRC && !opts.SplitSpreads && !opts.DewarpPerspective && !opts.DewarpCurve &&
					canPreserveHybridVectors(info, 0, 0) {
					if origContent, cerr := r.pageContent(r.pages[srcPage].dict); cerr == nil {
						resDict, _ := r.resolve(r.pages[srcPage].resources).(Dict)
						scanNames, hasInline, safe := inspectHybridContentForStripping(r, origContent, resDict)
						if safe && (len(scanNames) > 0 || hasInline) {
							pw.hybridCandidate = true
							pw.digitalBoxes = collectVisibleDigitalBoxes(r, srcPage)
						}
					}
				}

				var (
					img    *image.NRGBA
					effDPI float64
					aerr   error
				)
				if pw.hybridCandidate {
					img, effDPI, aerr = acquireHybridRasterImage(r, srcPage, info, opts.DPI)
				} else {
					includeVisText := info.visibleChars > 0
					img, effDPI, aerr = acquireScannedPageImage(r, srcPage, info, opts.DPI, includeVisText)
				}
				if aerr != nil {
					return fmt.Errorf("gopdf: converting page %d: %w", srcPage+1, aerr)
				}

				// Optional 2-up landscape book/journal spread splitting.
				if opts.SplitSpreads && !pw.hybridCandidate && img != nil {
					if halves, halfW, halfH, didSplit := detectAndSplitBookSpread(img, info.pageW, info.pageH); didSplit && len(halves) == 2 {
						spreadsSplit++
						for hi, halfImg := range halves {
							hInfo := info
							hInfo.pageW = halfW
							hInfo.pageH = halfH
							splitHalves = append(splitHalves, pageWork{
								srcPage:    srcPage,
								spreadHalf: hi + 1,
								info:       hInfo,
								img:        halfImg,
								effDPI:     effDPI,
							})
						}
						return nil
					}
				}

				pw.img = img
				pw.effDPI = effDPI
				return nil
			}

			var stage1Err error
			if opts.BestEffort {
				stage1Err = safeRecoverError(fmt.Sprintf("acquiring page %d", srcPage+1), acquireOne)
			} else {
				stage1Err = acquireOne()
			}
			if stage1Err != nil {
				if opts.BestEffort {
					pw.fallbackErr = stage1Err
					pw.skipProcessing = true
					pw.img = nil
					work = append(work, pw)
					continue
				}
				return nil, nil, nil, stage1Err
			}
			if len(splitHalves) > 0 {
				work = append(work, splitHalves...)
			} else {
				work = append(work, pw)
			}
		}

		// Stage 2 (parallel pure-compute + local OCR for this batch only).
		wLen := len(work)
		batchResults := make([]convertedPageData, wLen)
		baseOutIdx := len(results)
		estTotal := max(nSrc+spreadsSplit, baseOutIdx+wLen)

		workers := min(opts.Workers, wLen)
		if workers < 1 {
			workers = 1
		}
		jobs := make(chan int, wLen)
		for k := 0; k < wLen; k++ {
			jobs <- k
		}
		close(jobs)

		var wg sync.WaitGroup
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := range jobs {
					pw := work[k]
					var res convertedPageData
					if pw.preloaded != nil {
						res = *pw.preloaded
					} else if err := ctx.Err(); err != nil {
						res = convertedPageData{index: pw.srcPage, info: pw.info, err: err}
					} else if pw.fallbackErr != nil {
						res = convertedPageData{
							index:       pw.srcPage,
							info:        pw.info,
							pageW:       pw.info.pageW,
							pageH:       pw.info.pageH,
							fallbackErr: pw.fallbackErr,
							report: PageConvertReport{
								Page:              pw.srcPage,
								Kind:              pw.info.kind,
								SpreadHalf:        pw.spreadHalf,
								FallbackPreserved: true,
								Warnings:          []string{pw.fallbackErr.Error()},
							},
						}
					} else if opts.BestEffort {
						perr := safeRecoverError(fmt.Sprintf("processing page %d", pw.srcPage+1), func() error {
							res = processAcquiredPageContext(ctx, pw.srcPage, pw.spreadHalf, pw.info, pw.img, pw.effDPI,
								pw.skipProcessing, pw.hybridCandidate, pw.digitalBoxes, opts)
							return res.err
						})
						if perr != nil {
							if ctx.Err() != nil {
								res = convertedPageData{index: pw.srcPage, info: pw.info, err: ctx.Err()}
							} else {
								res = convertedPageData{
									index:       pw.srcPage,
									info:        pw.info,
									pageW:       pw.info.pageW,
									pageH:       pw.info.pageH,
									fallbackErr: perr,
									report: PageConvertReport{
										Page:              pw.srcPage,
										Kind:              pw.info.kind,
										SpreadHalf:        pw.spreadHalf,
										FallbackPreserved: true,
										Warnings:          []string{perr.Error()},
									},
								}
							}
						}
					} else {
						// A panic in the OCR engine runs in this goroutine,
						// where the caller cannot recover it: it is returned
						// as the page's error instead of ending the process.
						if perr := safeRecoverError(fmt.Sprintf("processing page %d", pw.srcPage+1), func() error {
							res = processAcquiredPageContext(ctx, pw.srcPage, pw.spreadHalf, pw.info, pw.img, pw.effDPI,
								pw.skipProcessing, pw.hybridCandidate, pw.digitalBoxes, opts)
							return nil
						}); perr != nil {
							res = convertedPageData{index: pw.srcPage, info: pw.info, err: perr}
						}
					}
					if pw.skipProcessing && len(pw.digitalOverlayWords) > 0 {
						res.digitalOverlayWords = pw.digitalOverlayWords
						res.report.DigitalImagesOCRed = pw.digitalImagesOCRed
						res.report.WordsConverted = len(pw.digitalOverlayWords)
						res.report.Words = layoutWordsToConvertedWords(pw.digitalOverlayWords)
					}
					batchResults[k] = res
					if opts.Progress != nil && res.err == nil {
						progMu.Lock()
						opts.Progress(baseOutIdx+k, estTotal, res.report)
						progMu.Unlock()
					}
				}
			}()
		}
		wg.Wait()

		if err := ctx.Err(); err != nil {
			return nil, nil, nil, err
		}

		// Stage 2b (sequential): check errors, handle rotated/skewed hybrid
		// fallback cleanly, save per-page checkpoints BEFORE clearing pixel
		// buffers, register compressed backdrop/figure images on doc, and
		// release all large pixel buffers before starting the next batch.
		var chkPending map[int][]convertedPageData
		var chkOrder []int
		if chk != nil {
			chkPending = make(map[int][]convertedPageData)
		}
		for k := 0; k < wLen; k++ {
			srcPage := work[k].srcPage
			fromCheckpoint := work[k].preloaded != nil
			work[k].img = nil

			res := &batchResults[k]
			if res.err != nil {
				if errors.Is(res.err, context.Canceled) || errors.Is(res.err, context.DeadlineExceeded) {
					return nil, nil, nil, res.err
				}
				return nil, nil, nil, fmt.Errorf("gopdf: converting page %d: %w", srcPage+1, res.err)
			}
			if res.fallbackErr != nil {
				if chk != nil && !fromCheckpoint {
					if _, seen := chkPending[srcPage]; !seen {
						chkOrder = append(chkOrder, srcPage)
					}
					chkPending[srcPage] = append(chkPending[srcPage], *res)
				}
				continue
			}

			// Rare fallback: if a hybrid candidate rotated or deskewed during
			// Stage 2, original vectors cannot align 1:1 — re-acquire full
			// composite (including visible digital text & vector art) so
			// nothing is lost.
			if work[k].hybridCandidate && !res.useHybridPreserve {
				reRun := func() error {
					fullImg, fullDPI, aerr := acquireScannedPageImage(r, srcPage, work[k].info, opts.DPI, work[k].info.visibleChars > 0)
					if aerr != nil {
						return aerr
					}
					reRes := processAcquiredPageContext(ctx, srcPage, work[k].spreadHalf, work[k].info, fullImg, fullDPI, false, false, nil, opts)
					if reRes.err != nil {
						return reRes.err
					}
					*res = reRes
					return nil
				}
				var rerr error
				if opts.BestEffort {
					rerr = safeRecoverError(fmt.Sprintf("re-acquiring rotated hybrid page %d", srcPage+1), reRun)
				} else {
					rerr = reRun()
				}
				if rerr != nil {
					if ctx.Err() != nil {
						return nil, nil, nil, ctx.Err()
					}
					if opts.BestEffort {
						res.fallbackErr = rerr
						res.backdropImg = nil
						res.backdropBitonal = nil
						res.backdropGray = nil
						res.backdropJPEG = nil
						res.figures = nil
						res.report.FallbackPreserved = true
						res.report.Warnings = append(res.report.Warnings, rerr.Error())
						continue
					}
					return nil, nil, nil, fmt.Errorf("gopdf: converting page %d: %w", srcPage+1, rerr)
				}
			}

			// Snapshot newly completed page BEFORE registerPageMediaOnDoc clears
			// backdrop and ConvertRebuild figure pixel buffers (deep-copying
			// res.figures so res.figures[i].img = nil cannot mutate the snapshot).
			if chk != nil && !fromCheckpoint {
				if _, seen := chkPending[srcPage]; !seen {
					chkOrder = append(chkOrder, srcPage)
				}
				snap := *res
				if len(res.figures) > 0 {
					snap.figures = append([]extractedFigure(nil), res.figures...)
				}
				chkPending[srcPage] = append(chkPending[srcPage], snap)
			}
		}

		// Persist newly completed source pages to CheckpointDir BEFORE
		// registerPageMediaOnDoc clears backdrop/figure pixel buffers.
		if chk != nil && len(chkOrder) > 0 {
			for _, sp := range chkOrder {
				if serr := chk.save(sp, chkPending[sp]); serr != nil {
					if !opts.BestEffort {
						return nil, nil, nil, fmt.Errorf("gopdf: saving checkpoint for page %d: %w", sp+1, serr)
					}
					chkWarnings = append(chkWarnings, fmt.Sprintf("checkpoint save for page %d failed: %v", sp+1, serr))
				}
			}
		}

		// Register compressed backdrop/figure images onto doc immediately so
		// raw pixel arrays are garbage-collected before the next batch.
		for k := 0; k < wLen; k++ {
			srcPage := work[k].srcPage
			spreadHalf := work[k].spreadHalf
			res := &batchResults[k]
			if res.fallbackErr == nil {
				if regErr := registerPageMediaOnDoc(doc, res, opts); regErr != nil {
					if opts.BestEffort {
						res.fallbackErr = regErr
						res.backdropImg = nil
						res.backdropBitonal = nil
						res.backdropGray = nil
						res.backdropJPEG = nil
						res.backdropRef = nil
						res.figures = nil
						res.report.FallbackPreserved = true
						res.report.Warnings = append(res.report.Warnings, regErr.Error())
					} else {
						return nil, nil, nil, fmt.Errorf("gopdf: encoding page %d backdrop: %w", srcPage+1, regErr)
					}
				}
			}

			results = append(results, *res)
			outSrcPages = append(outSrcPages, srcPage)
			outSpreadHalves = append(outSpreadHalves, spreadHalf)
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}

	report, err := assembleConvertedDocument(ctx, doc, r, fm, results, outSrcPages, outSpreadHalves, spreadsSplit, srcSigs, opts)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(chkWarnings) > 0 {
		report.Warnings = append(report.Warnings, chkWarnings...)
	}
	succeeded = true
	return doc, report, chk, nil
}

// assembleConvertedDocument performs deterministic Stage 3 PDF assembly across
// all processed pages (used by both ConvertScannedPDFContext and
// ConvertScannedImagesContext when r is nil).
func assembleConvertedDocument(
	ctx context.Context,
	doc *Document,
	r *Reader,
	fm *scanFontManager,
	results []convertedPageData,
	outSrcPages []int,
	outSpreadHalves []int,
	spreadsSplit int,
	srcSigs []string,
	opts ScanConvertOptions,
) (*ScanConvertReport, error) {
	if opts.languageAuto {
		if lg := detectDocumentLanguage(results); lg != "" {
			opts.Language = lg
			if doc.docLang != "" {
				doc.docLang = lg
			}
		}
	}
	// Detect near-duplicate pages via 64-bit perceptual dHash across non-blank
	// scanned pages, and optionally drop blank / duplicate pages before assembly.
	hashes := make([]uint64, len(results))
	for i, res := range results {
		if res.fallbackErr == nil && res.info.kind != PageBlank && !res.report.VisuallyBlank {
			hashes[i] = res.dHash
		}
	}
	dupMap := detectDuplicatePages(hashes, 4)
	dupFound := len(dupMap)
	for dupIdx, origIdx := range dupMap {
		results[dupIdx].report.DuplicateOfPage = origIdx + 1
	}

	blankDropped := 0
	dupDropped := 0
	if (opts.DropBlankPages || opts.DropDuplicatePages) && len(results) > 1 {
		keep := make([]bool, len(results))
		keptCount := 0
		for i, res := range results {
			isBlank := res.info.kind == PageBlank || res.report.VisuallyBlank
			_, isDup := dupMap[i]
			if opts.DropBlankPages && isBlank {
				blankDropped++
				continue
			}
			if opts.DropDuplicatePages && isDup {
				dupDropped++
				continue
			}
			keep[i] = true
			keptCount++
		}
		// PDF requires at least one page: if every page would be dropped, keep page 0.
		if keptCount == 0 {
			keep[0] = true
			if results[0].info.kind == PageBlank || results[0].report.VisuallyBlank {
				if blankDropped > 0 {
					blankDropped--
				}
			} else if dupDropped > 0 {
				dupDropped--
			}
		}
		fRes := make([]convertedPageData, 0, len(results))
		fSrc := make([]int, 0, len(outSrcPages))
		fHalves := make([]int, 0, len(outSpreadHalves))
		for i := range results {
			if keep[i] {
				fRes = append(fRes, results[i])
				fSrc = append(fSrc, outSrcPages[i])
				fHalves = append(fHalves, outSpreadHalves[i])
			}
		}
		results = fRes
		outSrcPages = fSrc
		outSpreadHalves = fHalves
	}

	nOut := len(results)

	// Cross-page running header/footer detection across the entire document
	// before assembling page content streams so repeating headers/footers are
	// cleanly tagged as /Artifact in PDF and omitted from Markdown/PlainText/HTML.
	var hfMap map[int]map[int]string
	if !opts.NoRunningHeaderFooter && nOut >= 3 {
		plans := make([]pageLayoutPlan, nOut)
		pageHeights := make([]float64, nOut)
		for i, res := range results {
			if res.fallbackErr == nil {
				plans[i] = res.layout
				pageHeights[i] = res.pageH
			}
		}
		hfMap = detectRunningHeaderFooterKeys(plans, pageHeights)
	}

	report := &ScanConvertReport{
		Language:              opts.Language,
		TotalPages:            nOut,
		BlankPagesDropped:     blankDropped,
		DuplicatePagesFound:   dupFound,
		DuplicatePagesDropped: dupDropped,
		SpreadsSplit:          spreadsSplit,
		PDFA:                  opts.PDFA,
		PDFUA:                 opts.PDFUA,
		PDFUA2:                opts.PDFUA2,
		Pages:                 make([]PageConvertReport, nOut),
	}
	if len(srcSigs) > 0 {
		report.SourceSigned = true
		report.SignatureNames = srcSigs
		report.Warnings = append(report.Warnings, fmt.Sprintf(
			"source PDF carries cryptographic digital signature(s) (%s); converted output is an unsigned copy",
			strings.Join(srcSigs, ", ")))
	}

	blockHFMap := make(map[int]map[int]string)
	outPages := make([]*Page, nOut)
	firstTitleCandidate := ""
	for outIdx, res := range results {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		srcPage := outSrcPages[outIdx]
		rep := res.report
		switch res.info.kind {
		case PageDigital:
			report.DigitalPages++
		case PageScanned:
			report.ScannedPages++
		case PageHybrid:
			report.HybridPages++
		case PageBlank:
			report.BlankPages++
		case PageVector:
			if res.preserveVector {
				report.DigitalPages++
			} else {
				report.ScannedPages++
			}
		}

		// BestEffort fallback: preserve the original page cleanly when
		// acquisition, OCR, or encoding failed.
		if res.fallbackErr != nil {
			var (
				p    *Page
				ierr error
			)
			if r != nil {
				ierr = safeRecoverError(fmt.Sprintf("importing fallback page %d", srcPage+1), func() error {
					var err error
					p, err = doc.ImportPage(r, srcPage)
					return err
				})
			}
			if r != nil && ierr == nil && p != nil {
				applyPreservedPageBoxes(p, res.info.boxes, res.info.rotate)
				outPages[outIdx] = p
				rep.PreservedDigital = true
				rep.FallbackPreserved = true
			} else {
				fw, fh := res.pageW, res.pageH
				if fw <= 0 || fh <= 0 {
					fw, fh = Letter.W, Letter.H
				}
				p = doc.AddPageSize(PageSize{W: fw, H: fh})
				outPages[outIdx] = p
				rep.FallbackPreserved = true
				if ierr != nil {
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("fallback ImportPage also failed: %v", ierr))
				}
			}
			report.Pages[outIdx] = rep
			continue
		}

		if r != nil && ((res.info.kind == PageDigital && !opts.NoPreserveDigital) || res.preserveVector) {
			p, err := doc.ImportPage(r, srcPage)
			if err != nil {
				if opts.BestEffort {
					fw, fh := res.pageW, res.pageH
					if fw <= 0 || fh <= 0 {
						fw, fh = Letter.W, Letter.H
					}
					p = doc.AddPageSize(PageSize{W: fw, H: fh})
					rep.FallbackPreserved = true
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("preserving digital page %d failed: %v", srcPage+1, err))
					outPages[outIdx] = p
					report.Pages[outIdx] = rep
					continue
				}
				return nil, fmt.Errorf("gopdf: preserving digital page %d: %w", srcPage+1, err)
			}
			applyPreservedPageBoxes(p, res.info.boxes, res.info.rotate)
			if len(res.digitalOverlayWords) > 0 {
				emitDigitalEmbeddedImageOverlay(doc, p, res.digitalOverlayWords, fm)
			}
			outPages[outIdx] = p
			rep.PreservedDigital = true
			report.TotalWords += rep.WordsConverted
			report.Pages[outIdx] = rep
			continue
		}

		if res.info.kind == PageBlank {
			bw, bh := res.pageW, res.pageH
			if mb := res.info.boxes.MediaBox.Normalized(); mb.Width() > 0 && mb.Height() > 0 {
				bw, bh = mb.Width(), mb.Height()
				if rot := ((res.info.rotate % 360) + 360) % 360; rot == 90 || rot == 270 {
					bw, bh = bh, bw
				}
			}
			p := doc.AddPageSize(PageSize{W: bw, H: bh})
			outPages[outIdx] = p
			applyPreservedPageBoxes(p, res.info.boxes, res.info.rotate)
			report.Pages[outIdx] = rep
			continue
		}

		var p *Page
		hybridActive := false
		if r != nil && res.useHybridPreserve {
			var (
				hp   *Page
				ok   bool
				herr error
			)
			if res.backdropRef != nil {
				hp, ok, herr = emitHybridPreservedPageWithImage(doc, r, srcPage, res.info, res.backdropRef)
			}
			if herr != nil && !opts.BestEffort {
				return nil, fmt.Errorf("gopdf: preserving hybrid page %d: %w", srcPage+1, herr)
			}
			if herr == nil && ok && hp != nil {
				p = hp
				hybridActive = true
				rep.HybridPreserved = true
			} else {
				// Backdrop was acquired without digital vectors/text; never emit a
				// digital-stripped raster. Fall back cleanly to ImportPage so all
				// original content stays intact.
				ip, ierr := doc.ImportPage(r, srcPage)
				if ierr != nil {
					if !opts.BestEffort {
						return nil, fmt.Errorf("gopdf: hybrid fallback ImportPage on page %d: %w", srcPage+1, ierr)
					}
					fw, fh := res.pageW, res.pageH
					if fw <= 0 || fh <= 0 {
						fw, fh = Letter.W, Letter.H
					}
					ip = doc.AddPageSize(PageSize{W: fw, H: fh})
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("hybrid fallback ImportPage failed: %v", ierr))
				} else {
					applyPreservedPageBoxes(ip, res.info.boxes, res.info.rotate)
					rep.PreservedDigital = true
				}
				if herr != nil {
					rep.Warnings = append(rep.Warnings, fmt.Sprintf("hybrid preservation failed: %v", herr))
				}
				rep.FallbackPreserved = true
				outPages[outIdx] = ip
				report.Pages[outIdx] = rep
				continue
			}
		}

		if !hybridActive {
			p = doc.AddPageSize(PageSize{W: res.pageW, H: res.pageH})
			// 1. Emit background template layer (wrapped as /Artifact when tagging;
			// ConvertRebuild figures get individual /Figure StructElems with /Alt & /BBox).
			if opts.Mode == ConvertRebuild && !opts.NoTagPDF {
				if err := emitPageBackdropTagged(doc, p, res, opts); err != nil {
					if opts.BestEffort {
						rep.Warnings = append(rep.Warnings, fmt.Sprintf("backdrop write failed: %v", err))
					} else {
						return nil, fmt.Errorf("gopdf: writing page %d backdrop: %w", srcPage+1, err)
					}
				}
			} else {
				if !opts.NoTagPDF {
					p.op("/Artifact BMC")
				}
				if err := emitPageBackdrop(doc, p, res, opts); err != nil {
					if opts.BestEffort {
						rep.Warnings = append(rep.Warnings, fmt.Sprintf("backdrop write failed: %v", err))
					} else {
						return nil, fmt.Errorf("gopdf: writing page %d backdrop: %w", srcPage+1, err)
					}
				}
				if !opts.NoTagPDF {
					p.op("EMC")
				}
			}
		}
		outPages[outIdx] = p

		// Preserve existing markup/URI annotations from the source scanned page
		// (sticky notes, highlights, underlines, stamps, ink, free text) with
		// rotation coordinate remapping when auto-rotation straightened the scan.
		if r != nil && !opts.NoPreserveAnnotations && !hybridActive && rep.SpreadHalf == 0 {
			beforeAnnots := len(p.rawAnnots)
			if aerr := copyPageMarkupAnnots(doc, r, srcPage, p, rep.RotationCorrected, res.info.pageW, res.info.pageH); aerr == nil {
				rep.AnnotationsPreserved = len(p.rawAnnots) - beforeAnnots
			}
		}

		// Finalize running header/footer block roles first so footnote/caption/KV
		// detection and Tagged PDF structure tree see final semantic roles.
		pageHF := hfMap[outIdx]
		blockIdx := 0
		paraToBlock := make([]int, len(res.layout.paragraphs))
		for pi, para := range res.layout.paragraphs {
			if len(para.lines) == 0 {
				paraToBlock[pi] = -1
				continue
			}
			paraToBlock[pi] = blockIdx
			hfRole := ""
			if pageHF != nil {
				hfRole = pageHF[pi]
			}
			if hfRole != "" {
				if blockIdx < len(rep.Blocks) {
					rep.Blocks[blockIdx].Role = hfRole
					if blockHFMap[outIdx] == nil {
						blockHFMap[outIdx] = make(map[int]string)
					}
					blockHFMap[outIdx][blockIdx] = hfRole
				}
				rep.RunningHeadersFooters++
			}
			blockIdx++
		}

		// Detect structural footnotes (/Note) and table/figure captions (/Caption)
		// and reflect their roles into both rep.Blocks and res.layout.paragraphs.
		if !opts.NoDetectFootnotes && len(rep.Blocks) > 0 {
			fns, caps := detectFootnotesAndCaptions(rep.Blocks, rep.TablesDetail, res.pageH)
			rep.Footnotes = fns
			rep.Captions = caps
			if len(rep.FiguresDetail) > 0 && len(rep.Captions) > 0 {
				linkCaptionsToFigures(rep.FiguresDetail, rep.Captions)
				// Sync matched figure captions into any /Figure StructElems emitted on p.
				fi := 0
				for si := range doc.structElems {
					if doc.structElems[si].page == p && doc.structElems[si].role == "Figure" {
						if fi < len(rep.FiguresDetail) && strings.TrimSpace(rep.FiguresDetail[fi].AltText) != "" {
							doc.structElems[si].altText = rep.FiguresDetail[fi].AltText
						}
						fi++
					}
				}
			}
			blockRoleOverride := make(map[int]string, len(fns)+len(caps))
			for _, fn := range fns {
				if fn.BlockIndex >= 0 && fn.BlockIndex < len(rep.Blocks) {
					rep.Blocks[fn.BlockIndex].Role = "Note"
					blockRoleOverride[fn.BlockIndex] = "Note"
				}
			}
			for _, cp := range caps {
				if cp.BlockIndex >= 0 && cp.BlockIndex < len(rep.Blocks) {
					rep.Blocks[cp.BlockIndex].Role = "Caption"
					blockRoleOverride[cp.BlockIndex] = "Caption"
				}
			}
			for pi := range res.layout.paragraphs {
				if bi := paraToBlock[pi]; bi >= 0 {
					if rOver, ok := blockRoleOverride[bi]; ok {
						res.layout.paragraphs[pi].role = rOver
					}
				}
			}
		} else if len(rep.FiguresDetail) > 0 {
			linkCaptionsToFigures(rep.FiguresDetail, nil)
		}

		// Mark detected display math formula blocks as /Formula in Tagged PDF.
		formulaAltByPara := make(map[int]string)
		if len(rep.Formulas) > 0 {
			for _, fmItem := range rep.Formulas {
				if !fmItem.Display {
					continue
				}
				bestPi := -1
				bestOverlap := 0.0
				for pi, para := range res.layout.paragraphs {
					bi := paraToBlock[pi]
					if bi < 0 || bi >= len(rep.Blocks) || para.inTable {
						continue
					}
					blk := rep.Blocks[bi]
					ox0 := math.Max(blk.X, fmItem.X)
					oy0 := math.Max(blk.Y, fmItem.Y)
					ox1 := math.Min(blk.X+blk.W, fmItem.X+fmItem.W)
					oy1 := math.Min(blk.Y+blk.H, fmItem.Y+fmItem.H)
					if ox1 > ox0 && oy1 > oy0 {
						ov := (ox1 - ox0) * (oy1 - oy0)
						if ov > bestOverlap {
							bestOverlap = ov
							bestPi = pi
						}
					}
				}
				if bestPi >= 0 {
					res.layout.paragraphs[bestPi].role = "Formula"
					alt := fmItem.LaTeX
					if alt == "" {
						alt = fmItem.Text
					}
					formulaAltByPara[bestPi] = alt
					if bi := paraToBlock[bestPi]; bi >= 0 && bi < len(rep.Blocks) {
						rep.Blocks[bi].Role = "Formula"
					}
				}
			}
		}

		// Track first H1/H2 heading as document title candidate for PDF/UA.
		if firstTitleCandidate == "" {
			for _, blk := range rep.Blocks {
				if (blk.Role == "H1" || blk.Role == "H2") && strings.TrimSpace(blk.Text) != "" {
					firstTitleCandidate = strings.TrimSpace(blk.Text)
					break
				}
			}
		}

		// 2. Build nested Tagged PDF structure tree (/Table -> /TR -> /TH|/TD
		// with /ColSpan & /RowSpan & /BBox attributes, /L -> /LI, /Note,
		// /Caption, /Formula with /Alt, running headers/footers as /Artifact)
		// and emit live, style-matched, BiDi-shaped, flow-compatible vector text.
		var paraMCID []int
		if !opts.NoTagPDF && len(res.layout.paragraphs) > 0 {
			var elems []docStructElem
			elems, paraMCID, p.nextMCID = buildPageStructElems(res.layout.paragraphs, p, p.nextMCID, pageHF)
			applyTableSpansToStructElems(elems, rep.TablesDetail)
			applyTableHeaderScopes(elems)
			applyLayoutBBoxAndAltToStructElems(elems, res.layout.paragraphs, paraMCID, rep.TablesDetail, formulaAltByPara, res.pageH, opts.Language)
			doc.structElems = append(doc.structElems, elems...)
		}

		invisible := opts.Mode == ConvertSearchable
		for pi, para := range res.layout.paragraphs {
			if len(para.lines) == 0 {
				continue
			}
			mcid := -1
			if pi < len(paraMCID) {
				mcid = paraMCID[pi]
			}
			// Detected links get marked content of their own inside the
			// paragraph, so their /Link structure elements can hold the
			// link text next to the annotation (ISO 32000-1 §14.8.4.4.2).
			var paraLinks [][]lineLinkRange
			if !opts.NoDetectLinks {
				paraLinks = make([][]lineLinkRange, len(para.lines))
				for li, line := range para.lines {
					for _, lk := range detectLinksInConvertedLine(line, fm.fontFor, para.fontSizePt) {
						p.LinkURL(lk.X, lk.Y, lk.W, lk.H, lk.URL)
						p.links[len(p.links)-1].contents = detectedLinkContents(lk)
						rep.LinksDetected++
						paraLinks[li] = append(paraLinks[li], lineLinkRange{
							start: lk.start, end: lk.end, text: lk.text,
							fromSpans: lk.fromSpans, link: len(p.links) - 1,
						})
					}
				}
			}
			emitConvertedParagraphLinked(doc, p, fm, para, invisible, !opts.NoTagPDF, !opts.NoTextDecorations, !opts.NoBiDiShaping, mcid, paraLinks)
		}

		// 3. Emit recognized sideways (90°/270°) vertical margin labels and
		// any arbitrary-angle diagonal text (rotated stamps, chart labels).
		if len(res.diagonalTexts) > 0 {
			emitDiagonalTexts(doc, p, res.diagonalTexts, fm, opts.Mode, !opts.NoTagPDF, res.figures)
		}
		for _, mt := range res.marginTexts {
			emitVerticalMarginText(doc, p, fm, mt, invisible, !opts.NoTagPDF)
			rep.Blocks = append(rep.Blocks, ConvertedBlock{
				Role:     "Margin",
				Text:     mt.Text,
				X:        mt.X,
				Y:        mt.Y,
				W:        mt.W,
				H:        mt.H,
				FontSize: mt.FontSizePt,
				Lines:    1,
			})
		}

		// 4. Optional low-confidence QA review highlight annotations.
		if opts.HighlightLowConfidence && len(rep.LowConfidenceWords) > 0 {
			if part, _, _, _ := pdfaExtendedPartConfRev(opts.PDFA); part == "1" {
				// The review highlights are translucent (/CA + /BM Multiply),
				// and PDF/A-1 (ISO 19005-1 §6.4) forbids all transparency.
				rep.Warnings = append(rep.Warnings, "low-confidence review highlights omitted: PDF/A-1 forbids transparency")
			} else {
				emitLowConfidenceHighlights(p, rep.LowConfidenceWords)
			}
		}

		// 4b. Clickable internal footnote links (body reference -> bottom /Note).
		if !opts.NoFootnoteLinks && len(rep.Footnotes) > 0 {
			nFnLinks := emitFootnoteInternalLinks(p, rep.Blocks, rep.Footnotes)
			rep.InternalLinks += nFnLinks
			report.TotalInternalLinks += nFnLinks
		}

		// 5. Extract structured key-value pairs after running header/footer roles are finalized.
		if !opts.NoExtractKeyValues {
			rep.KeyValues = extractKeyValuePairs(rep.Blocks, rep.TablesDetail)
		}

		// 6. Emit detected interactive form fields (when opted in) with
		// column-aware tab order, PDF/UA-accessible /TU tooltips (enriched with
		// date/currency/numeric format hints), multiline textareas, dropdown
		// choices, radio button groups, signature fields, and embedded TTF
		// fonts when PDF/A or PDF/UA compliance is enabled.
		formFont := Helvetica
		if opts.PDFA != "" || opts.PDFUA || opts.PDFUA2 {
			if emb := fm.fontFor(fontStyleKey{}); emb != nil && emb.ttf != nil {
				formFont = emb
			}
		}
		orderedFields := orderFormFieldsForTabNavigation(res.layout.formFields, res.pageW)
		if len(orderedFields) > 0 {
			emittedDetail := emitOrderedPageFormFields(doc, p, orderedFields, outIdx, formFont)
			rep.FormFieldsDetail = emittedDetail
			rep.FormFields = len(emittedDetail)
		}

		report.TotalWords += rep.WordsConverted
		report.TotalTables += rep.Tables
		report.TotalForms += rep.FormFields
		report.TotalLinks += rep.LinksDetected
		report.TotalVerticalMargins += rep.VerticalMargins
		report.TotalKeyValues += len(rep.KeyValues)
		report.TotalLowConfidence += len(rep.LowConfidenceWords)
		report.TotalBarcodes += len(rep.Barcodes)
		report.TotalFormulas += len(rep.Formulas)
		report.TotalFootnotes += len(rep.Footnotes)
		report.TotalCaptions += len(rep.Captions)
		report.Pages[outIdx] = rep
	}

	// PDF/UA-1 and PDF/UA-2 strictly require a non-empty document title (dc:title / Info /Title).
	if (opts.PDFUA || opts.PDFUA2) && strings.TrimSpace(doc.info.Title) == "" {
		info := doc.info
		if firstTitleCandidate != "" {
			info.Title = firstTitleCandidate
		} else {
			info.Title = "Converted Document"
		}
		doc.SetInfo(info)
	}

	// Preserve source bookmarks / outlines (remapped cleanly for PageRange & SplitSpreads),
	// or auto-generate H1/H2 outlines when requested and source has none.
	if r != nil {
		copyOutlinesFromReader(r, doc, outPages, outSrcPages)
	}
	if opts.GenerateOutlines && len(doc.outlines) == 0 {
		generateAutoOutlines(doc, outPages, report.Pages)
	}
	var outLabelStrings []string
	if r != nil {
		if labels := remapPageLabels(r, outSrcPages, outSpreadHalves); len(labels) > 0 {
			doc.SetPageLabels(labels)
			outLabelStrings = make([]string, nOut)
			for i := 0; i < nOut; i++ {
				if outSrcPages[i] >= 0 && outSrcPages[i] < r.NumPages() {
					outLabelStrings[i] = r.PageLabel(outSrcPages[i])
				}
			}
		}
		for _, att := range r.Attachments() {
			if data, err := att.Data(); err == nil {
				_ = doc.Attach(att.Name, data)
			}
		}
	}

	// Clickable scanned Table of Contents -> internal PDF /GoTo links.
	if !opts.NoToCLinks && len(outPages) >= 2 {
		if tocMap := detectToCEntries(report.Pages, outLabelStrings); len(tocMap) > 0 {
			for pIdx, entries := range tocMap {
				if pIdx < 0 || pIdx >= len(outPages) || outPages[pIdx] == nil {
					continue
				}
				for _, e := range entries {
					if e.TargetPage >= 0 && e.TargetPage < len(outPages) && outPages[e.TargetPage] != nil {
						src := outPages[pIdx]
						src.LinkPage(e.X, e.Y, e.W, e.H, outPages[e.TargetPage], 0)
						if title := strings.TrimSpace(e.Title); title != "" {
							src.links[len(src.links)-1].contents = title
						}
						report.Pages[pIdx].InternalLinks++
						report.TotalInternalLinks++
					}
				}
				report.Pages[pIdx].ToCEntries = entries
			}
		}
	}

	// Cross-page paragraph & multi-page table continuity analysis.
	report.CrossPageLinks, report.MergedTables = analyzeCrossPageContinuity(report.Pages, blockHFMap)

	// Self-describing PDF/A-3 Associated File attachment: embed report.json
	// directly inside the output PDF when requested.
	if opts.EmbedStructuredData {
		report.StructuredDataEmbedded = true
		if rawJSON, jerr := json.MarshalIndent(report, "", "  "); jerr == nil {
			if aerr := doc.AttachAssociatedFile("report.json", "Structured conversion report", "application/json", "Data", rawJSON); aerr != nil {
				report.StructuredDataEmbedded = false
				report.Warnings = append(report.Warnings, "embedding structured data failed: "+aerr.Error())
			}
		}
	}

	return report, nil
}

// ConvertScannedBytes converts a PDF byte slice into an editable PDF byte
// slice, optionally verifying read-back integrity and Flow editability.
func ConvertScannedBytes(pdfBytes []byte, opts ScanConvertOptions) ([]byte, *ScanConvertReport, error) {
	return ConvertScannedBytesContext(context.Background(), pdfBytes, opts)
}

// ConvertScannedBytesContext behaves like ConvertScannedBytes while honoring
// cancellation and deadlines on ctx and automatically closing any temporary
// media spool file after serialization.
func ConvertScannedBytesContext(ctx context.Context, pdfBytes []byte, opts ScanConvertOptions) ([]byte, *ScanConvertReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	var (
		r   *Reader
		err error
	)
	if opts.Password != "" {
		r, err = NewReaderPassword(pdfBytes, opts.Password)
	} else {
		r, err = NewReader(pdfBytes)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("gopdf: opening source PDF: %w", err)
	}
	doc, report, chk, err := convertScannedPDFContextWithCheckpointer(ctx, r, opts)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = doc.Close() }()

	out, rep, err := finalizeConvertedPDFBytes(ctx, doc, report, opts)
	if err != nil {
		return out, rep, err
	}
	if chk != nil {
		chk.cleanup()
	}
	return out, rep, nil
}

// ConvertScannedFile converts a scanned PDF on disk to a PC-editable PDF on
// disk using 100% local processing.
func ConvertScannedFile(inPath, outPath string, opts ScanConvertOptions) (*ScanConvertReport, error) {
	return ConvertScannedFileContext(context.Background(), inPath, outPath, opts)
}

// ConvertScannedFileContext converts a scanned PDF on disk to a PC-editable
// PDF on disk while honoring ctx cancellation and streaming directly to
// outPath when StreamMedia is enabled.
func ConvertScannedFileContext(ctx context.Context, inPath, outPath string, opts ScanConvertOptions) (*ScanConvertReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(inPath)
	if err != nil {
		return nil, fmt.Errorf("gopdf: reading %s: %w", inPath, err)
	}
	var r *Reader
	if opts.Password != "" {
		r, err = NewReaderPassword(raw, opts.Password)
	} else {
		r, err = NewReader(raw)
	}
	if err != nil {
		return nil, fmt.Errorf("gopdf: opening %s: %w", inPath, err)
	}
	doc, report, chk, err := convertScannedPDFContextWithCheckpointer(ctx, r, opts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = doc.Close() }()

	rep, err := finalizeConvertedPDFToFile(ctx, doc, outPath, report, opts)
	if err != nil {
		return rep, err
	}
	if chk != nil {
		chk.cleanup()
	}
	return rep, nil
}

func hasPostSerializePasses(opts ScanConvertOptions) bool {
	return opts.RedactPII != nil || opts.PseudonymizePII != nil ||
		opts.Linearize || opts.OutputEncryption != nil || opts.Sign != nil
}

// finalizeConvertedPDFBytes serializes doc and applies any configured
// post-serialization passes (verified PII redaction + scrubbed report.json
// re-attachment, reversible pseudonymization, Annex F linearization,
// conformance verification, AES output encryption, and PKCS#7/PAdES signing).
func finalizeConvertedPDFBytes(ctx context.Context, doc *Document, report *ScanConvertReport, opts ScanConvertOptions) ([]byte, *ScanConvertReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, report, err
	}
	var (
		out []byte
		err error
	)
	// In ConvertSearchable mode, raw scan pixels sit beneath invisible 3 Tr text;
	// collect exact matched PII word boxes BEFORE scrubbing report so raster
	// pixels inside the embedded scan image XObjects are forensically erased too.
	var searchableRedactAreas []piiPageArea
	if opts.Mode == ConvertSearchable && opts.RedactPII != nil {
		searchableRedactAreas = collectPIIRedactAreasFromReport(report, *opts.RedactPII)
	}

	if opts.StreamMedia && opts.RedactPII != nil {
		redPath, nMarks, cleanup, rerr := applyPIIRedactionStreamedWithAreas(ctx, doc, *opts.RedactPII, searchableRedactAreas, opts.SpoolTempDir)
		if rerr != nil {
			return nil, report, fmt.Errorf("gopdf: redacting PII: %w", rerr)
		}
		defer cleanup()
		out, err = os.ReadFile(redPath)
		if err != nil {
			return nil, report, fmt.Errorf("gopdf: reading redacted spool file: %w", err)
		}
		report.PIIRedactions = nMarks
		scrubbed, _, serr := scrubScanConvertReportPIIContext(ctx, report, *opts.RedactPII)
		if serr != nil {
			return nil, report, serr
		}
		if scrubbed != nil {
			*report = *scrubbed
		}
		if opts.EmbedStructuredData {
			report.StructuredDataEmbedded = true
			if reattached, aerr := reattachScrubbedReportJSON(out, report); aerr == nil {
				out = reattached
			} else {
				report.StructuredDataEmbedded = false
				report.Warnings = append(report.Warnings, "re-attaching scrubbed report.json failed: "+aerr.Error())
			}
		}
	} else {
		var buf bytes.Buffer
		if _, err := doc.WriteToContext(ctx, &buf); err != nil {
			if ctx.Err() != nil {
				return nil, report, ctx.Err()
			}
			return nil, nil, fmt.Errorf("gopdf: serializing editable PDF: %w", err)
		}
		out = buf.Bytes()
		if opts.RedactPII != nil {
			redacted, nMarks, rerr := applyPIIRedactionToPDFBytesContext(ctx, out, *opts.RedactPII, searchableRedactAreas)
			if rerr != nil {
				return nil, report, fmt.Errorf("gopdf: redacting PII: %w", rerr)
			}
			out = redacted
			report.PIIRedactions = nMarks
			scrubbed, _, serr := scrubScanConvertReportPIIContext(ctx, report, *opts.RedactPII)
			if serr != nil {
				return nil, report, serr
			}
			if scrubbed != nil {
				*report = *scrubbed
			}
			if opts.EmbedStructuredData {
				report.StructuredDataEmbedded = true
				if reattached, aerr := reattachScrubbedReportJSON(out, report); aerr == nil {
					out = reattached
				} else {
					report.StructuredDataEmbedded = false
					report.Warnings = append(report.Warnings, "re-attaching scrubbed report.json failed: "+aerr.Error())
				}
			}
		}
	}

	// Each pass below can take long on a large document; a cancelled
	// conversion stops between them rather than finishing and reporting
	// success.
	if err := ctx.Err(); err != nil {
		return nil, report, err
	}
	if opts.PseudonymizePII != nil {
		pseudoBytes, tokMap, nPseudo, perr := applyPIIPseudonymizationToPDFBytesContext(ctx, out, *opts.PseudonymizePII)
		if perr != nil {
			return nil, report, fmt.Errorf("gopdf: pseudonymizing PII: %w", perr)
		}
		out = pseudoBytes
		report.PseudonymCount = nPseudo
		if len(tokMap) > 0 {
			if opts.Mode == ConvertSearchable {
				if pAreas := collectPIIPseudonymAreasFromReport(report, tokMap); len(pAreas) > 0 {
					scrubbedImgPDF, serr := scrubSearchablePDFImageAreas(out, pAreas, White)
					if serr != nil {
						return nil, report, fmt.Errorf("gopdf: scrubbing searchable scan pixels after pseudonymization: %w", serr)
					}
					out = scrubbedImgPDF
				}
			}
			report.PseudonymMap = tokMap
			replacePseudonymsInReport(report, tokMap)
			if opts.EmbedStructuredData {
				report.StructuredDataEmbedded = true
				reattached, aerr := reattachScrubbedReportJSON(out, report)
				if aerr != nil {
					report.StructuredDataEmbedded = false
					return nil, report, fmt.Errorf("gopdf: re-attaching pseudonymized report.json: %w", aerr)
				}
				out = reattached
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, report, err
	}
	if opts.Linearize {
		if opts.OutputEncryption != nil {
			report.Warnings = append(report.Warnings, "linearization skipped because output encryption is enabled")
		} else {
			linBytes, lerr := linearizePDFContext(ctx, out)
			if lerr != nil {
				if !opts.BestEffort {
					return nil, report, fmt.Errorf("gopdf: linearizing PDF: %w", lerr)
				}
				report.Warnings = append(report.Warnings, "linearization failed: "+lerr.Error())
			} else {
				out = linBytes
				report.Linearized = true
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return nil, report, err
	}
	if !opts.NoVerify {
		if err := verifyConvertedPDF(ctx, out, report, opts.PDFA, opts.PDFUA, opts.BestEffort); err != nil {
			return out, report, err
		}
	}

	if opts.OutputEncryption != nil {
		if opts.PDFA != "" {
			// ISO 19005 forbids encryption in every PDF/A part, so the read-back
			// verification above no longer describes the file being returned.
			if !opts.BestEffort {
				return nil, report, fmt.Errorf("gopdf: PDF/A-%s output cannot be encrypted (ISO 19005 forbids encryption)", opts.PDFA)
			}
			report.PDFAVerified = false
			report.Warnings = append(report.Warnings, "output encryption voids PDF/A conformance (ISO 19005 forbids encryption)")
		}
		encBytes, eerr := applyOutputEncryptionToPDFBytes(out, *opts.OutputEncryption)
		if eerr != nil {
			return nil, report, fmt.Errorf("gopdf: encrypting output PDF: %w", eerr)
		}
		out = encBytes
		report.Encrypted = true
		if !opts.NoVerify {
			pw := opts.OutputEncryption.UserPassword
			if pw == "" {
				pw = opts.OutputEncryption.OwnerPassword
			}
			if _, oerr := NewReaderPassword(out, pw); oerr != nil {
				return out, report, fmt.Errorf("gopdf: encrypted output read-back verification failed: %w", oerr)
			}
		}
	}

	if opts.Sign != nil {
		signPw := ""
		if opts.OutputEncryption != nil {
			signPw = opts.OutputEncryption.UserPassword
			if signPw == "" {
				signPw = opts.OutputEncryption.OwnerPassword
			}
		}
		signedBytes, serr := applyDigitalSignatureToPDFBytesWithPassword(out, *opts.Sign, signPw)
		if serr != nil {
			return nil, report, fmt.Errorf("gopdf: signing output PDF: %w", serr)
		}
		out = signedBytes
		report.Signed = true
	}

	if err := ctx.Err(); err != nil {
		return nil, report, err
	}
	return out, report, nil
}

// finalizeConvertedPDFToFile streams doc directly to outPath via an atomic
// temp-file write + verification + rename when possible (StreamMedia without
// post-serialization passes), or runs the full post-serialization pipeline and
// commits outPath atomically so unverified/corrupt files never land at outPath.
func finalizeConvertedPDFToFile(ctx context.Context, doc *Document, outPath string, report *ScanConvertReport, opts ScanConvertOptions) (*ScanConvertReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.StreamMedia && !hasPostSerializePasses(opts) {
		dir := filepath.Dir(outPath)
		tmpFile, err := os.CreateTemp(dir, ".gopdf-out-*.tmp")
		if err != nil {
			return nil, fmt.Errorf("gopdf: creating temp output in %s: %w", dir, err)
		}
		tmpPath := tmpFile.Name()
		committed := false
		defer func() {
			if !committed {
				_ = os.Remove(tmpPath)
			}
		}()
		if _, err := doc.WriteTo(tmpFile); err != nil {
			_ = tmpFile.Close()
			return nil, fmt.Errorf("gopdf: writing %s: %w", outPath, err)
		}
		if err := tmpFile.Sync(); err != nil {
			_ = tmpFile.Close()
			return nil, fmt.Errorf("gopdf: syncing %s: %w", outPath, err)
		}
		if err := tmpFile.Close(); err != nil {
			return nil, fmt.Errorf("gopdf: closing %s: %w", outPath, err)
		}
		_ = os.Chmod(tmpPath, 0o644)
		if !opts.NoVerify {
			r2, err := Open(tmpPath)
			if err != nil {
				return report, fmt.Errorf("gopdf: verification read-back failed: %w", err)
			}
			if err := verifyConvertedReader(r2.withContext(ctx), report, opts.PDFA, opts.PDFUA, opts.BestEffort); err != nil {
				return report, err
			}
		}
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if err := os.Rename(tmpPath, outPath); err != nil {
			return nil, fmt.Errorf("gopdf: committing %s: %w", outPath, err)
		}
		committed = true
		return report, nil
	}

	out, rep, err := finalizeConvertedPDFBytes(ctx, doc, report, opts)
	if err != nil {
		return rep, err
	}
	dir := filepath.Dir(outPath)
	tmpFile, err := os.CreateTemp(dir, ".gopdf-out-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("gopdf: creating temp output in %s: %w", dir, err)
	}
	tmpPath := tmpFile.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmpFile.Write(out); err != nil {
		_ = tmpFile.Close()
		return nil, fmt.Errorf("gopdf: writing %s: %w", outPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return nil, fmt.Errorf("gopdf: syncing %s: %w", outPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("gopdf: closing %s: %w", outPath, err)
	}
	_ = os.Chmod(tmpPath, 0o644)
	if err := os.Rename(tmpPath, outPath); err != nil {
		return nil, fmt.Errorf("gopdf: committing %s: %w", outPath, err)
	}
	committed = true
	return rep, nil
}

func replacePseudonymsInReport(rep *ScanConvertReport, tokMap map[string]string) {
	if rep == nil || len(tokMap) == 0 {
		return
	}
	// find matches orig as written, across a line break ("555-321- 7788")
	// and, in a word window, across an OCR split ("alice" "@corp.example").
	type pair struct {
		orig, tok string
		find      func(string) [][2]int
	}
	pairs := make([]pair, 0, len(tokMap))
	maxWords := maxPIIWordSpan
	for tok, orig := range tokMap {
		if orig != "" && tok != "" {
			o := orig
			exact := func(s string) [][2]int {
				var spans [][2]int
				for pos := 0; pos < len(s); {
					idx := strings.Index(s[pos:], o)
					if idx < 0 {
						break
					}
					spans = append(spans, [2]int{pos + idx, pos + idx + len(o)})
					pos += idx + len(o)
				}
				return spans
			}
			find := func(s string) [][2]int { return findSpansAcrossBreaks(s, exact) }
			pairs = append(pairs, pair{orig: orig, tok: tok, find: find})
			if nw := len(strings.Fields(orig)); nw > maxWords {
				maxWords = nw
			}
		}
	}
	for i := 0; i < len(pairs); i++ {
		for j := i + 1; j < len(pairs); j++ {
			if len(pairs[j].orig) > len(pairs[i].orig) {
				pairs[i], pairs[j] = pairs[j], pairs[i]
			}
		}
	}
	repStr := func(s string) string {
		for _, pr := range pairs {
			spans := pr.find(s)
			if len(spans) == 0 {
				continue
			}
			var b strings.Builder
			pos := 0
			for _, sp := range spans {
				b.WriteString(s[pos:sp[0]])
				b.WriteString(pr.tok)
				pos = sp[1]
			}
			b.WriteString(s[pos:])
			s = b.String()
		}
		return s
	}

	for pi := range rep.Pages {
		pg := &rep.Pages[pi]
		for i := range pg.Blocks {
			pg.Blocks[i].Text = repStr(pg.Blocks[i].Text)
		}
		// Replace multi-word PII spanning adjacent (or line-wrapped / hyphenated)
		// pg.Words FIRST (longest window downward) so grouped IBANs, credit cards,
		// and phones split across words are fully replaced before single-word pass.
		usedWord := make([]bool, len(pg.Words))
		for start := 0; start < len(pg.Words); start++ {
			if usedWord[start] {
				continue
			}
			maxEnd := start + 1
			limit := start + maxWords
			if limit > len(pg.Words) {
				limit = len(pg.Words)
			}
			for maxEnd < limit {
				if usedWord[maxEnd] || !wordsCanJoinForPII(pg.Words[maxEnd-1], pg.Words[maxEnd]) {
					break
				}
				maxEnd++
			}
			matched := false
			for end := maxEnd; end >= start+2; end-- {
				var (
					pr     pair
					joined string
					sp     [2]int
					ok     bool
				)
				for _, p := range pairs {
					if j, s2, hit := matchPIIWordWindow(pg.Words, start, end, p.find); hit {
						pr, joined, sp, ok = p, j, s2, true
						break
					}
				}
				if ok {
					prefix := joined[:sp[0]]
					suffix := joined[sp[1]:]
					for k := start; k < end; k++ {
						usedWord[k] = true
						pg.Words[k].Text = pr.tok
					}
					if prefix != "" {
						pg.Words[start].Text = repStr(prefix) + pr.tok
					}
					if suffix != "" {
						pg.Words[end-1].Text = pr.tok + repStr(suffix)
					}
					start = end - 1
					matched = true
					break
				}
			}
			if !matched {
				pg.Words[start].Text = repStr(pg.Words[start].Text)
			}
		}
		for i := range pg.TablesDetail {
			for r := range pg.TablesDetail[i].Rows {
				for c := range pg.TablesDetail[i].Rows[r] {
					pg.TablesDetail[i].Rows[r][c] = repStr(pg.TablesDetail[i].Rows[r][c])
				}
			}
			for s := range pg.TablesDetail[i].Spans {
				pg.TablesDetail[i].Spans[s].Text = repStr(pg.TablesDetail[i].Spans[s].Text)
			}
		}
		for i := range pg.KeyValues {
			pg.KeyValues[i].Key = repStr(pg.KeyValues[i].Key)
			pg.KeyValues[i].Value = repStr(pg.KeyValues[i].Value)
		}
		for i := range pg.Footnotes {
			pg.Footnotes[i].Text = repStr(pg.Footnotes[i].Text)
		}
		for i := range pg.Captions {
			pg.Captions[i].Label = repStr(pg.Captions[i].Label)
			pg.Captions[i].Text = repStr(pg.Captions[i].Text)
		}
		for i := range pg.Barcodes {
			pg.Barcodes[i].Value = repStr(pg.Barcodes[i].Value)
		}
		for i := range pg.Formulas {
			pg.Formulas[i].Text = repStr(pg.Formulas[i].Text)
			pg.Formulas[i].LaTeX = repStr(pg.Formulas[i].LaTeX)
		}
		for i := range pg.ToCEntries {
			pg.ToCEntries[i].Title = repStr(pg.ToCEntries[i].Title)
		}
		for i := range pg.LowConfidenceWords {
			pg.LowConfidenceWords[i].Text = repStr(pg.LowConfidenceWords[i].Text)
		}
		for i := range pg.FiguresDetail {
			pg.FiguresDetail[i].Caption = repStr(pg.FiguresDetail[i].Caption)
			pg.FiguresDetail[i].AltText = repStr(pg.FiguresDetail[i].AltText)
		}
		for i := range pg.DiagonalTexts {
			pg.DiagonalTexts[i].Text = repStr(pg.DiagonalTexts[i].Text)
		}
	}
	for mi := range rep.MergedTables {
		mt := &rep.MergedTables[mi]
		for r := range mt.Rows {
			for c := range mt.Rows[r] {
				mt.Rows[r][c] = repStr(mt.Rows[r][c])
			}
		}
	}
}

// verifyConvertedPDF reads back the generated PDF bytes with gopdf.NewReader
// to guarantee 0 parse errors, exact page count, extractable text, live
// editable Flow counts, and optional PDF/A & PDF/UA conformance checks.
func verifyConvertedPDF(ctx context.Context, pdfBytes []byte, report *ScanConvertReport, pdfa PDFAConformance, pdfua bool, bestEffort bool) error {
	r2, err := NewReader(pdfBytes)
	if err != nil {
		return fmt.Errorf("gopdf: verification read-back failed: %w", err)
	}
	return verifyConvertedReader(r2.withContext(ctx), report, pdfa, pdfua, bestEffort)
}

func verifyConvertedReader(r2 *Reader, report *ScanConvertReport, pdfa PDFAConformance, pdfua bool, bestEffort bool) error {
	if err := r2.ctxErr(); err != nil {
		return err
	}
	if r2.NumPages() != report.TotalPages {
		return fmt.Errorf("gopdf: verification page count mismatch: got %d, want %d",
			r2.NumPages(), report.TotalPages)
	}
	u := Update(r2)
	totalFlows := 0
	for i := 0; i < r2.NumPages(); i++ {
		txt, err := r2.PageText(i)
		if err != nil {
			return fmt.Errorf("gopdf: verification text extraction failed on page %d: %w", i+1, err)
		}
		report.Pages[i].ExtractedChars = countNonSpace(txt)
		if pg, err := u.Page(i); err == nil {
			nFlows := len(pg.Flows())
			report.Pages[i].EditableFlows = nFlows
			totalFlows += nFlows
		}
	}
	if pdfa != "" {
		if err := r2.ctxErr(); err != nil {
			return err
		}
		issues := r2.CheckPDFA(pdfa)
		if len(issues) == 0 {
			report.PDFAVerified = true
		} else if !bestEffort {
			return fmt.Errorf("gopdf: PDF/A-%s verification failed (%d issue(s)): %s",
				pdfa, len(issues), issues[0].String())
		} else {
			for _, iss := range issues {
				if iss.Page >= 0 && iss.Page < len(report.Pages) {
					report.Pages[iss.Page].Warnings = append(report.Pages[iss.Page].Warnings, "PDF/A: "+iss.String())
				} else if len(report.Pages) > 0 {
					report.Pages[0].Warnings = append(report.Pages[0].Warnings, "PDF/A: "+iss.String())
				}
			}
		}
	}
	if pdfua {
		// Both of gopdf's checkers: the package-level one checks the
		// document, the method the structure tree (TH /Scope and the like).
		if err := r2.ctxErr(); err != nil {
			return err
		}
		issues := append(CheckPDFUA(r2), r2.CheckPDFUA()...)
		if len(issues) == 0 {
			report.PDFUAVerified = true
		} else if !bestEffort {
			return fmt.Errorf("gopdf: PDF/UA-1 verification failed (%d issue(s)): %s",
				len(issues), issues[0].String())
		} else {
			for _, iss := range issues {
				if iss.Page >= 0 && iss.Page < len(report.Pages) {
					report.Pages[iss.Page].Warnings = append(report.Pages[iss.Page].Warnings, "PDF/UA: "+iss.String())
				} else if len(report.Pages) > 0 {
					report.Pages[0].Warnings = append(report.Pages[0].Warnings, "PDF/UA: "+iss.String())
				}
			}
		}
	}
	if report.PDFUA2 {
		if err := r2.ctxErr(); err != nil {
			return err
		}
		issues := r2.CheckPDFUA2()
		if len(issues) == 0 {
			report.PDFUA2Verified = true
		} else if !bestEffort {
			return fmt.Errorf("gopdf: PDF/UA-2 verification failed (%d issue(s)): %s",
				len(issues), issues[0].String())
		} else {
			for _, iss := range issues {
				if iss.Page >= 0 && iss.Page < len(report.Pages) {
					report.Pages[iss.Page].Warnings = append(report.Pages[iss.Page].Warnings, "PDF/UA-2: "+iss.String())
				} else if len(report.Pages) > 0 {
					report.Pages[0].Warnings = append(report.Pages[0].Warnings, "PDF/UA-2: "+iss.String())
				}
			}
		}
	}
	report.TotalFlows = totalFlows
	report.Verified = true
	return nil
}

// processAcquiredPage performs all pure-compute OCR, perspective dewarping,
// artifact cleanup, deskew, style analysis, layout reconstruction, vertical
// margin OCR, and inpainting for one pre-acquired page image.
func processAcquiredPage(page int, info pageClassInfo, img *image.NRGBA,
	effDPI float64, skip bool, hybridCandidate bool, digitalBoxes []hybridDigitalBox,
	opts ScanConvertOptions) convertedPageData {
	return processAcquiredPageContext(context.Background(), page, 0, info, img, effDPI,
		skip, hybridCandidate, digitalBoxes, opts)
}

func processAcquiredPageContext(ctx context.Context, page, spreadHalf int, info pageClassInfo, img *image.NRGBA,
	effDPI float64, skip bool, hybridCandidate bool, digitalBoxes []hybridDigitalBox,
	opts ScanConvertOptions) convertedPageData {

	res := convertedPageData{
		index: page,
		info:  info,
		pageW: info.pageW,
		pageH: info.pageH,
		report: PageConvertReport{
			Page:         page,
			Kind:         info.kind,
			SpreadHalf:   spreadHalf,
			EffectiveDPI: effDPI,
		},
	}
	if err := ctx.Err(); err != nil {
		res.err = err
		return res
	}
	if skip || img == nil {
		if info.kind == PageVector {
			res.preserveVector = true
		}
		return res
	}

	// Optional 4-point projective perspective dewarping for angled phone photos.
	if opts.DewarpPerspective {
		if warped, applied := dewarpPerspectivePage(img); applied && warped != nil {
			wb := warped.Bounds()
			nw, nh := wb.Dx(), wb.Dy()
			if nw > 0 && nh > 0 && res.pageW > 0 && res.pageH > 0 {
				longPt := math.Max(res.pageW, res.pageH)
				if nw >= nh {
					res.pageW = longPt
					res.pageH = longPt * float64(nh) / float64(nw)
				} else {
					res.pageH = longPt
					res.pageW = longPt * float64(nw) / float64(nh)
				}
				effDPI = float64(nw) * 72.0 / res.pageW
				res.report.EffectiveDPI = effDPI
			}
			img = warped
			res.report.Dewarped = true
			hybridCandidate = false
		}
	}

	// Optional coarse 90/180/270 auto-rotation + writing-script detection
	// before deskew and OCR (preferring fast Tesseract OSD --psm 0 pre-pass when
	// available, then ScriptOCREngine / OrientationOCREngine).
	// orientationDecided records that an orientation detector already looked
	// at this page. The rotation the OCR pass reports afterwards comes from a
	// second detection on the preprocessed OCR copy; it is not applied over
	// the first one's answer (it flipped upright pages upside down).
	orientationDecided := false
	if !opts.NoAutoRotate {
		type osdFastDetector interface {
			DetectOrientationScript(ctx context.Context, img image.Image) (int, string, float64, error)
		}
		osdHandled := false
		if osdEng, ok := opts.OCR.(osdFastDetector); ok {
			if deg, script, conf, oerr := osdEng.DetectOrientationScript(WithOCRImageDPI(ctx, effDPI), img); oerr == nil && conf >= 1.5 {
				osdHandled = true
				if script != "" {
					res.report.DetectedScript = script
				}
				if (deg == 90 || deg == 180 || deg == 270) && confirmPageRotation(WithOCRImageDPI(ctx, effDPI), opts.OCR, img, deg) {
					img = rotate90(img, deg)
					if deg == 90 || deg == 270 {
						res.pageW, res.pageH = res.pageH, res.pageW
					}
					res.report.RotationCorrected = deg
				}
			} else if oerr != nil && ctx.Err() != nil {
				res.err = oerr
				return res
			}
		}
		if !osdHandled {
			if sinfo, ok, err := detectScriptContext(WithOCRImageDPI(ctx, effDPI), opts.OCR, img); ok {
				if err != nil && ctx.Err() != nil {
					res.err = err
					return res
				}
				if err == nil {
					osdHandled = true
					if sinfo.Script != "" {
						res.report.DetectedScript = sinfo.Script
					}
					if (sinfo.RotationDeg == 90 || sinfo.RotationDeg == 180 || sinfo.RotationDeg == 270) && confirmPageRotation(WithOCRImageDPI(ctx, effDPI), opts.OCR, img, sinfo.RotationDeg) {
						img = rotate90(img, sinfo.RotationDeg)
						if sinfo.RotationDeg == 90 || sinfo.RotationDeg == 270 {
							res.pageW, res.pageH = res.pageH, res.pageW
						}
						res.report.RotationCorrected = sinfo.RotationDeg
					}
				}
			} else if deg, ok, err := detectOrientationContext(WithOCRImageDPI(ctx, effDPI), opts.OCR, img); ok {
				if err != nil && ctx.Err() != nil {
					res.err = err
					return res
				}
				if err == nil {
					osdHandled = true
				}
				if err == nil && (deg == 90 || deg == 180 || deg == 270) && confirmPageRotation(WithOCRImageDPI(ctx, effDPI), opts.OCR, img, deg) {
					img = rotate90(img, deg)
					if deg == 90 || deg == 270 {
						res.pageW, res.pageH = res.pageH, res.pageW
					}
					res.report.RotationCorrected = deg
				}
			}
		}
		orientationDecided = osdHandled
	}

	if err := ctx.Err(); err != nil {
		res.err = err
		return res
	}

	bg := estimatePaperBackground(img)
	res.bgColor = bg

	// Optional fine deskew (-12..+12 deg).
	if !opts.NoDeskew {
		if skew := detectSkewAngle(img, bg); math.Abs(skew) >= 0.35 {
			img = rotateBilinear(img, skew, bg)
			res.report.SkewCorrectedDeg = skew
		}
	}

	// Optional scanner artifact cleanup (flatbed black borders, 2/3-hole binder
	// punch marks, and smooth book-spine/edge gutter shadows).
	if opts.CleanBorders {
		cleaned, stats := cleanScannerArtifacts(img, bg)
		if cleaned != nil {
			img = cleaned
			nClean := stats.BordersCleaned + stats.PunchHolesRemoved
			if stats.GutterShadowFixed {
				nClean++
			}
			res.report.ArtifactsCleaned = nClean
		}
	}

	// Optional 3D cylindrical book-page curve dewarping for arched book spines.
	if opts.DewarpCurve {
		if curved, applied := dewarpCurvedPage(img, bg); applied && curved != nil {
			img = curved
			res.report.CurveDewarped = true
			hybridCandidate = false
		}
	}

	// Optional interior illumination flattening, double-sided bleed-through
	// suppression, and halftone moiré descreening.
	if opts.NormalizeIllumination {
		if normImg, applied := normalizeIllumination(img); applied && normImg != nil {
			img = normImg
			bg = estimatePaperBackground(img)
			res.bgColor = bg
			res.report.IlluminationNormalized = true
		}
	}
	if opts.SuppressBleedThrough {
		if cleanImg, nCleaned := suppressBleedThrough(img, bg); cleanImg != nil && nCleaned > 0 {
			img = cleanImg
			res.report.BleedThroughCleaned = nCleaned
		}
	}
	if opts.DescreenHalftone {
		if smoothImg, nTiles := descreenHalftone(img); smoothImg != nil && nTiles > 0 {
			img = smoothImg
			res.report.HalftoneDescreened = nTiles
		}
	}

	// Build single-pass luminance/chroma/bitonal cache once per page and reuse
	// it across watermark separation, 1D/QR barcode detection, and bitonal check.
	imgCache := buildPageImageCache(img)

	// Detect structural rules & borders (protected during text inpainting and
	// used for table, form, and rebuild vector line extraction).
	sl := detectStructuralLines(img, bg)
	res.rules = sl

	// Run OCR — applying colored stamp / translucent watermark separation,
	// shadow/illumination normalization, fax despeckling, low-DPI upscaling,
	// and dark-background inversion on the OCR copy ONLY while keeping the
	// original visual backdrop pixel-intact.
	rawWords, extraRot, wmCleaned, err := runOCROnImageCachedContext(ctx, img, effDPI, bg, imgCache, opts.OCR, !opts.NoStripWatermarks)
	if err != nil {
		res.err = err
		return res
	}
	res.report.WatermarkCleaned = wmCleaned
	if !opts.NoAutoRotate && !orientationDecided && res.report.RotationCorrected == 0 && (extraRot == 90 || extraRot == 180 || extraRot == 270) &&
		confirmPageRotation(WithOCRImageDPI(ctx, effDPI), opts.OCR, img, extraRot) {
		img = rotate90(img, extraRot)
		if extraRot == 90 || extraRot == 270 {
			res.pageW, res.pageH = res.pageH, res.pageW
		}
		res.report.RotationCorrected = extraRot
		bg = estimatePaperBackground(img)
		res.bgColor = bg
		imgCache = buildPageImageCache(img)
		sl = detectStructuralLines(img, bg)
		res.rules = sl
		rawWords, _, wmCleaned, err = runOCROnImageCachedContext(ctx, img, effDPI, bg, imgCache, opts.OCR, !opts.NoStripWatermarks)
		if err != nil {
			res.err = err
			return res
		}
		res.report.WatermarkCleaned = res.report.WatermarkCleaned || wmCleaned
	}

	// Secondary deskew fallback from OCR word baselines when projection
	// profile was inconclusive (e.g. heavy page borders or sparse illustrations).
	if !opts.NoDeskew && res.report.SkewCorrectedDeg == 0 && len(rawWords) >= 6 {
		if wordSkew := estimateSkewFromWords(rawWords); math.Abs(wordSkew) >= 0.65 {
			img = rotateBilinear(img, wordSkew, bg)
			res.report.SkewCorrectedDeg = wordSkew
			imgCache = buildPageImageCache(img)
			sl = detectStructuralLines(img, bg)
			res.rules = sl
			rawWords, _, wmCleaned, err = runOCROnImageCachedContext(ctx, img, effDPI, bg, imgCache, opts.OCR, !opts.NoStripWatermarks)
			if err != nil {
				res.err = err
				return res
			}
			res.report.WatermarkCleaned = res.report.WatermarkCleaned || wmCleaned
		}
	}

	if err := ctx.Err(); err != nil {
		res.err = err
		return res
	}

	// Targeted inverted OCR pass on dark banners / dark table headers on light
	// pages so white-on-dark titles & headers are recovered even if the main
	// OCR pass missed them.
	rawWords = augmentDarkRegionOCRContext(ctx, img, effDPI, bg, opts.OCR, rawWords)

	// Lines of dark text the main pass left out entirely (a large title
	// taken for a picture) are read again on their own.
	rawWords = recoverUnreadTextLines(ctx, img, effDPI, bg, opts.OCR, rawWords)

	// Optional 2nd-pass targeted crop + 2x-3x bicubic + Sauvola re-OCR on
	// low-confidence words to recover blurry digits, serial numbers, and footnotes.
	if opts.ReOCRWeakWords && len(rawWords) > 0 && ctx.Err() == nil {
		updated, improved := reOCRWeakWordsContext(ctx, opts.OCR, img, rawWords, opts.ReviewConfidence, 24)
		rawWords = updated
		res.report.ReOCRedWords = improved
	}

	// Sideways 90°/270° vertical margin label detection & OCR (with full ctx
	// propagation for responsive cancellation).
	var marginTexts []verticalMarginText
	if !opts.NoVerticalMargins && ctx.Err() == nil {
		horizWords, vertRaw := separateVerticalMarginRawWords(img, rawWords)
		marginTexts = recognizeVerticalMarginBandsContext(ctx, img, effDPI, bg, sl, opts.OCR, res.pageW, res.pageH, horizWords)
		rawWords = restoreUncoveredVerticalWords(horizWords, vertRaw, marginTexts)
	}

	if err := ctx.Err(); err != nil {
		res.err = err
		return res
	}

	// Detect 1D barcodes & 2D QR codes reusing the precomputed luminance cache.
	if !opts.NoDetectBarcodes {
		var cachedGray []uint8
		if imgCache != nil {
			cachedGray = imgCache.gray
		}
		res.report.Barcodes = detectBarcodesWithGrayContext(ctx, img, cachedGray, res.pageW, res.pageH)
	}

	// Analyze local ink/background colors, tight bounds, and typography.
	analyzed := analyzeOCRWords(img, rawWords, sl, opts.MinConfidence)
	applyPageTypefaces(opts.typefaces, img, analyzed)

	// Protect detected 1D/2D barcodes & QR codes from OCR hallucinations so
	// spurious tokens inside barcode modules never inpaint or corrupt scannable codes.
	if len(res.report.Barcodes) > 0 && len(analyzed) > 0 {
		b := img.Bounds()
		res.report.Barcodes = dropBarcodesOverText(res.report.Barcodes, analyzed, b.Dx(), b.Dy(), res.pageW, res.pageH)
		analyzed = filterWordsOverlappingBarcodes(analyzed, b.Dx(), b.Dy(), res.pageW, res.pageH, res.report.Barcodes)
	}

	// True vector preservation on upright, unskewed hybrid pages: drop any OCR
	// word or vertical margin label overlapping existing born-digital text so
	// preserved digital text is neither duplicated nor inpainted out.
	if hybridCandidate && canPreserveHybridVectors(info, res.report.RotationCorrected, res.report.SkewCorrectedDeg) {
		res.useHybridPreserve = true
		if len(digitalBoxes) > 0 {
			b := img.Bounds()
			analyzed = filterWordsOverlappingDigital(analyzed, b.Dx(), b.Dy(), res.pageW, res.pageH, digitalBoxes)
			marginTexts = filterMarginTextsOverlappingDigital(marginTexts, digitalBoxes)
		}
	}

	res.marginTexts = marginTexts
	res.report.VerticalMargins = len(marginTexts)
	res.report.WordsConverted = len(analyzed)

	// Compute 64-bit perceptual dHash for duplicate detection and visual blank
	// detection for optional duplex ADF blank-page dropping.
	res.dHash = computePageDHash(img)
	if vBlank, _ := isVisuallyBlankScan(img, analyzed, bg); vBlank && len(marginTexts) == 0 && len(res.report.Barcodes) == 0 {
		res.report.VisuallyBlank = true
	}

	// Collect word-level coordinates (for hOCR / ALTO XML exports) and
	// low-confidence OCR words for QA review & optional PDF highlights.
	if b := img.Bounds(); b.Dx() > 0 && b.Dy() > 0 {
		res.report.Words = analyzedWordsToConvertedWords(analyzed, b.Dx(), b.Dy(), res.pageW, res.pageH)
		res.report.LowConfidenceWords = collectLowConfidenceWords(analyzed, b.Dx(), b.Dy(), res.pageW, res.pageH, opts.ReviewConfidence)
	}

	// Optional arbitrary-angle diagonal text (rotated stamps, chart labels).
	if opts.DetectDiagonalText && ctx.Err() == nil {
		if diag := detectDiagonalTextContext(ctx, img, analyzed, opts.OCR, res.pageW, res.pageH, opts.MinConfidence); len(diag) > 0 {
			res.diagonalTexts = diag
			res.report.DiagonalTexts = diag
		}
	}

	// If a vector-only page (0 text ops, 0 raster images) has no recognized
	// text, it is a pure vector diagram/illustration — preserve its crisp
	// original vector graphics losslessly instead of rasterizing it!
	if info.kind == PageVector && len(analyzed) < 2 && len(marginTexts) == 0 && !opts.NoPreserveDigital {
		res.preserveVector = true
		res.rules = nil
		return res
	}

	// Reconstruct multi-column reading order, tables (with ColSpan/RowSpan),
	// flow-snapped paragraphs, decorations, semantic roles, full-page vertical
	// CJK (tategaki) columns, and optional interactive form fields.
	layout := buildPageLayout(img, analyzed, sl, res.pageW, res.pageH, !opts.NoDetectTables, opts.DetectForms)
	if !opts.NoVerticalCJK && len(layout.tables) == 0 && detectVerticalCJKLayout(analyzed) {
		if b := img.Bounds(); b.Dx() > 0 && b.Dy() > 0 {
			sx := res.pageW / float64(b.Dx())
			sy := res.pageH / float64(b.Dy())
			if vParas := buildVerticalCJKColumns(analyzed, sx, sy); len(vParas) > 0 {
				layout.paragraphs = vParas
				res.report.VerticalCJK = true
			}
		}
	}
	res.report.Blocks, res.report.TablesDetail, res.report.FormFieldsDetail = layout.toProgrammatic()
	if opts.DetectForms {
		if extra := detectExtraFormFields(img, sl, res.report.Blocks, layout.formFields, res.pageW, res.pageH); len(extra) > 0 {
			layout.formFields = append(layout.formFields, extra...)
		}
		if b := img.Bounds(); b.Dx() > 0 && b.Dy() > 0 {
			sx := res.pageW / float64(b.Dx())
			sy := res.pageH / float64(b.Dy())
			var allLines []convLine
			for _, pr := range layout.paragraphs {
				allLines = append(allLines, pr.lines...)
			}
			if adv := detectAdvancedFormFields(img, allLines, sl, layout.formFields, sx, sy, res.pageW, res.pageH); len(adv) > 0 {
				layout.formFields = mergeAdvancedFormFields(layout.formFields, adv)
			}
		}
		layout.formFields = orderFormFieldsForTabNavigation(layout.formFields, res.pageW)
		res.report.FormFieldsDetail = make([]ConvertedFormField, 0, len(layout.formFields))
		for _, ff := range layout.formFields {
			res.report.FormFieldsDetail = append(res.report.FormFieldsDetail, ConvertedFormField{
				Name:     ff.name,
				Kind:     ff.kind,
				X:        ff.x,
				Y:        ff.y,
				W:        ff.w,
				H:        ff.h,
				Selected: ff.selected,
			})
		}
	}
	res.layout = layout
	res.report.Paragraphs = len(layout.paragraphs)
	res.report.Tables = len(layout.tables)
	res.report.FormFields = len(layout.formFields)

	// Detect mathematical formulas & display equations (optionally calling
	// local MathOCRCmd on cropped regions for LaTeX).
	if !opts.NoDetectMath && len(res.report.Blocks) > 0 {
		res.report.Formulas = detectMathFormulasContext(ctx, img, res.report.Blocks, res.pageW, res.pageH, opts.MathOCRCmd)
	}

	buildFiguresDetail := func(figs []extractedFigure) []ConvertedFigure {
		if len(figs) == 0 {
			return nil
		}
		out := make([]ConvertedFigure, 0, len(figs))
		for fi, fg := range figs {
			cf := ConvertedFigure{
				Page:  res.report.Page,
				Index: fi,
				X:     fg.x,
				Y:     fg.y,
				W:     fg.w,
				H:     fg.h,
			}
			if fg.img != nil {
				if pb, pw, ph, err := encodeConvertedFigurePNG(fg.img, 1200); err == nil {
					cf.PNG = pb
					cf.PixelW = pw
					cf.PixelH = ph
				}
			}
			out = append(out, cf)
		}
		return out
	}

	// Prepare visual backdrop according to conversion mode (with optional
	// BackdropDPI downsampling and 1-bit CCITT Group 4 bitonal compression).
	switch opts.Mode {
	case ConvertSearchable:
		if opts.MRC {
			res.backdropMRCImg = img
		} else {
			prepareBackdropEncodingCached(&res, img, effDPI, imgCache, opts)
		}
		res.rules = nil
	case ConvertRebuild:
		inpainted := inpaintRecognizedText(img, analyzed, sl)
		inpaintVerticalMarginText(inpainted, marginTexts, sl)
		figs := extractNonTextFigures(inpainted, bg, sl, res.pageW, res.pageH)
		res.figures = figs
		res.report.Figures = len(figs)
		res.report.FiguresDetail = buildFiguresDetail(figs)
		// Drop the large full-resolution boolean pixel mask now that figures
		// are extracted; only hLines/vLines + dimensions are needed for drawing.
		if res.rules != nil {
			res.rules.mask = nil
		}
	default: // ConvertEditable
		inpainted := inpaintRecognizedText(img, analyzed, sl)
		inpaintVerticalMarginText(inpainted, marginTexts, sl)
		if opts.DetectForms && len(layout.formFields) > 0 {
			cleanDetectedCheckboxInteriors(inpainted, layout.formFields, res.pageW, res.pageH)
		}
		if opts.ExtractFigures {
			figs := extractNonTextFigures(inpainted, bg, sl, res.pageW, res.pageH)
			res.report.Figures = len(figs)
			res.report.FiguresDetail = buildFiguresDetail(figs)
		}
		if opts.MRC {
			res.backdropMRCImg = inpainted
		} else {
			prepareBackdropEncodingCached(&res, inpainted, effDPI, nil, opts)
		}
		res.rules = nil
	}

	return res
}

// filterWordsOverlappingBarcodes drops OCR words that overlap any detected
// 1D/2D barcode or QR code bounding box so OCR hallucinations inside barcode
// modules never erase or overwrite scannable codes on the backdrop.
// dropBarcodesOverText discards a detected barcode whose area holds lines
// of confidently read words: that is text the detector mistook for bars,
// and filtering the words under it deleted whole paragraphs (42 words read
// at 96% under a false Codabar). Hallucinated words inside real bar or
// module patterns are short and read with low confidence.
func dropBarcodesOverText(barcodes []ConvertedBarcode, words []analyzedWord, imgW, imgH int, pageW, pageH float64) []ConvertedBarcode {
	if len(barcodes) == 0 || len(words) == 0 || imgW <= 0 || imgH <= 0 || pageW <= 0 || pageH <= 0 {
		return barcodes
	}
	sx := pageW / float64(imgW)
	sy := pageH / float64(imgH)
	kept := barcodes[:0:0]
	for _, bc := range barcodes {
		textWords := 0
		lines := map[int]bool{}
		for _, w := range words {
			if w.raw.Confidence < 0.85 || w.alnumCount < 3 {
				continue
			}
			wx0, wy0 := float64(w.inkX0)*sx, float64(w.inkY0)*sy
			wx1, wy1 := float64(w.inkX1+1)*sx, float64(w.inkY1+1)*sy
			area := (wx1 - wx0) * (wy1 - wy0)
			ix := math.Min(wx1, bc.X+bc.W) - math.Max(wx0, bc.X)
			iy := math.Min(wy1, bc.Y+bc.H) - math.Max(wy0, bc.Y)
			if area <= 0 || ix <= 0 || iy <= 0 || ix*iy < area*0.5 {
				continue
			}
			textWords++
			lines[int(math.Round((wy0+wy1)/2/math.Max(1, wy1-wy0)))] = true
		}
		if textWords >= 4 && len(lines) >= 2 {
			continue
		}
		kept = append(kept, bc)
	}
	return kept
}

func filterWordsOverlappingBarcodes(words []analyzedWord, imgW, imgH int, pageW, pageH float64, barcodes []ConvertedBarcode) []analyzedWord {
	if len(words) == 0 || len(barcodes) == 0 || imgW <= 0 || imgH <= 0 || pageW <= 0 || pageH <= 0 {
		return words
	}
	sx := pageW / float64(imgW)
	sy := pageH / float64(imgH)
	kept := make([]analyzedWord, 0, len(words))
	for _, w := range words {
		wx0 := float64(w.inkX0) * sx
		wy0 := float64(w.inkY0) * sy
		wx1 := float64(w.inkX1+1) * sx
		wy1 := float64(w.inkY1+1) * sy
		wArea := (wx1 - wx0) * (wy1 - wy0)
		if wArea <= 0 {
			kept = append(kept, w)
			continue
		}
		overlaps := false
		for _, bc := range barcodes {
			if bc.W <= 0 || bc.H <= 0 {
				continue
			}
			// Expand slightly (2pt) to catch edge hallucinations resting on QR
			// finder modules without touching separate captions underneath.
			bx0, by0 := bc.X-2, bc.Y-2
			bx1, by1 := bc.X+bc.W+2, bc.Y+bc.H+2
			ix0 := math.Max(wx0, bx0)
			iy0 := math.Max(wy0, by0)
			ix1 := math.Min(wx1, bx1)
			iy1 := math.Min(wy1, by1)
			if ix1 > ix0 && iy1 > iy0 {
				inter := (ix1 - ix0) * (iy1 - iy0)
				if inter >= wArea*0.20 {
					overlaps = true
					break
				}
			}
		}
		if !overlaps {
			kept = append(kept, w)
		}
	}
	return kept
}

// filterMarginTextsOverlappingDigital removes sideways vertical margin hits
// that overlap preserved visible born-digital text on a hybrid page.
func filterMarginTextsOverlappingDigital(items []verticalMarginText, boxes []hybridDigitalBox) []verticalMarginText {
	if len(items) == 0 || len(boxes) == 0 {
		return items
	}
	kept := make([]verticalMarginText, 0, len(items))
	for _, it := range items {
		ix0, iy0, ix1, iy1 := it.X, it.Y, it.X+it.W, it.Y+it.H
		area := (ix1 - ix0) * (iy1 - iy0)
		overlapped := false
		if area > 0 {
			for _, b := range boxes {
				ox0 := math.Max(ix0, b.X0)
				oy0 := math.Max(iy0, b.Y0)
				ox1 := math.Min(ix1, b.X1)
				oy1 := math.Min(iy1, b.Y1)
				if ox1 > ox0 && oy1 > oy0 && ((ox1-ox0)*(oy1-oy0))/area >= 0.30 {
					overlapped = true
					break
				}
			}
		}
		if !overlapped {
			kept = append(kept, it)
		}
	}
	return kept
}

// registerPageMediaOnDoc compresses and attaches a page's backdrop image (or
// ConvertRebuild figures) onto doc right after its batch completes, releasing
// all raw pixel buffers so sliding-batch peak RAM stays bounded.
func registerPageMediaOnDoc(doc *Document, res *convertedPageData, opts ScanConvertOptions) error {
	if opts.Mode == ConvertRebuild {
		for i := range res.figures {
			if res.figures[i].img != nil {
				im, err := doc.AddImage(res.figures[i].img)
				if err != nil {
					return err
				}
				res.figures[i].imgRef = im
				res.figures[i].img = nil
			}
		}
		return nil
	}

	if res.backdropMRCImg != nil {
		srcDPI := res.report.EffectiveDPI
		if srcDPI <= 0 {
			srcDPI = opts.DPI
		}
		bgDPI := opts.BackdropDPI
		if bgDPI <= 0 {
			bgDPI = 100
		}
		fgDPI := 150.0
		if layers, merr := encodeMRCBackdrop(doc, res.backdropMRCImg, res.bgColor, bgDPI, fgDPI, srcDPI, opts.JBIG2); merr == nil && layers != nil {
			res.mrcLayers = layers
			res.report.MRCApplied = !layers.usedFallback
			if !layers.usedFallback && layers.maskCodec == "JBIG2Decode" {
				res.report.JBIG2Applied = true
			}
			res.backdropMRCImg = nil
			return nil
		}
		// Fallback to standard single-layer encoding when MRC isn't beneficial.
		prepareBackdropEncodingCached(res, res.backdropMRCImg, srcDPI, nil, opts)
		res.backdropMRCImg = nil
	}

	var (
		im  *Image
		err error
	)
	switch {
	case len(res.backdropJPEG) > 0:
		im, err = doc.AddImageReader(bytes.NewReader(res.backdropJPEG))
	case res.backdropBitonal != nil:
		if opts.JBIG2 {
			mask, mw, mh := packBitonalMaskNRGBA(res.backdropBitonal, 128)
			if jImg, jerr := addJBIG2MaskImage(doc, mask, mw, mh); jerr == nil {
				im = &jImg
				res.report.JBIG2Applied = true
			} else {
				im, err = doc.AddImageBitonalCCITT(res.backdropBitonal, 128)
				if err == nil {
					res.report.BitonalCCITT = true
				}
			}
		} else {
			im, err = doc.AddImageBitonalCCITT(res.backdropBitonal, 128)
			if err == nil {
				res.report.BitonalCCITT = true
			}
		}
	case res.backdropGray != nil:
		im, err = doc.AddImage(res.backdropGray)
	case res.backdropImg != nil:
		im, err = doc.AddImage(res.backdropImg)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	res.backdropRef = im
	res.backdropJPEG = nil
	res.backdropBitonal = nil
	res.backdropGray = nil
	res.backdropImg = nil
	return nil
}

// packBitonalMaskNRGBA thresholds img into a 1-byte-per-pixel binary mask
// (1 = ink where lum < threshold, 0 = white paper, length w*h) matching
// encodeJBIG2Generic's contract.
func packBitonalMaskNRGBA(img *image.NRGBA, threshold uint8) ([]byte, int, int) {
	if img == nil {
		return nil, 0, 0
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= 0 || h <= 0 {
		return nil, w, h
	}
	mask := make([]byte, w*h)
	for y := 0; y < h; y++ {
		sRow := img.PixOffset(b.Min.X, b.Min.Y+y)
		dRow := y * w
		for x := 0; x < w; x++ {
			o := sRow + x*4
			r, g, bl, a := img.Pix[o], img.Pix[o+1], img.Pix[o+2], img.Pix[o+3]
			if a != 255 {
				ia := uint32(255 - a)
				r = uint8((uint32(r)*uint32(a) + 255*ia + 127) / 255)
				g = uint8((uint32(g)*uint32(a) + 255*ia + 127) / 255)
				bl = uint8((uint32(bl)*uint32(a) + 255*ia + 127) / 255)
			}
			lum := uint8((299*int(r) + 587*int(g) + 114*int(bl) + 500) / 1000)
			if lum < threshold {
				mask[dRow+x] = 1
			}
		}
	}
	return mask, w, h
}

func analyzedWordsToConvertedWords(words []analyzedWord, imgW, imgH int, pageW, pageH float64) []ConvertedWord {
	if len(words) == 0 || imgW <= 0 || imgH <= 0 {
		return nil
	}
	sx := pageW / float64(imgW)
	sy := pageH / float64(imgH)
	out := make([]ConvertedWord, 0, len(words))
	for _, w := range words {
		if strings.TrimSpace(w.text) == "" {
			continue
		}
		x0, y0, x1, y1 := w.inkX0, w.inkY0, w.inkX1, w.inkY1
		if x1 < x0 || y1 < y0 {
			x0, y0 = w.raw.X, w.raw.Y
			x1, y1 = w.raw.X+w.raw.W-1, w.raw.Y+w.raw.H-1
		}
		out = append(out, ConvertedWord{
			Text:       w.text,
			X:          float64(x0) * sx,
			Y:          float64(y0) * sy,
			W:          math.Max(1, float64(x1-x0+1)*sx),
			H:          math.Max(1, float64(y1-y0+1)*sy),
			Confidence: w.raw.Confidence,
		})
	}
	return out
}

func layoutWordsToConvertedWords(words []OCRLayoutWord) []ConvertedWord {
	if len(words) == 0 {
		return nil
	}
	out := make([]ConvertedWord, 0, len(words))
	for _, w := range words {
		if strings.TrimSpace(w.Text) == "" {
			continue
		}
		out = append(out, ConvertedWord{
			Text:       w.Text,
			X:          float64(w.X),
			Y:          float64(w.Y),
			W:          float64(w.W),
			H:          float64(w.H),
			Confidence: w.Confidence,
		})
	}
	return out
}

func emitDigitalEmbeddedImageOverlay(doc *Document, p *Page, words []OCRLayoutWord, fm *scanFontManager) {
	if doc == nil || p == nil || len(words) == 0 || fm == nil {
		return
	}
	for _, w := range words {
		txt := strings.TrimSpace(w.Text)
		if txt == "" || w.W <= 0 || w.H <= 0 {
			continue
		}
		runs := fm.splitByFont(fontStyleKey{}, txt)
		if len(runs) == 0 {
			continue
		}
		// The engine's point-size hint is untrusted (NaN/Inf would write
		// "NaN Tf"/"+Inf Tf" operands) and is measured in the OCR crop's own
		// pixel space, not in page points, so fall back to the box height
		// when it is unusable or cannot fit the box, and stretch the
		// invisible run to the word box like emitConvertedLineFull.
		sz := w.PointSize
		if !(sz > 0) || sz > 2*float64(w.H) {
			sz = math.Max(6, float64(w.H)*0.82)
		}
		naturalW := 0.0
		for _, r := range runs {
			naturalW += r.font.TextWidth(r.text, sz)
		}
		tz := 100.0
		if naturalW > 1 && w.W > 1 {
			tz = math.Max(50.0, math.Min(200.0, float64(w.W)/naturalW*100.0))
		}
		pdfY := p.flip(float64(w.Y) + float64(w.H)*0.82)
		var b strings.Builder
		b.WriteString("q BT 3 Tr ")
		if math.Abs(tz-100.0) > 0.5 {
			fmt.Fprintf(&b, "%s Tz ", fl(tz))
		}
		fmt.Fprintf(&b, "1 0 0 1 %s %s Tm", fl(float64(w.X)), fl(pdfY))
		var lastFont *Font
		for _, r := range runs {
			if r.font != lastFont {
				fIdx := doc.addFont(r.font)
				fmt.Fprintf(&b, " /%s %s Tf", p.resName("F", fIdx+1), fl(sz))
				lastFont = r.font
			}
			fmt.Fprintf(&b, " %s", encodeCleanTj(doc, r.font, r.text))
		}
		b.WriteString(" ET Q")
		p.op("%s", b.String())
	}
}

func diagonalTextOverlapsFigure(it ConvertedDiagonalText, figs []extractedFigure) bool {
	if len(figs) == 0 || it.W <= 0 || it.H <= 0 {
		return false
	}
	area := it.W * it.H
	for _, f := range figs {
		ox0 := math.Max(it.X, f.x)
		oy0 := math.Max(it.Y, f.y)
		ox1 := math.Min(it.X+it.W, f.x+f.w)
		oy1 := math.Min(it.Y+it.H, f.y+f.h)
		if ox1 > ox0 && oy1 > oy0 && ((ox1-ox0)*(oy1-oy0))/area >= 0.25 {
			return true
		}
	}
	return false
}

func emitDiagonalTexts(doc *Document, p *Page, items []ConvertedDiagonalText, fm *scanFontManager, mode ConvertMode, tagPDF bool, figures []extractedFigure) {
	if doc == nil || p == nil || len(items) == 0 || fm == nil {
		return
	}
	for _, it := range items {
		txt := strings.TrimSpace(it.Text)
		if txt == "" {
			continue
		}
		runs := fm.splitByFont(fontStyleKey{bold: true}, txt)
		if len(runs) == 0 {
			continue
		}
		sz := it.FontSize
		if sz <= 0 {
			sz = math.Max(8, math.Min(36, it.H*0.5))
		}
		textW := 0.0
		for _, r := range runs {
			textW += r.font.TextWidth(r.text, sz)
		}
		// Mathematical CCW angleDeg maps directly to PDF (+x right, +y up) CCW rotation.
		rad := it.AngleDeg * math.Pi / 180.0
		cosA := math.Cos(rad)
		sinA := math.Sin(rad)
		cx := it.X + it.W*0.5
		cyPDF := p.flip(it.Y + it.H*0.5)
		halfW := 0.5 * textW
		halfCap := 0.35 * sz
		tx := cx - halfW*cosA + halfCap*sinA
		ty := cyPDF - halfW*sinA - halfCap*cosA

		// Diagonal text is not inpainted from raster backdrops in Searchable or
		// Editable mode (nor from extracted figures in Rebuild mode), so emit
		// invisible 3 Tr text whenever the backdrop still displays the ink.
		invisible := mode != ConvertRebuild || diagonalTextOverlapsFigure(it, figures)

		if tagPDF {
			mcid := p.nextMCID
			p.nextMCID++
			p.op("/P << /MCID %d >> BDC", mcid)
			doc.structElems = append(doc.structElems, docStructElem{
				role:       "P",
				page:       p,
				mcid:       mcid,
				actualText: txt,
			})
		}

		var b strings.Builder
		b.WriteString("q BT ")
		if invisible {
			b.WriteString("3 Tr ")
		} else {
			b.WriteString("0 0 0 rg ")
		}
		fmt.Fprintf(&b, "%s %s %s %s %s %s Tm", fl(cosA), fl(sinA), fl(-sinA), fl(cosA), fl(tx), fl(ty))
		var lastFont *Font
		for _, r := range runs {
			if r.font != lastFont {
				fIdx := doc.addFont(r.font)
				fmt.Fprintf(&b, " /%s %s Tf", p.resName("F", fIdx+1), fl(sz))
				lastFont = r.font
			}
			fmt.Fprintf(&b, " %s", encodeCleanTj(doc, r.font, r.text))
		}
		if invisible {
			b.WriteString(" 0 Tr")
		}
		b.WriteString(" ET Q")
		p.op("%s", b.String())

		if tagPDF {
			p.op("EMC")
		}
	}
}

// runOCROnImage executes OCR on img, running adaptive shadow/illumination
// normalization, isolated fax despeckling, dark-background inversion, and
// low-DPI upscaling on the OCR copy ONLY while mapping returned boxes back to
// img's native pixel coordinates.
func runOCROnImage(img *image.NRGBA, effDPI float64, bg [3]uint8, engine OCREngine) ([]OCRLayoutWord, int, error) {
	return runOCROnImageContext(context.Background(), img, effDPI, bg, engine)
}

func runOCROnImageContext(ctx context.Context, img *image.NRGBA, effDPI float64, bg [3]uint8, engine OCREngine) ([]OCRLayoutWord, int, error) {
	words, rot, _, err := runOCROnImageFullContext(ctx, img, effDPI, bg, engine, false)
	return words, rot, err
}

func runOCROnImageFullContext(ctx context.Context, img *image.NRGBA, effDPI float64, bg [3]uint8, engine OCREngine, stripWatermarks bool) ([]OCRLayoutWord, int, bool, error) {
	return runOCROnImageCachedContext(ctx, img, effDPI, bg, nil, engine, stripWatermarks)
}

func runOCROnImageCachedContext(ctx context.Context, img *image.NRGBA, effDPI float64, bg [3]uint8, cache *pageImageCache, engine OCREngine, stripWatermarks bool) ([]OCRLayoutWord, int, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, false, err
	}
	workImg := img
	wmCleaned := false
	if stripWatermarks {
		if cleaned, changed := stripWatermarksWithCache(img, bg, cache); changed && cleaned != nil {
			workImg = cleaned
			wmCleaned = true
		}
	}
	ocrImg := preprocessForOCR(workImg, bg)
	scale := 1.0
	if effDPI > 0 && effDPI < 190 {
		scale = math.Min(2.5, 260.0/effDPI)
		if scale > 1.15 {
			ocrImg = upscaleForOCR(ocrImg, scale)
		} else {
			scale = 1.0
		}
	}

	lay, err := recognizeLayoutContext(WithOCRImageDPI(ctx, effDPI*scale), engine, ocrImg)
	if err != nil {
		return nil, 0, wmCleaned, err
	}
	words := lay.Words
	rot := lay.RotationDeg

	if scale > 1.0 {
		inv := 1.0 / scale
		for i := range words {
			words[i].X = int(math.Round(float64(words[i].X) * inv))
			words[i].Y = int(math.Round(float64(words[i].Y) * inv))
			words[i].W = max(1, int(math.Round(float64(words[i].W)*inv)))
			words[i].H = max(1, int(math.Round(float64(words[i].H)*inv)))
			if words[i].Baseline > 0 {
				words[i].Baseline = int(math.Round(float64(words[i].Baseline) * inv))
			}
		}
	}
	return words, rot, wmCleaned, nil
}

// augmentDarkRegionOCR detects dark filled banners and table headers on an
// otherwise light page, runs a targeted inverted OCR pass on any dark region
// that has few or no words from the main pass, and merges non-overlapping
// newly discovered words back into full-page coordinates.
func augmentDarkRegionOCR(img *image.NRGBA, effDPI float64, bg [3]uint8, engine OCREngine, existing []OCRLayoutWord) []OCRLayoutWord {
	return augmentDarkRegionOCRContext(context.Background(), img, effDPI, bg, engine, existing)
}

func augmentDarkRegionOCRContext(ctx context.Context, img *image.NRGBA, effDPI float64, bg [3]uint8, engine OCREngine, existing []OCRLayoutWord) []OCRLayoutWord {
	if ctx != nil && ctx.Err() != nil {
		return existing
	}
	regions := detectDarkTextRegions(img, bg)
	if len(regions) == 0 {
		return existing
	}
	// Limit secondary crops per page so pathological checkerboard images stay fast.
	if len(regions) > 8 {
		regions = regions[:8]
	}

	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	out := existing
	nextBlock := 1000
	for _, ew := range existing {
		if ew.Block >= nextBlock {
			nextBlock = ew.Block + 10
		}
	}

	overlapsExisting := func(wx, wy, ww, wh int) bool {
		if ww <= 0 || wh <= 0 {
			return true
		}
		cx, cy := wx+ww/2, wy+wh/2
		wArea := ww * wh
		for _, e := range out {
			if cx >= e.X && cx <= e.X+e.W && cy >= e.Y && cy <= e.Y+e.H {
				return true
			}
			ix0 := max(wx, e.X)
			iy0 := max(wy, e.Y)
			ix1 := min(wx+ww, e.X+e.W)
			iy1 := min(wy+wh, e.Y+e.H)
			if ix1 > ix0 && iy1 > iy0 {
				inter := (ix1 - ix0) * (iy1 - iy0)
				minArea := min(wArea, max(1, e.W*e.H))
				if inter*3 >= minArea {
					return true
				}
			}
		}
		return false
	}

	for rIdx, rc := range regions {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		// Skip region ONLY if the main OCR pass already read substantial
		// high-confidence, well-contained text inside it. Low-confidence or
		// oversized multi-row hallucinations (e.g. Tesseract misreading a dark
		// table header bar as giant garbage glyphs) must NOT suppress inverted
		// dark-region recovery.
		covArea := 0
		maxWordH := int(float64(rc.Dy()) * 1.25)
		for _, e := range out {
			if e.Confidence < 0.65 || e.H > maxWordH {
				continue
			}
			et := cleanOCRText(e.Text)
			if et == "" || isLikelyGiantHallucinationWord(e, et, e.W, e.H) {
				continue
			}
			ix0 := max(rc.Min.X, e.X)
			iy0 := max(rc.Min.Y, e.Y)
			ix1 := min(rc.Max.X, e.X+e.W)
			iy1 := min(rc.Max.Y, e.Y+e.H)
			if ix1 > ix0 && iy1 > iy0 {
				covArea += (ix1 - ix0) * (iy1 - iy0)
			}
		}
		if covArea > rc.Dx()*rc.Dy()/10 {
			continue
		}

		// Crop strictly inside rc (avoiding outer light paper pixels that
		// would invert into a solid black border frame around the text),
		// invert so light text becomes crisp dark text, and place onto a
		// generous white quiet margin for reliable OCR line detection.
		x0 := max(0, rc.Min.X)
		y0 := max(0, rc.Min.Y)
		x1 := min(w, rc.Max.X)
		y1 := min(h, rc.Max.Y)
		cw, ch := x1-x0, y1-y0
		if cw < 16 || ch < 12 {
			continue
		}
		const pad = 16
		invCrop := image.NewNRGBA(image.Rect(0, 0, cw+2*pad, ch+2*pad))
		for i := 0; i < len(invCrop.Pix); i += 4 {
			invCrop.Pix[i] = 255
			invCrop.Pix[i+1] = 255
			invCrop.Pix[i+2] = 255
			invCrop.Pix[i+3] = 255
		}
		for y := 0; y < ch; y++ {
			so := (y0+y)*img.Stride + x0*4
			do := (y+pad)*invCrop.Stride + pad*4
			for x := 0; x < cw; x++ {
				invCrop.Pix[do+x*4] = 255 - img.Pix[so+x*4]
				invCrop.Pix[do+x*4+1] = 255 - img.Pix[so+x*4+1]
				invCrop.Pix[do+x*4+2] = 255 - img.Pix[so+x*4+2]
				invCrop.Pix[do+x*4+3] = 255
			}
		}
		scale := 1.0
		if effDPI > 0 && effDPI < 220 {
			scale = math.Min(2.5, 260.0/effDPI)
			if scale > 1.15 {
				invCrop = upscaleForOCR(invCrop, scale)
			} else {
				scale = 1.0
			}
		}

		var subWords []OCRLayoutWord
		if lay, err := recognizeLayoutContext(ctx, engineForScript(engine, dominantWordScript(existing)), invCrop); err == nil {
			subWords = lay.Words
		}

		invScale := 1.0 / scale
		recovered := make([]OCRLayoutWord, 0, len(subWords))
		bestRecoveredConf := 0.0
		for _, sw := range subWords {
			if cleanOCRText(sw.Text) == "" || sw.Confidence < 0.45 {
				continue
			}
			gx := x0 + int(math.Round(float64(sw.X)*invScale-float64(pad)))
			gy := y0 + int(math.Round(float64(sw.Y)*invScale-float64(pad)))
			gw := max(1, int(math.Round(float64(sw.W)*invScale)))
			gh := max(1, int(math.Round(float64(sw.H)*invScale)))
			if gx < x0-4 || gy < y0-4 || gx+gw > x1+4 || gy+gh > y1+4 {
				continue
			}
			gx = max(x0, gx)
			gy = max(y0, gy)
			if gx+gw > x1 {
				gw = max(1, x1-gx)
			}
			if gy+gh > y1 {
				gh = max(1, y1-gy)
			}
			sw.X, sw.Y, sw.W, sw.H = gx, gy, gw, gh
			sw.Block = nextBlock + rIdx*100 + sw.Block
			if sw.Confidence > bestRecoveredConf {
				bestRecoveredConf = sw.Confidence
			}
			recovered = append(recovered, sw)
		}
		if len(recovered) == 0 {
			continue
		}

		// When inverted OCR recovers clean text inside the dark region, evict
		// any low-confidence or oversized main-pass garbage words overlapping
		// that region so they cannot block or corrupt the recovered headers.
		if bestRecoveredConf >= 0.55 {
			rcArea := max(1, rc.Dx()*rc.Dy())
			filtered := out[:0]
			for _, e := range out {
				isWeakOrOversized := e.Confidence < 0.60 || (e.H > int(float64(rc.Dy())*1.30) && e.Confidence < 0.75)
				if isWeakOrOversized && e.Confidence < bestRecoveredConf {
					ix0 := max(rc.Min.X, e.X)
					iy0 := max(rc.Min.Y, e.Y)
					ix1 := min(rc.Max.X, e.X+e.W)
					iy1 := min(rc.Max.Y, e.Y+e.H)
					if ix1 > ix0 && iy1 > iy0 {
						inter := (ix1 - ix0) * (iy1 - iy0)
						eArea := max(1, e.W*e.H)
						if inter*4 >= min(eArea, rcArea) {
							continue
						}
					}
				}
				filtered = append(filtered, e)
			}
			out = filtered
		}

		for _, sw := range recovered {
			if overlapsExisting(sw.X, sw.Y, sw.W, sw.H) {
				continue
			}
			out = append(out, sw)
		}
	}
	return out
}

// prepareBackdropEncoding selects the smallest crisp encoding for the backdrop
// image: JPEG for continuous-tone color scans (or explicit BackgroundQuality),
// compact 8-bit grayscale Flate for pure grayscale scans, or lossless RGB Flate
// for crisp business graphics/templates.
func prepareBackdropEncoding(res *convertedPageData, img *image.NRGBA, quality int) {
	prepareBackdropEncodingWithOpts(res, img, 0, ScanConvertOptions{BackgroundQuality: quality})
}

func prepareBackdropEncodingWithOpts(res *convertedPageData, img *image.NRGBA, effDPI float64, opts ScanConvertOptions) {
	prepareBackdropEncodingCached(res, img, effDPI, nil, opts)
}

func prepareBackdropEncodingCached(res *convertedPageData, img *image.NRGBA, effDPI float64, cache *pageImageCache, opts ScanConvertOptions) {
	if img == nil {
		return
	}
	downsampled := false
	if opts.BackdropDPI > 0 && effDPI > 0 {
		ds := downsampleBackdropNRGBA(img, effDPI, opts.BackdropDPI)
		if ds != img {
			img = ds
			downsampled = true
		}
	}
	quality := opts.BackgroundQuality
	useJPEG := quality > 0 || (quality == 0 && isPhotographicScan(img))
	if useJPEG {
		q := quality
		if q <= 0 {
			q = 90
		} else if q > 100 {
			q = 100
		}
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err == nil {
			res.backdropJPEG = buf.Bytes()
			return
		}
	}
	if (!opts.NoBitonalCCITT || opts.JBIG2) && quality == 0 && !res.report.WatermarkCleaned {
		bitonal := false
		if cache != nil && !downsampled {
			bitonal = cache.bitonalOK && cache.highChromaPixels < 64 &&
				(cache.maxChroma < 24 || !hasChromaticCluster(img, 24, 64))
		} else {
			bitonal = isBitonalImage(img) && !hasChromaticCluster(img, 24, 64)
		}
		if bitonal {
			res.backdropBitonal = img
			return
		}
	}
	if gray, ok := tryExtractGrayscale(img); ok {
		res.backdropGray = gray
		return
	}
	res.backdropImg = img
}

// hasChromaticCluster reports whether img contains at least minPixels pixels
// whose RGB chroma (max-min) is at least minChroma. Used to ensure small
// colored stamps, logos, highlights, or ink signatures on an otherwise
// black-and-white page are never flattened into 1-bit CCITT.
func hasChromaticCluster(img *image.NRGBA, minChroma uint8, minPixels int) bool {
	if img == nil || minPixels <= 0 {
		return false
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	count := 0
	for y := 0; y < h; y++ {
		row := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for x := 0; x < len(row); x += 4 {
			r, g, bl := row[x], row[x+1], row[x+2]
			maxC, minC := r, r
			if g > maxC {
				maxC = g
			} else if g < minC {
				minC = g
			}
			if bl > maxC {
				maxC = bl
			} else if bl < minC {
				minC = bl
			}
			if maxC-minC >= minChroma {
				count++
				if count >= minPixels {
					return true
				}
			}
		}
	}
	return false
}

func tryExtractGrayscale(img *image.NRGBA) (*image.Gray, bool) {
	w, h := img.Bounds().Dx(), img.Bounds().Dy()
	for y := 0; y < h; y++ {
		row := y * img.Stride
		for x := 0; x < w; x++ {
			o := row + x*4
			r, g, b := img.Pix[o], img.Pix[o+1], img.Pix[o+2]
			if absInt(int(r)-int(g)) > 4 || absInt(int(g)-int(b)) > 4 {
				return nil, false
			}
		}
	}
	gray := image.NewGray(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		sRow := y * img.Stride
		dRow := y * gray.Stride
		for x := 0; x < w; x++ {
			gray.Pix[dRow+x] = img.Pix[sRow+x*4]
		}
	}
	return gray, true
}

// emitPageBackdropTagged writes ConvertRebuild backgrounds and rules as
// /Artifact while tagging every extracted non-text figure as a PDF/UA-compliant
// /Figure StructElem carrying /Alt and /BBox attributes.
func emitPageBackdropTagged(doc *Document, p *Page, res convertedPageData, opts ScanConvertOptions) error {
	// 1. Paper tint and vector rules are decorative /Artifact content.
	p.op("/Artifact BMC")
	if !isNearWhite(res.bgColor) {
		p.SetFillColor(Color{R: res.bgColor[0], G: res.bgColor[1], B: res.bgColor[2]})
		p.Rect(0, 0, res.pageW, res.pageH, Fill)
	}
	if res.rules != nil && res.rules.w > 0 && res.rules.h > 0 {
		sx := res.pageW / float64(res.rules.w)
		sy := res.pageH / float64(res.rules.h)
		drawRule := func(r detectedRule) {
			thick := float64(r.thickness)
			if r.horizontal {
				thick *= sy
			} else {
				thick *= sx
			}
			if thick < 0.5 {
				thick = 0.5
			}
			p.SetStrokeColor(r.color)
			p.SetLineWidth(thick)
			if r.horizontal {
				ym := (float64(r.y0+r.y1)/2.0 + 0.5) * sy
				p.Line(float64(r.x0)*sx, ym, float64(r.x1+1)*sx, ym)
			} else {
				xm := (float64(r.x0+r.x1)/2.0 + 0.5) * sx
				p.Line(xm, float64(r.y0)*sy, xm, float64(r.y1+1)*sy)
			}
		}
		for _, r := range res.rules.hLines {
			drawRule(r)
		}
		for _, r := range res.rules.vLines {
			drawRule(r)
		}
	}
	p.op("EMC")

	// 2. Each cropped graphic/figure is emitted with its own /Figure MCID,
	// /Alt description, and PDF bottom-left /BBox attribute.
	for fi, fig := range res.figures {
		im := fig.imgRef
		if im == nil && fig.img != nil {
			var err error
			im, err = doc.AddImage(fig.img)
			if err != nil {
				return err
			}
		}
		if im == nil {
			continue
		}
		mcid := p.nextMCID
		p.nextMCID++
		y0PDF := res.pageH - (fig.y + fig.h)
		y1PDF := res.pageH - fig.y
		if y0PDF < 0 {
			y0PDF = 0
		}
		alt := fmt.Sprintf("Figure %d on page %d", fi+1, res.report.Page+1)
		if fi < len(res.report.FiguresDetail) && strings.TrimSpace(res.report.FiguresDetail[fi].AltText) != "" {
			alt = res.report.FiguresDetail[fi].AltText
		}
		doc.structElems = append(doc.structElems, docStructElem{
			role:    "Figure",
			page:    p,
			mcid:    mcid,
			altText: alt,
			bbox:    [4]float64{fig.x, y0PDF, fig.x + fig.w, y1PDF},
			hasBBox: true,
		})
		p.op("/Figure << /MCID %d >> BDC", mcid)
		p.DrawImage(im, fig.x, fig.y, fig.w, fig.h)
		p.op("EMC")
	}
	return nil
}

// applyLayoutBBoxAndAltToStructElems attaches PDF/UA /BBox layout attributes
// on /Table containers, /Alt + /BBox attributes on /Formula leaf elements, and
// per-element /Lang BCP-47 tags on multilingual blocks whose script differs
// from the document default language.
func applyLayoutBBoxAndAltToStructElems(elems []docStructElem, paras []convParagraph, paraMCID []int, tables []ConvertedTable, formulaAltByPara map[int]string, pageH float64, docLang string) {
	if len(elems) == 0 || pageH <= 0 {
		return
	}
	mcidToPara := make(map[int]int, len(paraMCID))
	for pi, m := range paraMCID {
		if m >= 0 {
			mcidToPara[m] = pi
		}
	}
	var setChildLang func(children []docStructElem)
	setChildLang = func(children []docStructElem) {
		for ci := range children {
			if children[ci].actualText != "" && children[ci].lang == "" {
				if lg := inferBlockBCP47Lang(children[ci].actualText, docLang); lg != "" {
					children[ci].lang = lg
				}
			}
			if len(children[ci].children) > 0 {
				setChildLang(children[ci].children)
			}
		}
	}
	tIdx := 0
	for ei := range elems {
		el := &elems[ei]
		if el.actualText != "" && el.lang == "" {
			if lg := inferBlockBCP47Lang(el.actualText, docLang); lg != "" {
				el.lang = lg
			}
		}
		if len(el.children) > 0 {
			setChildLang(el.children)
		}
		switch el.role {
		case "Table":
			if tIdx < len(tables) {
				tb := tables[tIdx]
				tIdx++
				if tb.W > 0 && tb.H > 0 {
					y0PDF := math.Max(0, pageH-(tb.Y+tb.H))
					y1PDF := math.Max(y0PDF, pageH-tb.Y)
					el.bbox = [4]float64{tb.X, y0PDF, tb.X + tb.W, y1PDF}
					el.hasBBox = true
				}
			}
		case "Formula":
			if pi, ok := mcidToPara[el.mcid]; ok {
				if alt, ok2 := formulaAltByPara[pi]; ok2 && alt != "" {
					el.altText = alt
				}
				if pi < len(paras) && len(paras[pi].lines) > 0 {
					p := paras[pi]
					x0, y0, x1, y1 := p.lines[0].x0Pt, p.lines[0].y0Pt, p.lines[0].x1Pt, p.lines[0].y1Pt
					for _, l := range p.lines[1:] {
						x0 = math.Min(x0, l.x0Pt)
						y0 = math.Min(y0, l.y0Pt)
						x1 = math.Max(x1, l.x1Pt)
						y1 = math.Max(y1, l.y1Pt)
					}
					y0PDF := math.Max(0, pageH-y1)
					y1PDF := math.Max(y0PDF, pageH-y0)
					el.bbox = [4]float64{x0, y0PDF, x1, y1PDF}
					el.hasBBox = true
				}
			}
		}
	}
}

// emitPageBackdrop draws the template layer (inpainted backdrop, untouched
// scan, or rebuilt vector rules + cropped non-text figures).
func emitPageBackdrop(doc *Document, p *Page, res convertedPageData, opts ScanConvertOptions) error {
	if opts.Mode == ConvertRebuild {
		// Solid tinted background if paper isn't white.
		if !isNearWhite(res.bgColor) {
			p.SetFillColor(Color{R: res.bgColor[0], G: res.bgColor[1], B: res.bgColor[2]})
			p.Rect(0, 0, res.pageW, res.pageH, Fill)
		}
		// Draw cropped non-text visual figures (logos, banners, photos, stamps).
		for _, fig := range res.figures {
			im := fig.imgRef
			if im == nil && fig.img != nil {
				var err error
				im, err = doc.AddImage(fig.img)
				if err != nil {
					return err
				}
			}
			if im != nil {
				p.DrawImage(im, fig.x, fig.y, fig.w, fig.h)
			}
		}
		// Draw detected structural rules/borders as crisp vector lines.
		if res.rules != nil && res.rules.w > 0 && res.rules.h > 0 {
			sx := res.pageW / float64(res.rules.w)
			sy := res.pageH / float64(res.rules.h)
			drawRule := func(r detectedRule) {
				p.SetStrokeColor(r.color)
				lw := math.Max(0.5, float64(r.thickness)*math.Min(sx, sy))
				p.SetLineWidth(lw)
				if r.horizontal {
					ym := 0.5 * float64(r.y0+r.y1) * sy
					p.Line(float64(r.x0)*sx, ym, float64(r.x1+1)*sx, ym)
				} else {
					xm := 0.5 * float64(r.x0+r.x1) * sx
					p.Line(xm, float64(r.y0)*sy, xm, float64(r.y1+1)*sy)
				}
			}
			for _, r := range res.rules.hLines {
				drawRule(r)
			}
			for _, r := range res.rules.vLines {
				drawRule(r)
			}
		}
		return nil
	}

	if res.mrcLayers != nil {
		drawMRCBackdrop(p, res.mrcLayers, res.pageW, res.pageH)
		return nil
	}
	var im *Image
	var err error
	switch {
	case res.backdropRef != nil:
		im = res.backdropRef
	case len(res.backdropJPEG) > 0:
		im, err = doc.AddImageReader(bytes.NewReader(res.backdropJPEG))
	case res.backdropBitonal != nil:
		if opts.JBIG2 {
			mask, mw, mh := packBitonalMaskNRGBA(res.backdropBitonal, 128)
			if jImg, jerr := addJBIG2MaskImage(doc, mask, mw, mh); jerr == nil {
				im = &jImg
			} else {
				im, err = doc.AddImageBitonalCCITT(res.backdropBitonal, 128)
			}
		} else {
			im, err = doc.AddImageBitonalCCITT(res.backdropBitonal, 128)
		}
	case res.backdropGray != nil:
		im, err = doc.AddImage(res.backdropGray)
	case res.backdropImg != nil:
		im, err = doc.AddImage(res.backdropImg)
	default:
		return nil
	}
	if err != nil {
		return err
	}
	p.DrawImage(im, 0, 0, res.pageW, res.pageH)
	return nil
}

// emitConvertedParagraph writes one paragraph's lines into the page content
// stream with exact visual geometry, color, font style, optional Tagged PDF
// MCID markers, and full gopdf Flows() compatibility.
func emitConvertedParagraph(doc *Document, p *Page, fm *scanFontManager,
	para convParagraph, invisible, tagPDF bool) {

	if len(para.lines) == 0 {
		return
	}
	mcid := -1
	if tagPDF {
		mcid = p.nextMCID
		p.nextMCID++
		role := para.role
		if role == "" {
			role = "P"
		}
		doc.structElems = append(doc.structElems, docStructElem{
			role:       role,
			page:       p,
			mcid:       mcid,
			actualText: paragraphPlainText(para),
		})
	}
	emitConvertedParagraphWithMCID(doc, p, fm, para, invisible, tagPDF, true, mcid)
}

// emitConvertedParagraphWithMCID emits one paragraph using a pre-allocated
// nested structure-tree MCID (or /Artifact BMC when tagPDF is true and
// mcid < 0, such as for detected running headers/footers).
func emitConvertedParagraphWithMCID(doc *Document, p *Page, fm *scanFontManager,
	para convParagraph, invisible, tagPDF, emitDecorations bool, mcid int) {
	emitConvertedParagraphFull(doc, p, fm, para, invisible, tagPDF, emitDecorations, true, mcid)
}

func emitConvertedParagraphFull(doc *Document, p *Page, fm *scanFontManager,
	para convParagraph, invisible, tagPDF, emitDecorations, shapeBiDi bool, mcid int) {
	emitConvertedParagraphLinked(doc, p, fm, para, invisible, tagPDF, emitDecorations, shapeBiDi, mcid, nil)
}

// emitConvertedParagraphLinked is emitConvertedParagraphFull for a paragraph
// whose lines carry detected links (links[i] for line i). In a tagged
// paragraph, each link's text becomes a marked-content sequence of its own
// and the paragraph's structure leaf lists its pieces in order through
// Page.tagKids.
func emitConvertedParagraphLinked(doc *Document, p *Page, fm *scanFontManager,
	para convParagraph, invisible, tagPDF, emitDecorations, shapeBiDi bool, mcid int,
	links [][]lineLinkRange) {

	if len(para.lines) == 0 {
		return
	}
	if tagPDF && mcid >= 0 {
		recordTagRect(p, mcid, para)
		if hasLineLinks(links) {
			emitParagraphWithLinkTags(doc, p, fm, para, invisible, emitDecorations, shapeBiDi, mcid, links)
			return
		}
	}
	if tagPDF {
		if mcid >= 0 {
			role := para.role
			if role == "" {
				if para.inTable {
					role = "TD"
				} else {
					role = "P"
				}
			}
			p.op("/%s << /MCID %d >> BDC", role, mcid)
		} else {
			p.op("/Artifact BMC")
		}
	}

	for _, line := range para.lines {
		emitConvertedLineFull(doc, p, fm, line, para.fontSizePt, invisible, emitDecorations, shapeBiDi)
	}

	if tagPDF {
		p.op("EMC")
	}
}

func paragraphPlainText(para convParagraph) string {
	parts := make([]string, 0, len(para.lines))
	for _, l := range para.lines {
		parts = append(parts, linePlainText(l))
	}
	return strings.TrimSpace(joinWrappedLineTexts(parts))
}

// emitConvertedLine emits one visual line as a clean, contiguous BT..ET text
// object containing its styled spans. Gentle horizontal scaling (clamped to
// 88%..112%) matches the scanned line's width without distorting letterforms.
func emitConvertedLine(doc *Document, p *Page, fm *scanFontManager,
	line convLine, fontSize float64, invisible bool) {
	emitConvertedLineStyled(doc, p, fm, line, fontSize, invisible, true)
}

func emitConvertedLineStyled(doc *Document, p *Page, fm *scanFontManager,
	line convLine, fontSize float64, invisible, emitDecorations bool) {
	emitConvertedLineFull(doc, p, fm, line, fontSize, invisible, emitDecorations, true)
}

func emitConvertedLineFull(doc *Document, p *Page, fm *scanFontManager,
	line convLine, fontSize float64, invisible, emitDecorations, shapeBiDi bool) {
	emitConvertedLineTagged(doc, p, fm, line, fontSize, invisible, emitDecorations, shapeBiDi, nil)
}

// emitConvertedLineTagged emits one line. With split set, the line's link
// text gets marked content of its own (see emitParagraphWithLinkTags); it
// reports whether that happened. When it cannot (the glyphs were reordered
// or rebuilt from words), the line goes into the paragraph's current
// marked content as a whole.
func emitConvertedLineTagged(doc *Document, p *Page, fm *scanFontManager,
	line convLine, fontSize float64, invisible, emitDecorations, shapeBiDi bool,
	split *lineLinkSplit) bool {

	if len(line.spans) == 0 || fontSize <= 0 {
		return false
	}

	// Detect any superscript/subscript offsets attached to individual words.
	var scriptByWord map[int]int // wordIdx -> +1 (sup) or -1 (sub)
	if emitDecorations && len(line.decorations) > 0 && len(line.words) > 0 {
		for _, dec := range line.decorations {
			if dec.superscript {
				if scriptByWord == nil {
					scriptByWord = make(map[int]int)
				}
				scriptByWord[dec.wordIdx] = 1
			} else if dec.subscript {
				if scriptByWord == nil {
					scriptByWord = make(map[int]int)
				}
				scriptByWord[dec.wordIdx] = -1
			}
		}
	}

	// Build concrete font-resolved segments across the line (inserting real
	// ASCII space between adjacent spans so Flows()/Acrobat/pdftotext read
	// natural words cleanly).
	type seg struct {
		font     *Font
		text     string
		color    Color
		fontSize float64
		risePt   float64
	}
	var segs []seg
	naturalW := 0.0
	plainSpans := false // segs spell the spans in logical order

	fontHasGlyph := func(style fontStyleKey) func(rune) bool {
		primary := fm.fontFor(style)
		return func(r rune) bool {
			f := fm.fontForRune(primary, r)
			if f == nil || f.ttf == nil {
				return false
			}
			gid, ok := f.ttf.cmap[r]
			return ok && gid != 0
		}
	}

	// For Arabic/Hebrew RTL lines, apply contextual glyph shaping and visual
	// BiDi reordering to the emitted PDF glyphs while keeping logical Unicode
	// intact in /ActualText, Blocks, and programmatic exports.
	fullLogical := linePlainText(line)
	if shapeBiDi && len(scriptByWord) == 0 && containsStrongRTL(fullLogical) {
		uniformStyle := true
		baseStyle := line.spans[0].style
		baseColor := line.spans[0].color
		for _, sp := range line.spans[1:] {
			if sp.style != baseStyle || sp.color != baseColor {
				uniformStyle = false
				break
			}
		}
		if uniformStyle {
			visual, isRTL := shapeVisualRTLText(fullLogical, fontHasGlyph(baseStyle))
			if isRTL && visual != "" {
				for _, run := range fm.splitByFont(baseStyle, visual) {
					segs = append(segs, seg{font: run.font, text: run.text, color: baseColor, fontSize: fontSize})
					naturalW += run.font.TextWidth(run.text, fontSize)
				}
			}
		} else if isRTLBaseDirection(fullLogical) {
			// Mixed-style RTL-base line: emit spans right-to-left visually and
			// shape each RTL span contextually.
			for si := len(line.spans) - 1; si >= 0; si-- {
				sp := line.spans[si]
				txt := sp.text
				if visual, isRTL := shapeVisualRTLText(txt, fontHasGlyph(sp.style)); isRTL && visual != "" {
					txt = visual
				}
				if si < len(line.spans)-1 {
					txt = " " + txt
				}
				for _, run := range fm.splitByFont(sp.style, txt) {
					segs = append(segs, seg{font: run.font, text: run.text, color: sp.color, fontSize: fontSize})
					naturalW += run.font.TextWidth(run.text, fontSize)
				}
			}
		} else {
			// Mixed-style LTR-base line containing styled RTL spans: keep LTR
			// span emission order while shaping each embedded RTL span.
			for si, sp := range line.spans {
				txt := sp.text
				if visual, isRTL := shapeVisualRTLText(txt, fontHasGlyph(sp.style)); isRTL && visual != "" {
					txt = visual
				}
				if si > 0 {
					joined := joinSpanWords(line.spans[si-1].text, sp.text)
					if strings.HasPrefix(joined, line.spans[si-1].text+" ") {
						txt = " " + txt
					}
				}
				for _, run := range fm.splitByFont(sp.style, txt) {
					segs = append(segs, seg{font: run.font, text: run.text, color: sp.color, fontSize: fontSize})
					naturalW += run.font.TextWidth(run.text, fontSize)
				}
			}
		}
	}

	if len(segs) == 0 && len(scriptByWord) > 0 {
		for wi, wd := range line.words {
			txt := wd.text
			if shapeBiDi && containsStrongRTL(txt) {
				if visual, isRTL := shapeVisualRTLText(txt, fontHasGlyph(wd.style)); isRTL && visual != "" {
					txt = visual
				}
			}
			if wi > 0 {
				prev := line.words[wi-1].text
				joined := joinSpanWords(prev, wd.text)
				if strings.HasPrefix(joined, prev+" ") {
					txt = " " + txt
				}
			}
			sz := fontSize
			rise := 0.0
			switch scriptByWord[wi] {
			case 1:
				sz = math.Max(4.0, fontSize*0.70)
				rise = fontSize * 0.35
			case -1:
				sz = math.Max(4.0, fontSize*0.70)
				rise = -fontSize * 0.22
			}
			for _, run := range fm.splitByFont(wd.style, txt) {
				segs = append(segs, seg{font: run.font, text: run.text, color: wd.fg, fontSize: sz, risePt: rise})
				naturalW += run.font.TextWidth(run.text, sz)
			}
		}
	} else if len(segs) == 0 {
		plainSpans = true
		for si, sp := range line.spans {
			txt := sp.text
			if si > 0 {
				joined := joinSpanWords(line.spans[si-1].text, sp.text)
				if strings.HasPrefix(joined, line.spans[si-1].text+" ") {
					txt = " " + sp.text
				}
			}
			for _, run := range fm.splitByFont(sp.style, txt) {
				segs = append(segs, seg{font: run.font, text: run.text, color: sp.color, fontSize: fontSize})
				naturalW += run.font.TextWidth(run.text, fontSize)
			}
		}
	}
	if len(segs) == 0 {
		return false
	}

	// Link text can only be cut out of the glyph runs when they spell the
	// line in logical order, as the link detector measured it.
	var cuts []lineLinkRange
	if split != nil {
		var joined strings.Builder
		for _, s := range segs {
			joined.WriteString(s.text)
		}
		cuts = split.cutsFor(plainSpans, joined.String())
		if cuts == nil {
			split.ts.open()
		}
	}

	// Compute subtle Tz scaling so the line matches the scan's exact width.
	scannedW := line.x1Pt - line.x0Pt
	tz := 100.0
	if naturalW > 1 && scannedW > 1 {
		ratio := scannedW / naturalW * 100.0
		if invisible {
			// Invisible searchable overlay can scale more freely so selection
			// boxes align pixel-for-pixel over every word in the scan.
			tz = math.Max(50.0, math.Min(200.0, ratio))
		} else if math.Abs(ratio-100.0) > 3.0 {
			tz = math.Max(88.0, math.Min(112.0, ratio))
			// A line that would still be wider than the scan's is set in
			// a smaller size rather than left to run past its box: the
			// size of CJK text, whose characters fill their em, came out a
			// quarter too large, and the end of each line ran off the page,
			// where viewers and text extraction lose it.
			if ratio < 88.0 {
				k := ratio / 88.0
				for i := range segs {
					segs[i].fontSize *= k
					segs[i].risePt *= k
				}
				naturalW *= k
			}
		}
	}

	var b strings.Builder
	b.WriteString("BT ")
	if invisible {
		b.WriteString("3 Tr ")
	}
	if math.Abs(tz-100.0) > 0.5 {
		fmt.Fprintf(&b, "%s Tz ", fl(tz))
	}
	fmt.Fprintf(&b, "1 0 0 1 %s %s Tm", fl(line.x0Pt), fl(p.flip(line.baselinePt)))

	var lastFont *Font
	lastSize := -1.0
	lastRise := 0.0
	var lastColor Color
	hasColor := false

	inline := inlineTagger{ts: splitTagger(split), cuts: cuts}
	for _, s := range segs {
		if cuts != nil {
			inline.boundary(&b)
		}
		if s.font != lastFont || math.Abs(s.fontSize-lastSize) > 0.05 {
			fIdx := doc.addFont(s.font)
			fmt.Fprintf(&b, " /%s %s Tf", p.resName("F", fIdx+1), fl(s.fontSize))
			lastFont = s.font
			lastSize = s.fontSize
		}
		if math.Abs(s.risePt-lastRise) > 0.05 {
			fmt.Fprintf(&b, " %s Ts", fl(s.risePt))
			lastRise = s.risePt
		}
		if !invisible && (!hasColor || s.color != lastColor) {
			fmt.Fprintf(&b, " %s rg", s.color.components())
			lastColor = s.color
			hasColor = true
		}
		if cuts != nil {
			inline.write(&b, doc, s.font, s.text)
			continue
		}
		fmt.Fprintf(&b, " %s", encodeCleanTj(doc, s.font, s.text))
	}
	inline.close(&b)
	if math.Abs(lastRise) > 0.05 {
		b.WriteString(" 0 Ts")
	}
	if math.Abs(tz-100.0) > 0.5 {
		b.WriteString(" 100 Tz")
	}
	if invisible {
		b.WriteString(" 0 Tr")
	}
	b.WriteString(" ET")
	p.op("%s", b.String())
	if cuts != nil && !invisible && emitDecorations && len(line.decorations) > 0 {
		split.ts.open() // the strokes belong to the paragraph
	}

	// Emit crisp vector underlines & strikethrough strokes when visible.
	if !invisible && emitDecorations && len(line.decorations) > 0 {
		emitLineDecorations(p, line.decorations)
	}
	return cuts != nil
}

// encodeCleanTj encodes text as a single clean Tj operation (hex GIDs for
// embedded TTF with glyph usage recorded, or WinAnsi literal for Standard 14)
// so desktop PDF editors and gopdf.Flows() see uninterrupted editable strings.
//
// A ToUnicode CMap maps each glyph to exactly one character, so a rune with
// no glyph in any local font (.notdef, GID 0) or whose glyph already stands
// for a different rune cannot be recovered from the glyph alone: every
// missing rune would copy out as whichever missing rune came first. Such
// runes are wrapped in a /Span with /ActualText carrying the recognized
// character instead of claiming the shared glyph's ToUnicode entry.
func encodeCleanTj(doc *Document, f *Font, s string) string {
	if f.ttf == nil {
		return "(" + string(escapeString(winAnsiEncode(s))) + ") Tj"
	}
	idx := doc.addFont(f)
	usage := doc.glyphUsage(idx)
	var b strings.Builder
	b.Grow(len(s)*4 + 6)
	open := false
	for _, r := range s {
		gid := f.ttf.cmap[r]
		if prev, ok := usage[gid]; gid != 0 && (!ok || prev == r) {
			usage[gid] = r
			if !open {
				if b.Len() > 0 {
					b.WriteByte(' ')
				}
				b.WriteByte('<')
				open = true
			}
			fmt.Fprintf(&b, "%04X", gid)
			continue
		}
		if open {
			b.WriteString("> Tj")
			open = false
		}
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "/Span << /ActualText %s >> BDC <%04X> Tj EMC", pdfTextString(string(r)), gid)
	}
	if open {
		b.WriteString("> Tj")
	}
	if b.Len() == 0 {
		return "<> Tj"
	}
	return b.String()
}

// isRTLBaseDirection reports whether the first strong directional rune in s
// (per UAX #9 P2/P3) is right-to-left (Arabic/Hebrew).
func isRTLBaseDirection(s string) bool {
	for _, r := range s {
		switch classifyBidiRune(r) {
		case bidiL:
			return false
		case bidiR, bidiAL:
			return true
		}
	}
	return false
}

// transformPreservedPageBox transforms a source PDF page box (CropBox, TrimBox,
// BleedBox, ArtBox) by (-MediaBox.LLX, -MediaBox.LLY) and source page /Rotate
// into the normalized upright coordinate space created by Document.ImportPage.
func transformPreservedPageBox(b, mb Box, rotate int) Box {
	b = b.Normalized()
	mb = mb.Normalized()
	w, h := mb.Width(), mb.Height()
	if w <= 0 || h <= 0 {
		return b
	}
	ox, oy := mb.LLX, mb.LLY
	rot := ((rotate % 360) + 360) % 360
	var m matrix
	switch rot {
	case 90:
		m = matrix{0, -1, 1, 0, -oy, w + ox}
	case 180:
		m = matrix{-1, 0, 0, -1, w + ox, h + oy}
	case 270:
		m = matrix{0, 1, -1, 0, h + oy, -ox}
	default:
		m = matrix{1, 0, 0, 1, -ox, -oy}
	}
	x1, y1 := m.apply(b.LLX, b.LLY)
	x2, y2 := m.apply(b.URX, b.URY)
	return Box{LLX: x1, LLY: y1, URX: x2, URY: y2}.Normalized()
}

func applyPreservedPageBoxes(p *Page, boxes PageBoxes, rotate int) {
	if boxes.CropBox != nil {
		p.SetCropBox(transformPreservedPageBox(*boxes.CropBox, boxes.MediaBox, rotate))
	}
	if boxes.BleedBox != nil {
		p.SetBleedBox(transformPreservedPageBox(*boxes.BleedBox, boxes.MediaBox, rotate))
	}
	if boxes.TrimBox != nil {
		p.SetTrimBox(transformPreservedPageBox(*boxes.TrimBox, boxes.MediaBox, rotate))
	}
	if boxes.ArtBox != nil {
		p.SetArtBox(transformPreservedPageBox(*boxes.ArtBox, boxes.MediaBox, rotate))
	}
	if boxes.UserUnit > 0 && boxes.UserUnit != 1 {
		p.SetUserUnit(boxes.UserUnit)
	}
}

func copyOutlinesFromReader(r *Reader, doc *Document, pages []*Page, pageIndices []int) {
	cat := r.Catalog()
	if cat == nil {
		return
	}
	root, ok := r.resolve(cat["Outlines"]).(Dict)
	if !ok {
		return
	}
	srcIdxToOutIdx := make(map[int]int, len(pageIndices))
	for outIdx, srcIdx := range pageIndices {
		if _, exists := srcIdxToOutIdx[srcIdx]; !exists {
			srcIdxToOutIdx[srcIdx] = outIdx
		}
	}
	pageNumToIdx := make(map[int]int, len(pages))
	for i := 0; i < r.NumPages(); i++ {
		outIdx, kept := srcIdxToOutIdx[i]
		if !kept {
			continue
		}
		if num, ok := r.pageObjectNumber(i); ok {
			pageNumToIdx[num] = outIdx
		}
	}
	seen := make(map[int]bool)
	var walk func(parent *Outline, refVal any, depth int)
	walk = func(parent *Outline, refVal any, depth int) {
		if depth > 32 || refVal == nil {
			return
		}
		for cur := refVal; cur != nil; {
			if ref, ok := cur.(Ref); ok {
				if seen[ref.Num] {
					return
				}
				seen[ref.Num] = true
			}
			d, ok := r.resolve(cur).(Dict)
			if !ok {
				return
			}
			var title string
			if s, ok := r.resolve(d["Title"]).(String); ok {
				title = decodeTextString(s)
			}
			pageIdx, y := resolveOutlineDest(r, d, pageNumToIdx, srcIdxToOutIdx, pages)
			var node *Outline
			if title != "" && pageIdx >= 0 && pageIdx < len(pages) {
				node = doc.AddOutline(parent, title, pages[pageIdx], y)
			}
			if first := d["First"]; first != nil {
				walk(node, first, depth+1)
			}
			cur = d["Next"]
		}
	}
	walk(nil, root["First"], 0)
}

func resolveOutlineDest(r *Reader, d Dict, pageNumToIdx, srcIdxToOutIdx map[int]int, pages []*Page) (int, float64) {
	dest := d["Dest"]
	if dest == nil {
		if act, ok := r.resolve(d["A"]).(Dict); ok && r.resolve(act["S"]) == Name("GoTo") {
			dest = act["D"]
		}
	}
	arr, ok := r.resolve(dest).(Array)
	if !ok || len(arr) == 0 {
		return 0, 0
	}
	pageIdx := -1
	switch p := arr[0].(type) {
	case Ref:
		if idx, ok := pageNumToIdx[p.Num]; ok {
			pageIdx = idx
		}
	case int64:
		if idx, ok := srcIdxToOutIdx[int(p)]; ok {
			pageIdx = idx
		}
	}
	if pageIdx < 0 || pageIdx >= len(pages) {
		return -1, 0
	}
	y := 0.0
	if len(arr) >= 4 && r.resolve(arr[1]) == Name("XYZ") {
		if top, ok := toFloat(r.resolve(arr[3])); ok {
			y = pages[pageIdx].h - top
			if y < 0 {
				y = 0
			}
		}
	}
	return pageIdx, y
}

// generateAutoOutlines builds a clickable PDF bookmark hierarchy from detected
// H1 and H2 heading blocks across pages (nesting H2 items under the preceding
// H1 when present).
func generateAutoOutlines(doc *Document, pages []*Page, reports []PageConvertReport) {
	var curH1 *Outline
	for outIdx, rep := range reports {
		if outIdx >= len(pages) || pages[outIdx] == nil {
			continue
		}
		pg := pages[outIdx]
		for _, blk := range rep.Blocks {
			if blk.Role != "H1" && blk.Role != "H2" {
				continue
			}
			title := strings.TrimSpace(blk.Text)
			if title == "" {
				continue
			}
			runes := []rune(title)
			if len(runes) > 120 {
				title = string(runes[:117]) + "..."
			}
			y := math.Max(0, blk.Y-4)
			if blk.Role == "H1" {
				curH1 = doc.AddOutline(nil, title, pg, y)
			} else {
				doc.AddOutline(curH1, title, pg, y)
			}
		}
	}
}

// Keep unused import check satisfied cleanly if color package is referenced elsewhere.
var _ = color.Black
