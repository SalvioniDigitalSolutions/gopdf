# gopdf

**Create, read, edit, fill, sign and redact PDFs — in pure Go, with nothing but the standard library.**

[![test](https://github.com/SalvioniDigitalSolutions/gopdf/actions/workflows/test.yml/badge.svg)](https://github.com/SalvioniDigitalSolutions/gopdf/actions/workflows/test.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/SalvioniDigitalSolutions/gopdf.svg)](https://pkg.go.dev/github.com/SalvioniDigitalSolutions/gopdf)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

No cgo. No third-party dependencies. **Zero network calls** — everything
runs 100% locally offline and nothing ever leaves the device. No native
PDF library underneath — the document writer, the file parser, the font
subsetter, the ICC colour engine, the filters and the encryption are all
implemented here.

📖 **[Documentation](https://salvionidigitalsolutions.github.io/gopdf/)**

```go
package main

import (
	"log"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

func main() {
	doc := gopdf.New()
	page := doc.AddPage()
	page.SetFont(gopdf.Helvetica, 14)
	page.Text(72, 72, "Hello, PDF!")
	if err := doc.Save("hello.pdf"); err != nil {
		log.Fatal(err)
	}
}
```

```
go get github.com/SalvioniDigitalSolutions/gopdf
```

## What it does

**Writing**

- Multi-page documents, standard sizes (A3–A5, Letter, Legal) or custom, in
  either orientation, with full page boundaries (`MediaBox`, `CropBox`,
  `BleedBox`, `TrimBox`, `ArtBox`), `UserUnit` scaling, and Unicode metadata
- The standard 14 fonts with accurate metrics, **TrueType and OpenType
  embedding** (`.ttf`, `.ttc` and `.otf` subset to the glyphs you use,
  outlines, subroutines and glyph names alike, CID-keyed fonts included —
  a 55 MB CJK face embeds as a few hundred kilobytes — with `cmap` formats
  0/4/6/10/12/13/14, `kern` & `GPOS` Types 1/2/3/4/5/6/7/8/9 (SinglePos,
  PairPos, CursivePos, MarkToBase, MarkToLigature, MarkToMark, Contextual),
  `GSUB` Types 1/2/3/4/5/6/7/8 (including Format 2 class-based Context &
  Chaining Context), **Variable Fonts** (`fvar`/`avar`/`gvar` simple &
  composite component-offset/phantom deltas baked into subset `glyf`+`hmtx`,
  `HVAR`/`VVAR`/`MVAR` metric tables, plus **`CFF2`** variable outlines baked
  into static CFF1 subsets on embed), **Color Fonts**
  (`CPAL`/`COLR` v0 & **v1** gradients/transforms/composites + **`sbix` &
  `CBDT`/`CBLC`** PNG bitmap glyphs), pure-Go **Unicode BiDi (UAX #9),
  Arabic contextual shaping & Indic/Khmer syllable reordering** via
  `ShapeText`/`DrawShapedText` with `/ActualText`, ToUnicode maps,
  **vertical writing** `WMode`/`DW2`/`W2`, and custom & predefined CJK
  CMaps via `WithCustomCMap`/`WithPredefinedCMap`), and **Type 3 font
  authoring** (`d0`/`d1` glyph procedures)
- Vector graphics: lines, rectangles, rounded rectangles, circles,
  ellipses, polygons, Bézier paths, dash patterns, caps and joins,
  fill/stroke opacity, **blend modes**, **isolated and knockout
  transparency groups**, **vector/group ExtGState soft masks**
  (`SetSoftMask`/`ClearSoftMask`), **tiling and shading patterns** (filled
  and stroked), **CalGray**, **CalRGB**, **Lab**, **Indexed**,
  **ICCBased**, **CMYK**, **Separation spot**, and **DeviceN** colours,
  rendering intents, overprint, transfer functions, BG/UCR, halftones
  (Types 1/5/6/10/16), scan conversion (`FL`/`SM`/`SA`), black point
  compensation, clipping, and scoped transforms
- **Shadings & Functions**: all 7 PDF shading types — **function-based
  (Type 1)**, **axial (Type 2)**, **radial (Type 3)**, **free-form Gouraud
  triangle mesh (Type 4)**, **lattice mesh (Type 5)**, **Coons patch
  (Type 6)**, and **tensor-product patch (Type 7)** — plus `/PatternType 2`
  shading patterns and all 4 function types (including **Type 0 sampled
  function streams** with `Order=1` linear and `Order=3` cubic spline)
- Images: JPEG embedded byte-for-byte, **CCITT Group 4 fax**
  (`AddCCITTFaxImage`), **JBIG2** (`AddJBIG2Image`, `EncodeJBIG2`/`EncodeJBIG2MMR`),
  **JPEG 2000 lossless 5/3 & lossy 9/7** (`AddJPEG2000Image`,
  `AddJPEG2000ImageLossy`, `EncodeJPEG2000`, `EncodeJPEG2000WithOptions`,
  `EncodeJPEG2000Lossy`, embedded ICC `colr`, `cdef` opacity channel),
  PNG/GIF/`image.Image` with alpha preserved as soft masks, grayscale,
  Adobe CMYK handling, **alternate images** (`/Alternates`), **OPI 1.3/2.0**,
  and **Reference XObjects**
- Stream filter encoding: Flate, LZW, ASCII85, ASCIIHex, RunLength,
  CCITT Group 4, JBIG2, and lossless/lossy JPEG 2000 (`NewFilteredStream`, `Encode*`)
- Word wrapping, **cross-page paragraph flow** (`FlowParagraphs`),
  alignment, links, named destinations, viewer preferences, page
  thumbnails, portfolios (`Collection`), article threads, page
  transitions, **measurements** (`/VP`, `/RL`, `/GEO`, `/3D`),
  **document requirements** (`/Requirements`), `/Extensions`,
  `/PieceInfo`, passive `/SpiderInfo`, **multimedia** (renditions,
  sounds, movies, alternate presentations, 3D U3D/PRC, RichMedia),
  **prepress** (printer's marks, `/SeparationInfo`, trapping), and a
  nestable bookmark tree
- **Encryption**: AES-128, AES-256 (with RFC 4013 SASLprep + NFKC R=6
  passwords, `/Perms` verification, encrypted `/ObjStm` + `/XRef`, and
  encrypted Annex F linearization), **ISO/TS 32003:2023 authenticated
  AES-256-GCM** (`AES256GCM`, `/CFM /AESGCM`, `ErrGCMAuthFailed`), and
  **ISO/TS 32004:2024 whole-file MAC integrity protection**
  (`EnableEncryptionMAC`, `/AuthCode` CMS `AuthenticatedData` with HKDF +
  `/KDFSalt` + AES-256 Key Wrap + HMAC-SHA-256/384/512, bit 13 downgrade
  protection, `HasMAC`/`MACRequired`/`VerifyMAC`/`ErrMACTampered`) with
  per-field permissions, **per-stream `/Crypt` filters &
  embedded-files-only `/EFF` encryption** (`EncryptEmbeddedFilesOnly`),
  plus **public-key certificate encryption** (`/Adobe.PubSec`,
  `/adbe.pkcs7.s5`, CMS EnvelopedData supporting RSA PKCS#1 v1.5, RSA-OAEP
  `EncryptPublicKeyOAEP`, **ECDH `KeyAgreeRecipientInfo`** P-256/P-384/P-521
  with RFC 3394 AES Key Wrap, `AES256GCM`, `EnableEncryptionMAC`, and `/EFF`
  `EncryptPublicKeyEmbeddedFilesOnly`)
- **Page labels**: the numbering a reader sees — roman front matter,
  prefixed appendices — read, written and resolved a page at a time
- **Layers**: declare optional content groups with `/Usage` dicts
  (`View`/`Print`/`Export`/`Zoom`/`Language`/`User`), `/OCMD` membership
  policies, `/VE` boolean visibility expressions (`Not`/`And`/`Or`),
  alternate `/Configs` (`AddOCConfig`/`OCConfigs`), and `/AS` usage events
  (`RenderOpts.OCConfig`/`RenderOpts.OCEvent`), draw on them, and switch
  layers on or off incrementally
- **XMP metadata**: read a packet in whichever shape its producer wrote,
  and write one generated from the information dictionary so the two
  cannot disagree
- **Tagged PDF & PDF/UA-1/2**: author accessible structure trees
  (`EnableTagging`, `BeginTag`/`EndTag`, `TagLastLink` `/OBJR` + `/StructParent`,
  `BeginArtifact`, `/RoleMap`, typed `StructAttr` `/A` & `/C` + `/ClassMap`
  via `SetStructClassMap`, `/UserProperties`, `/ID` + `/IDTree` (`StructByID`),
  `/E` abbreviation expansion, `/ParentTree` reverse lookups
  (`StructNodeForMCID`/`StructNodeForObject`), `/Namespaces`, `SetPDFUA` with
  XMP `pdfuaid` & `pdfaExtension:schemas`) and validate documents with
  `CheckPDFUA` / `CheckPDFUALevel`
- **PDF/A, PDF/X, PDF/VT & PDF 2.0**: write and strictly check archival
  (**PDF/A-1b/1a, 2b/2u/2a, 3b/3u/3a, 4/4f/4e**), prepress (**PDF/X-1a/X-3/X-4/X-6**),
  and variable-printing (**PDF/VT-1/VT-2/VT-3** via `SetPDFVT`/`CheckPDFVT`)
  profiles with embedded built-in ICC v2.1 sRGB & CMYK `/DestOutputProfile`
  streams (`BuildSRGBProfile`, `BuildCMYKProfile`, `SetOutputIntentProfile`)
  — refusing rather than claiming a conformance a file does not meet — and
  full **%PDF-2.0** support (`SetPDF20`, `Reader.Version`): UTF-8 strings,
  **unencrypted wrapper documents** (§7.6.7 + `OpenEncryptedPayload` /
  `OpenEncryptedPayloadPublicKey`), Associated Files (`/AF`), page-level
  `/OutputIntents`, Document Parts (`/DPartRoot`), Geospatial/3D
  measurements, RichMedia, Halftone Origin (`/HTO`), and **CxF/X-4
  spectrally defined colours** (`BuildCxF`, `ParseCxF`, CIE D65 `ToSRGB`)
- **Linearized PDF (Fast Web View)**: write Annex F linearized documents
  (`Document.Linearize` and `Linearize(r, w)`) with Page Offset, Shared
  Object, and Outline hint tables, validated with `qpdf --check-linearization`

**Reading and manipulating**

- A native parser (in-memory or **lazy `io.ReaderAt`-backed streaming** via
  `OpenStreaming`/`NewReaderFrom`): classic xref tables, PDF 1.5+
  cross-reference streams, object streams (including `/Extends` chains),
  hybrid files; Flate (with PNG & 1/2/4/8/16-bpc TIFF predictors), LZW,
  ASCII85, ASCIIHex, RunLength, CCITT Group 3 1D/2D & Group 4, JBIG2
  (including Amendment 2 `EXTTEMPLATE=1`), JPEG 2000 Part 1 + Part 2
  (`CAP`/`DFS`/`ATK`/`MCT`/`MCC`/`MCO`), explicit & colour-key image
  `/Mask` + soft-mask `/Matte` un-blending, and per-stream `/Crypt` filters
- Merge, split, rotate, stamp and watermark
- **Styled text fragments**: `PageTextFragments` gives every show-text
  operation with its baseline, advance width, `/BaseFont`, effective size
  and render mode, in content-stream order, descending into forms —
  enough to anchor a frame over a word or to feed a detector that reports
  offsets
- **Justified text and ligatures**: a line justified by drawing a space
  and then moving the pen reads with one space, not two, so a name typed
  the only way anyone types it still matches; and a face whose `f` exists
  only inside an `fi` can still be written back, because a ligature is
  inverted as a run rather than a rune at a time
- **Text extraction** through ToUnicode CMaps and simple-font encodings,
  descending into nested form XObjects, with word breaks decided by
  measuring the gap rather than guessing — troff and TeX output reads as
  words, not as `BA SH` and `Softw are`
- **Type 3 fonts**: glyph-space widths scaled through the font matrix,
  text that extracts instead of coming out empty, and glyph procedures
  drawn directly (`d0` coloured and `d1` uncoloured alike)
- **In-place text editing** that preserves the layout exactly
- **Paragraph reflow** that re-wraps text across a paragraph's own lines
- **Flow engine**: replace text of any length, keeping each part's
  styling, growing or shrinking the paragraph by whole lines and pushing
  what follows out of the way — including **cross-page reflow**
  (`ReplaceTextFlowAcrossPages`) when a paragraph overflows its page
- **Interactive forms & FDF/XFDF**: read fields, fill them (flattened or
  still editable), author new ones from scratch — text (single/multiline,
  password, comb, `/RV` rich text), checkboxes, radio groups, pushbuttons
  (`AddPushButton` + `/MK /CA` + `/A`), combo boxes, list boxes (`AddListBox`
  with `MultiSelect`), signature fields (`/SV` + `/Lock`), and `/CO`
  calculation order — and export/import field values in pure-Go **FDF**
  (`%FDF-1.2`) and **XFDF** (ISO 19444)
- **Images**: list what a page draws, with placement, draw matrix and
  colour space, decode the pixels (including alternate images and OPI
  metadata), and replace one in place
- **Restyling**: change an existing run's typeface, size or colour, not
  just the characters it draws
- **Annotations & navigation**: read, add and remove all ISO 32000-1/2
  annotation subtypes (highlights, underlines, squiggly, strike-outs,
  sticky notes, free text, lines, polygons, polylines, stamps, carets,
  ink, redaction marks, watermarks, file attachments, printer's marks,
  trap networks, screen, sound, movie, 3D, RichMedia, boxes and links) —
  plus named destinations, viewer preferences, all 19 PDF action types and
  **Additional Actions (`/AA`)** across catalog, pages, annotations and
  form fields (passive data, never auto-executed), thumbnails, collections,
  articles, measurements, requirements and page transitions
- **Embedded files**: list what a document carries inside it, extract
  it (including `/RF` related-files arrays and `/CI` collection items),
  attach more — to a document being built or an existing one — and
  take them out again, including the paperclip annotations on a page
- **Page operations**: delete, reorder and move pages, in place
- **Incremental update**: edit text, draw, annotate and reorder, appended
  so the original file survives byte for byte — including everything the
  library does not model
- **Digital signatures & PAdES-LTA (100% offline)**: sign with an X.509
  certificate (SHA-256/384/512 and **ISO/TS 32001 pure-Go FIPS 202
  SHA-3-256/384/512** via `SignOptions.Hash`; RSA PKCS#1 v1.5,
  **RSASSA-PSS** `UsePSS`, ECDSA, Ed25519, and **ISO/TS 32002:2022
  `secp256k1`, `Brainpool` P256r1/384r1/512r1, & `Ed448`+`SHAKE256`** via
  `GenerateISO32002Key`/`BuildISO32002Certificate`) as `adbe.pkcs7.detached`
  or PAdES `ETSI.CAdES.detached` (with RFC 5035 `signingCertificateV2`),
  verify legacy `/SubFilter /adbe.x509.rsa_sha1` signatures, inspect legacy
  `/UR3` Usage Rights (`Signature.UsageRights`, `Reader.HasUsageRights`), draw
  visible signature appearances (`SignatureAppearance`) or sign into
  existing unsigned signature fields, certify with `/DocMDP`, lock form
  fields with `/FieldMDP` / `/Lock`, author and read signature field `/SV`
  seed values (`AddSignatureField`, `SignatureSeedValues`), attach and
  verify offline RFC 3161 timestamps (`BuildTimestampToken`,
  `VerifyTimestamp`), embed and read `/DSS` + `/VRI` validation stores,
  verify offline CRL and RFC 6960 OCSP revocation status from `/DSS`, CMS
  `SignedData.CRLs`, CAdES `id-aa-ets-revocationValues`, and Adobe
  `adbe-revocationInfoArchival` (including RSA-PSS, SHA-3, and ISO/TS 32002
  OCSP responder signatures: `Signature.CheckRevocation`,
  `ErrCertificateRevoked`), seal archives with standalone PAdES-LTA
  **`/Type /DocTimeStamp`** (`Updater.AddDocumentTimestamp`), verify
  cryptographic integrity and certificate chains strictly offline against
  caller-supplied roots, and audit post-signature `/DocMDP`/`/FieldMDP` and
  page-content tampering (`Signature.VerifyIncrementalChanges`)
- **Allowlist sanitization (`KeepOnly`)**: rebuild a document from a
  closed list of known PDF structures and drawing operators, stripping
  scripts, attachments, forms, hidden layers, unknown keys and image
  metadata, and failing closed if any reachable object was not rebuilt
- **Redaction** that actually removes: glyphs come out of the content
  stream, pixels out of the image, annotations out of the page, and the
  result is a fresh file rather than an appended revision — then read back
  and checked, so a document that still shows the text is withheld
- **Pseudonymization**: swap identifying text for tokens of any length,
  reflowing the paragraph and reaching the copies in metadata, annotations,
  bookmarks and form fields — then proving none of the original is left
- **Width-fitted substitutions**: or keep the whole token and set it at
  the size that makes it exactly as wide as the text it replaced, so the
  line breaks stay where they were and nothing below them moves
- **Scanned PDF to PC Editable PDF conversion**: convert image-only or hybrid
  scans 100% locally (`ConvertScannedPDF`, `ConvertScannedFile`, `cmd/scan2pdf`)
  with edge- and border-preserving local ink inpainting (keeping logos, photos,
  colored banners, shaded table cells, borders, stamps and signatures intact),
  sampled ink colors, bold/italic/serif/monospace style matching, full-repertoire
  embedded local fonts, automatic deskew & 90°/180°/270° rotation, multi-column
  reading order, table & optional interactive form-field detection, Tagged PDF
  output, lossless preservation of born-digital pages, and read-back verification
- **OCR-driven redaction**: plug in a local engine (`ocr/tesseract`,
  `ocr/vision`, `ocr/winocr`, `ocr/localcmd`, and `ocr/consensus` all ship
  in the repo) and text rules also reach words inside a scan — pixels
  overwritten, a token drawn in their place, then read again to prove it
- **Fonts are told apart by identity, not by name**: a form XObject
  carries its own `/Font` dictionary and producers reuse the same short
  names inside it, so `/TT0` on the page and `/TT0` in a form are
  routinely two different faces — drawn with each other's metrics, a
  heading comes out as one blot of ink
- **Page rendering & colour management**: `RenderPage` draws a page to an
  image — paths, fills, strokes with caps, joins, dashes and **pattern
  strokes** (including stroked text), clips, **pure-Go ICC v2/v4 profiles**
  (Matrix/TRC, per-intent `A2B0`/`A2B1`/`A2B2` `mft1`/`mft2`/`mAB` CLUTs,
  `AbsoluteColorimetric` media-white adaptation, and **ISO 18619 Black Point
  Compensation**, including embedded JPEG 2000 ICC profiles),
  `DefaultGray`/`DefaultRGB`/`DefaultCMYK` substitution, calibrated
  `CalGray`/`CalRGB`/`Lab` spaces with Bradford white-point adaptation, all
  7 shading types (with `/BBox` and `/Background`), tiling and shading
  patterns, spot/DeviceN colours through PostScript calculator functions,
  non-isolated transparency group backdrop removal (§11.4.4), soft masks
  (with `/TR` and `/BC`), rendering intents, CMYK non-zero overprint mode
  (`OPM=1`), transfer functions, BG/UCR, **active halftone screening**
  (`RenderOpts.ApplyHalftones` across Types 1/5/6/10/16, all 21 Table 128
  spot functions, custom PDF Functions, and `/HTO`), all fifteen blend
  modes, raster images, annotation appearances (plus synthesized fallback
  appearances including widgets when `/AP` is absent), and **text**
  (horizontal and vertical), set from the outlines the document's own fonts
  carry. Layers the document switches off are not painted. Each layer is a
  separate switch, so the artwork behind live text is one call and a
  full-page picture is another
- **Glyph outlines**: TrueType `glyf` contours including composites,
  CFF Type 2 charstrings (both OpenType and bare `/Type1C`), embedded
  PostScript Type 1 & **Multiple Master Type 1 (`MMType1` `Blend`)** font
  programs (`/FontFile` in PFA, PFB or raw PDF form), and Type 3 glyph
  procedures — run properly rather than approximated, the same shapes a
  viewer draws
- **Font substitution**: a document may name Arial without embedding it.
  `SubstituteFont` lets you supply the shapes and `SystemFonts` builds
  that from the machine's own fonts; advances still come from the
  document, so the text lands exactly where the document says
- **The object graph**: `Resolve`, `Object`, `Catalog`, `PageDict` and
  `Walk` read any object in the file, and `AddObject`/`SetObject` write
  them back — the escape hatch for anything the typed API does not model,
  going through the same decryption, filters and cross-reference
  machinery as everything else
- **Tagged PDF**: read the structure tree with true MCID & `/MCR`
  reading-order extraction (`StructText`, excluding `/Artifact` and honoring
  `/ActualText`/`/Alt`), element names mapped through its role map, typed
  `/A` & `/C` structure attributes (`/ClassMap`), alternate & expansion text
  a screen reader depends on, and the heading outline (`StructOutline`,
  including MCID-backed headings) whether or not the document also has
  bookmarks
- **Repairs damaged files**: a wrong `startxref`, bytes before the header
  or a broken table are recovered by scanning for the objects
- Reads encrypted files — password-protected (RC4, AES-128, AES-256) with
  either password, and public-key encrypted (`/Adobe.PubSec`) with a
  matching certificate and private key

## Highlights

### Edit text without destroying the layout

```go
src, _ := gopdf.Open("invoice.pdf")
doc := gopdf.New()

page, _ := doc.EditPage(src, 0)          // keeps the original operators
page.ReplaceText("DRAFT", "FINAL")       // drawn in the page's own font
doc.Save("final.pdf")
```

The replacement is encoded with the font the original text used, so it
renders identically, and the width difference is compensated so nothing
else on the page moves. Editing a real-world PDF this way changes only the
pixels of the edited lines — the rest of the page is byte-identical.

If the page's font is a subset without a glyph your replacement needs, the
edit is **refused with a clear message** rather than rendering blank boxes.

### Replace text of any length, keeping the styling

`ReplaceText` swaps text inside one line. When the replacement is a
different length, a flow re-wraps the whole paragraph instead.

```go
r, _ := gopdf.Open("contract.pdf")
u := gopdf.Update(r)
page, _ := u.Page(0)

// Rewrites every paragraph containing the phrase, and moves the ones
// below to make room.
page.ReplaceTextFlow("twelve months", "thirty-six calendar months from the effective date")

// Or work a paragraph at a time.
for _, f := range page.Flows() {
	f.Replace("EUR 1,200", "EUR 27,450.99")   // stays bold if it was bold
	fmt.Println(f.LineCount(), f.LineDelta()) // how it grew
}
u.Save("revised.pdf")
```

Two things it gets right. **Styling survives**: a paragraph is modelled as
styled spans rather than lines, so a replacement inherits the styling of
the text it replaces and everything around it keeps its own — swap a
figure inside a bold phrase and it stays bold, while the sentence around
it does not. **Length is free**: the paragraph is re-wrapped to its own
column using each span's own font metrics, taking however many lines it
needs, and everything below it on the page moves down or up to match.

A word split across two operations, or drawn one glyph at a time as
justified documents often are, is matched all the same. Cap the growth
with `SetMaxExtraLines` where a paragraph must not run past its box.

### Fill a form, or build one

```go
// Fill and flatten — the result cannot be changed by the recipient
doc.FillForm(src, map[string]string{"applicant": "Ada Lovelace"})

// Fill and keep it editable, with freshly generated appearances
doc.FillFormInteractive(src, map[string]string{"applicant": "Ada Lovelace"})

// Or author a form from scratch
page.AddTextField("name", 160, 100, 240, 20, gopdf.FieldOptions{MaxLen: 60})
page.AddCheckbox("newsletter", 160, 160, 16, gopdf.FieldOptions{Selected: true})
page.AddRadioButton("plan", "pro", 240, 190, 14, gopdf.FieldOptions{Selected: true})
page.AddChoiceField("country", 160, 130, 160, 20,
	[]string{"Italy", "France", "Spain"}, gopdf.FieldOptions{Value: "Italy"})
```

### Convert a scanned PDF or image (TIFF/BigTIFF/PNG/JPEG/WebP/JP2/BMP/GIF/PNM) to an editable PDF (100% locally)

```go
engine, _ := tesseract.New(tesseract.Options{
	Languages:         []string{"auto"}, // or explicit {"eng", "deu", "ara"}
	AutoLanguage:      true,             // local OSD script -> installed model routing
	DetectOrientation: true,
})
// Local OCR adapters included (all 100% offline, zero cgo):
//   - ocr/tesseract : cross-platform Tesseract CLI
//   - ocr/vision    : macOS native Apple Vision (handwriting, receipts, dense CJK)
//   - ocr/winocr    : Windows 10/11 native WinRT OCR
//   - ocr/localcmd  : PaddleOCR / RapidOCR / Surya / EasyOCR / custom CLI or loopback 127.0.0.1 HTTP
//   - ocr/consensus : parallel multi-engine consensus combining any two local engines

report, err := gopdf.ConvertScannedFileContext(ctx, "scanned.pdf", "editable.pdf",
	gopdf.ScanConvertOptions{
		Mode:                   gopdf.ConvertEditable, // or ConvertSearchable / ConvertRebuild
		OCR:                    engine,
		Password:               "",           // optional password for encrypted source PDFs
		PDFA:                   gopdf.PDFA4f, // archival PDF/A-1b, 2b, 2u, 2a, 3b, 3u, 3a, 4, 4f, or 4e (with embedded sRGB ICC)
		PDFUA2:                 true,         // accessible PDF/UA-2 (or PDFUA for PDF/UA-1)
		Linearize:              true,         // ISO 32000-1 Annex F Fast Web View byte layout
		MRC:                    true,         // 3-layer Mixed Raster Content backdrop compression
		JBIG2:                  true,         // pure-Go JBIG2 1-bit compression
		EmbedStructuredData:    true,         // attach report.json (scrubbed if RedactPII active) as /AF
		ExtractFigures:         true,         // crop visual figures for DOCX, HTML5 & EPUB 3 embedding
		DropBlankPages:         true,         // omit empty & pixel-blank duplex ADF back pages
		DropDuplicatePages:     true,         // omit perceptual-dHash duplicate scanned pages
		ReOCRWeakWords:         true,         // 2nd-pass 2x-3x bicubic + Sauvola crop re-OCR on weak words
		NormalizeIllumination:  true,         // flatten uneven phone shadows & flash gradients
		SuppressBleedThrough:   true,         // suppress double-sided paper ghost ink
		OCRDigitalImages:       true,         // OCR embedded scanned screenshots inside born-digital pages
		BackdropDPI:            150,          // optional backdrop downsampling while keeping 300-DPI OCR
		BatchSize:              8,            // bounded-memory sliding batch
		StreamMedia:            true,         // disk-backed spool for O(1) RAM on 10,000+ page scans
		CheckpointDir:          "./chk",      // optional per-page checkpoints (PDFs & image batches)
		BestEffort:             true,         // recover per-page codec/OCR failures without aborting
		GenerateOutlines:       true,         // auto-generate H1/H2 PDF bookmarks when source has none
		DewarpPerspective:      true,         // 4-point homography unwarping for angled phone photos
		DewarpCurve:            true,         // 3D cylindrical book-page curve dewarping
		CleanBorders:           true,         // remove flatbed edges, punch holes & spine shadows
		SplitSpreads:           true,         // split landscape 2-up book spreads into upright pages
		HighlightLowConfidence: true,         // attach yellow review highlights on low-confidence words
		// Optional one-pass PII burn-in redaction, reversible pseudonymization, AES-256 encryption, or PKCS#7 signing:
		// RedactPII:        &gopdf.PIIRedactOptions{BuiltinTypes: []string{"ssn", "credit_card", "email"}},
		// PseudonymizePII:  &gopdf.PIIPseudonymizeOptions{BuiltinTypes: []string{"ssn", "email"}},
		// OutputEncryption: &gopdf.ScanEncryptionOptions{UserPassword: "secret", Method: gopdf.AES256},
		// Sign:             &gopdf.ScanSignOptions{CertPath: "cert.pem", KeyPath: "key.pem", Reason: "Archived"},
	})
// Direct multi-page TIFF / BigTIFF / PNG / JPEG (EXIF-aware) / WebP / JP2 / BMP / GIF / Netpbm input:
// report, err := gopdf.ConvertScannedImageFilesContext(ctx, []string{"scan.tiff"}, "editable.pdf", opts)
// Batch split a multi-document ADF scan stack on QR/barcode or blank separator sheets:
// parts, err := gopdf.SplitScannedFileContext(ctx, "adf_stack.pdf", "./split_out", opts, gopdf.SplitDocumentOptions{SplitOnBarcode: true, BarcodePrefix: "DOC:"})

md := report.Markdown()                         // GFM Markdown (headings, lists, merged tables, formulas, barcodes)
htmlDoc := report.HTML()                        // Standalone semantic HTML5 with figures, clickable footnotes & merged tables
docxBytes, _ := report.DOCX()                   // Native OOXML Word (.docx) with rich runs, hyperlinks, footnotes & figures
xlsxBytes, _ := report.XLSX()                   // Multi-sheet OOXML Excel (.xlsx) workbook (Summary + stitched tables)
epubBytes, _ := report.EPUB()                   // Pure-Go EPUB 3 reflowable e-book with embedded figures & footnotes
hocrDoc := report.HOCR()                        // W3C hOCR 1.2 word-coordinate XHTML
altoXML := report.ALTO()                        // Library of Congress ALTO XML v4
ragJSONL := report.RAGJSONL(gopdf.RAGChunkOptions{}) // Section-aware RAG/LLM JSONL chunks with bounding boxes
plain := report.PlainText()                     // Stitched reading-order plain text without running headers/footers
_, _ = report.WriteCSVTables("./csv")           // RFC 4180 CSV file per detected table
```

Or directly from the command line:

```sh
go run ./cmd/scan2pdf scanned.pdf editable.pdf
go run ./cmd/scan2pdf multi_page_scan.tiff editable.pdf
# Archive preset defaults to PDF/A-3u + PDF/UA-1 + linearization + embedded report.json;
# override with PDF/A-4f + PDF/UA-2 + MRC/JBIG2 + PII redaction (scrubbing report.json) + all exports:
go run ./cmd/scan2pdf -preset archive -pdfa 4f -pdfua2 -mrc -jbig2 -redact-pii all -reocr-weak -drop-blank -drop-duplicates \
  -docx out.docx -xlsx out.xlsx -html out.html -epub out.epub -hocr out.hocr -alto out.alto.xml \
  -markdown out.md -txt out.txt -rag-jsonl chunks.jsonl -csv-tables ./tables -json-report report.json \
  scanned.pdf editable.pdf
# Split a multi-document ADF scan stack on barcode separator sheets:
go run ./cmd/scan2pdf -split-barcode "DOC:" -in adf_stack.pdf -out ./split_docs
# Merge a folder of numbered scanned photos (WebP/JP2/BMP/GIF/PNM/PNG/JPG/TIFF) into one editable PDF:
go run ./cmd/scan2pdf -in ./page_photos -out combined_editable.pdf -merge-images
# Hardened concurrent local hot-folder daemon with archive/quarantine directories & JSON config:
go run ./cmd/scan2pdf -config ./scan2pdf.json -in ./inbox -out ./editable -done-dir ./done -error-dir ./errors -watch -watch-workers 4
# Benchmark standard + adversarial suites (WER/CER, Table F1, SSIM/PSNR, external qpdf/verapdf):
go run ./cmd/scan2pdf-bench -dpi 200 -adversarial -verify-external
```

Everything runs locally with zero cloud calls. Recognized text ink — including
sideways 90°/270° vertical margin labels — is inpainted out of the scan using
edge- and rule-preserving interpolation (leaving colored banners, shaded table
headers, crisp gridlines, logos, photographs and signatures untouched) and
replaced with live, style-matched, paragraph-flowed Unicode text (including
Arabic contextual glyph shaping & Hebrew/Arabic BiDi visual order with logical
`/ActualText`, vector underlines, strikethroughs, and superscript/subscript
offsets) backed by full-repertoire local fonts so the result looks like the
original scan and edits cleanly in Acrobat, Preview, Word, LibreOffice and
`gopdf`'s own `Flows()` engine. Colored stamps and translucent watermarks are
separated on the OCR copy only, clean bitonal scans re-compress with 1-bit
CCITT Group 4, born-digital pages are preserved losslessly, hybrid pages keep
their original vectors/fonts/links verbatim, existing markup annotations and
remapped page labels survive conversion, digitally signed PDFs emit clear
warnings (or skip via `SkipSigned`), 1D/2D barcodes & QR codes, display math
formulas (`/Formula`), and linked footnotes (`/Note`) & captions (`/Caption`)
are extracted automatically, tables and lists emit nested Tagged PDF trees
(`/Table` → `/TR` → `/TH`/`/TD` with `/ColSpan`/`/RowSpan`/`/BBox`, `/L` → `/LI`),
every output file is read back and verified (including optional `CheckPDFA` and
`CheckPDFUA`/`CheckPDFUA2`), `ScanConvertReport` exposes `Pages` (each
`PageConvertReport` carrying `Blocks`, `TablesDetail`, `KeyValues`, `Barcodes`,
`Formulas`, `Footnotes`, `Captions`, `LowConfidenceWords`, and
`FormFieldsDetail`), `CrossPageLinks`, `MergedTables`, `DOCX()`, `XLSX()`,
`EPUB()`, `HOCR()`, `ALTO()`, `RAGJSONL(...)`, `HTML()`, `Markdown()`,
`PlainText()`, and `WriteCSVTables(...)` for immediate programmatic downstream
use.

### Update a file without rewriting it

```go
r, _ := gopdf.Open("contract.pdf")
u := gopdf.Update(r)

page, _ := u.Page(0)
page.ReplaceText("2024", "2026")          // edit what is there
page.SetFont(gopdf.HelveticaBold, 48)     // draw on top, same pass
page.SetFillColor(gopdf.RGB(200, 30, 30))
page.Text(120, 400, "REVISED")
page.AddHighlight(60, 300, 200, 14, "check", gopdf.NoteOptions{Author: "AL"})
u.SetFormValues(map[string]string{"signatory": "A. Lovelace"})
u.MovePage(3, 0)                          // and reorder

u.Save("contract.pdf")   // safe to overwrite the source
```

An incremental update writes the original bytes out unchanged and appends
only what differs, chained to the old cross-reference table. Structure
trees, embedded files, optional content, scripts — anything gopdf does not
model — survives untouched, because it is never rewritten. Rebuilding a
document with `EditPage` or `ImportPage` keeps only what the library
understands; `Update` keeps everything.

An updated page carries the full drawing API, so stamps, watermarks and
signatures can be added without rewriting a single original object: the
drawn content becomes an extra content stream and its resources are merged
under a collision-proof prefix.

### Images and restyling

```go
imgs, _ := r.PageImages(0)
for _, im := range imgs {
	fmt.Printf("%dx%d %s at (%.0f,%.0f)\n", im.Width, im.Height, im.ColorSpace, im.X, im.Y)
	pixels, err := im.Decode()          // an image.Image
}

u := gopdf.Update(r)
u.ReplaceImage(im, newLogo)             // scaled into the same box

page, _ := u.Page(0)
for _, run := range page.Runs() {
	if run.Text == "Heading" {
		blue := gopdf.RGB(20, 70, 190)
		run.Restyle(gopdf.TextStyle{Font: gopdf.HelveticaBold, Size: 15, Color: &blue})
	}
}
```

### Gradients

```go
page.FillGradientRect(30, 60, 200, 80, gopdf.GradientVertical,
	gopdf.Stop(0, gopdf.RGB(40, 90, 200)),
	gopdf.Stop(1, gopdf.RGB(230, 240, 255)))

page.FillGradientCircle(300, 100, 45,
	gopdf.Stop(0, gopdf.White), gopdf.Stop(1, gopdf.RGB(180, 30, 90)))

// Or into any shape you clip to
page.Push()
page.Circle(cx, cy, r, gopdf.ClipPath)
page.PaintLinearGradient(x0, y0, x1, y1, stops...)
page.Pop()
```

### Draw a page

```go
r, _ := gopdf.Open("report.pdf")

// The artwork only: paths, shadings, patterns and soft masks, with the
// text left out. Useful behind a live text layer.
art, _, _ := r.RenderPageDetail(0, gopdf.RenderOpts{
    DPI: 150, IncludeVector: true,
})

// Or the whole page. Fonts the document embeds are drawn from their own
// outlines; SystemFonts stands in for the ones it only names.
img, report, err := r.RenderPageDetail(0, gopdf.RenderOpts{
    DPI:                 150,
    IncludeVector:       true,
    IncludeText:         true,
    IncludeRasterImages: true,
    SubstituteFont:      gopdf.SystemFonts(),
})
if report.Missing > 0 {
    log.Printf("%d glyphs had no font to draw them with", report.Missing)
}
```

Text that clips is followed whether or not text is drawn, because a
headline used as a clip decides where a gradient shows through — ignore
it and the gradient covers the page.

`MinTextSize` draws only glyphs at or above a size, measured after the
text matrix and the transform have scaled them — the size
`PageTextFragments` reports. A watermark is set many times larger than
the body it sits over, so a threshold between the two renders the
watermark alone, from the document's own matrices and therefore in
exactly the place the document puts it:

```go
backdrop, _ := r.RenderPage(0, gopdf.RenderOpts{
    DPI: 150, IncludeText: true, MinTextSize: 72, Transparent: true,
})
```

The body is not drawn and painted over; it is never drawn. What comes
back can be handed on without a stripped copy of the file ever existing.

### Reach the object graph

Everything else in the package is an opinion about what a PDF is for.
When a file does something those opinions have no word for, the graph
itself is reachable:

```go
r, _ := gopdf.Open("odd.pdf")

// Read: follow a reference, walk from the trailer, decode a stream.
lang := r.Resolve(r.Catalog()["Lang"])
if stm, ok := r.Resolve(r.PageDict(0)["Contents"]).(*gopdf.Stream); ok {
    data, _ := stm.Data() // decoded, and decrypted if the file is
    _ = data
}
r.Walk(func(ref gopdf.Ref, obj any) bool {
    _ = obj
    return true // false stops the walk
})

// Write: add objects and replace existing ones, appended incrementally.
u := gopdf.Update(r)
ref := u.AddObject(gopdf.NewStream(gopdf.Dict{}, []byte("q 1 0 0 RG 4 w 0 0 m 99 99 l S Q")))
u.SetCatalogEntry("Lang", gopdf.String("en-GB"))
_ = u.Save("odd-out.pdf")
_, _ = ref, lang
```

The reader hands back its own dictionaries: `Clone` one before changing
it, and write the copy back with `SetObject`.

### What a document says about itself

A file carries more than its pages: what a reader should call page 4, what
can be switched off, what it claims to be, and what it has tucked inside.

```go
doc := gopdf.New()

// The numbering a reader sees, which need not be the numbering underneath.
doc.SetPageLabels([]gopdf.PageLabelRange{
    {From: 0, Style: gopdf.LabelRomanLower},          // i, ii, iii, iv
    {From: 4, Style: gopdf.LabelDecimal, Start: 1},   // 1, 2, 3...
    {From: 40, Style: gopdf.LabelDecimal, Prefix: "A-"},
})

// Content that can be switched off.
draft, _ := doc.AddLayer("Draft stamp", false) // starts hidden
p := doc.AddPage()
p.BeginLayer(draft)
p.Text(100, 400, "DRAFT")
p.EndLayer()

// Metadata generated from the information dictionary, and the archival
// profile — which refuses rather than claim a conformance it does not meet.
doc.SetInfo(gopdf.Info{Title: "Report", Author: "Ada Lovelace"})
doc.SetXMP(true)
doc.SetPDFA(gopdf.PDFA2b)
_ = doc.Attach("figures.csv", csv)
_ = doc.Save("report.pdf")
```

And the same things, read back off a file someone else wrote:

```go
r, _ := gopdf.Open("report.pdf")

fmt.Println(r.PageLabel(3))  // "iv"
for _, l := range r.Layers() {
    fmt.Println(l.Name, l.On)
}
fmt.Println(r.XMP().Title)

// A tagged document says what its content is, not just where it sits.
if r.Tagged() {
    for _, h := range r.StructOutline() {
        fmt.Printf("%*s%s (page %d)\n", h.Level*2, "", h.Text, h.Page+1)
    }
    fmt.Println(r.StructText()) // in reading order, from the structure
}

for _, a := range r.Attachments() {
    data, _ := a.Data()
    fmt.Println(a.Name, len(data), a.Description)
}

for _, issue := range r.CheckPDFA(gopdf.PDFA2b) {
    fmt.Println(issue) // page 2: every font must be embedded (/F1 is Helvetica...)
}
```

An incremental update can change any of them without rewriting the file:
`SetPageLabels`, `SetLayerVisible`, `SetXMP`, `Attach` and
`RemoveAttachments` are all on `Updater` too.

### Merge, watermark, encrypt

```go
gopdf.Merge("combined.pdf", "a.pdf", "b.pdf")
gopdf.ExtractPages("first-two.pdf", "input.pdf", 0, 1)

doc := gopdf.New()
for i := 0; i < src.NumPages(); i++ {
	page, _ := doc.ImportPage(src, i)      // an imported page is a normal Page
	page.Push()
	page.SetAlpha(0.3, 0.3)
	page.RotateAt(45, page.Width()/2, page.Height()/2)
	page.SetFont(gopdf.HelveticaBold, 72)
	page.TextAligned(0, page.Height()/2, page.Width(), gopdf.AlignCenter, "DRAFT")
	page.Pop()
}
doc.Encrypt("", "owner-password", gopdf.AllowPrint, gopdf.AES256)
doc.Save("watermarked.pdf")
```

### Redact, and mean it

Covering something with a black rectangle hides it from a reader and
leaves it in the file. This removes it.

```go
r, _ := gopdf.Open("case-file.pdf")
rd := gopdf.Redact(r)

rd.Text("Ada Lovelace")                                  // every occurrence
rd.Pattern(regexp.MustCompile(`\d{3}-\d{2}-\d{4}`))      // every match
rd.Area(2, 60, 200, 180, 40)                             // a rectangle on page 2
rd.Match(func(run *gopdf.TextRun) bool {                 // anything else
	return run.FontName == "F3"
})

marks, _ := rd.Marks()          // review before committing to it
for _, m := range marks {
	fmt.Printf("%s p%d %q\n", m.Kind, m.Page, m.Text)
}
rd.Save("redacted.pdf")
```

What gets removed, and how:

| Content | What happens |
| --- | --- |
| Text | The glyphs are cut out of the content stream. A gap the same width is left behind, so nothing on the line moves. |
| Images | The pixels in the area are overwritten and the image re-encoded. One that cannot be decoded is dropped whole rather than left. |
| Vector artwork | A path lying entirely inside the area is deleted. One that straddles the edge is reported by `PartialArtwork`, not silently kept. |
| Annotations | Removed, along with whatever text they hold. |
| Metadata | The information dictionary and XMP stream go by default. |
| Second copies | `/Thumb`, `/Alternates` and `/PieceInfo` are dropped: each can hold the page as it was before redaction. |
| Scans | With an OCR engine set, words inside images are found, their pixels overwritten, and every image read again to prove it. |
| Annotations | Their appearance streams are read as well as their strings, and a stale appearance is dropped when the strings change. |

Matching is word-bounded (`Rossi` not inside `Rossini`), joins words
hyphenated across a line break, reads lines a document set one fragment at
a time, and matches non-breaking-space and soft-hyphen spellings — with
the same definition used by the read-back, so the check and the matcher
never disagree.

The output is read back before you get it. If a document draws text in a
way redaction could not reach, `WriteTo` reports it and writes nothing,
rather than handing back a file that looks redacted and is not. Turn the
check off with `SetVerify(false)` if the second parse costs more than the
assurance is worth.

Two properties it is built around. First, a word a content stream split
in two — `Administra` then `tion`, or one glyph at a time, as justified
documents often are — is still matched, because matching runs over a whole
line rather than one operation at a time. Second, the output is a
**complete rewrite**, not an incremental update: an update appends, and
everything it replaced stays readable in the bytes underneath it.

### Pseudonymize, when a marker beats a gap

```go
res, _ := gopdf.PseudonymizeFile("case.pdf", "anonymous.pdf", []gopdf.Pseudonym{
	{From: "Ada Lovelace", To: "[[PII_NAME_1]]"},
	{From: "12 Dorset Street", To: "[REDACTED]"},
})
```

The token need not be the same length — the paragraph re-wraps around it
and keeps its styling. Or it need not move the paragraph at all:

```go
{From: "Ada Lovelace", To: "[[PII_NAME_1]]", FitWidth: true}
```

`FitWidth` keeps the whole token and makes it claim exactly the width
the words it replaced took — shrinking a wider one, padding a narrower
one with a kern — so nothing after it moves. Where every token on a page
fits, the page is edited in place: the strings holding them are
rewritten and nothing else is, kerns included, so a highlight or a rule
or the dots of a dash leader still sit over the same text afterwards.
Shrinking stops at 45% of the run's size, or wherever `MinScale` says: a
key-reversible marker like `[[PII_LOCATION_001]]` is long by
construction, and over a short word it needs a fifth of the size rather
than a half — still searchable, still extractable, still exactly what the
key file holds. A token that will not come down that far is set at the
floor and the paragraph re-wraps as it otherwise would. Across 127 documents of a real corpus the page came back
exactly as it was, tokens aside, on 108 of them — against 22 without
the flag. Where the document's own subset font cannot set the
token (no `[` in it), the inserted text falls back to a standard font
matched to the face, and only ever the inserted text. Mappings are also
expanded into the spellings a document might have used, so a name typed
with an ordinary space still matches one written with a non-breaking one. It reaches the copies of a name that nothing draws
but everything reads: the metadata, the XMP packet, annotation notes,
bookmark titles, form field values. Then it reads the result back and
withholds it if any original is still findable.

Full guide: **[docs/REDACTION.md](docs/REDACTION.md)**.

### Sanitize to an allowlist (`KeepOnly`)

When a file comes from outside — or after redaction, when carrying over
unknown application keys is unacceptable — `KeepOnly` rebuilds the
document from a closed list of known entries and drawing operators.
Anything not on the list (scripts, attachments, forms, hidden layers,
thumbnails, private keys, EXIF/XMP/IPTC inside JPEGs, unreachable objects
and earlier revisions) is never followed and never written; if any
reachable object was not rebuilt, the copy is refused.

```go
r, _ := gopdf.Open("untrusted.pdf")
var clean bytes.Buffer
report, err := gopdf.KeepOnly(r, &clean, gopdf.KeepPolicy{
	WebLink: func(uri string) bool { return strings.HasPrefix(uri, "https://example.com/") },
})
fmt.Printf("stripped %d scripts, %d attachments, %d annotations\n",
	report.Scripts, report.Attachments, report.Annotations)
```

### Sign a document, and check the ones already on it

```go
r, _ := gopdf.Open("contract.pdf")
u := gopdf.Update(r)
u.Sign(gopdf.SignOptions{
	Certificate: cert,           // *x509.Certificate
	Key:         key,            // any crypto.Signer, including an HSM
	Name:        "Ada Lovelace",
	Reason:      "Approval",
})
u.Save("signed.pdf")
```

The signature is a detached PKCS#7 blob covering every byte of the file
except itself, written as an incremental update — so signing a document
twice leaves the first signature intact and still valid. Reading and
verifying work on anything, not just files gopdf wrote:

```go
for _, s := range r.Signatures() {
	err := s.Verify() // checks ByteRange, file digest, and CMS signature
	fmt.Println(s.Signer, s.When, s.CoversWholeFile, err == nil)
	// Or also verify the certificate chain offline against explicit roots:
	// chains, err := s.VerifyWith(x509.VerifyOptions{Roots: rootPool})
	// If an RFC 3161 timestamp is attached:
	// err = s.VerifyTimestamp()
	// tsaChains, err := s.VerifyTimestampWith(x509.VerifyOptions{Roots: rootPool})
}
```

`Verify` checks cryptographic integrity over the signed bytes and
`CoversWholeFile` reports whether anything was appended after signing.
`VerifyWith` and `VerifyTimestampWith` run strictly offline against an
explicit, non-nil `x509.NewCertPool()` — `nil` roots and OS-backed
`x509.SystemCertPool()` pools are refused so certificate validation never
delegates to platform verifiers that may perform outbound AIA, OCSP or CRL
network fetches. `VerifyWith` accepts a signing certificate issued for any
purpose; to refuse certificates that weren't issued for signing documents
(for example a time-stamping-only certificate), call
`s.VerifyWithPolicy(opts, gopdf.SignerPolicy{RequireDocumentSigningEKU: true})`.

Full guides, the complete API tour and the design notes are in the
**[documentation](https://salvionidigitalsolutions.github.io/gopdf/)**.

## Examples

| Command | What it shows |
| --- | --- |
| [`examples/demo`](examples/demo) | Every drawing feature on three pages |
| [`examples/stamp`](examples/stamp) | Watermarking an existing PDF |
| [`examples/edit`](examples/edit) | Listing and rewriting text in place |
| [`examples/redact`](examples/redact) | Removing text permanently, with a dry run first |

```bash
go run ./examples/edit -in report.pdf -list
```

```bash
go run ./examples/edit -in report.pdf -out final.pdf -replace "DRAFT=FINAL"
```

```bash
go run ./examples/redact -in case.pdf -list -text "Ada Lovelace"
```

## Correctness

Coordinates are in points (1/72 inch) with the origin at the **top-left**
of the page; `Mm`, `Cm` and `Inch` convert other units.

- **1,700+ tests** across the module (the root package, `internal/ccitt`,
  the OCR engines and the `scan2pdf` command), including differential
  cross-checks against Poppler, qpdf, OpenJPEG, OpenSSL, and Tesseract,
  covering the writer, the parser
  (in-memory & lazy `io.ReaderAt` streaming, `/ObjStm /Extends` chains, and
  strict generation checks), the font subsetter (including baked `gvar`
  variable-font subsets), OpenType `GPOS` PairPos/MarkToBase/MarkToMark,
  `GSUB` Types 1/2/3/4/5/6/8, `cmap` 10/13/14, Variable (`fvar`/`avar`/
  `gvar` & `CFF2`) & Color (`CPAL`/`COLR` v0/v1, `sbix`, `CBDT`/`CBLC`)
  fonts, BiDi/Arabic/Indic/Khmer shaping, custom/predefined CJK CMaps,
  `/ReversedChars` & `/E` extraction, the filters (including JBIG2,
  lossless/lossy JPEG 2000 + Part 2 `CAP`/`DFS`/`ATK`/`MCT`/`MCC`/`MCO`,
  `/Interpolate` bilinear sampling, explicit/colour-key `/Mask`, and
  `/Matte` un-blending), password (RFC 4013 SASLprep/NFKC R=6), `/Perms`,
  encrypted `/ObjStm`, `/EFF`, **ISO/TS 32003 AES-256-GCM**, public-key RSA
  PKCS#1/OAEP & ECDH `KeyAgreeRecipientInfo` encryption, built-in ICC
  profiles, active `/OutputIntents`, group `/CS`, `DeviceN /NChannel`,
  spot/CMYK overprint & ISO 18619 BPC colour management, `/AIS`/`/TK`,
  active halftone screening, CxF spectral colours, editing, reflow,
  multi-page flow, interactive forms (with `/RV` rich text styling),
  FDF/XFDF, PAdES-LTA, RSASSA-PSS, legacy `adbe.x509.rsa_sha1`, & **ISO/TS
  32001 FIPS 202 SHA-3-256/384/512** signatures (including
  `signingCertificateV2` verification), offline RFC 3161 timestamps,
  offline `/DSS` CRL/OCSP revocation & MDP tamper auditing, unencrypted &
  encrypted linearization, deep PDF/A-1..4, PDF/X-1a/3/4/6, PDF/UA-1/2
  (with typed `StructAttr` `/A` & `/C`/`ClassMap`), PDF 2.0 (including
  extended `/AF` across StructElems, XObjects, Annotations & Marked
  Content), multimedia, prepress, redaction, rendering, attachments and the
  local scanned-to-editable OCR pipeline
- **Text extraction measured against `pdftotext`** over 918 real
  documents: agreement rose from 0.773 to 0.849 when word breaks started
  being measured rather than guessed, improving 581 files and regressing
  35. Two later corrections were measured the same way, over 127
  documents: asking the font's own encoder how wide a space is rather
  than assuming code 32 — which in a CID font is whichever glyph happens
  to sit there — changed one document and moved it closer to Poppler;
  and reading the pen move that follows a drawn space as justification
  rather than as a second word break cut runs of two-or-more spaces from
  2,172 to 1,621, changing 30 documents, 29 of them closer to Poppler and
  none farther
- **Swept against 4,635 real PDFs** — macOS and application resources, Go
  module fixtures, and a 130,000-file legal corpus spanning Word,
  StarOffice, LibreOffice, iText, Aspose, Quartz, groff and TeX, PDF 1.1
  through 2.0. Every one opens, extracts and round-trips. A further
  **3,613-file redaction sweep** removed a word from each and confirmed it
  was gone from both the text and the raw bytes, and a **2,000-file flow
  sweep** replaced a word with a much longer one and checked the
  paragraph reflowed intact. Between them the sweeps found four real
  bugs, all fixed and now regression-tested.

  A later **4,000-document redaction sweep** removed a word from each and
  had `pdftotext` confirm it was gone: 3,986 succeeded, none silently,
  and none produced a damaged document. The 137 that were refused rather
  than written turned out to be the matcher and the verifier reading the
  same page differently — a gap inside one show-text operation, and a
  word hyphenated across a line — and fixing both left 14
- **Generated documents, as many as there is patience for.** A corpus of
  real files covers what those files happen to do; a generator covers the
  combinations nobody thought of, and hands back a seed that reproduces a
  failure exactly. Each seed builds a document from a different mixture of
  page sizes, rotations, fonts, colours, transforms, transparency,
  compression and object streams, and the properties asserted are the
  ones that must hold for any document at all: it parses with a
  cross-reference table that leads everywhere, every word written comes
  back out, writing it again changes nothing, it renders, and what
  redaction says it removed is gone from the text and from the bytes.
  **250,000 documents** have been through it
- **Fuzz targets** for the PDF reader, the TrueType, CFF and Type 1
  parsers, the content-stream lexer, the CMap parser, the stream filters,
  calculator functions, ICC profile parser, JPEG 2000 and JBIG2 decoders,
  with a checked-in regression corpus. Fuzzing has found and fixed real bugs: a
  denial-of-service in `cmap` parsing, and one in JBIG2 where the sizes a
  stream declares decided how many pixels to walk — forty-three bytes kept
  the decoder busy for thirteen seconds before reporting the stream
  malformed, and now take 245 microseconds
- **Rendering measured against `pdftoppm`**: across 1,500 documents
  99.9% of the glyphs a page asks for are drawn, and on the check that
  matters — ink where the reference has none — the median page scores
  zero and 99% are under two per cent
- **The JPEG 2000 decoder is checked against OpenJPEG**, on streams
  OpenJPEG wrote: 36 of them, one for each thing the standard lets a
  stream do. A lossless one has to come back as the picture it was made
  from, to the sample; a lossy one within a level of what OpenJPEG makes
  of the same bytes. Streams with their packet headers kept apart, which
  no encoder to hand writes, are made from ones without and handed to
  OpenJPEG as well, so the test cannot pass on two mistakes that agree.
  Every prefix of a stream and every single damaged byte has been tried
  for a panic or a hang
- **Validated against Poppler** in both directions: files gopdf writes are
  read by an independent implementation, and files other tools wrote are
  read, edited and rewritten by gopdf with their text preserved.
  The JBIG2 decoder is checked against Poppler's own, which is an
  independent implementation of the same specification: a stream goes
  through both and every pixel has to match — 113 streams, covering
  every generic-region template, MMR, arithmetic and Huffman symbol
  dictionaries and text regions in every layout, refinement, symbols
  built from other symbols, halftones and the combination operators.
  The comparison found two conformance mistakes in the test encoder and
  one in the decoder that a round trip could not see. It also found
  where Poppler itself departs from the specification; the seventeen
  streams that land there are named, with the reason, and left to the
  round trip.
  Attachments extracted by gopdf are byte-identical to `pdfdetach`, and
  every font a stream selects is checked to be declared where that
  stream resolves names — a thing gopdf's own forgiving reader could not
  have caught.
  Signatures (both `adbe.pkcs7.detached` and PAdES `ETSI.CAdES.detached`)
  are checked with `pdfsig`, which reports them valid and the document
  wholly covered; CMS blobs and public-key envelopes are verified with
  OpenSSL; and linearized files are validated with `qpdf --check-linearization`
  with zero errors or warnings
- Unencrypted output is byte-for-byte **deterministic**
- Stream decoding is bounded against decompression bombs

## Limitations

Stated plainly, because they matter when choosing a library:

- The document's own words can only be re-set in the document's own
  fonts, and a subset carries only the glyphs its pages draw. Inserted
  text is not held to that: a token whose characters the subset lacks is
  set in a standard font matched to the face, and only ever the inserted
  text. A letter the document draws only inside a ligature — an `f` in a
  face that always joins it — can be written back, because the ligature
  is invertible as a run even though it is not invertible one rune at a
  time. What remains impossible is refused rather than mangled.
- An incremental update only grows a file; superseded objects stay in it.
- Object streams (`CompressObjects`) are opt-in and supported on both
  unencrypted and encrypted documents (ISO 32000-1 §7.6.1 keeps `/Encrypt`
  outside any object stream while encrypting the `/ObjStm` stream itself).
- Reflow (`TextBlock`) re-wraps within the lines a paragraph already
  occupies. Use a `Flow` when the length changes: it adds or removes
  lines and moves the text below. A flow moves text, not images or
  rules. Where the font has no space glyph — a document that sets every
  word separately and never draws one embeds a subset without it — the
  gap is written as a move, which is what that document already did.
  A single-page `Flow` refuses to run past the bottom of its page; use
  `Updater.ReplaceTextFlowAcrossPages` (or `Document.FlowParagraphs` for
  new documents) when a paragraph needs to spill onto following pages.
- `FillForm` flattens; `FillFormInteractive` keeps fields editable.
- Permission flags on encrypted documents are advisory, as the PDF
  specification defines them — they are not a security boundary.
- Signatures support `adbe.pkcs7.detached`, PAdES-B/T/LT/LTA
  (`ETSI.CAdES.detached` with RFC 5035 `signingCertificateV2`, `/DSS` +
  `/VRI` validation stores, standalone `/Type /DocTimeStamp` via
  `Updater.AddDocumentTimestamp`), certifying `/DocMDP` and `/FieldMDP`
  transforms, signature field `/SV` seed values, and local offline RFC 3161
  timestamp creation and verification (`BuildTimestampToken`,
  `VerifyTimestamp`, `VerifyTimestampWith`). `VerifyWith` and
  `VerifyTimestampWith` validate chains strictly offline against an
  explicit `x509.NewCertPool()` — `nil` roots and OS-backed system trust
  stores are refused so nothing reaches out to the network for AIA, OCSP or
  CRL data. Because gopdf makes zero network calls, contacting an external
  TSA or fetching remote OCSP/CRL responses stays outside the library; pass
  any caller-supplied timestamp or revocation material into `SignOptions`,
  `DocumentTimestampOptions`, and `Updater.AddDSS`.
- The archival and prepress profiles (`CheckPDFA`, `CheckPDFX`,
  `CheckPDFUA`) check the structural requirements that go wrong in
  practice — unembedded fonts, encryption, scripts, missing intents,
  untagged headings or missing `/Alt` text. They are not a substitute for
  a formal certification engine that validates every font program table
  and colour-management profile byte.
- JBIG2 images are both decoded in every coding the standard defines
  (generic regions arithmetic or MMR including Amendment 2 `EXTTEMPLATE=1`
  with 12 AT pixels, symbol dictionaries and text regions, refinement,
  halftone regions, unknown-length segments) and written cleanly
  (`AddJBIG2Image`, `EncodeJBIG2`, `EncodeJBIG2MMR`).
- JPEG 2000 images are both decoded whole (Part 1 reversible and
  irreversible wavelets, tiles and tile-parts, precincts, quality layers,
  all five packet orders and POC changes, all code-block styles, regions of
  interest, packed packet headers, subsampled components, embedded `colr`
  ICC profiles, `SMaskInData=2` un-premultiplication, plus JPX Part 2
  `jpch`/`jplh` boxes and `colr` METH 3/4 / EnumCS 11/14/21) and written
  both losslessly (multi-level 5/3 + RCT) and lossily (multi-level 9/7 +
  ICT + dead-zone quantization via `AddJPEG2000Image`,
  `AddJPEG2000ImageLossy`, `EncodeJPEG2000WithOptions`, verified against
  OpenJPEG and Poppler).
- Rendering draws a glyph from the outlines the document carries
  (TrueType, OpenType/CFF, bare CFF, embedded Type 1, and Type 3 glyph
  procedures). A font the document names but does not embed has no
  outlines to draw; supply `SubstituteFont` (such as `SystemFonts()`) to
  fill those in, or leave them undrawn and inspect `RenderPageDetail`.
- Redaction removes *content*. A string can also live somewhere
  structural — a font's `/BaseFont` name, for instance — and that is not
  content to remove. Attachments are always removed, because no text rule
  reaches into an attached file. Vector artwork that straddles the edge
  of an area is covered but not deleted; `PartialArtwork` reports it so
  you can enlarge the area. A rewrite writes an encrypted source out
  unencrypted, since re-encrypting is a decision to take deliberately.

## Roadmap

**[docs/CONFORMANCE.md](docs/CONFORMANCE.md)** tables what of ISO 32000-1
and ISO 32000-2 is read, written and drawn, clause by clause. All six
planned conformance phases — including every row of the ISO 32000-2
(PDF 2.0) table — are complete. Intentionally outside library scope:
viewer-side JavaScript/XFA execution and legacy RC4 encryption writing
(deprecated by ISO 32000-2).

## License

[MIT](LICENSE)
