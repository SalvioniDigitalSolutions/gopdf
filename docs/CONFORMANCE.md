# Coverage of ISO 32000

What of the PDF standard this package covers, clause by clause, and the
order the rest is being added in. Clause numbers are those of ISO
32000-1:2008 (PDF 1.7); the additions of ISO 32000-2 (PDF 2.0) have a
table of their own.

A feature is covered three ways, and a library can do each without the
others:

- **Read** — a file that uses it is parsed and the feature reaches the
  caller through the typed API.
- **Write** — the typed API produces it.
- **Draw** — `RenderPage` paints it as a viewer would. Only what changes
  the look of a page has this column.

`yes`, `part` or `no` in each; `–` where the column does not apply.
Whatever the typed API has no word for is still reachable through the
object graph (`Resolve`, `Walk`, `AddObject`, `SetObject`) and survives
an incremental update untouched; the tables are about the typed API.

The table is an audit of the code, not the report of a validator. A row
moves to `yes` with the test that shows it.

## 7 Syntax

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 7.2–7.3 Lexical conventions, objects | yes | yes | – | |
| 7.4 Filters: Flate, LZW, ASCII85, ASCIIHex, RunLength, Crypt | yes | part | – | Written streams are Flate or plain |
| 7.4 Filters: DCT, CCITTFax, JBIG2 | yes | part | yes | JPEG is written; fax and JBIG2 are not. The JBIG2 extended template of the later amendment is not decoded |
| 7.4.9 JPXDecode (JPEG 2000) | yes | no | yes | Part 1 of the JPEG 2000 standard is decoded whole: both wavelets, tiles, precincts, layers, the five packet orders and changes between them, every code-block style, regions of interest, packet headers kept apart, subsampled components, and embedded `colr` ICC profiles. Part 2 extensions are not decoded |
| 7.5 File structure: cross-reference tables and streams, object streams, hybrid files, incremental updates | yes | yes | – | |
| 7.5 Repair of damaged files | yes | – | – | |
| 7.6 Encryption, standard handler: RC4, AES-128, AES-256 | yes | part | – | RC4 is read, not written |
| 7.6.4 Public-key security handlers | yes | yes | – | `/Filter /Adobe.PubSec` (`/adbe.pkcs7.s5`) with RSA CMS EnvelopedData (PKCS#1 v1.5 & OAEP, AES-128/192/256-CBC & 3DES-CBC) |
| 7.7 Document structure: catalog, page tree, inherited attributes | yes | yes | – | |
| 7.8 Content streams and resources | yes | yes | yes | |
| 7.9 Common data structures: text strings, dates, name and number trees | yes | yes | – | |
| 7.10 Functions: sampled, exponential, stitching, calculator | yes | part | yes | Gradients are written with exponential and stitching functions only. A sampled table is read linearly whatever its `Order` |
| 7.11 File specifications, embedded files | yes | yes | – | Related-files arrays, collection items |
| 7.12 Extensions dictionary | no | no | – | |

## 8 Graphics

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 8.2–8.5 Graphics state, paths, clipping | yes | yes | yes | |
| 8.6 Colour spaces: device, CalGray, CalRGB, Lab, Indexed, Separation, DeviceN, Pattern | yes | yes | yes | DeviceRGB, DeviceCMYK, Separation (spot), and Pattern are written; CalGray, CalRGB, and Lab convert with white-point Bradford chromatic adaptation |
| 8.6.5.5 ICCBased | yes | part | yes | Pure-Go ICC v2/v4 profile engine (Matrix/TRC, `curv`, `para` 0–4, `mft1`/`mft2`/`mAB` CLUTs) applied for drawing and image decoding |
| 8.6.5.8 Rendering intents | yes | no | part | Tracked via `ri` and ExtGState `/RI` |
| 8.6.7 Overprint | yes | no | part | `/OP`, `/op`, and `/OPM 1` non-zero CMYK overprint mode |
| 8.7.3 Tiling patterns | yes | yes | yes | |
| 8.7.4 Shadings: function-based, axial, radial, the four meshes | yes | part | yes | Axial and radial are written; `/BBox` and pattern `/Background` are drawn |
| 8.9 Images: sampled, masks, soft masks, inline | yes | yes | yes | Alternate images |
| 8.10 Form XObjects, groups, references | part | yes | yes | Reference XObjects (8.10.4) |
| 8.11 Optional content | yes | yes | yes | Membership dictionaries are read by their policy, not by a visibility expression; only groups are written |

## 9 Text

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 9.2–9.4 Text state, text objects, operators | yes | yes | yes | |
| 9.6.2 Type 1 fonts, the standard 14 | yes | yes | yes | Unembedded fonts still need a substitute |
| 9.6.2.3 Multiple master fonts | part | no | no | |
| 9.6.3 TrueType fonts | yes | yes | yes | |
| 9.6.5 Type 3 fonts | yes | yes | yes | |
| 9.6.6 Character encodings | yes | yes | yes | |
| 9.7 Composite fonts, CIDFontType0 and 2 | yes | yes | yes | |
| 9.7.5 Predefined CMaps | yes | part | yes | All Table 118 predefined CJK CMaps and custom embedded encoding CMap streams are read; Identity-H and Identity-V are written |
| 9.7.4.3 Vertical writing | yes | yes | yes | `WMode`, `DW2`, `W2`, and `Identity-V` authoring, extraction, and rendering |
| 9.10 Extraction of text content, ToUnicode | yes | yes | – | |
| Shaping of complex scripts, right-to-left text | – | no | – | Outside the standard, and needed to write such text correctly |

## 10 Rendering

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 10.3 Conversions between device colour spaces | – | – | part | `/BG`/`/BG2` and `/UCR`/`/UCR2` parsed into graphics state |
| 10.4 Transfer functions | yes | no | yes | `/TR` and `/TR2` applied during rendering |
| 10.5 Halftones | yes | no | – | Types 1, 5, 6, 10, and 16 halftone dictionaries/streams read via `PageHalftones` |
| 10.6 Scan conversion: flatness, smoothness, stroke adjustment | part | no | part | |

## 11 Transparency

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 11.3 Blend modes | yes | yes | yes | |
| 11.4 Groups, isolated and knockout | yes | yes | yes | |
| 11.5–11.6 Soft masks, constant alpha | yes | yes | yes | Includes soft mask `/TR` transfer function and `/BC` background |
| 11.7 Overprinting and transparency | yes | no | part | Non-zero CMYK overprint mode (`OPM = 1`) |

## 12 Interactive features

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 12.2 Viewer preferences, page layout and mode | yes | yes | – | |
| 12.3.2 Destinations | yes | yes | – | Explicit and named destinations (`/Dests` and `/Names /Dests`) |
| 12.3.3 Document outline | yes | yes | – | |
| 12.3.4 Thumbnails | yes | yes | – | |
| 12.3.5 Collections | yes | yes | – | |
| 12.4.2 Page labels | yes | yes | – | |
| 12.4.3 Articles | yes | yes | – | |
| 12.4.4 Presentations | yes | yes | – | `/Trans` and `/Dur` |
| 12.5 Annotations: text, link, free text, square, circle, highlight, underline, strike-out, squiggly, line, polygon, polyline, stamp, caret, ink, redact, watermark, popup, widget, file attachment | yes | yes | yes | Appearance streams drawn; synthesized fallback appearances rendered when `/AP` is absent |
| 12.5 Annotations: printer's mark, trap network | no | no | part | Typed access. Their appearance streams are drawn |
| 12.5 Annotations: sound, movie, screen, 3D, rich media | no | no | no | |
| 12.6 Actions: GoTo, GoToR, GoToE, Launch, URI, Named, JavaScript, ResetForm, SubmitForm, Hide | yes | yes | – | Typed reading and writing (passive PDF structures only; never executes external commands or network I/O) |
| 12.6 Actions: multimedia, thread, OCG state, transition, rendition | no | no | – | |
| 12.7 Interactive forms: text, button, choice | yes | yes | yes | Calculation and validation scripts are not run |
| 12.7.5 Form actions, 12.7.7 forms data format | part | part | – | ResetForm/SubmitForm/Hide actions supported; FDF/XFDF not parsed |
| 12.7.8 XFA forms | no | no | – | Recognised, and removed by a rewrite |
| 12.8 Digital signatures | yes | yes | – | Approval and certifying (`/DocMDP`) signing, `adbe.pkcs7.detached` and PAdES `ETSI.CAdES.detached` (with `signingCertificateV2`), 100% local offline RFC 3161 timestamps, and `/DSS` LTV store |
| 12.9 Measurement properties | no | no | – | |
| 12.10 Document requirements | no | no | – | |

## 13 Multimedia

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 13.2 Multimedia: renditions, media clips | no | no | – | |
| 13.3 Sounds, 13.4 Movies | no | no | – | |
| 13.5 Alternate presentations | no | no | – | |
| 13.6 3D artwork | no | no | no | |

## 14 Document interchange

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 14.3 Metadata: information dictionary, XMP | yes | yes | – | |
| 14.4 File identifiers | yes | yes | – | |
| 14.5 Page-piece dictionaries | no | no | – | Removed by a redaction; otherwise untouched |
| 14.6 Marked content | yes | yes | – | Written for layers, tagged MCIDs, artifacts, and actual text |
| 14.7 Logical structure | yes | yes | – | |
| 14.8 Tagged PDF | yes | yes | – | Structure authoring, artifacts, `/RoleMap`, `/ParentTree`, and `CheckPDFUA` |
| 14.9 Accessibility support: language, alternate and actual text | yes | yes | – | |
| 14.10 Web capture | no | no | – | |
| 14.11.2 Page boundaries | yes | yes | yes | MediaBox, CropBox, BleedBox, TrimBox, ArtBox, and `UserUnit` |
| 14.11.3–14.11.4 Printer's marks, separation dictionaries | no | no | – | |
| 14.11.5 Output intents | yes | yes | – | PDF/A and PDF/X (`PDF/X-1a`, `PDF/X-4`) authoring and checking, plus PDF 2.0 page-level output intents |
| 14.11.6 Trapping, 14.11.7 OPI | no | no | – | |
| Annex F Linearized PDF | yes | yes | – | Fast Web View writer with Page Offset, Shared Object, and Outline hint tables (validated with `qpdf --check-linearization`) |

## ISO 32000-2 (PDF 2.0)

| Addition | Read | Write | Missing |
| --- | --- | --- | --- |
| AES-256 encryption, revision 6 | yes | yes | |
| Unencrypted wrapper documents | no | no | |
| UTF-8 text strings | yes | yes | Opt-in via `SetPDF20()` / `UseUTF8Strings` |
| Page-level output intents, black point compensation | yes | yes | |
| Associated files | yes | yes | Catalog and page `/AF` with `/AFRelationship` |
| Document parts | yes | yes | `/DPartRoot` and `/DPart` trees |
| Structure namespaces, PDF 2.0 standard structure types | yes | yes | `/Namespaces` and `/NS` on structure elements |
| PAdES signatures, document security store, timestamps | yes | yes | `ETSI.CAdES.detached`, `signingCertificateV2`, `/DSS` + `/VRI`, and 100% local offline RFC 3161 timestamps |
| Geospatial measurement, rich media, 3D measurement | no | no | |
| Halftone origin, spectrally defined colours (CxF) | no | no | |

## Order of work

Each step is the smallest that leaves the package correct on more real
files than before, and each lands with its tests.

1. **What real files do that reads or draws wrongly today.**
   Calculator functions, functions of several inputs and function-based
   shadings (done). JPEG 2000 decoding including embedded ICC profiles
   (done). Embedded Type 1 font programs, bare CFF simple fonts, Type 3
   glyph procedures when drawing, and cryptographic signature verification
   (done). Predefined CJK character maps, vertical writing (`WMode`, `DW2`,
   `W2`), page boundaries & `UserUnit`, and public-key security handlers
   (done). Remaining: the JBIG2 Amendment 2 extended template.
2. **Colour as a press sees it.** Pure-Go ICC v2/v4 profile engine,
   calibrated spaces with white-point adaptation, shading `/BBox` &
   `/Background`, soft mask `/TR`, rendering intents, CMYK non-zero
   overprint mode, transfer functions, BG/UCR, and halftone dictionaries
   (done).
3. **The interactive model.** All common annotation types with synthesized
   fallback appearances when `/AP` is absent, actions, named destinations,
   articles, presentations, collections, thumbnails, and viewer preferences
   (done). Remaining: measurement dictionaries and document requirements.
4. **Writing what was previously read-only.** Tagged PDF & PDF/UA authoring
   and checking, tiling patterns, blend modes, transparency groups,
   CMYK/spot colours, Type 3 font writing, Annex F linearization, PAdES
   certifying signatures + offline RFC 3161 timestamps + `/DSS`, PDF/X-1a
   & PDF/X-4, and cross-page paragraph flow/reflow (done).
5. **PDF 2.0 additions.** Opt-in `%PDF-2.0` + UTF-8 strings, Associated
   Files (`/AF`), page-level `/OutputIntents`, Black Point Compensation,
   Document Parts (`/DPartRoot`), and structure `/Namespaces` (done).
6. **Multimedia and prepress dictionaries.** Sound, movie, screen and
   rendition, 3D and rich media, web capture, printer's marks, trapping,
   OPI, and geospatial/3D measurement: typed reading and writing. Playing
   a movie or driving a press is a viewer's business, not a library's.
