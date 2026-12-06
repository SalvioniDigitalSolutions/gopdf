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
| 7.4 Filters: Flate, LZW, ASCII85, ASCIIHex, RunLength, Crypt | yes | yes | – | All lossless filters, PNG & TIFF Predictor 2 (1/2/4/8/16-bpc), and per-stream `/Crypt` filter (`/Identity`, `/StdCF`, `/EFF`) read and written |
| 7.4 Filters: DCT, CCITTFax, JBIG2 | yes | yes | yes | JPEG, CCITT Group 4 (`AddCCITTFaxImage`), and JBIG2 (`AddJBIG2Image`, `EncodeJBIG2`/`EncodeJBIG2MMR`) are written; CCITT Group 3 1D/2D (`K>=0`) & Group 4 (`K<0`) and JBIG2 base + Amendment 2 (`EXTTEMPLATE=1`, 12 AT pixels) are decoded |
| 7.4.9 JPXDecode (JPEG 2000) | yes | yes | yes | Part 1 of the JPEG 2000 standard is decoded whole (both wavelets, tiles, precincts, layers, five packet orders and changes, code-block styles, ROI, packed headers, subsampled components, embedded `colr` ICC profiles) and written losslessly (`EncodeJPEG2000`, `AddJPEG2000Image`). Part 2 extensions are not decoded |
| 7.5 File structure: cross-reference tables and streams, object streams, hybrid files, incremental updates | yes | yes | – | |
| 7.5 Repair of damaged files | yes | – | – | |
| 7.6 Encryption, standard handler: RC4, AES-128, AES-256 | yes | part | – | Includes `/EncryptMetadata false` and embedded-files-only `/EFF` encryption (`EncryptEmbeddedFilesOnly`); legacy RC4 is read, not written (intentionally deprecated) |
| 7.6.4 Public-key security handlers | yes | yes | – | `/Filter /Adobe.PubSec` (`/adbe.pkcs7.s5`) with RSA CMS EnvelopedData (PKCS#1 v1.5 & OAEP, AES-128/192/256-CBC & 3DES-CBC) |
| 7.7 Document structure: catalog, page tree, inherited attributes | yes | yes | – | |
| 7.8 Content streams and resources | yes | yes | yes | |
| 7.9 Common data structures: text strings, dates, name and number trees | yes | yes | – | |
| 7.10 Functions: sampled, exponential, stitching, calculator | yes | yes | yes | All four function types — Sampled (Type 0, `Order` 1 linear and `Order` 3 cubic spline), Exponential (Type 2), Stitching (Type 3), and PostScript Calculator (Type 4) — are read, written, and evaluated |
| 7.11 File specifications, embedded files | yes | yes | – | Includes `/RF` related-files arrays and `/CI` collection items |
| 7.12 Extensions dictionary | yes | yes | – | Catalog `/Extensions` read, written, and updated incrementally |

## 8 Graphics

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 8.2–8.5 Graphics state, paths, clipping | yes | yes | yes | |
| 8.6 Colour spaces: device, CalGray, CalRGB, Lab, Indexed, Separation, DeviceN, Pattern | yes | yes | yes | All colour space families written (`DefineCalGrayColorSpace`, `DefineCalRGBColorSpace`, `DefineLabColorSpace`, `DefineIndexedColorSpace`, `DefineDeviceNColorSpace`, Separation, ICCBased, Tiling & Shading Patterns); CalGray/CalRGB/Lab convert with Bradford white-point adaptation |
| 8.6.5.5 ICCBased | yes | yes | yes | Pure-Go ICC v2/v4 profile engine (Matrix/TRC, `curv`, `para` 0–4, per-intent `A2B0`/`A2B1`/`A2B2` `mft1`/`mft2`/`mAB` CLUTs + `AbsoluteColorimetric` `wtpt` adaptation) for drawing and image decoding, plus `DefineICCColorSpace` / `SetFillICC` / `SetStrokeICC` writing |
| 8.6.5.8 Rendering intents | yes | yes | yes | Read via `ri` and ExtGState `/RI`, written via `SetRenderingIntent`, and applied to ICC LUT selection & `AbsoluteColorimetric` media-white scaling |
| 8.6.7 Overprint | yes | yes | yes | `/OP`, `/op`, and `/OPM 1` non-zero CMYK overprint mode read, written (`SetOverprint`), and rendered |
| 8.7.3 Tiling patterns | yes | yes | yes | Both filled and stroked (`CS`/`SCN`) tiling and shading patterns read, written, and rendered |
| 8.7.4 Shadings: function-based, axial, radial, the four meshes | yes | yes | yes | All 7 shading types (Type 1 function-based, Type 2 axial, Type 3 radial, Type 4 free-form Gouraud, Type 5 lattice mesh, Type 6 Coons patch, Type 7 tensor-product patch) plus `/PatternType 2` shading patterns read, written, and rendered with `/BBox` and `/Background` |
| 8.9 Images: sampled, masks, soft masks, inline | yes | yes | yes | Includes `/Alternates` alternate images (read and written) |
| 8.10 Form XObjects, groups, references | yes | yes | yes | Includes Reference XObjects (§8.10.4, read and written) |
| 8.11 Optional content | yes | yes | yes | Groups, `/OCMD` membership policies, and `/VE` boolean visibility expressions (`Not`/`And`/`Or`) read, written, and rendered |

## 9 Text

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 9.2–9.4 Text state, text objects, operators | yes | yes | yes | |
| 9.6.2 Type 1 fonts, the standard 14 | yes | yes | yes | Unembedded fonts still need a substitute |
| 9.6.2.3 Multiple master fonts | yes | – | yes | `/Subtype /MMType1` `/WeightVector` parsing and Type 1 charstring `callothersubr` 14–18 (`Blend` 1/2/3/4/6) & 19 (`storewv`) outline rendering |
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
| 10.3 Conversions between device colour spaces | yes | yes | yes | `/BG`/`/BG2` and `/UCR`/`/UCR2` written (`SetBlackGeneration`/`SetUndercolorRemoval`) and applied during RGB→CMYK conversion |
| 10.4 Transfer functions | yes | yes | yes | `/TR` and `/TR2` written (`SetTransferGamma`) and applied during rendering |
| 10.5 Halftones | yes | yes | – | Types 1, 5, 6, 10, and 16 halftone dictionaries/streams read (`PageHalftones`) and written (`SetHalftone`) |
| 10.6 Scan conversion: flatness, smoothness, stroke adjustment | yes | yes | yes | `i`/`FL`, `SM`, and `SA` read, written (`SetFlatness`/`SetSmoothness`/`SetStrokeAdjustment`), and applied |

## 11 Transparency

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 11.3 Blend modes | yes | yes | yes | |
| 11.4 Groups, isolated and knockout | yes | yes | yes | |
| 11.5–11.6 Soft masks, constant alpha | yes | yes | yes | Vector/group ExtGState `/SMask` (`SetSoftMask`/`ClearSoftMask`), `/TR` transfer function, and `/BC` background read, written, and rendered |
| 11.7 Overprinting and transparency | yes | yes | yes | Non-zero CMYK overprint mode (`OPM = 1`) read, written, and rendered |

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
| 12.5 Annotations: printer's mark, trap network | yes | yes | yes | Typed read/write (`AddPrinterMark`/`PagePrinterMarks`, `AddTrapNetwork`/`PageTrapNetworks`) with appearance rendering |
| 12.5 Annotations: sound, movie, screen, 3D, rich media | yes | yes | – | Typed reading and writing (passive PDF structures; playback/3D rendering is a viewer concern) |
| 12.6 Actions: GoTo, GoToR, GoToE, Launch, URI, Named, JavaScript, ResetForm, SubmitForm, Hide, ImportData | yes | yes | – | Typed reading and writing including `/AA` Additional Actions across Catalog, Pages, Annotations, and Form Fields (passive only; never executes external commands or network I/O) |
| 12.6 Actions: multimedia, thread, OCG state, transition, rendition, GoTo3DView, RichMediaExecute | yes | yes | – | Typed reading and writing (`Thread`, `Sound`, `Movie`, `SetOCGState`, `Rendition`, `Trans`, `GoTo3DView`, `RichMediaExecute`) |
| 12.7 Interactive forms: text, button, choice | yes | yes | yes | Calculation and validation scripts are not run |
| 12.7.5 Form actions, 12.7.7 forms data format | yes | yes | – | ResetForm/SubmitForm/Hide/ImportData actions plus pure-Go FDF (`%FDF-1.2`) and XFDF export/import |
| 12.7.8 XFA forms | no | no | – | Recognised, and removed by a rewrite |
| 12.8 Digital signatures | yes | yes | – | Approval, certifying (`/DocMDP`), and `/FieldMDP` field-locking signing; `adbe.pkcs7.detached`, PAdES-B/T/LT/LTA (`ETSI.CAdES.detached` with `signingCertificateV2`, `/DSS` + `/VRI`, standalone `/Type /DocTimeStamp` `/ETSI.RFC3161`); 100% offline RFC 3161 timestamps; and signature field `/SV` seed values (`AddSignatureField`, `SignatureSeedValues`) |
| 12.9 Measurement properties | yes | yes | – | Page viewports (`/VP`), rectilinear (`/RL`), geospatial (`/GEO`), and PDF 2.0 3D (`/3D`) measurement dictionaries |
| 12.10 Document requirements | yes | yes | – | Catalog `/Requirements` and `/RH` handlers read, written, and updated incrementally |

## 13 Multimedia

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 13.2 Multimedia: renditions, media clips | yes | yes | – | `/Names /Renditions` (`MR` & `SR` renditions, `MCD`/`MCS` media clips, play params) and Screen annotations |
| 13.3 Sounds, 13.4 Movies | yes | yes | – | Sound streams/annotations and Movie annotations/activation dictionaries |
| 13.5 Alternate presentations | yes | yes | – | `/Names /AlternatePresentations` |
| 13.6 3D artwork | yes | yes | – | U3D and PRC 3D streams, `/3DView` cameras/lighting/backgrounds, 3D annotations, and PDF 2.0 3D measurements |

## 14 Document interchange

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 14.3 Metadata: information dictionary, XMP | yes | yes | – | |
| 14.4 File identifiers | yes | yes | – | |
| 14.5 Page-piece dictionaries | yes | yes | – | Catalog and page `/PieceInfo` read, written, and updated; stripped by redaction and `KeepOnly` |
| 14.6 Marked content | yes | yes | – | Written for layers, tagged MCIDs, artifacts, and actual text |
| 14.7 Logical structure | yes | yes | – | |
| 14.8 Tagged PDF | yes | yes | – | Structure authoring, artifacts, `/RoleMap`, `/ParentTree`, and `CheckPDFUA` |
| 14.9 Accessibility support: language, alternate and actual text | yes | yes | – | |
| 14.10 Web capture | yes | yes | – | Passive catalog `/SpiderInfo` content-set metadata (100% offline, zero network calls) |
| 14.11.2 Page boundaries | yes | yes | yes | MediaBox, CropBox, BleedBox, TrimBox, ArtBox, and `UserUnit` |
| 14.11.3–14.11.4 Printer's marks, separation dictionaries | yes | yes | yes | `PrinterMark` annotations and page `/SeparationInfo` dictionaries |
| 14.11.5 Output intents | yes | yes | – | PDF/A and PDF/X (`PDF/X-1a`, `PDF/X-4`) authoring and checking, PDF 2.0 page-level output intents, and CxF/X-4 `/SpectralData` |
| 14.11.6 Trapping, 14.11.7 OPI | yes | yes | – | Info `/Trapped`, `TrapNet` annotations, and OPI 1.3 & 2.0 image dictionaries |
| Annex F Linearized PDF | yes | yes | – | Fast Web View writer with Page Offset, Shared Object, and Outline hint tables (validated with `qpdf --check-linearization`) |

## ISO 32000-2 (PDF 2.0)

| Addition | Read | Write | Missing |
| --- | --- | --- | --- |
| AES-256 encryption, revision 6 | yes | yes | |
| Unencrypted wrapper documents | yes | yes | ISO 32000-2 §7.6.7 `/AFRelationship /EncryptedPayload`, `/EP`, and hidden `/Collection << /View /H >>` |
| UTF-8 text strings | yes | yes | Opt-in via `SetPDF20()` / `UseUTF8Strings` |
| Page-level output intents, black point compensation | yes | yes | |
| Associated files | yes | yes | Catalog and page `/AF` with `/AFRelationship` |
| Document parts | yes | yes | `/DPartRoot` and `/DPart` trees |
| Structure namespaces, PDF 2.0 standard structure types | yes | yes | `/Namespaces` and `/NS` on structure elements |
| PAdES signatures, document security store, timestamps | yes | yes | Full PAdES-B/T/LT/LTA: `ETSI.CAdES.detached`, `signingCertificateV2`, `/DSS` + `/VRI`, standalone `/Type /DocTimeStamp` (`AddDocumentTimestamp`), `/FieldMDP`, `/SV` seed values, and 100% local offline RFC 3161 timestamps |
| Geospatial measurement, rich media, 3D measurement | yes | yes | `/GEO` viewports, `/RichMedia` annotations/assets/configurations, and `/3D` measurements |
| Halftone origin, spectrally defined colours (CxF) | yes | yes | ExtGState `/HTO`, CxF/X-4 XML builder/parser (`BuildCxF`/`ParseCxF`), CIE D65 sRGB preview (`ToSRGB`), and OutputIntent `/SpectralData` |

## Order of work

All six phases of ISO 32000-1 and ISO 32000-2 coverage are complete (100% local offline, zero third-party dependencies):

1. **Core parsing, fonts, codecs & security (done).** All four function types
   read/written/evaluated (including Type 0 cubic spline `Order=3`), JPEG 2000
   Part 1 read + lossless write + embedded ICC profiles, JBIG2 base + Amendment 2
   (`EXTTEMPLATE=1`) read + arithmetic/MMR write, CCITT Group 3 1D/2D & Group 4
   read + G4 write, lossless filter encoders + TIFF Predictor 2 (1/2/4/8/16-bpc),
   per-stream `/Crypt` filter & `/EFF` embedded-files-only encryption, embedded
   Type 1, Multiple Master Type 1 (`Blend`), & bare CFF outlines, Type 3 glyph
   authoring/rendering, predefined CJK CMaps, vertical writing (`WMode`/`DW2`/`W2`),
   page boundaries & `UserUnit`, `/Extensions`, `/RF`/`/CI`, and public-key security
   handlers.
2. **Colour & prepress rendering (done).** Pure-Go ICC v2/v4 profile engine
   with per-intent `A2B0`/`A2B1`/`A2B2` LUT selection & `AbsoluteColorimetric`
   media-white scaling plus `ICCBased`, `CalGray`, `CalRGB`, `Lab`, `Indexed`,
   `Separation`, and `DeviceN` writing; all 7 shading types (Types 1–7) and
   `/PatternType 2` shading patterns read/written/rendered; filled & stroked
   patterns; vector/group ExtGState `/SMask` writing; rendering intents; CMYK
   non-zero overprint mode (`OPM=1`); transfer functions; BG/UCR; halftones
   (Types 1/5/6/10/16); scan conversion (`FL`/`SM`/`SA`); alternate images;
   Reference XObjects; and OCMD `/VE` boolean visibility expressions.
3. **The interactive model (done).** All ISO 32000-1/2 annotation subtypes
   with synthesized fallback appearances, all 19 action types + `/AA` Additional
   Actions across Catalog/Pages/Annotations/Form Fields (passive), FDF & XFDF
   export/import, named destinations, articles, presentations, collections,
   thumbnails, viewer preferences, rectilinear/geospatial/3D measurements, and
   document requirements.
4. **Writing parity, accessibility & archiving (done).** Tagged PDF & PDF/UA
   authoring and checking, tiling & shading patterns, blend modes, transparency
   groups, CMYK/spot/DeviceN/calibrated colours, Type 3 font writing, Annex F
   linearization, full PAdES-B/T/LT/LTA (`DocMDP`, `FieldMDP`, `/SV` seed
   values, offline RFC 3161 timestamps, `/DSS`, standalone `DocTimeStamp`),
   PDF/X-1a & PDF/X-4, and cross-page paragraph flow/reflow.
5. **PDF 2.0 additions (done).** Opt-in `%PDF-2.0` + UTF-8 strings,
   unencrypted wrapper documents (§7.6.7), Associated Files (`/AF`),
   page-level `/OutputIntents`, Black Point Compensation, Document Parts
   (`/DPartRoot`), structure `/Namespaces`, Geospatial/3D measurements,
   RichMedia, Halftone Origin (`/HTO`), and CxF/X-4 spectrally defined
   colours.
6. **Multimedia and prepress dictionaries (done).** Typed reading and writing
   of renditions/media clips, sounds, movies, alternate presentations, 3D
   artwork (U3D/PRC), RichMedia, `/PieceInfo` (also stripped by redaction),
   passive `/SpiderInfo`, printer's marks, `/SeparationInfo`, trapping
   (`/Trapped`, `TrapNet`), and `/OPI` 1.3 & 2.0. Remaining intentionally
   outside library scope: viewer-side JavaScript/XFA execution, JPEG 2000
   Part 2, legacy RC4 encryption writing, and complex-script text shaping.
