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
| 7.4.9 JPXDecode (JPEG 2000) | yes | yes | yes | Part 1 decoded whole (both wavelets, tiles, precincts, layers, five packet orders and changes, code-block styles, ROI, packed headers, subsampled components, embedded `colr` ICC profiles, `SMaskInData=2` un-premultiplication) plus ISO/IEC 15444-2 Part 2 container boxes (`jpch`/`jplh`, `colr` METH 3/4, EnumCS 11/14/21) and codestream extensions (`CAP`, `DFS`, `ATK` arbitrary lifting kernels, `MCT`/`MCC`/`MCO` multi-component matrices & offsets); written both losslessly (multi-level 5/3 + RCT) and lossily (multi-level 9/7 + ICT + scalar quantization, `EncodeJPEG2000WithOptions`, `EncodeJPEG2000Lossy`, `AddJPEG2000ImageLossy`, embedded ICC `colr`, `cdef` opacity channel) |
| 7.5 File structure: cross-reference tables and streams, object streams, hybrid files, incremental updates | yes | yes | – | Includes `/ObjStm /Extends` chains (§7.5.7), strict generation-number enforcement (§7.3.10), encrypted `/ObjStm` + `/XRef` writing (§7.6.1), and lazy `io.ReaderAt`-backed streaming parsing (`OpenStreaming`, `NewReaderFrom`) |
| 7.5 Repair of damaged files | yes | – | – | |
| 7.6 Encryption, standard handler: RC4, AES-128, AES-256, AES-256-GCM | yes | part | – | Includes `/EncryptMetadata false`, RFC 4013 SASLprep + Unicode NFKC R=6 passwords (127-byte truncation, raw UTF-8 open fallback), cryptographic `/Perms` verification (`PermissionsVerified`, `PermissionsMismatch`, `ErrPermsTampered`; a well-formed `/Perms` that disagrees with `/P` opens with a warning, a missing or malformed one is refused), encrypted `/ObjStm` + `/XRef`, embedded-files-only `/EFF` encryption with `/AuthEvent /EFOpen` (`EncryptEmbeddedFilesOnly`, `AuthEvent`), **ISO/TS 32003:2023 authenticated AES-256-GCM** (`AES256GCM`, `/CFM /AESGCM`, `ErrGCMAuthFailed`), and **ISO/TS 32004:2024 whole-file MAC integrity protection** (`EnableEncryptionMAC`, `/AuthCode` CMS `AuthenticatedData` with HKDF + `/KDFSalt` + AES Key Wrap + HMAC-SHA-256/384/512, bit 13 downgrade protection, `HasMAC`/`MACRequired`/`VerifyMAC`/`ErrMACTampered`); legacy RC4 is read, not written (deprecated by ISO 32000-2) |
| 7.6.4 Public-key security handlers | yes | yes | – | `/Filter /Adobe.PubSec` (`/adbe.pkcs7.s5`) with CMS EnvelopedData supporting RSA `KeyTransRecipientInfo` (PKCS#1 v1.5 & RSA-OAEP `EncryptPublicKeyOAEP`), ISO 32000-2 §7.6.5 **ECDH `KeyAgreeRecipientInfo`** (P-256/P-384/P-521 + ANSI X9.63 KDF + RFC 3394 AES Key Wrap, `OpenPublicKeyWithKey`/`NewReaderPublicKeyWithKey`), AES-128/192/256-CBC, 3DES-CBC, **ISO/TS 32003 AES-256-GCM** (`AES256GCM`), **ISO/TS 32004 whole-file MAC** (`EnableEncryptionMAC`), and embedded-files-only `/EFF` (`EncryptPublicKeyEmbeddedFilesOnly`) |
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
| 8.6 Colour spaces: device, CalGray, CalRGB, Lab, Indexed, Separation, DeviceN, Pattern | yes | yes | yes | All colour space families written (`DefineCalGrayColorSpace`, `DefineCalRGBColorSpace`, `DefineLabColorSpace`, `DefineIndexedColorSpace`, `DefineDeviceNColorSpace`, Separation, ICCBased, Tiling & Shading Patterns); `DefaultGray`/`DefaultRGB`/`DefaultCMYK` resource substitution (§8.6.5.6); `DeviceN` `/Subtype /NChannel` `/Attributes /Colorants` subtractive mixing (§8.6.6.5); CalGray/CalRGB/Lab convert with Bradford white-point adaptation |
| 8.6.5.5 ICCBased | yes | yes | yes | Pure-Go ICC v2/v4 profile engine (Matrix/TRC, `curv`, `para` 0–4, per-intent `A2B0`/`A2B1`/`A2B2` `mft1`/`mft2`/`mAB` CLUTs, `AbsoluteColorimetric` `wtpt` adaptation, ISO 18619 Black Point Compensation) plus built-in ICC v2.1 sRGB & CMYK profiles (`BuildSRGBProfile`, `BuildCMYKProfile`), active `/OutputIntents` ICC working space (`RenderOpts.ApplyOutputIntent`), and `DefineICCColorSpace` / `SetFillICC` / `SetStrokeICC` writing |
| 8.6.5.8 Rendering intents | yes | yes | yes | Read via `ri` and ExtGState `/RI`, written via `SetRenderingIntent`, and applied to ICC LUT selection & `AbsoluteColorimetric` media-white scaling |
| 8.6.7 Overprint | yes | yes | yes | `/OP`, `/op`, and `/OPM 1` non-zero CMYK overprint mode (vector paths, `DeviceCMYK` images, and `Separation`/`DeviceN` spot inks) read, written (`SetOverprint`), and rendered |
| 8.7.3 Tiling patterns | yes | yes | yes | Both coloured (`PaintType 1`) and uncoloured (`PaintType 2`, `NewUncoloredTilingPattern`) filled and stroked (`CS`/`SCN`) tiling patterns and shading patterns read, written, and rendered |
| 8.7.4 Shadings: function-based, axial, radial, the four meshes | yes | yes | yes | All 7 shading types (Type 1 function-based, Type 2 axial, Type 3 radial, Type 4 free-form Gouraud, Type 5 lattice mesh, Type 6 Coons patch, and exact 16-point bicubic Type 7 tensor-product patch) plus `/PatternType 2` shading patterns read, written, and rendered with `/BBox` and `/Background` |
| 8.9 Images: sampled, masks, soft masks, inline | yes | yes | yes | Includes `/Interpolate true` bilinear sampling (§8.9.5.3), full 16-bpc precision, `DCTDecode` `/ColorTransform` / `/Decode` / ICC colour management (§7.4.8), `Indexed` `/Decode` remapping, PDF 2.0 inline image `/L` length (§8.9.7), stencil `/ImageMask`, explicit 1-bit `/Mask <stream>` (§8.9.6.3), colour-key `/Mask [min max ...]` (§8.9.6.4), soft-mask `/Matte` pre-blended un-matting (§11.6.5.3), and `/Alternates` alternate images |
| 8.10 Form XObjects, groups, references | yes | yes | yes | Includes Reference XObjects (§8.10.4, read and written) |
| 8.11 Optional content | yes | yes | yes | Groups, `/OCMD` membership policies, `/VE` boolean visibility expressions (`Not`/`And`/`Or`), `/Usage` dicts (`View`/`Print`/`Export`/`Zoom`/`Language`/`User`), alternate `/Configs` (`AddOCConfig`/`OCConfigs`), and `/AS` usage events (`RenderOpts.OCConfig`/`RenderOpts.OCEvent`) read, written, and rendered |

## 9 Text

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 9.2–9.4 Text state, text objects, operators | yes | yes | yes | |
| 9.6.2 Type 1 fonts, the standard 14 | yes | yes | yes | Unembedded fonts still need a substitute |
| 9.6.2.3 Multiple master fonts | yes | – | yes | `/Subtype /MMType1` `/WeightVector`, automatic design-axis blending from `/BlendDesignMap`/`/BlendDesignPositions`/`/BaseFont`, and Type 1 charstring `callothersubr` 14–18 (`Blend` 1/2/3/4/6) & 19 (`storewv`) outline rendering |
| 9.6.3 TrueType & OpenType fonts | yes | yes | yes | Includes OpenType `cmap` formats 0/4/6/10/12/13/14 (Unicode variation sequences), `GPOS` Types 1/2/3/4/5/6/7/8/9 (SinglePos, PairPos, CursivePos, MarkToBase, MarkToLigature, MarkToMark, Contextual/Chaining, Extension), `GSUB` Types 1/2/3/4/5/6/7/8 (including Format 2 class-based Context & Chaining Context), Variable Fonts (`fvar`/`avar`/`gvar` simple & composite component-offset/phantom deltas baked into subset `glyf`+`hmtx`, `HVAR`/`VVAR`/`MVAR` metric variations, plus `CFF2` variable outlines with `vsindex`/`blend`/`ItemVariationStore` baked into static CFF1 subset outlines during embedding), and Color Fonts (`CPAL` + `COLR` v0 & **v1** paint graphs with linear/radial gradients/transforms/composites, plus **`sbix` & `CBDT`/`CBLC`** PNG bitmap glyphs: `ColorLayers`, `HasColorV1`, `ColorBitmap`) |
| 9.6.5 Type 3 fonts | yes | yes | yes | |
| 9.6.6 Character encodings | yes | yes | yes | |
| 9.7 Composite fonts, CIDFontType0 and 2 | yes | yes | yes | |
| 9.7.5 Predefined CMaps | yes | yes | yes | All Table 118 predefined CJK CMaps and custom embedded encoding CMap streams are read; Identity-H, Identity-V, custom embedded `/Type /CMap` streams (`WithCustomCMap`), and predefined CJK CMaps + `/CIDSystemInfo` ROS (`WithPredefinedCMap`) are written |
| 9.7.4.3 Vertical writing | yes | yes | yes | `WMode`, `DW2`, `W2`, and `Identity-V` authoring, extraction, and rendering |
| 9.10 Extraction of text content, ToUnicode | yes | yes | – | Includes `/ActualText` (§14.9.4), `/ReversedChars` rune reversal (§14.8.2.3.3), and `/E` abbreviation expansion (`PageTextWithOptions`, §14.9.5) |
| Shaping of complex scripts, right-to-left text | – | yes | – | Pure-Go Unicode BiDi (UAX #9) reordering, Arabic contextual joining & Lam-Alef ligatures, Indic (Devanagari–Malayalam) & Khmer/Thai pre-base vowel/split-matra/Reph reordering (`ShapeText`), `GPOS` mark positioning, and `Page.DrawShapedText` wrapping visual glyphs in `/Span << /ActualText ... >>` |

## 10 Rendering

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 10.3 Conversions between device colour spaces | yes | yes | yes | `/BG`/`/BG2` and `/UCR`/`/UCR2` written (`SetBlackGeneration`/`SetUndercolorRemoval`) and applied during RGB→CMYK conversion |
| 10.4 Transfer functions | yes | yes | yes | `/TR` and `/TR2` written (`SetTransferGamma`) and applied during rendering |
| 10.5 Halftones | yes | yes | yes | Types 1, 5, 6, 10, and 16 halftone dictionaries/streams read (`PageHalftones`), written (`SetHalftone`), and screened (`RenderOpts.ApplyHalftones` with all 21 Table 128 spot functions, custom PDF Function spot functions, and `/HTO` halftone origin) |
| 10.6 Scan conversion: flatness, smoothness, stroke adjustment | yes | yes | yes | `i`/`FL`, `SM`, and `SA` read, written (`SetFlatness`/`SetSmoothness`/`SetStrokeAdjustment`), and applied |

## 11 Transparency

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 11.3 Blend modes | yes | yes | yes | |
| 11.4 Groups, isolated and knockout | yes | yes | yes | Includes Page-level & Form XObject transparency `/Group` (§11.4.7), ISO 32000-1 §11.4.4 non-isolated transparency group backdrop removal, group blending colour space `/CS` (`DeviceGray`, `DeviceCMYK`, `DeviceRGB`, `ICCBased`, §11.4.7), `/AIS` Alpha Is Shape (`SetAlphaIsShape`), and `/TK` Text Knockout (`SetTextKnockout`) |
| 11.5–11.6 Soft masks, constant alpha | yes | yes | yes | Vector/group ExtGState `/SMask` (`SetSoftMask`/`ClearSoftMask`), `/TR` transfer function, and `/BC` background read, written, and rendered |
| 11.7 Overprinting and transparency | yes | yes | yes | Non-zero CMYK overprint mode (`OPM = 1`) read, written, and rendered |

## 12 Interactive features

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 12.2 Viewer preferences, page layout and mode | yes | yes | – | |
| 12.3.2 Destinations | yes | yes | – | Explicit and named destinations (`/Dests` and `/Names /Dests`) |
| 12.3.3 Document outline | yes | yes | – | Hierarchical `Reader.Outlines()` & `Document.AddOutline`, plus `/C` colours, `/F` bold/italic flags, collapsed `/Count`, and `/A` actions |
| 12.3.4 Thumbnails | yes | yes | – | |
| 12.3.5 Collections | yes | yes | – | |
| 12.4.2 Page labels | yes | yes | – | |
| 12.4.3 Articles | yes | yes | – | |
| 12.4.4 Presentations | yes | yes | – | `/Trans`, `/Dur`, and sub-page `/PresSteps` navigation chains (`SetPresSteps`/`PagePresSteps`, §12.4.4.2) |
| 12.5 Annotations: text, link, free text, square, circle, highlight, underline, strike-out, squiggly, line, polygon, polyline, stamp, caret, ink, redact, watermark, popup, widget, file attachment | yes | yes | yes | Appearance streams drawn (plus synthesized fallbacks when `/AP` is absent, including `/LE` line endings, `/BE` cloudy borders, and `FreeText` `/CL` callouts); honors `NoRotate` & `NoZoom` flags, `/BS` border styles, `/Subj`, `/NM`, `/M`, `/F`, `/Popup`, `/IRT` replies (`AddReply`), and `/State`/`/StateModel` |
| 12.5 Annotations: printer's mark, trap network | yes | yes | yes | Typed read/write (`AddPrinterMark`/`PagePrinterMarks`, `AddTrapNetwork`/`PageTrapNetworks`) with appearance rendering |
| 12.5 Annotations: sound, movie, screen, 3D, rich media | yes | yes | – | Typed reading and writing (passive PDF structures; playback/3D rendering is a viewer concern) |
| 12.6 Actions: GoTo, GoToR, GoToE, Launch, URI, Named, JavaScript, ResetForm, SubmitForm, Hide, ImportData | yes | yes | – | Typed reading and writing including `/AA` Additional Actions across Catalog, Pages, Annotations, and Form Fields (passive only; never executes external commands or network I/O) |
| 12.6 Actions: multimedia, thread, OCG state, transition, rendition, GoTo3DView, RichMediaExecute | yes | yes | – | Typed reading and writing (`Thread`, `Sound`, `Movie`, `SetOCGState`, `Rendition`, `Trans`, `GoTo3DView`, `RichMediaExecute`) |
| 12.7 Interactive forms: text, button, choice | yes | yes | yes | Text (single/multiline/password/comb/`/RV` rich text XHTML with styled bold/italic/size/color appearance rendering), checkboxes, radio groups, pushbuttons (`AddPushButton` + `/MK /CA` + `/A`), combo boxes, list boxes (`AddListBox` + `MultiSelect`), `/CO` calculation order, rich appearance regeneration (`FillFormInteractive` honoring `/MK`, `Password`, `Comb`, `Multiline`, `MultiSelect`, `/RV`), and synthesized widget rendering when `/AP` is absent; scripts are passive |
| 12.7.5 Form actions, 12.7.7 forms data format | yes | yes | – | ResetForm/SubmitForm/Hide/ImportData actions plus pure-Go FDF (`%FDF-1.2`) and XFDF export/import |
| 12.7.8 XFA forms | no | no | – | Recognised, and removed by a rewrite |
| 12.8 Digital signatures | yes | yes | – | Approval, certifying (`/DocMDP`), and `/FieldMDP` / `/Lock` signing; SHA-256/384/512 and **ISO/TS 32001 SHA-3-256/384/512** (`SignOptions.Hash`), RSA PKCS#1 v1.5, **RSASSA-PSS** (`UsePSS`), ECDSA, Ed25519, and **ISO/TS 32002:2022 elliptic curves** (`secp256k1`, `brainpoolP256r1`/`384r1`/`512r1`, and `Ed448` + `SHAKE256` via `GenerateISO32002Key`/`BuildISO32002Certificate`/`BuildISO32002CACertificate` + pure-Go CA chain validation `VerifyChain`/`VerifyTimestampChain`); legacy `/SubFilter /adbe.x509.rsa_sha1` verification (§12.8.3.2), `/UR3` Usage Rights (`Signature.UsageRights`, `Reader.HasUsageRights`, §12.8.2.3), and Catalog `/Legal` attestations (`SetLegalAttestation`/`LegalAttestation`, §12.8.5); visible appearances (`SignatureAppearance`) and signing into existing unsigned fields; `adbe.pkcs7.detached`, PAdES-B/T/LT/LTA (`ETSI.CAdES.detached` with `signingCertificateV2` emission & verification, `/DSS` + `/VRI`, standalone `/Type /DocTimeStamp` `/ETSI.RFC3161`); 100% offline RFC 3161 timestamps (including SHA-3, RSA-PSS, & ISO/TS 32002 TSA keys), offline CRL & RFC 6960 OCSP revocation checks from `/DSS`, CMS `SignedData.CRLs`, CAdES `id-aa-ets-revocationValues`, and Adobe `adbe-revocationInfoArchival` (including RSA-PSS, SHA-3, and ISO/TS 32002 OCSP responder signatures: `CheckRevocation`, `ErrCertificateRevoked`), post-signature `/DocMDP`/`/FieldMDP` tamper auditing (`VerifyIncrementalChanges`), and `/SV` seed values |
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
| 14.7 Logical structure | yes | yes | – | Full structure tree with `/ID` + `/IDTree` (`StructByID`), `/OBJR` object references (`StructNode.ObjectRefs`, `Page.TagLastLink`), `/ParentTree` reverse lookups (`StructNodeForMCID`, `StructNodeForObject`), typed structure attributes `/A` (`StructAttr`: `Layout`, `Table`, `List`, `PrintField`, `UserProperties`), `/C` classes + `/StructTreeRoot /ClassMap` (`SetStructClassMap`, §14.7.6) |
| 14.8 Tagged PDF | yes | yes | – | Structure authoring, true MCID & `/MCR` (including Form XObject `/Stm`) reading-order extraction in `StructText()` & MCID-backed `StructOutline()` (excluding `/Artifact`, honoring `/ActualText` & `/Alt`), `/RoleMap`, `/ClassMap`, `/ParentTree`, `/IDTree`, `/ReversedChars` extraction (§14.8.2.3.3), PDF/UA-1 & PDF/UA-2 (`SetPDFUA`, `CheckPDFUA`, `CheckPDFUALevel` with `TH`/`Scope`, `L`/`LI`, `Link` `/OBJR`+`/Alt`, heading skip, `Figure` `/Alt` checks, `NamespacePDF20`, `Reader.Namespaces`, XMP `pdfuaid` & `pdfaExtension:schemas`); every annotation of a tagged document is written with `/StructParent` and an `/OBJR` in a `/Link`, `/Annot` or `/Form` element, and `CheckPDFUA`/`CheckPDFUA2` report untagged annotations (§7.18) |
| 14.9 Accessibility support: language, alternate, actual, and expansion text | yes | yes | – | Includes `/ActualText` marked-content emission/extraction (§14.9.4) and `/E` abbreviation expansion (`StructNode.Expansion`, `PageTextWithOptions`, §14.9.5) |
| 14.10 Web capture | yes | yes | – | Passive catalog `/SpiderInfo` content-set metadata (100% offline, zero network calls) |
| 14.11.2 Page boundaries | yes | yes | yes | MediaBox, CropBox, BleedBox, TrimBox, ArtBox, `UserUnit`, and `/BoxColorInfo` (`SetBoxColorInfo`/`PageBoxColorInfo`, §14.11.2.2) |
| 14.11.3–14.11.4 Printer's marks, separation dictionaries | yes | yes | yes | `PrinterMark` annotations and page `/SeparationInfo` dictionaries |
| 14.11.5 Output intents | yes | yes | – | PDF/A (`1B`/`1A`/`2B`/`2U`/`2A`/`3B`/`3U`/`3A`/`4`/`4F`/`4E`), PDF/X (`PDF/X-1a`, `PDF/X-3`, `PDF/X-4`, `PDF/X-6`), and **PDF/VT** (`PDFVT1`/`PDFVT2`/`PDFVT3`, `SetPDFVT`, `CheckPDFVT`, ISO 16612-2/3) authoring and strict checking (including embedded font width consistency, `/CIDToGIDMap`, `/CIDSet`, device colour space vs OutputIntent, and `/Info` ↔ XMP sync) with embedded built-in ICC v2.1 `/DestOutputProfile` streams (`BuildSRGBProfile`, `BuildCMYKProfile`, `SetOutputIntentProfile`), PDF 2.0 page-level output intents, and CxF/X-4 `/SpectralData` |
| 14.11.6 Trapping, 14.11.7 OPI | yes | yes | – | Info `/Trapped`, `TrapNet` annotations, and OPI 1.3 & 2.0 image dictionaries |
| Annex F Linearized PDF | yes | yes | – | Fast Web View writer (unencrypted and encrypted PDFs alike) with Page Offset, Shared Object, and Outline hint tables (validated with `qpdf --check-linearization`) |

## ISO 32000-2 (PDF 2.0)

| Addition | Read | Write | Missing |
| --- | --- | --- | --- |
| AES-256 encryption, revision 6 | yes | yes | Includes RFC 4013 SASLprep + NFKC normalization, cryptographic `/Perms` verification, encrypted `/ObjStm` + `/XRef`, encrypted linearization, and ECDH `KeyAgreeRecipientInfo` |
| ISO/TS 32003:2023 AES-256-GCM encryption | yes | yes | Authenticated AES-256-GCM (`/CFM /AESGCM`, `AES256GCM`, 12-byte nonce + 16-byte GCM tag, `ErrGCMAuthFailed`, password & public-key, catalog `/Extensions /ISO_ 32003`) |
| ISO/TS 32004:2024 encrypted-file MAC integrity | yes | yes | Whole-file CMS `AuthenticatedData` MAC in trailer `/AuthCode` (`/MACLocation /Standalone` across fresh saves & `Updater` incremental updates, classic trailer and `/XRef` streams) and `/MACLocation /AttachedToSig` (CMS `oidPDFMacData` unsigned attribute coexisting with signatures & RFC 3161 timestamps), RFC 5869 HKDF + `/Encrypt /KDFSalt` + RFC 3394 AES-256 Key Wrap + HMAC-SHA-256/384/512, permission bit 13 downgrade protection, `EnableEncryptionMAC`/`HasMAC`/`MACRequired`/`VerifyMAC`/`ErrMACTampered`, catalog `/Extensions /ISO_ 32004` |
| ISO/TS 32001:2022 SHA-3 signatures | yes | yes | Pure-Go FIPS 202 SHA-3-256/384/512 (`crypto.SHA3_256/384/512`) for RSA PKCS#1 v1.5, RSASSA-PSS, ECDSA signatures, and local RFC 3161 timestamps (catalog `/Extensions /ISO_ 32001`) |
| ISO/TS 32002:2022 elliptic curve signatures | yes | yes | Pure-Go `secp256k1`, `brainpoolP256r1`/`384r1`/`512r1`, and `Ed448` (RFC 8032 + FIPS 202 `SHAKE256`) signing, X.509 leaf & CA certificate building, pure-Go CA chain verification (`VerifyChain`/`VerifyTimestampChain`), local RFC 3161 timestamps, and CMS/OCSP verification (`GenerateISO32002Key`, `ISO32002Key`, `BuildISO32002Certificate`, `BuildISO32002CACertificate`, catalog `/Extensions /ISO_ 32002`) |
| Unencrypted wrapper documents | yes | yes | ISO 32000-2 §7.6.7 `/AFRelationship /EncryptedPayload`, `/EP`, hidden `/Collection << /View /H >>`, plus `OpenEncryptedPayload` & `OpenEncryptedPayloadPublicKey` |
| UTF-8 text strings | yes | yes | Opt-in via `SetPDF20()` / `UseUTF8Strings` |
| Page-level output intents, black point compensation | yes | yes | Includes ISO 18619 Black Point Compensation in the pure-Go ICC engine |
| Associated files | yes | yes | Catalog, Page, Structure Element, XObject, Annotation, and Marked-Content `/AF` with `/AFRelationship` (§14.13) |
| Document parts | yes | yes | `/DPartRoot` and `/DPart` trees |
| Structure namespaces, PDF 2.0 standard structure types | yes | yes | `/Namespaces` (`Reader.Namespaces`), `/NS` on structure elements, `NamespacePDF20`, and PDF/UA-2 (`SetPDFUA(PDFUA2, ...)`) |
| PAdES signatures, document security store, timestamps | yes | yes | Full PAdES-B/T/LT/LTA: SHA-256/384/512, `ETSI.CAdES.detached`, `signingCertificateV2`, `/DSS` + `/VRI`, offline CRL & RFC 6960 OCSP verification, post-signature MDP tamper audit, standalone `/Type /DocTimeStamp` (`AddDocumentTimestamp`), `/FieldMDP`, `/SV` seed values, and 100% local offline RFC 3161 timestamps |
| Geospatial measurement, rich media, 3D measurement | yes | yes | `/GEO` viewports, `/RichMedia` annotations/assets/configurations, and `/3D` measurements |
| Halftone origin, spectrally defined colours (CxF) | yes | yes | ExtGState `/HTO` (active in `ApplyHalftones`), CxF/X-4 XML builder/parser (`BuildCxF`/`ParseCxF`), CIE D65 sRGB preview (`ToSRGB`), and OutputIntent `/SpectralData` |

## Order of work

All six phases of ISO 32000-1 and ISO 32000-2 coverage are complete (100% local offline, zero third-party dependencies):

1. **Core parsing, fonts, codecs & security (done).** All four function types
   read/written/evaluated (including Type 0 cubic spline `Order=3`), JPEG 2000
   Part 1 read + multi-level lossless 5/3 & lossy 9/7 write + embedded ICC
   profiles + JPX Part 2 container boxes, JBIG2 base + Amendment 2
   (`EXTTEMPLATE=1`) read + arithmetic/MMR write, CCITT Group 3 1D/2D & Group 4
   read + G4 write, lossless filter encoders + TIFF Predictor 2 (1/2/4/8/16-bpc),
   `/ObjStm /Extends` chains & strict generation enforcement, encrypted
   `/ObjStm` + `/XRef`, R=6 `/Perms` verification, per-stream `/Crypt` filter &
   `/EFF` embedded-files-only encryption, public-key RSA-OAEP & `/EFF`,
   embedded Type 1, Multiple Master Type 1 (`Blend`), & bare CFF outlines,
   OpenType `cmap` 10/13/14 + `GPOS` kerning + `GSUB` ligatures/positional
   forms, pure-Go UAX #9 BiDi & Arabic shaping (`ShapeText`/`DrawShapedText`)
   with `/ActualText` extraction, Type 3 glyph authoring/rendering, custom &
   predefined CJK CMaps (`WithCustomCMap`/`WithPredefinedCMap`), vertical
   writing (`WMode`/`DW2`/`W2`), page boundaries & `UserUnit`, `/Extensions`,
   and `/RF`/`/CI`.
2. **Colour & prepress rendering (done).** Pure-Go ICC v2/v4 profile engine
   with built-in sRGB & CMYK profiles, per-intent `A2B0`/`A2B1`/`A2B2` LUT
   selection, `AbsoluteColorimetric` media-white scaling, and ISO 18619 Black
   Point Compensation; `DefaultGray`/`DefaultRGB`/`DefaultCMYK` substitution;
   `ICCBased`, `CalGray`, `CalRGB`, `Lab`, `Indexed`, `Separation`, and
   `DeviceN` writing; all 7 shading types (Types 1–7) and `/PatternType 2`
   shading patterns read/written/rendered; filled & stroked patterns (including
   stroked text); non-isolated transparency group backdrop removal (§11.4.4);
   vector/group ExtGState `/SMask` writing; rendering intents; CMYK non-zero
   overprint mode (`OPM=1`); transfer functions; BG/UCR; active halftone
   screening (Types 1/5/6/10/16 + all 21 Table 128 spot functions + custom
   functions + `/HTO`); scan conversion (`FL`/`SM`/`SA`); alternate images;
   Reference XObjects; and OCMD `/VE` boolean visibility expressions.
3. **The interactive model (done).** All ISO 32000-1/2 annotation subtypes
   with synthesized fallback appearances (including widgets without `/AP`),
   rich interactive form appearance regeneration (`/MK`, `Password`, `Comb`,
   `Multiline`, `MultiSelect`), all 19 action types + `/AA` Additional Actions
   across Catalog/Pages/Annotations/Form Fields (passive), FDF & XFDF
   export/import, named destinations, articles, presentations, collections,
   thumbnails, viewer preferences, rectilinear/geospatial/3D measurements, and
   document requirements.
4. **Writing parity, accessibility & archiving (done).** Tagged PDF, PDF/UA-1 &
   PDF/UA-2 authoring and checking (with XMP extension schemas), tiling &
   shading patterns, blend modes, transparency groups, CMYK/spot/DeviceN/calibrated
   colours, Type 3 font writing, Annex F linearization, full PAdES-B/T/LT/LTA
   (SHA-256/384/512, `DocMDP`, `FieldMDP`, `/SV` seed values, offline RFC 3161
   timestamps, `/DSS`, offline CRL & RFC 6960 OCSP verification, post-signature
   MDP tamper auditing, standalone `DocTimeStamp`), PDF/A-1..4 & PDF/X-1a/3/4/6
   with embedded ICC OutputIntents, and cross-page paragraph flow/reflow.
5. **PDF 2.0 additions (done).** Opt-in `%PDF-2.0` + UTF-8 strings,
   unencrypted wrapper documents (§7.6.7 + `OpenEncryptedPayload*`), Associated
   Files (`/AF`), page-level `/OutputIntents`, ISO 18619 Black Point
   Compensation, Document Parts (`/DPartRoot`), structure `/Namespaces` &
   PDF/UA-2, Geospatial/3D measurements, RichMedia, Halftone Origin (`/HTO`),
   and CxF/X-4 spectrally defined colours.
6. **Multimedia and prepress dictionaries (done).** Typed reading and writing
   of renditions/media clips, sounds, movies, alternate presentations, 3D
   artwork (U3D/PRC), RichMedia, `/PieceInfo` (also stripped by redaction),
   passive `/SpiderInfo`, printer's marks, `/SeparationInfo`, trapping
   (`/Trapped`, `TrapNet`), and `/OPI` 1.3 & 2.0. Remaining intentionally
   outside library scope: viewer-side JavaScript/XFA execution and legacy RC4
   encryption writing (deprecated by ISO 32000-2).
