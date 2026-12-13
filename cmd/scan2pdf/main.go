// Command scan2pdf converts scanned PDFs and scanned images (multi-page TIFF,
// PNG, JPEG, WebP, JP2, BMP, GIF, PNM) into live, PC-editable PDFs 100% locally
// — preserving the original visual look, templates, logos, colors, tables,
// borders, annotations, and paragraph flows using pure Go and local OCR.
//
// Usage:
//
//	scan2pdf scanned.pdf
//	scan2pdf scanned.tif editable.pdf
//	scan2pdf -in invoice.pdf -out invoice_editable.pdf -pdfa 2u -pdfua -docx invoice.docx -xlsx invoice.xlsx
//	scan2pdf -in ./scans_dir -out ./editable_dir -resume -watch
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/SalvioniDigitalSolutions/gopdf"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/consensus"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/localcmd"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/tesseract"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/vision"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/winocr"
)

type exportTargets struct {
	jsonOut        string
	mdOut          string
	txtOut         string
	htmlOut        string
	hocrOut        string
	altoOut        string
	epubOut        string
	docxOut        string
	xlsxOut        string
	ragOut         string
	csvDir         string
	pseudonymMapTo string
	reportOn       bool
}

type watchOptions struct {
	resume   bool
	interval time.Duration
	doneDir  string
	errorDir string
	workers  int
	quiet    bool
}

type cliConfigFile struct {
	Preset           string  `json:"preset,omitempty"`
	Mode             string  `json:"mode,omitempty"`
	OCR              string  `json:"ocr,omitempty"`
	Lang             string  `json:"lang,omitempty"`
	DPI              float64 `json:"dpi,omitempty"`
	BackdropDPI      float64 `json:"backdrop_dpi,omitempty"`
	PDFA             string  `json:"pdfa,omitempty"`
	PDFUA            *bool   `json:"pdfua,omitempty"`
	PDFUA2           *bool   `json:"pdfua2,omitempty"`
	Linearize        *bool   `json:"linearize,omitempty"`
	MRC              *bool   `json:"mrc,omitempty"`
	JBIG2            *bool   `json:"jbig2,omitempty"`
	EmbedJSON        *bool   `json:"embed_json,omitempty"`
	ExtractFigures   *bool   `json:"extract_figures,omitempty"`
	DropBlank        *bool   `json:"drop_blank,omitempty"`
	DropDuplicates   *bool   `json:"drop_duplicates,omitempty"`
	ReOCRWeak        *bool   `json:"reocr_weak,omitempty"`
	NormalizeLight   *bool   `json:"normalize_light,omitempty"`
	SuppressBleed    *bool   `json:"suppress_bleed,omitempty"`
	Descreen         *bool   `json:"descreen,omitempty"`
	OCRDigitalImages *bool   `json:"ocr_digital_images,omitempty"`
	DiagonalText     *bool   `json:"diagonal_text,omitempty"`
	Dewarp           *bool   `json:"dewarp,omitempty"`
	DewarpCurve      *bool   `json:"dewarp_curve,omitempty"`
	CleanBorders     *bool   `json:"clean_borders,omitempty"`
	SplitSpreads     *bool   `json:"split_spreads,omitempty"`
	AutoBookmarks    *bool   `json:"auto_bookmarks,omitempty"`
	StreamMedia      *bool   `json:"stream_media,omitempty"`
	RedactPII        string  `json:"redact_pii,omitempty"`
	PseudonymizePII  string  `json:"pseudonymize_pii,omitempty"`
	Title            string  `json:"title,omitempty"`
	Author           string  `json:"author,omitempty"`
	Subject          string  `json:"subject,omitempty"`
	Keywords         string  `json:"keywords,omitempty"`
	Workers          int     `json:"workers,omitempty"`
	WatchWorkers     int     `json:"watch_workers,omitempty"`
	DoneDir          string  `json:"done_dir,omitempty"`
	ErrorDir         string  `json:"error_dir,omitempty"`
}

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runContext(ctx, args)
}

func runContext(ctx context.Context, args []string) int {
	fs := flag.NewFlagSet("scan2pdf", flag.ContinueOnError)
	inPath := fs.String("in", "", "input scanned PDF, TIFF/PNG/JPEG/WebP/JP2/BMP/GIF/PNM image, or directory")
	outPath := fs.String("out", "", "output editable PDF file or directory (default: <input>_editable.pdf)")
	modeStr := fs.String("mode", "editable", "conversion mode: editable | searchable | rebuild")
	ocrBackend := fs.String("ocr", "tesseract", "local OCR backend: tesseract | vision | winocr | localcmd | consensus | auto")
	ocrPreset := fs.String("ocr-preset", "", "localcmd preset: json | paddleocr | rapidocr | surya | easyocr")
	ocrCmd := fs.String("ocr-cmd", "", "localcmd CLI command template, e.g. '/path/to/ocr {image}'")
	ocrEndpoint := fs.String("ocr-endpoint", "", "localcmd loopback-only HTTP endpoint (http://127.0.0.1:...)")
	langStr := fs.String("lang", "eng", "local OCR language(s), e.g. eng, eng+deu, or auto (auto script/language detection)")
	tessBin := fs.String("tesseract", "tesseract", "path to local tesseract binary")
	dpi := fs.Float64("dpi", 300, "render DPI for composite/multi-strip scanned pages (72..600)")
	backdropDPI := fs.Float64("backdrop-dpi", 0, "optional downsampling DPI for empty inpainted paper backdrop (0 = native DPI)")
	minConf := fs.Float64("min-conf", 0.25, "minimum OCR word confidence in 0..1")
	reviewConf := fs.Float64("review-conf", 0.65, "confidence threshold (0..1) below which words are flagged for QA review")
	bgQuality := fs.Int("bg-quality", 0, "JPEG quality 1..100 for backdrop (0 = auto lossless/CCITT/JPEG)")
	password := fs.String("password", "", "password for encrypted input PDFs")
	pages := fs.String("pages", "", "1-based page range to convert, e.g. 1-5,8,12- (default: all pages)")
	workers := fs.Int("workers", runtime.NumCPU(), "number of pages to process in parallel")
	batchSize := fs.Int("batch-size", 0, "pages decoded per bounded-memory sliding batch (0 = auto)")
	psm := fs.Int("psm", 3, "Tesseract page segmentation mode (--psm)")
	pdfaStr := fs.String("pdfa", "", "emit archival PDF/A conformance: 1b | 2b | 2u | 2a | 3b | 3u | 3a | 4 | 4f | 4e")
	pdfua := fs.Bool("pdfua", false, "emit accessible PDF/UA-1 conformance (combinable with -pdfa)")
	pdfua2 := fs.Bool("pdfua2", false, "emit accessible PDF/UA-2 (PDF 2.0) conformance")
	linearize := fs.Bool("linearize", false, "optimize output PDF into ISO 32000-1 Annex F Fast Web View byte layout")
	mrc := fs.Bool("mrc", false, "compress complex/color backdrops using 3-layer Mixed Raster Content (MRC)")
	jbig2 := fs.Bool("jbig2", false, "compress 1-bit bitonal backdrops & MRC masks using pure-Go JBIG2 arithmetic coding")
	embedJSON := fs.Bool("embed-json", false, "attach structured report.json inside the output PDF as a PDF/A-3 Associated File (/AF)")
	extractFigures := fs.Bool("extract-figures", false, "crop non-text visual figures (logos, charts, diagrams) for embedding inside -docx, -html, and -epub")
	mergeImages := fs.Bool("merge-images", false, "when -in is a directory of scanned images, merge all images in natural order into one multi-page editable PDF")
	dropBlank := fs.Bool("drop-blank", false, "automatically detect and omit empty or visually blank duplex ADF back-side pages")
	dropDuplicates := fs.Bool("drop-duplicates", false, "detect near-identical double-scanned pages via perceptual dHash and omit duplicates")
	splitBarcode := fs.String("split-barcode", "", "split multi-document PDF on QR/1D barcode separator sheets (pass prefix like 'DOC:' or '*' for any barcode)")
	splitBlank := fs.Bool("split-blank", false, "split multi-document PDF into separate files on blank separator pages")
	reocrWeak := fs.Bool("reocr-weak", false, "run 2nd-pass 2x-3x bicubic + Sauvola crop re-OCR on low-confidence words")
	normalizeLight := fs.Bool("normalize-light", false, "flatten uneven smartphone shadows and flash gradients across page interior")
	suppressBleed := fs.Bool("suppress-bleed", false, "suppress mirrored double-sided paper bleed-through ghost ink")
	descreen := fs.Bool("descreen", false, "descreen periodic halftone/newspaper dot patterns before OCR and compression")
	ocrDigitalImages := fs.Bool("ocr-digital-images", false, "OCR embedded scanned receipts/screenshots inside born-digital pages and overlay searchable text")
	diagonalText := fs.Bool("diagonal-text", false, "detect and emit arbitrary-angle diagonal text, stamps, and rotated chart labels")
	verticalCJK := fs.Bool("vertical-cjk", true, "automatically detect and group full-page vertical CJK (tategaki) columns")
	redactPII := fs.String("redact-pii", "", "permanently burn out PII after conversion: comma-separated list of all, ssn, credit_card, email, phone, iban, ip")
	redactPattern := fs.String("redact-pattern", "", "optional custom regular expression to permanently redact after conversion")
	pseudonymizePII := fs.String("pseudonymize-pii", "", "replace matching PII with reversible deterministic tokens: comma-separated list of all, ssn, credit_card, email, phone, iban, ip")
	pseudonymMap := fs.String("pseudonym-map", "", "optional path to write local JSON reversible pseudonym token mapping")
	outPassword := fs.String("out-password", "", "encrypt converted output PDF with AES-256 user password")
	ownerPassword := fs.String("owner-password", "", "optional owner password for encrypted output PDF (defaults to -out-password)")
	signCert := fs.String("sign-cert", "", "path to PEM X.509 certificate for PKCS#7/PAdES digital signing")
	signKey := fs.String("sign-key", "", "path to PEM private key for PKCS#7/PAdES digital signing")
	signReason := fs.String("sign-reason", "", "optional digital signature reason string")
	signLocation := fs.String("sign-location", "", "optional digital signature location string")
	metaTitle := fs.String("title", "", "override output PDF /Info Title")
	metaAuthor := fs.String("author", "", "override output PDF /Info Author")
	metaSubject := fs.String("subject", "", "override output PDF /Info Subject")
	metaKeywords := fs.String("keywords", "", "override output PDF /Info Keywords")
	configPath := fs.String("config", "", "path to local JSON config file supplying default CLI options")
	presetName := fs.String("preset", "", "named workflow preset: archive | fast | rag | legal")
	tocLinks := fs.Bool("toc-links", true, "detect scanned Table of Contents entries and attach clickable internal /GoTo links")
	footnoteLinks := fs.Bool("footnote-links", true, "attach clickable internal links from body footnote markers to bottom-of-page /Note blocks")
	bestEffort := fs.Bool("best-effort", false, "keep converting remaining pages on per-page errors/panics (fallback preserves original page)")
	autoBookmarks := fs.Bool("auto-bookmarks", false, "generate clickable PDF bookmarks from detected H1/H2 headings when source PDF has none")
	dewarp := fs.Bool("dewarp", false, "apply 4-point projective perspective dewarping for angled smartphone photos")
	dewarpCurve := fs.Bool("dewarp-curve", false, "apply 3D cylindrical book-page curve dewarping for arched book spines")
	cleanBorders := fs.Bool("clean-borders", false, "remove black flatbed scan borders, binder punch holes, and spine gutter shadows")
	splitSpreads := fs.Bool("split-spreads", false, "detect and split landscape 2-up book/magazine spreads into individual upright pages")
	highlightLowConf := fs.Bool("highlight-low-conf", false, "attach yellow PDF highlight review annotations on low-confidence OCR words")
	streamMedia := fs.Bool("stream-media", false, "spool compressed backdrops to a temp file for O(1) RAM on ultra-large archives")
	checkpointDir := fs.String("checkpoint-dir", "", "directory for atomic per-page checkpoints to resume interrupted huge PDFs mid-file")
	skipSigned := fs.Bool("skip-signed", false, "skip converting source PDFs carrying cryptographic digital signatures")
	resume := fs.Bool("resume", false, "skip already-converted valid PDFs when batch-converting a directory")
	watch := fs.Bool("watch", false, "watch input directory continuously as a local hot-folder until interrupted")
	watchInterval := fs.Duration("watch-interval", 2*time.Second, "polling interval for -watch hot-folder mode")
	watchWorkers := fs.Int("watch-workers", 1, "number of files to process concurrently in -watch hot-folder mode")
	doneDir := fs.String("done-dir", "", "optional directory to move successfully processed source files in batch/-watch mode")
	errorDir := fs.String("error-dir", "", "optional directory to quarantine failed source files in batch/-watch mode")
	deskew := fs.Bool("deskew", true, "automatically detect and correct page skew")
	autoRotate := fs.Bool("autorotate", true, "automatically detect and correct 90/180/270 rotation")
	embedFonts := fs.Bool("embed-fonts", true, "embed local system TTF/OTF fonts with full editable ASCII/Latin repertoire")
	preserveDigital := fs.Bool("preserve-digital", true, "keep born-digital pages untouched byte-for-byte")
	preserveHybrid := fs.Bool("preserve-hybrid", true, "preserve original digital text, vectors, and links losslessly on hybrid pages")
	preserveAnnots := fs.Bool("preserve-annots", true, "preserve existing markup/sticky-note/link annotations on converted scanned pages")
	detectTables := fs.Bool("tables", true, "detect tables and keep cell flows column-isolated")
	detectForms := fs.Bool("forms", false, "detect scanned blanks/checkboxes and add interactive form fields")
	detectLinks := fs.Bool("detect-links", true, "detect URLs/emails and attach clickable PDF link annotations")
	verticalMargins := fs.Bool("vertical-margins", true, "detect, OCR, inpaint, and emit sideways 90°/270° vertical margin labels")
	runningHF := fs.Bool("running-hf", true, "detect repeating running headers/footers on 3+ page docs and tag as /Artifact")
	extractKV := fs.Bool("key-values", true, "extract structured key-value metadata pairs into JSON report")
	decorations := fs.Bool("decorations", true, "detect and emit vector underlines, strikethroughs, and superscript/subscript offsets")
	bidiShaping := fs.Bool("bidi", true, "shape Arabic contextual glyphs and Hebrew/Arabic BiDi visual order while preserving logical /ActualText")
	stripWatermarks := fs.Bool("strip-watermarks", true, "separate colored stamps and translucent watermarks on the OCR copy only")
	bitonalCCITT := fs.Bool("bitonal-ccitt", true, "compress clean bitonal/monochrome backdrops using 1-bit CCITT Group 4")
	detectBarcodes := fs.Bool("barcodes", true, "decode 1D barcodes (Code 39/128, EAN-13/UPC-A) and 2D QR codes")
	detectMath := fs.Bool("math", true, "detect display mathematical formulas and emit /Formula tags with LaTeX")
	mathOCRCmd := fs.String("math-ocr-cmd", "", "optional local CLI command (e.g. pix2tex) for cropped math formula LaTeX recognition")
	detectFootnotes := fs.Bool("footnotes", true, "detect and link bottom-of-page footnotes (/Note) and table/figure captions (/Caption)")
	tagPDF := fs.Bool("tag", true, "emit Tagged PDF structure tree (/StructTreeRoot) and /Lang")
	verify := fs.Bool("verify", true, "read back output PDF to verify 0 errors and Flow editability")
	reportFlag := fs.Bool("report", false, "print detailed per-page conversion report")
	jsonReport := fs.String("json-report", "", "write structured JSON layout/tables/forms/barcodes/formulas report to path (or '-' for stdout)")
	markdownOut := fs.String("markdown", "", "write clean GitHub-Flavored Markdown export to path (or '-' for stdout)")
	txtOut := fs.String("txt", "", "write clean plain-text export to path (or '-' for stdout)")
	htmlOut := fs.String("html", "", "write standalone semantic HTML5 export to path (or '-' for stdout)")
	hocrOut := fs.String("hocr", "", "write W3C hOCR 1.2 word-coordinate XHTML export to path (or '-' for stdout)")
	altoOut := fs.String("alto", "", "write Library of Congress ALTO XML v4 export to path (or '-' for stdout)")
	epubOut := fs.String("epub", "", "write pure-Go EPUB 3 reflowable e-book (.epub) export to path")
	docxOut := fs.String("docx", "", "write native OOXML Word (.docx) export to path")
	xlsxOut := fs.String("xlsx", "", "write multi-sheet OOXML Excel (.xlsx) workbook export to path")
	ragOut := fs.String("rag-jsonl", "", "write RAG/LLM-ready section-aware JSONL chunks to path (or '-' for stdout)")
	csvTablesDir := fs.String("csv-tables", "", "write every detected table as CSV files inside directory")
	quiet := fs.Bool("quiet", false, "suppress progress output")

	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, "scan2pdf — 100%% local Scanned PDF & Image to PC Editable PDF converter\n\n")
		fmt.Fprintf(os.Stderr, "Usage:\n  scan2pdf [flags] [input.pdf|input.tif|input.png|input.jpg|input.webp|input.jp2|input.bmp|input.gif|input.pnm|dir [output.pdf|dir]]\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	// Track which flags were explicitly set on the CLI so -config / -preset
	// provide defaults without overriding explicit command-line flags.
	explicitFlags := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicitFlags[f.Name] = true })

	// Load optional JSON config file first so it may declare a preset, then
	// apply defaults in strict precedence order:
	//   built-in defaults < -preset < -config < explicit CLI flags.
	var cfg *cliConfigFile
	if strings.TrimSpace(*configPath) != "" {
		rawCfg, cerr := os.ReadFile(*configPath)
		if cerr != nil {
			fmt.Fprintf(os.Stderr, "error reading -config %s: %v\n", *configPath, cerr)
			return 2
		}
		var parsed cliConfigFile
		if jerr := json.Unmarshal(rawCfg, &parsed); jerr != nil {
			fmt.Fprintf(os.Stderr, "error parsing -config %s: %v\n", *configPath, jerr)
			return 2
		}
		cfg = &parsed
		if !explicitFlags["preset"] && cfg.Preset != "" {
			*presetName = cfg.Preset
		}
	}

	// Apply named preset defaults BEFORE -config defaults so -config values
	// override -preset, while explicit CLI flags override both.
	if err := applyPresetDefaults(*presetName, cfg, explicitFlags,
		dpi, backdropDPI, pdfaStr, pdfua, pdfua2,
		embedJSON, autoBookmarks, linearize, cleanBorders,
		extractFigures, dropBlank, dropDuplicates, reocrWeak, skipSigned); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 2
	}

	if cfg != nil {
		applyCLIConfigDefaults(cfg, explicitFlags,
			modeStr, ocrBackend, langStr, dpi, backdropDPI, pdfaStr, pdfua, pdfua2,
			linearize, mrc, jbig2, embedJSON, extractFigures, dropBlank, dropDuplicates,
			reocrWeak, normalizeLight, suppressBleed, descreen, ocrDigitalImages, diagonalText,
			dewarp, dewarpCurve, cleanBorders, splitSpreads, autoBookmarks, streamMedia,
			redactPII, pseudonymizePII, metaTitle, metaAuthor, metaSubject, metaKeywords,
			workers, watchWorkers, doneDir, errorDir)
	}

	// Support simple positional arguments: scan2pdf input [output].
	pos := fs.Args()
	if *inPath == "" && len(pos) >= 1 {
		*inPath = pos[0]
	}
	if *outPath == "" && len(pos) >= 2 {
		*outPath = pos[1]
	}
	if *inPath == "" {
		fs.Usage()
		return 2
	}

	var mode gopdf.ConvertMode
	switch strings.ToLower(strings.TrimSpace(*modeStr)) {
	case "editable", "edit", "":
		mode = gopdf.ConvertEditable
	case "searchable", "search", "overlay":
		mode = gopdf.ConvertSearchable
	case "rebuild", "clean", "vector":
		mode = gopdf.ConvertRebuild
	default:
		fmt.Fprintf(os.Stderr, "error: unknown -mode %q (want editable, searchable, or rebuild)\n", *modeStr)
		return 2
	}

	var pdfa gopdf.PDFAConformance
	switch strings.ToUpper(strings.TrimSpace(*pdfaStr)) {
	case "":
	case "1B", "PDFA-1B", "PDF/A-1B":
		pdfa = gopdf.PDFA1b
	case "2B", "PDFA-2B", "PDF/A-2B":
		pdfa = gopdf.PDFA2b
	case "2U", "PDFA-2U", "PDF/A-2U":
		pdfa = gopdf.PDFA2u
	case "2A", "PDFA-2A", "PDF/A-2A":
		pdfa = gopdf.PDFA2a
	case "3B", "PDFA-3B", "PDF/A-3B":
		pdfa = gopdf.PDFA3b
	case "3U", "PDFA-3U", "PDF/A-3U":
		pdfa = gopdf.PDFA3u
	case "3A", "PDFA-3A", "PDF/A-3A":
		pdfa = gopdf.PDFA3a
	case "4", "PDFA-4", "PDF/A-4":
		pdfa = gopdf.PDFA4
	case "4F", "PDFA-4F", "PDF/A-4F":
		pdfa = gopdf.PDFA4f
	case "4E", "PDFA-4E", "PDF/A-4E":
		pdfa = gopdf.PDFA4e
	default:
		fmt.Fprintf(os.Stderr, "error: unknown -pdfa %q (want 1b, 2b, 2u, 2a, 3b, 3u, 3a, 4, 4f, or 4e)\n", *pdfaStr)
		return 2
	}

	var piiOpts *gopdf.PIIRedactOptions
	if strings.TrimSpace(*redactPII) != "" || strings.TrimSpace(*redactPattern) != "" {
		var types []string
		for _, part := range strings.Split(*redactPII, ",") {
			if t := strings.TrimSpace(part); t != "" {
				types = append(types, t)
			}
		}
		var pats []string
		if p := strings.TrimSpace(*redactPattern); p != "" {
			pats = append(pats, p)
		}
		piiOpts = &gopdf.PIIRedactOptions{
			BuiltinTypes: types,
			Patterns:     pats,
		}
	}

	var pseudoOpts *gopdf.PIIPseudonymizeOptions
	if strings.TrimSpace(*pseudonymizePII) != "" {
		var types []string
		for _, part := range strings.Split(*pseudonymizePII, ",") {
			if t := strings.TrimSpace(part); t != "" {
				types = append(types, t)
			}
		}
		pseudoOpts = &gopdf.PIIPseudonymizeOptions{
			BuiltinTypes: types,
		}
	}

	var outEnc *gopdf.ScanEncryptionOptions
	if *outPassword != "" || *ownerPassword != "" {
		own := *ownerPassword
		if own == "" {
			own = *outPassword
		}
		outEnc = &gopdf.ScanEncryptionOptions{
			UserPassword:  *outPassword,
			OwnerPassword: own,
			Permissions:   gopdf.AllowAll,
			Method:        gopdf.AES256,
		}
	}

	var signOpts *gopdf.ScanSignOptions
	if *signCert != "" || *signKey != "" {
		if *signCert == "" || *signKey == "" {
			fmt.Fprintf(os.Stderr, "error: -sign-cert and -sign-key must both be provided\n")
			return 2
		}
		signOpts = &gopdf.ScanSignOptions{
			CertPath: *signCert,
			KeyPath:  *signKey,
			Reason:   *signReason,
			Location: *signLocation,
		}
	}

	var metaOverride *gopdf.MetadataOverride
	if *metaTitle != "" || *metaAuthor != "" || *metaSubject != "" || *metaKeywords != "" {
		metaOverride = &gopdf.MetadataOverride{
			Title:    *metaTitle,
			Author:   *metaAuthor,
			Subject:  *metaSubject,
			Keywords: *metaKeywords,
		}
	}

	langs := splitLanguages(*langStr)
	autoLang := hasAutoLang(langs)
	docLang := primaryBCP47(langs)

	// -dpi is the render DPI of composite pages, not the scan's: the
	// converter tells tesseract each page's own resolution.
	ocrEngine, ocrErr := buildOCREngine(*ocrBackend, *tessBin, *ocrPreset, *ocrCmd, *ocrEndpoint, langs, *psm, 0, *autoRotate, autoLang)
	if ocrEngine == nil && *ocrBackend != "tesseract" && *ocrBackend != "auto" {
		fmt.Fprintf(os.Stderr, "error: %v\n", ocrErr)
		return 2
	}
	if closer, ok := ocrEngine.(io.Closer); ok {
		defer closer.Close()
	}

	opts := gopdf.ScanConvertOptions{
		Mode:                    mode,
		OCR:                     ocrEngine,
		DPI:                     *dpi,
		BackdropDPI:             *backdropDPI,
		MinConfidence:           *minConf,
		ReviewConfidence:        *reviewConf,
		BackgroundQuality:       *bgQuality,
		Language:                docLang,
		Workers:                 *workers,
		PageRange:               *pages,
		BestEffort:              *bestEffort,
		BatchSize:               *batchSize,
		GenerateOutlines:        *autoBookmarks,
		PDFA:                    pdfa,
		PDFUA:                   *pdfua,
		PDFUA2:                  *pdfua2,
		Linearize:               *linearize,
		MRC:                     *mrc,
		JBIG2:                   *jbig2,
		Password:                *password,
		EmbedStructuredData:     *embedJSON,
		ExtractFigures:          *extractFigures || *docxOut != "" || *htmlOut != "" || *epubOut != "",
		DropBlankPages:          *dropBlank,
		DropDuplicatePages:      *dropDuplicates,
		NormalizeIllumination:   *normalizeLight,
		SuppressBleedThrough:    *suppressBleed,
		DescreenHalftone:        *descreen,
		ReOCRWeakWords:          *reocrWeak,
		OCRDigitalImages:        *ocrDigitalImages,
		DetectDiagonalText:      *diagonalText,
		RedactPII:               piiOpts,
		PseudonymizePII:         pseudoOpts,
		OutputEncryption:        outEnc,
		Sign:                    signOpts,
		MetadataOverride:        metaOverride,
		StreamMedia:             *streamMedia,
		DewarpPerspective:       *dewarp,
		DewarpCurve:             *dewarpCurve,
		CleanBorders:            *cleanBorders,
		SplitSpreads:            *splitSpreads,
		HighlightLowConfidence:  *highlightLowConf,
		DetectForms:             *detectForms,
		MathOCRCmd:              *mathOCRCmd,
		SkipSigned:              *skipSigned,
		CheckpointDir:           *checkpointDir,
		NoDeskew:                !*deskew,
		NoAutoRotate:            !*autoRotate,
		NoEmbedFonts:            !*embedFonts,
		NoPreserveDigital:       !*preserveDigital,
		NoDetectTables:          !*detectTables,
		NoTagPDF:                !*tagPDF,
		NoVerify:                !*verify,
		NoDetectLinks:           !*detectLinks,
		NoVerticalMargins:       !*verticalMargins,
		NoPreserveHybridVectors: !*preserveHybrid,
		NoRunningHeaderFooter:   !*runningHF,
		NoExtractKeyValues:      !*extractKV,
		NoTextDecorations:       !*decorations,
		NoBiDiShaping:           !*bidiShaping,
		NoStripWatermarks:       !*stripWatermarks,
		NoBitonalCCITT:          !*bitonalCCITT,
		NoDetectBarcodes:        !*detectBarcodes,
		NoDetectMath:            !*detectMath,
		NoDetectFootnotes:       !*detectFootnotes,
		NoPreserveAnnotations:   !*preserveAnnots,
		NoToCLinks:              !*tocLinks,
		NoFootnoteLinks:         !*footnoteLinks,
		NoVerticalCJK:           !*verticalCJK,
	}

	baseExports := exportTargets{
		jsonOut:        *jsonReport,
		mdOut:          *markdownOut,
		txtOut:         *txtOut,
		htmlOut:        *htmlOut,
		hocrOut:        *hocrOut,
		altoOut:        *altoOut,
		epubOut:        *epubOut,
		docxOut:        *docxOut,
		xlsxOut:        *xlsxOut,
		ragOut:         *ragOut,
		csvDir:         *csvTablesDir,
		pseudonymMapTo: *pseudonymMap,
		reportOn:       *reportFlag,
	}

	wOpts := watchOptions{
		resume:   *resume,
		interval: *watchInterval,
		doneDir:  *doneDir,
		errorDir: *errorDir,
		workers:  *watchWorkers,
		quiet:    *quiet,
	}

	fi, err := os.Stat(*inPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}

	if fi.IsDir() {
		if *mergeImages {
			dst := *outPath
			if dst == "" {
				dst = strings.TrimRight(*inPath, string(filepath.Separator)) + "_merged_editable.pdf"
			}
			if err := mergeImagesDir(ctx, *inPath, dst, opts, ocrErr, baseExports, *quiet); err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				return 1
			}
			return 0
		}
		outDir := *outPath
		if outDir == "" {
			outDir = strings.TrimRight(*inPath, string(filepath.Separator)) + "_editable"
		}
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			fmt.Fprintf(os.Stderr, "error creating output directory: %v\n", err)
			return 1
		}
		if *watch {
			return runWatchDir(ctx, *inPath, outDir, *password, opts, ocrErr, baseExports, wOpts)
		}
		return runBatchDir(ctx, *inPath, outDir, *password, opts, ocrErr, baseExports, wOpts)
	}

	if *watch {
		fmt.Fprintf(os.Stderr, "error: -watch requires -in to be a directory\n")
		return 2
	}

	// Multi-document ADF batch splitting on barcode/QR or blank separator sheets.
	if strings.TrimSpace(*splitBarcode) != "" || *splitBlank {
		outDir := *outPath
		if outDir == "" {
			ext := filepath.Ext(*inPath)
			outDir = strings.TrimSuffix(*inPath, ext) + "_split"
		}
		prefix := strings.TrimSpace(*splitBarcode)
		splitOnBC := prefix != ""
		if prefix == "*" {
			prefix = ""
		}
		parts, serr := gopdf.SplitScannedFileContext(ctx, *inPath, outDir, opts, gopdf.SplitDocumentOptions{
			SplitOnBarcode: splitOnBC,
			BarcodePrefix:  prefix,
			SplitOnBlank:   *splitBlank,
		})
		if serr != nil {
			fmt.Fprintf(os.Stderr, "error splitting %s: %v\n", *inPath, serr)
			return 1
		}
		if !*quiet {
			fmt.Fprintf(os.Stderr, "Split %s into %d document(s) -> %s\n", *inPath, len(parts), outDir)
			for _, pt := range parts {
				fmt.Fprintf(os.Stderr, "  %s (%d pages, sep=%q)\n", pt.Name, pt.PageCount, pt.SeparatorValue)
			}
		}
		return 0
	}

	dst := *outPath
	if dst == "" {
		ext := filepath.Ext(*inPath)
		base := strings.TrimSuffix(*inPath, ext)
		dst = base + "_editable.pdf"
	}
	if err := convertOne(ctx, *inPath, dst, *password, opts, ocrErr, baseExports, *quiet); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func isSupportedBatchInput(name string) bool {
	if strings.EqualFold(filepath.Ext(name), ".pdf") {
		return true
	}
	return gopdf.IsSupportedScanImagePath(name)
}

func perFileExports(base exportTargets, dstPDF, baseNoExt string) exportTargets {
	stem := strings.TrimSuffix(dstPDF, filepath.Ext(dstPDF))
	out := exportTargets{reportOn: base.reportOn}
	if base.jsonOut != "" && base.jsonOut != "-" {
		out.jsonOut = stem + ".json"
	}
	if base.mdOut != "" && base.mdOut != "-" {
		out.mdOut = stem + ".md"
	}
	if base.txtOut != "" && base.txtOut != "-" {
		out.txtOut = stem + ".txt"
	}
	if base.htmlOut != "" && base.htmlOut != "-" {
		out.htmlOut = stem + ".html"
	}
	if base.hocrOut != "" && base.hocrOut != "-" {
		out.hocrOut = stem + ".hocr"
	}
	if base.altoOut != "" && base.altoOut != "-" {
		out.altoOut = stem + ".alto.xml"
	}
	if base.epubOut != "" {
		out.epubOut = stem + ".epub"
	}
	if base.docxOut != "" {
		out.docxOut = stem + ".docx"
	}
	if base.xlsxOut != "" {
		out.xlsxOut = stem + ".xlsx"
	}
	if base.ragOut != "" && base.ragOut != "-" {
		out.ragOut = stem + ".jsonl"
	}
	if base.pseudonymMapTo != "" {
		out.pseudonymMapTo = stem + ".pseudonyms.json"
	}
	if base.csvDir != "" {
		out.csvDir = filepath.Join(base.csvDir, baseNoExt)
	}
	return out
}

func moveProcessedInput(src, targetDir string) error {
	if targetDir == "" {
		return nil
	}
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return fmt.Errorf("creating directory %s: %w", targetDir, err)
	}
	// os.Rename replaces an existing file, so a later input with the same
	// name (routine in -watch hot folders) would destroy the archived
	// original of the earlier one. Pick the first free name instead.
	base := filepath.Base(src)
	ext := filepath.Ext(base)
	dst := filepath.Join(targetDir, base)
	for n := 2; ; n++ {
		if _, err := os.Lstat(dst); os.IsNotExist(err) {
			break
		}
		dst = filepath.Join(targetDir, fmt.Sprintf("%s_%d%s", strings.TrimSuffix(base, ext), n, ext))
	}
	if err := os.Rename(src, dst); err == nil {
		return nil
	}
	// Fallback for cross-device moves: stream copy to temp file in destination
	// dir, preserve mode, sync, atomic rename, then remove source.
	return copyFileAtomicAndRemove(src, dst)
}

func copyFileAtomicAndRemove(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	fi, err := in.Stat()
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(dst), ".scan2pdf-move-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, fi.Mode().Perm()); err != nil {
		return err
	}
	if err := in.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanupTmp = false
	if err := os.Remove(src); err != nil {
		return fmt.Errorf("copied to %s but failed to remove source %s: %w", dst, src, err)
	}
	return nil
}

func resolveBatchOutput(outDir, filename string, stemCounts map[string]int, usedDst map[string]bool) (string, string) {
	ext := filepath.Ext(filename)
	baseNoExt := strings.TrimSuffix(filename, ext)
	stem := baseNoExt
	if stemCounts[strings.ToLower(baseNoExt)] > 1 {
		extTag := strings.ToLower(strings.TrimPrefix(ext, "."))
		if extTag != "" {
			stem = baseNoExt + "_" + extTag
		}
	}
	candidate := filepath.Join(outDir, stem+".pdf")
	if usedDst != nil {
		key := strings.ToLower(candidate)
		if usedDst[key] {
			origStem := stem
			for n := 2; ; n++ {
				stem = fmt.Sprintf("%s_%d", origStem, n)
				candidate = filepath.Join(outDir, stem+".pdf")
				key = strings.ToLower(candidate)
				if !usedDst[key] {
					break
				}
			}
		}
		usedDst[key] = true
	}
	return candidate, stem
}

func outputPasswordFor(opts gopdf.ScanConvertOptions) string {
	if opts.OutputEncryption == nil {
		return ""
	}
	if opts.OutputEncryption.UserPassword != "" {
		return opts.OutputEncryption.UserPassword
	}
	return opts.OutputEncryption.OwnerPassword
}

func runBatchDir(ctx context.Context, inDir, outDir, password string, opts gopdf.ScanConvertOptions,
	ocrErr error, baseExports exportTargets, wOpts watchOptions) int {

	entries, err := os.ReadDir(inDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error reading directory: %v\n", err)
		return 1
	}

	stemCounts := make(map[string]int)
	for _, e := range entries {
		if e.IsDir() || !isSupportedBatchInput(e.Name()) {
			continue
		}
		baseNoExt := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
		stemCounts[strings.ToLower(baseNoExt)]++
	}
	usedDst := make(map[string]bool)
	outPass := outputPasswordFor(opts)

	converted, skipped, failed := 0, 0, 0
	for _, e := range entries {
		if ctx.Err() != nil {
			fmt.Fprintf(os.Stderr, "interrupted: %v\n", ctx.Err())
			return 130
		}
		if e.IsDir() || !isSupportedBatchInput(e.Name()) {
			continue
		}
		src := filepath.Join(inDir, e.Name())
		dst, outStem := resolveBatchOutput(outDir, e.Name(), stemCounts, usedDst)
		if wOpts.resume && isValidConvertedOutput(dst, outPass) {
			skipped++
			if !wOpts.quiet {
				fmt.Fprintf(os.Stderr, "  skipping already-converted %s\n", dst)
			}
			continue
		}
		exp := perFileExports(baseExports, dst, outStem)
		if err := convertOne(ctx, src, dst, password, opts, ocrErr, exp, wOpts.quiet); err != nil {
			if ctx.Err() != nil || errors.Is(err, context.Canceled) {
				fmt.Fprintf(os.Stderr, "interrupted: %v\n", err)
				return 130
			}
			fmt.Fprintf(os.Stderr, "error converting %s: %v\n", src, err)
			if merr := moveProcessedInput(src, wOpts.errorDir); merr != nil {
				fmt.Fprintf(os.Stderr, "warning: moving %s to error-dir: %v\n", src, merr)
			}
			failed++
		} else {
			if merr := moveProcessedInput(src, wOpts.doneDir); merr != nil {
				fmt.Fprintf(os.Stderr, "warning: moving %s to done-dir: %v\n", src, merr)
			}
			converted++
		}
	}
	if !wOpts.quiet {
		if skipped > 0 {
			fmt.Fprintf(os.Stderr, "batch complete: %d converted, %d skipped (resumed), %d failed\n", converted, skipped, failed)
		} else {
			fmt.Fprintf(os.Stderr, "batch complete: %d converted, %d failed\n", converted, failed)
		}
	}
	if failed > 0 {
		return 1
	}
	return 0
}

type fileFingerprint struct {
	size    int64
	modUnix int64
}

// runWatchDir continuously monitors inDir for newly dropped PDF/image files,
// waits until each file's size & mtime stabilize across consecutive polls,
// processes files concurrently up to wOpts.workers, and optionally archives
// processed inputs into wOpts.doneDir or quarantines failures into wOpts.errorDir.
func runWatchDir(ctx context.Context, inDir, outDir, password string, opts gopdf.ScanConvertOptions,
	ocrErr error, baseExports exportTargets, wOpts watchOptions) int {

	interval := wOpts.interval
	if interval <= 0 {
		interval = 2 * time.Second
	}
	maxConc := wOpts.workers
	if maxConc < 1 {
		maxConc = 1
	}
	if !wOpts.quiet {
		fmt.Fprintf(os.Stderr, "watching %s -> %s (interval %s, workers %d; Ctrl+C to stop)\n", inDir, outDir, interval, maxConc)
	}
	outPass := outputPasswordFor(opts)

	var mu sync.Mutex
	seenPending := make(map[string]fileFingerprint)
	processed := make(map[string]fileFingerprint)
	inFlightSrc := make(map[string]bool)
	inFlightDst := make(map[string]bool)
	sem := make(chan struct{}, maxConc)
	var wg sync.WaitGroup

	pollOnce := func() {
		entries, err := os.ReadDir(inDir)
		if err != nil {
			if !wOpts.quiet {
				fmt.Fprintf(os.Stderr, "watch error reading %s: %v\n", inDir, err)
			}
			return
		}
		stemCounts := make(map[string]int)
		for _, e := range entries {
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") || !isSupportedBatchInput(e.Name()) {
				continue
			}
			baseNoExt := strings.TrimSuffix(e.Name(), filepath.Ext(e.Name()))
			stemCounts[strings.ToLower(baseNoExt)]++
		}
		for _, e := range entries {
			if ctx.Err() != nil {
				return
			}
			if e.IsDir() || strings.HasPrefix(e.Name(), ".") || !isSupportedBatchInput(e.Name()) {
				continue
			}
			name := e.Name()
			src := filepath.Join(inDir, name)
			info, err := e.Info()
			if err != nil || info.Size() == 0 {
				continue
			}
			fp := fileFingerprint{size: info.Size(), modUnix: info.ModTime().UnixNano()}
			mu.Lock()
			if inFlightSrc[name] {
				mu.Unlock()
				continue
			}
			if prev, ok := processed[name]; ok && prev == fp {
				mu.Unlock()
				continue
			}
			if prevPend, ok := seenPending[name]; !ok || prevPend != fp {
				seenPending[name] = fp
				mu.Unlock()
				continue
			}
			dst, outStem := resolveBatchOutput(outDir, name, stemCounts, nil)
			dstKey := strings.ToLower(dst)
			if inFlightDst[dstKey] {
				// Another file with the same output destination is currently in flight.
				// Disambiguate non-PDF extensions if possible; otherwise defer to next poll.
				ext := filepath.Ext(name)
				if !strings.EqualFold(ext, ".pdf") {
					extTag := strings.ToLower(strings.TrimPrefix(ext, "."))
					baseNoExt := strings.TrimSuffix(name, ext)
					if extTag != "" {
						altStem := baseNoExt + "_" + extTag
						altDst := filepath.Join(outDir, altStem+".pdf")
						altKey := strings.ToLower(altDst)
						if !inFlightDst[altKey] {
							dst = altDst
							outStem = altStem
							dstKey = altKey
						}
					}
				}
				if inFlightDst[dstKey] {
					mu.Unlock()
					continue
				}
			}
			delete(seenPending, name)
			if wOpts.resume && isValidConvertedOutput(dst, outPass) {
				processed[name] = fp
				mu.Unlock()
				if !wOpts.quiet {
					fmt.Fprintf(os.Stderr, "  [watch] skipping already-converted %s\n", dst)
				}
				continue
			}
			inFlightSrc[name] = true
			inFlightDst[dstKey] = true
			mu.Unlock()

			exp := perFileExports(baseExports, dst, outStem)
			wg.Add(1)
			go func() {
				defer wg.Done()
				var acquired bool
				var recordProcessed bool
				defer func() {
					if acquired {
						<-sem
					}
					mu.Lock()
					delete(inFlightSrc, name)
					delete(inFlightDst, dstKey)
					if recordProcessed {
						processed[name] = fp
					}
					mu.Unlock()
				}()

				if ctx.Err() != nil {
					return
				}
				select {
				case sem <- struct{}{}:
					acquired = true
				case <-ctx.Done():
					return
				}
				if ctx.Err() != nil {
					return
				}

				if err := convertOne(ctx, src, dst, password, opts, ocrErr, exp, wOpts.quiet); err != nil {
					if ctx.Err() != nil || errors.Is(err, context.Canceled) {
						return
					}
					fmt.Fprintf(os.Stderr, "[watch] error converting %s: %v\n", src, err)
					if merr := moveProcessedInput(src, wOpts.errorDir); merr != nil {
						fmt.Fprintf(os.Stderr, "[watch] warning: moving %s to error-dir: %v\n", src, merr)
					}
					recordProcessed = true
					return
				}
				if merr := moveProcessedInput(src, wOpts.doneDir); merr != nil {
					fmt.Fprintf(os.Stderr, "[watch] warning: moving %s to done-dir: %v\n", src, merr)
				}
				recordProcessed = true
			}()
		}
	}

	pollOnce()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return 0
		case <-ticker.C:
			pollOnce()
		}
	}
}

func buildOCREngine(backend, tessBin, preset, cmdStr, endpoint string, langs []string, psm, dpi int, autoRotate, autoLang bool) (gopdf.OCREngine, error) {
	newTess := func() (*tesseract.Engine, error) {
		return tesseract.New(tesseract.Options{
			Binary:            tessBin,
			Languages:         langs,
			PageSegMode:       psm,
			DPI:               dpi,
			DetectOrientation: autoRotate,
			AutoLanguage:      autoLang,
		})
	}
	newVis := func() (*vision.Engine, error) {
		var vLangs []string
		if !autoLang {
			vLangs = langs
		}
		return vision.New(vision.Options{
			Languages: vLangs,
		})
	}
	newWin := func() (*winocr.Engine, error) {
		var wLangs []string
		if !autoLang {
			wLangs = langs
		}
		return winocr.New(winocr.Options{
			Languages: wLangs,
		})
	}
	newLocalCmd := func() (*localcmd.Engine, error) {
		var cmdSlice []string
		if strings.TrimSpace(cmdStr) != "" {
			var err error
			cmdSlice, err = splitCommandArgs(cmdStr)
			if err != nil {
				return nil, fmt.Errorf("invalid -ocr-cmd: %w", err)
			}
		}
		return localcmd.New(localcmd.Options{
			Command:   cmdSlice,
			Preset:    preset,
			Endpoint:  endpoint,
			Languages: langs,
		})
	}

	switch strings.ToLower(strings.TrimSpace(backend)) {
	case "", "tesseract":
		return ocrEngineOrNil(newTess())
	case "vision":
		return ocrEngineOrNil(newVis())
	case "winocr":
		return ocrEngineOrNil(newWin())
	case "localcmd":
		return ocrEngineOrNil(newLocalCmd())
	case "consensus":
		tEng, tErr := newTess()
		var sec gopdf.OCREngine
		var secErr error
		switch {
		case strings.TrimSpace(cmdStr) != "" || strings.TrimSpace(preset) != "" || strings.TrimSpace(endpoint) != "":
			sec, secErr = newLocalCmd()
		case vision.Available():
			sec, secErr = newVis()
		case winocr.Available():
			sec, secErr = newWin()
		default:
			secErr = errors.New("no secondary native OCR available on this platform")
		}
		if secErr == nil && sec != nil && tErr == nil {
			return consensus.New(consensus.Options{
				Primary:            tEng,
				Secondary:          sec,
				Parallel:           true,
				PreferPrimaryOnTie: true,
			})
		}
		if tErr == nil {
			return tEng, nil
		}
		if secErr == nil && sec != nil {
			return sec, nil
		}
		return nil, fmt.Errorf("consensus OCR requires at least one local OCR engine: tesseract=%v; secondary=%v", tErr, secErr)
	case "auto":
		tEng, tErr := newTess()
		if vision.Available() {
			if vEng, vErr := newVis(); vErr == nil {
				if tErr == nil {
					return consensus.New(consensus.Options{
						Primary:            tEng,
						Secondary:          vEng,
						Parallel:           true,
						PreferPrimaryOnTie: true,
					})
				}
				return vEng, nil
			}
		}
		if winocr.Available() {
			if wEng, wErr := newWin(); wErr == nil {
				if tErr == nil {
					return consensus.New(consensus.Options{
						Primary:            tEng,
						Secondary:          wEng,
						Parallel:           true,
						PreferPrimaryOnTie: true,
					})
				}
				return wEng, nil
			}
		}
		if tErr == nil {
			return tEng, nil
		}
		return nil, tErr
	default:
		return nil, fmt.Errorf("unknown -ocr backend %q (want tesseract, vision, winocr, localcmd, consensus, or auto)", backend)
	}
}

// ocrEngineOrNil converts a constructor's (*T, error) result into an
// OCREngine that is a true nil interface on failure. Returning the typed nil
// pointer directly yields a non-nil interface, which callers treat as a usable
// engine and then dereference.
func ocrEngineOrNil[T gopdf.OCREngine](eng T, err error) (gopdf.OCREngine, error) {
	if err != nil {
		return nil, err
	}
	return eng, nil
}

func splitCommandArgs(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inToken := false
	var quote byte

	for i := 0; i < len(s); i++ {
		c := s[i]
		if quote != 0 {
			if c == quote {
				quote = 0
				continue
			}
			if quote == '"' && c == '\\' && i+1 < len(s) && (s[i+1] == '"' || s[i+1] == '\\') {
				i++
				cur.WriteByte(s[i])
				continue
			}
			cur.WriteByte(c)
			continue
		}

		switch c {
		case ' ', '\t', '\n', '\r':
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
		case '\'', '"':
			quote = c
			inToken = true
		case '\\':
			inToken = true
			if runtime.GOOS != "windows" && i+1 < len(s) {
				i++
				cur.WriteByte(s[i])
			} else {
				cur.WriteByte(c)
			}
		default:
			cur.WriteByte(c)
			inToken = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("unterminated %c quote", quote)
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

func isValidConvertedOutput(path, outPass string) bool {
	fi, err := os.Stat(path)
	if err != nil || fi.IsDir() || fi.Size() < 128 {
		return false
	}
	var r *gopdf.Reader
	if outPass != "" {
		r, err = gopdf.OpenPassword(path, outPass)
	} else {
		r, err = gopdf.Open(path)
	}
	return err == nil && r.NumPages() > 0
}

func mergeImagesDir(ctx context.Context, inDir, outPDF string, opts gopdf.ScanConvertOptions,
	ocrErr error, exp exportTargets, quiet bool) error {

	entries, err := os.ReadDir(inDir)
	if err != nil {
		return fmt.Errorf("reading directory %s: %w", inDir, err)
	}
	var imgPaths []string
	for _, e := range entries {
		if e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if gopdf.IsSupportedScanImagePath(e.Name()) {
			imgPaths = append(imgPaths, filepath.Join(inDir, e.Name()))
		}
	}
	if len(imgPaths) == 0 {
		return fmt.Errorf("no supported image files found in %s", inDir)
	}
	gopdf.NaturalSortPaths(imgPaths)

	start := time.Now()
	pageOpts := opts
	if !quiet {
		pageOpts.Progress = makeProgressReporter()
	}
	rep, err := gopdf.ConvertScannedImageFilesContext(ctx, imgPaths, outPDF, pageOpts)
	if err != nil {
		if ocrErr != nil && strings.Contains(err.Error(), "OCR engine") {
			return fmt.Errorf("%w (local OCR unavailable: %v)", err, ocrErr)
		}
		return err
	}
	return emitExportsAndSummary(rep, outPDF, exp, quiet, start)
}

func makeProgressReporter() func(idx, total int, rep gopdf.PageConvertReport) {
	return func(idx, total int, rep gopdf.PageConvertReport) {
		extra := ""
		if rep.DetectedScript != "" {
			extra += fmt.Sprintf(", script=%s", rep.DetectedScript)
		}
		if rep.Dewarped {
			extra += ", dewarped"
		}
		if rep.CurveDewarped {
			extra += ", curve-dewarped"
		}
		if rep.WatermarkCleaned {
			extra += ", watermark-cleaned"
		}
		if rep.BitonalCCITT {
			extra += ", ccitt-g4"
		}
		if rep.ArtifactsCleaned > 0 {
			extra += fmt.Sprintf(", cleaned=%d", rep.ArtifactsCleaned)
		}
		if rep.SpreadHalf > 0 {
			extra += fmt.Sprintf(", spread#%d", rep.SpreadHalf)
		}
		if rep.RotationCorrected != 0 {
			extra += fmt.Sprintf(", rotated %d°", rep.RotationCorrected)
		}
		if rep.SkewCorrectedDeg != 0 {
			extra += fmt.Sprintf(", deskewed %.2f°", rep.SkewCorrectedDeg)
		}
		if rep.VerticalMargins > 0 {
			extra += fmt.Sprintf(", %d margin label(s)", rep.VerticalMargins)
		}
		if len(rep.Barcodes) > 0 {
			extra += fmt.Sprintf(", %d barcode(s)", len(rep.Barcodes))
		}
		if len(rep.Formulas) > 0 {
			extra += fmt.Sprintf(", %d formula(s)", len(rep.Formulas))
		}
		if rep.FallbackPreserved {
			fmt.Fprintf(os.Stderr, "  page %d/%d [%s]: fallback preserved original (%s)\n",
				idx+1, total, rep.Kind, strings.Join(rep.Warnings, "; "))
		} else if rep.PreservedDigital {
			fmt.Fprintf(os.Stderr, "  page %d/%d [digital]: preserved losslessly\n", idx+1, total)
		} else {
			fmt.Fprintf(os.Stderr, "  page %d/%d [%s]: %d words, %d paragraphs, %d tables%s\n",
				idx+1, total, rep.Kind, rep.WordsConverted, rep.Paragraphs, rep.Tables, extra)
		}
	}
}

func convertOne(ctx context.Context, inPath, outPath, password string, opts gopdf.ScanConvertOptions,
	ocrErr error, exp exportTargets, quiet bool) error {

	// The conversion writes outPath atomically over whatever is there, so an
	// output naming the input itself would silently replace the original scan.
	if inFi, ierr := os.Stat(inPath); ierr == nil {
		if outFi, oerr := os.Stat(outPath); oerr == nil && os.SameFile(inFi, outFi) {
			return fmt.Errorf("output %s is the input file; refusing to overwrite it", outPath)
		}
	}

	start := time.Now()
	pageOpts := opts
	if password != "" {
		pageOpts.Password = password
	}
	if !quiet {
		pageOpts.Progress = makeProgressReporter()
	}

	var (
		rep *gopdf.ScanConvertReport
		err error
	)

	if gopdf.IsSupportedScanImagePath(inPath) {
		// Direct TIFF (single or multi-page), PNG, JPEG, WebP, JP2, BMP, GIF, or PNM scan conversion.
		rep, err = gopdf.ConvertScannedImageFilesContext(ctx, []string{inPath}, outPath, pageOpts)
	} else {
		rep, err = gopdf.ConvertScannedFileContext(ctx, inPath, outPath, pageOpts)
	}
	if err != nil {
		if ocrErr != nil && strings.Contains(err.Error(), "OCR engine") {
			return fmt.Errorf("%w (local OCR unavailable: %v)", err, ocrErr)
		}
		return err
	}

	return emitExportsAndSummary(rep, outPath, exp, quiet, start)
}

func emitExportsAndSummary(rep *gopdf.ScanConvertReport, outPath string, exp exportTargets, quiet bool, start time.Time) error {

	if exp.jsonOut != "" {
		rawJSON, err := json.MarshalIndent(rep, "", "  ")
		if err != nil {
			return fmt.Errorf("marshaling JSON report: %w", err)
		}
		if exp.jsonOut == "-" {
			fmt.Println(string(rawJSON))
		} else if err := os.WriteFile(exp.jsonOut, rawJSON, 0o644); err != nil {
			return fmt.Errorf("writing JSON report %s: %w", exp.jsonOut, err)
		}
	}

	if exp.mdOut != "" {
		md := rep.Markdown()
		if exp.mdOut == "-" {
			fmt.Println(md)
		} else if err := os.WriteFile(exp.mdOut, []byte(md), 0o644); err != nil {
			return fmt.Errorf("writing Markdown export %s: %w", exp.mdOut, err)
		}
	}

	if exp.txtOut != "" {
		txt := rep.PlainText()
		if exp.txtOut == "-" {
			fmt.Println(txt)
		} else if err := os.WriteFile(exp.txtOut, []byte(txt), 0o644); err != nil {
			return fmt.Errorf("writing plain-text export %s: %w", exp.txtOut, err)
		}
	}

	if exp.htmlOut != "" {
		htmlDoc := rep.HTML()
		if exp.htmlOut == "-" {
			fmt.Println(htmlDoc)
		} else if err := os.WriteFile(exp.htmlOut, []byte(htmlDoc), 0o644); err != nil {
			return fmt.Errorf("writing HTML export %s: %w", exp.htmlOut, err)
		}
	}

	if exp.hocrOut != "" {
		hocr := rep.HOCR()
		if exp.hocrOut == "-" {
			fmt.Print(hocr)
		} else if err := os.WriteFile(exp.hocrOut, []byte(hocr), 0o644); err != nil {
			return fmt.Errorf("writing hOCR export %s: %w", exp.hocrOut, err)
		}
	}

	if exp.altoOut != "" {
		alto := rep.ALTO()
		if exp.altoOut == "-" {
			fmt.Print(alto)
		} else if err := os.WriteFile(exp.altoOut, []byte(alto), 0o644); err != nil {
			return fmt.Errorf("writing ALTO XML export %s: %w", exp.altoOut, err)
		}
	}

	if exp.epubOut != "" {
		epubBytes, err := rep.EPUB()
		if err != nil {
			return fmt.Errorf("building EPUB export: %w", err)
		}
		if err := os.WriteFile(exp.epubOut, epubBytes, 0o644); err != nil {
			return fmt.Errorf("writing EPUB export %s: %w", exp.epubOut, err)
		}
	}

	if exp.pseudonymMapTo != "" && len(rep.PseudonymMap) > 0 {
		rawMap, err := json.MarshalIndent(rep.PseudonymMap, "", "  ")
		if err != nil {
			return fmt.Errorf("marshaling pseudonym map: %w", err)
		}
		if err := os.WriteFile(exp.pseudonymMapTo, rawMap, 0o600); err != nil {
			return fmt.Errorf("writing pseudonym map %s: %w", exp.pseudonymMapTo, err)
		}
	}

	if exp.docxOut != "" {
		docxBytes, err := rep.DOCX()
		if err != nil {
			return fmt.Errorf("building DOCX export: %w", err)
		}
		if err := os.WriteFile(exp.docxOut, docxBytes, 0o644); err != nil {
			return fmt.Errorf("writing DOCX export %s: %w", exp.docxOut, err)
		}
	}

	if exp.xlsxOut != "" {
		xlsxBytes, err := rep.XLSX()
		if err != nil {
			return fmt.Errorf("building XLSX export: %w", err)
		}
		if err := os.WriteFile(exp.xlsxOut, xlsxBytes, 0o644); err != nil {
			return fmt.Errorf("writing XLSX export %s: %w", exp.xlsxOut, err)
		}
	}

	if exp.ragOut != "" {
		jsonl := rep.RAGJSONL(gopdf.RAGChunkOptions{})
		if exp.ragOut == "-" {
			fmt.Print(jsonl)
		} else if err := os.WriteFile(exp.ragOut, []byte(jsonl), 0o644); err != nil {
			return fmt.Errorf("writing RAG JSONL export %s: %w", exp.ragOut, err)
		}
	}

	if exp.csvDir != "" {
		written, err := rep.WriteCSVTables(exp.csvDir)
		if err != nil {
			return fmt.Errorf("writing CSV tables to %s: %w", exp.csvDir, err)
		}
		if !quiet && len(written) > 0 {
			fmt.Fprintf(os.Stderr, "Exported %d CSV table(s) -> %s\n", len(written), exp.csvDir)
		}
	}

	if exp.reportOn {
		for _, p := range rep.Pages {
			fmt.Printf("page %d: kind=%s preserved=%v hybrid=%v fallback=%v dpi=%.0f rot=%d skew=%.2f words=%d paras=%d flows=%d tables=%d forms=%d links=%d margins=%d kvs=%d barcodes=%d formulas=%d footnotes=%d captions=%d lowconf=%d chars=%d\n",
				p.Page+1, p.Kind, p.PreservedDigital, p.HybridPreserved, p.FallbackPreserved,
				p.EffectiveDPI, p.RotationCorrected, p.SkewCorrectedDeg,
				p.WordsConverted, p.Paragraphs, p.EditableFlows,
				p.Tables, p.FormFields, p.LinksDetected, p.VerticalMargins,
				len(p.KeyValues), len(p.Barcodes), len(p.Formulas),
				len(p.Footnotes), len(p.Captions), len(p.LowConfidenceWords), p.ExtractedChars)
		}
	}
	if !quiet {
		status := "unverified"
		if rep.Verified {
			status = "verified 0 errors"
		}
		if rep.PDFAVerified {
			status += fmt.Sprintf(" (PDF/A-%s)", rep.PDFA)
		}
		if rep.PDFUAVerified {
			status += " (PDF/UA-1)"
		}
		if rep.PDFUA2Verified {
			status += " (PDF/UA-2)"
		}
		if rep.Linearized {
			status += " (linearized)"
		}
		if rep.Encrypted {
			status += " (AES-256)"
		}
		if rep.Signed {
			status += " (signed)"
		}
		extras := ""
		if rep.BlankPagesDropped > 0 {
			extras += fmt.Sprintf(", %d blank dropped", rep.BlankPagesDropped)
		}
		if rep.DuplicatePagesDropped > 0 {
			extras += fmt.Sprintf(", %d duplicate(s) dropped", rep.DuplicatePagesDropped)
		}
		if rep.PseudonymCount > 0 {
			extras += fmt.Sprintf(", %d PII pseudonymized", rep.PseudonymCount)
		}
		if rep.TotalLinks > 0 {
			extras += fmt.Sprintf(", %d links", rep.TotalLinks)
		}
		if rep.TotalVerticalMargins > 0 {
			extras += fmt.Sprintf(", %d margin labels", rep.TotalVerticalMargins)
		}
		if rep.TotalKeyValues > 0 {
			extras += fmt.Sprintf(", %d key-values", rep.TotalKeyValues)
		}
		if rep.TotalBarcodes > 0 {
			extras += fmt.Sprintf(", %d barcodes", rep.TotalBarcodes)
		}
		if rep.TotalFormulas > 0 {
			extras += fmt.Sprintf(", %d formulas", rep.TotalFormulas)
		}
		if rep.TotalFootnotes > 0 {
			extras += fmt.Sprintf(", %d footnotes", rep.TotalFootnotes)
		}
		if rep.TotalInternalLinks > 0 {
			extras += fmt.Sprintf(", %d internal links", rep.TotalInternalLinks)
		}
		if rep.PIIRedactions > 0 {
			extras += fmt.Sprintf(", %d PII redacted", rep.PIIRedactions)
		}
		if rep.StructuredDataEmbedded {
			extras += ", embedded report.json (/AF)"
		}
		if rep.SpreadsSplit > 0 {
			extras += fmt.Sprintf(", %d spread(s) split", rep.SpreadsSplit)
		}
		if len(rep.MergedTables) > 0 {
			extras += fmt.Sprintf(", %d merged tables", len(rep.MergedTables))
		}
		for _, w := range rep.Warnings {
			fmt.Fprintf(os.Stderr, "warning: %s\n", w)
		}
		fmt.Fprintf(os.Stderr, "Converted %d page(s) (%d scanned, %d digital, %d hybrid, %d blank): "+
			"%d words, %d editable flows, %d tables, %d form fields%s — %s in %s -> %s\n",
			rep.TotalPages, rep.ScannedPages, rep.DigitalPages, rep.HybridPages, rep.BlankPages,
			rep.TotalWords, rep.TotalFlows, rep.TotalTables, rep.TotalForms, extras,
			status, time.Since(start).Round(time.Millisecond), outPath)
	}
	return nil
}

func splitLanguages(s string) []string {
	var out []string
	for _, part := range strings.FieldsFunc(s, func(r rune) bool { return r == '+' || r == ',' || r == ' ' }) {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []string{"eng"}
	}
	return out
}

func hasAutoLang(langs []string) bool {
	for _, l := range langs {
		if strings.EqualFold(strings.TrimSpace(l), "auto") {
			return true
		}
	}
	return false
}

func primaryBCP47(langs []string) string {
	m := map[string]string{
		"eng": "en", "deu": "de", "fra": "fr", "ita": "it", "spa": "es",
		"por": "pt", "nld": "nl", "pol": "pl", "rus": "ru", "jpn": "ja",
		"chi_sim": "zh-Hans", "chi_tra": "zh-Hant", "kor": "ko", "ara": "ar",
		"ell": "el", "heb": "he", "hin": "hi", "tha": "th",
	}
	for _, l := range langs {
		low := strings.ToLower(strings.TrimSpace(l))
		// Script models name no language.
		if low == "" || low == "auto" || strings.HasPrefix(low, "script/") {
			continue
		}
		if code, ok := m[low]; ok {
			return code
		}
		return l
	}
	// No language named: the converter takes it from the text it reads.
	return "auto"
}

func applyPresetDefaults(
	presetName string,
	cfg *cliConfigFile,
	explicitFlags map[string]bool,
	dpi, backdropDPI *float64,
	pdfaStr *string,
	pdfua, pdfua2, embedJSON, autoBookmarks, linearize, cleanBorders *bool,
	extractFigures, dropBlank, dropDuplicates, reocrWeak, skipSigned *bool,
) error {
	pName := strings.ToLower(strings.TrimSpace(presetName))
	if pName == "" {
		return nil
	}
	effectivePDFUA2 := *pdfua2 || (!explicitFlags["pdfua2"] && cfg != nil && cfg.PDFUA2 != nil && *cfg.PDFUA2)
	switch pName {
	case "archive":
		if !explicitFlags["pdfa"] && *pdfaStr == "" {
			*pdfaStr = "3u"
		}
		if !explicitFlags["pdfua"] && !effectivePDFUA2 {
			*pdfua = true
		}
		if !explicitFlags["embed-json"] {
			*embedJSON = true
		}
		if !explicitFlags["auto-bookmarks"] {
			*autoBookmarks = true
		}
		if !explicitFlags["linearize"] {
			*linearize = true
		}
		if !explicitFlags["clean-borders"] {
			*cleanBorders = true
		}
	case "fast":
		if !explicitFlags["dpi"] {
			*dpi = 200
		}
		if !explicitFlags["backdrop-dpi"] {
			*backdropDPI = 120
		}
	case "rag":
		if !explicitFlags["extract-figures"] {
			*extractFigures = true
		}
		if !explicitFlags["drop-blank"] {
			*dropBlank = true
		}
		if !explicitFlags["drop-duplicates"] {
			*dropDuplicates = true
		}
		if !explicitFlags["reocr-weak"] {
			*reocrWeak = true
		}
	case "legal":
		if !explicitFlags["pdfa"] && *pdfaStr == "" {
			*pdfaStr = "2u"
		}
		if !explicitFlags["skip-signed"] {
			*skipSigned = true
		}
		if !explicitFlags["auto-bookmarks"] {
			*autoBookmarks = true
		}
		if !explicitFlags["reocr-weak"] {
			*reocrWeak = true
		}
	default:
		return fmt.Errorf("unknown -preset %q (want archive, fast, rag, or legal)", presetName)
	}
	return nil
}

func applyCLIConfigDefaults(
	cfg *cliConfigFile,
	explicit map[string]bool,
	modeStr, ocrBackend, langStr *string,
	dpi, backdropDPI *float64,
	pdfaStr *string,
	pdfua, pdfua2, linearize, mrc, jbig2, embedJSON, extractFigures *bool,
	dropBlank, dropDuplicates, reocrWeak, normalizeLight, suppressBleed, descreen *bool,
	ocrDigitalImages, diagonalText, dewarp, dewarpCurve, cleanBorders, splitSpreads *bool,
	autoBookmarks, streamMedia *bool,
	redactPII, pseudonymizePII, metaTitle, metaAuthor, metaSubject, metaKeywords *string,
	workers, watchWorkers *int,
	doneDir, errorDir *string,
) {
	setStr := func(name string, dst *string, v string) {
		if !explicit[name] && v != "" {
			*dst = v
		}
	}
	setFloat := func(name string, dst *float64, v float64) {
		if !explicit[name] && v > 0 {
			*dst = v
		}
	}
	setInt := func(name string, dst *int, v int) {
		if !explicit[name] && v > 0 {
			*dst = v
		}
	}
	setBool := func(name string, dst *bool, v *bool) {
		if !explicit[name] && v != nil {
			*dst = *v
		}
	}
	setStr("mode", modeStr, cfg.Mode)
	setStr("ocr", ocrBackend, cfg.OCR)
	setStr("lang", langStr, cfg.Lang)
	setFloat("dpi", dpi, cfg.DPI)
	setFloat("backdrop-dpi", backdropDPI, cfg.BackdropDPI)
	setStr("pdfa", pdfaStr, cfg.PDFA)
	setBool("pdfua", pdfua, cfg.PDFUA)
	setBool("pdfua2", pdfua2, cfg.PDFUA2)
	setBool("linearize", linearize, cfg.Linearize)
	setBool("mrc", mrc, cfg.MRC)
	setBool("jbig2", jbig2, cfg.JBIG2)
	setBool("embed-json", embedJSON, cfg.EmbedJSON)
	setBool("extract-figures", extractFigures, cfg.ExtractFigures)
	setBool("drop-blank", dropBlank, cfg.DropBlank)
	setBool("drop-duplicates", dropDuplicates, cfg.DropDuplicates)
	setBool("reocr-weak", reocrWeak, cfg.ReOCRWeak)
	setBool("normalize-light", normalizeLight, cfg.NormalizeLight)
	setBool("suppress-bleed", suppressBleed, cfg.SuppressBleed)
	setBool("descreen", descreen, cfg.Descreen)
	setBool("ocr-digital-images", ocrDigitalImages, cfg.OCRDigitalImages)
	setBool("diagonal-text", diagonalText, cfg.DiagonalText)
	setBool("dewarp", dewarp, cfg.Dewarp)
	setBool("dewarp-curve", dewarpCurve, cfg.DewarpCurve)
	setBool("clean-borders", cleanBorders, cfg.CleanBorders)
	setBool("split-spreads", splitSpreads, cfg.SplitSpreads)
	setBool("auto-bookmarks", autoBookmarks, cfg.AutoBookmarks)
	setBool("stream-media", streamMedia, cfg.StreamMedia)
	setStr("redact-pii", redactPII, cfg.RedactPII)
	setStr("pseudonymize-pii", pseudonymizePII, cfg.PseudonymizePII)
	setStr("title", metaTitle, cfg.Title)
	setStr("author", metaAuthor, cfg.Author)
	setStr("subject", metaSubject, cfg.Subject)
	setStr("keywords", metaKeywords, cfg.Keywords)
	setInt("workers", workers, cfg.Workers)
	setInt("watch-workers", watchWorkers, cfg.WatchWorkers)
	setStr("done-dir", doneDir, cfg.DoneDir)
	setStr("error-dir", errorDir, cfg.ErrorDir)
}
