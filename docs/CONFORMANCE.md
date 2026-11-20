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
| 7.4.9 JPXDecode (JPEG 2000) | yes | no | yes | Part 1 of the JPEG 2000 standard is decoded whole: both wavelets, tiles, precincts, layers, the five packet orders and changes between them, every code-block style, regions of interest, packet headers kept apart, subsampled components. Not its Part 2 extensions; and where the file gives its colour as an ICC profile the profile is not applied |
| 7.5 File structure: cross-reference tables and streams, object streams, hybrid files, incremental updates | yes | yes | – | |
| 7.5 Repair of damaged files | yes | – | – | |
| 7.6 Encryption, standard handler: RC4, AES-128, AES-256 | yes | part | – | RC4 is read, not written |
| 7.6.4 Public-key security handlers | no | no | – | All of it |
| 7.7 Document structure: catalog, page tree, inherited attributes | yes | yes | – | |
| 7.8 Content streams and resources | yes | yes | yes | |
| 7.9 Common data structures: text strings, dates, name and number trees | part | yes | – | A text string without a byte-order mark is read as Latin-1, which PDFDocEncoding is not quite |
| 7.10 Functions: sampled, exponential, stitching, calculator | yes | part | yes | Gradients are written with exponential and stitching functions only. A sampled table is read linearly whatever its `Order` |
| 7.11 File specifications, embedded files | yes | yes | – | Related-files arrays, collection items |
| 7.12 Extensions dictionary | no | no | – | |

## 8 Graphics

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 8.2–8.5 Graphics state, paths, clipping | yes | yes | yes | |
| 8.6 Colour spaces: device, CalGray, CalRGB, Lab, Indexed, Separation, DeviceN, Pattern | yes | part | yes | Written colours are device spaces. CalGray, CalRGB and Lab are drawn without their white point |
| 8.6.5.5 ICCBased | part | part | part | A profile is written for PDF/A; none is applied when drawing, the alternate space stands in |
| 8.6.5.8 Rendering intents | no | no | no | |
| 8.6.7 Overprint | no | no | no | |
| 8.7.3 Tiling patterns | yes | no | yes | Writing |
| 8.7.4 Shadings: function-based, axial, radial, the four meshes | yes | part | yes | Axial and radial are written. `Background`, `BBox` and `AntiAlias` are not drawn |
| 8.9 Images: sampled, masks, soft masks, inline | yes | yes | yes | Alternate images |
| 8.10 Form XObjects, groups, references | part | yes | yes | Reference XObjects (8.10.4) |
| 8.11 Optional content | yes | yes | yes | Membership dictionaries are read by their policy, not by a visibility expression; only groups are written |

## 9 Text

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 9.2–9.4 Text state, text objects, operators | yes | yes | yes | |
| 9.6.2 Type 1 fonts, the standard 14 | yes | yes | part | An embedded Type 1 program (`FontFile`) is not drawn without a substitute |
| 9.6.2.3 Multiple master fonts | part | no | no | |
| 9.6.3 TrueType fonts | yes | yes | yes | |
| 9.6.5 Type 3 fonts | yes | no | no | Glyph procedures are not run when drawing |
| 9.6.6 Character encodings | yes | yes | yes | MacExpertEncoding |
| 9.7 Composite fonts, CIDFontType0 and 2 | yes | yes | yes | |
| 9.7.5 Predefined CMaps | no | no | no | Only Identity-H; the CJK maps are known by name alone |
| 9.7.4.3 Vertical writing | no | no | no | `WMode`, `W2`, `DW2` |
| 9.10 Extraction of text content, ToUnicode | yes | yes | – | |
| Shaping of complex scripts, right-to-left text | – | no | – | Outside the standard, and needed to write such text correctly |

## 10 Rendering

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 10.3 Conversions between device colour spaces | – | – | part | Black generation and undercolour removal |
| 10.4 Transfer functions | no | no | no | |
| 10.5 Halftones | no | no | no | A continuous-tone picture has no use for a screen; the dictionaries are still to be read |
| 10.6 Scan conversion: flatness, smoothness, stroke adjustment | part | no | part | |

## 11 Transparency

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 11.3 Blend modes | yes | no | yes | Writing a blend mode |
| 11.4 Groups, isolated and knockout | yes | no | yes | |
| 11.5–11.6 Soft masks, constant alpha | yes | yes | yes | A soft mask's transfer function (`TR`) |
| 11.7 Overprinting and transparency | no | no | no | |

## 12 Interactive features

| Clause | Read | Write | Draw | Missing |
| --- | --- | --- | --- | --- |
| 12.2 Viewer preferences, page layout and mode | no | no | – | Typed access |
| 12.3.2 Destinations | part | part | – | Named destinations through the typed API |
| 12.3.3 Document outline | yes | yes | – | |
| 12.3.4 Thumbnails | no | no | – | Removed by a redaction; otherwise untouched |
| 12.3.5 Collections | no | no | – | |
| 12.4.2 Page labels | yes | yes | – | |
| 12.4.3 Articles | no | no | – | |
| 12.4.4 Presentations | no | no | – | |
| 12.5 Annotations: text, link, free text, square, circle, highlight, underline, strike-out, popup, widget, file attachment | yes | yes | part | Appearance streams are drawn; none is made up for an annotation without one |
| 12.5 Annotations: line, polygon, polyline, squiggly, stamp, caret, ink, redact, watermark, printer's mark, trap network | no | no | part | Typed access. Their appearance streams are drawn |
| 12.5 Annotations: sound, movie, screen, 3D, rich media | no | no | no | |
| 12.6 Actions: go-to, URI | yes | yes | – | |
| 12.6 Actions: the other sixteen | no | no | – | |
| 12.7 Interactive forms: text, button, choice | yes | yes | yes | Calculation and validation scripts are not run |
| 12.7.5 Form actions, 12.7.7 forms data format | no | no | – | |
| 12.7.8 XFA forms | no | no | – | Recognised, and removed by a rewrite |
| 12.8 Digital signatures | part | part | – | A signature is not verified, only its byte range; no timestamp; `adbe.pkcs7.detached` only |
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
| 14.6 Marked content | yes | part | – | Written for layers and actual text |
| 14.7 Logical structure | yes | no | – | Writing a structure tree |
| 14.8 Tagged PDF | yes | no | – | Writing; artifacts; PDF/UA |
| 14.9 Accessibility support: language, alternate and actual text | yes | part | – | |
| 14.10 Web capture | no | no | – | |
| 14.11.2 Page boundaries | part | part | part | Bleed, trim and art boxes; `UserUnit` |
| 14.11.3–14.11.4 Printer's marks, separation dictionaries | no | no | – | |
| 14.11.5 Output intents | yes | yes | – | PDF/A only; PDF/X is not written or checked |
| 14.11.6 Trapping, 14.11.7 OPI | no | no | – | |
| Annex F Linearized PDF | yes | no | – | A linearized file is read as any other; none is written |

## ISO 32000-2 (PDF 2.0)

| Addition | Read | Write | Missing |
| --- | --- | --- | --- |
| AES-256 encryption, revision 6 | yes | yes | |
| Unencrypted wrapper documents | no | no | |
| UTF-8 text strings | no | no | |
| Page-level output intents, black point compensation | no | no | |
| Associated files | no | no | |
| Document parts | no | no | |
| Structure namespaces, PDF 2.0 standard structure types | no | no | |
| PAdES signatures, document security store, timestamps | no | no | |
| Geospatial measurement, rich media, 3D measurement | no | no | |
| Halftone origin, spectrally defined colours (CxF) | no | no | |

## Order of work

Each step is the smallest that leaves the package correct on more real
files than before, and each lands with its tests.

1. **What real files do that reads or draws wrongly today.**
   Calculator functions, functions of several inputs and function-based
   shadings (done). JPEG 2000 decoding (done). Then: embedded Type 1 font
   programs; Type 3 glyph procedures when drawing; the predefined CJK
   character maps; vertical writing; the JBIG2 extended template;
   verifying a signature; public-key security handlers.
2. **Colour as a press sees it.** ICC profiles applied; rendering
   intents; overprint and overprint mode; transfer functions; black
   generation and undercolour removal; halftone dictionaries read.
3. **The interactive model.** The remaining annotation types, with
   appearances generated where a file carries none; the remaining
   actions; named destinations; articles, presentations, collections,
   thumbnails, viewer preferences; measurement and requirements.
4. **Writing what is so far only read.** A structure tree and tagged
   PDF, and with it PDF/UA; tiling patterns, blend modes and groups;
   linearization; signature timestamps and the security store; PDF/X.
5. **Multimedia and prepress dictionaries.** Sound, movie, screen and
   rendition, 3D and rich media, web capture, printer's marks, trapping,
   OPI: typed reading and writing. Playing a movie or driving a press is
   a viewer's business, not a library's.
6. **What PDF 2.0 adds**, as tabled above.
