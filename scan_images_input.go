package gopdf

import (
	"context"
	"errors"
	"fmt"
	"image"
	"sync"
)

// IsSupportedScanImagePath reports whether path has a direct image file
// extension supported by ConvertScannedImageFiles (single/multi-page TIFF,
// PNG, JPEG, BMP, GIF, and PBM/PGM/PPM/PNM).
func IsSupportedScanImagePath(path string) bool {
	return isSupportedExtendedImagePath(path)
}

// NaturalSortPaths sorts file paths in natural numeric order (so "page2.png"
// precedes "page10.png"), ideal for merging folders of numbered page scans.
func NaturalSortPaths(paths []string) {
	naturalSortStrings(paths)
}

// ConvertScannedImages converts one or more raw scanned page images (decoded
// from multi-page TIFF, PNG, JPEG, or in-memory scanner buffers) directly into
// a live, PC-editable *Document using only local processing.
//
// pageDPIs is optional; any page with missing or non-positive DPI uses
// opts.DPI (default 300) to compute PDF page dimensions in points.
func ConvertScannedImages(pages []*image.NRGBA, pageDPIs []float64, opts ScanConvertOptions) (*Document, *ScanConvertReport, error) {
	return ConvertScannedImagesContext(context.Background(), pages, pageDPIs, opts)
}

// ConvertScannedImagesContext behaves like ConvertScannedImages while honoring
// cancellation and deadlines on ctx.
func ConvertScannedImagesContext(ctx context.Context, pages []*image.NRGBA, pageDPIs []float64, opts ScanConvertOptions) (*Document, *ScanConvertReport, error) {
	doc, report, chk, err := convertScannedImagesContextWithCheckpointer(ctx, pages, pageDPIs, opts)
	if err != nil {
		return nil, nil, err
	}
	cleanupImageBatchCheckpoint(chk)
	return doc, report, nil
}

func convertScannedImagesContextWithCheckpointer(ctx context.Context, pages []*image.NRGBA, pageDPIs []float64, opts ScanConvertOptions) (*Document, *ScanConvertReport, *scanCheckpointer, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	if len(pages) == 0 {
		return nil, nil, nil, errors.New("gopdf: no source images provided")
	}
	opts = opts.normalized()
	if opts.OCR == nil {
		return nil, nil, nil, errors.New("gopdf: OCR engine is required to convert scanned images")
	}
	if err := checkMetadataStripConformance(opts); err != nil {
		return nil, nil, nil, err
	}

	pageIndices, err := parsePageRanges(opts.PageRange, len(pages))
	if err != nil {
		return nil, nil, nil, err
	}
	nSrc := len(pageIndices)
	if nSrc == 0 {
		return nil, nil, nil, errors.New("gopdf: page range selected zero images")
	}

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
	if opts.StreamMedia {
		if err := doc.EnableMediaSpool(opts.SpoolTempDir); err != nil {
			return nil, nil, nil, fmt.Errorf("gopdf: enabling media spool: %w", err)
		}
	}
	succeeded := false
	defer func() {
		if !succeeded {
			_ = doc.Close()
		}
	}()

	// Optional mid-batch per-image atomic checkpointing for crash/SIGINT resume.
	chk, err := newImageBatchCheckpointerFromPages(opts.CheckpointDir, pages, pageDPIs, opts)
	if err != nil {
		return nil, nil, nil, err
	}

	info := Info{
		Creator:  "gopdf scan2pdf",
		Producer: "gopdf",
	}
	if opts.MetadataOverride != nil {
		info = applyMetadataOverride(info, *opts.MetadataOverride)
	}
	doc.SetInfo(info)
	fm := newScanFontManager(doc, !opts.NoEmbedFonts, opts.FontResolver)
	if !opts.NoEmbedFonts {
		opts.typefaces = newTypefaceSet(fm.resolver)
	}

	type imgWork struct {
		srcPage    int
		spreadHalf int
		info       pageClassInfo
		img        *image.NRGBA
		effDPI     float64
		preloaded  *convertedPageData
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
		work := make([]imgWork, 0, bEnd-bStart)

		for k := bStart; k < bEnd; k++ {
			srcIdx := pageIndices[k]
			if chk != nil {
				if cached, ok := loadImageBatchCheckpointPage(chk, srcIdx); ok && len(cached) > 0 {
					if len(cached) == 2 {
						spreadsSplit++
					}
					for ci := range cached {
						itemCopy := cached[ci]
						work = append(work, imgWork{
							srcPage:    srcIdx,
							spreadHalf: itemCopy.report.SpreadHalf,
							info:       itemCopy.info,
							preloaded:  &itemCopy,
						})
					}
					continue
				}
			}
			im := pages[srcIdx]
			if im == nil {
				continue
			}
			// Normalize caller-supplied *image.NRGBA into a dense 0-origin
			// opaque white-flattened buffer so sub-images (Stride > w*4 or
			// non-zero Rect.Min) and transparent images are always safe.
			im = toNRGBA(im)
			b := im.Bounds()
			if b.Dx() <= 0 || b.Dy() <= 0 {
				continue
			}
			dpi := opts.DPI
			if srcIdx < len(pageDPIs) && pageDPIs[srcIdx] >= 36 && pageDPIs[srcIdx] <= 2400 {
				dpi = pageDPIs[srcIdx]
			}
			pw := float64(b.Dx()) * 72.0 / dpi
			ph := float64(b.Dy()) * 72.0 / dpi
			if pw <= 0 {
				pw = Letter.W
			}
			if ph <= 0 {
				ph = Letter.H
			}
			// Bound the raster like the PDF acquisition path does; the page
			// keeps its physical size and only the effective DPI drops.
			if capped, scale := capScanDimensions(im, defaultMaxScanSide); scale < 1 {
				im = capped
				dpi *= scale
			}
			info := pageClassInfo{
				kind:  PageScanned,
				pageW: pw,
				pageH: ph,
			}

			if opts.SplitSpreads {
				if halves, halfW, halfH, split := detectAndSplitBookSpread(im, pw, ph); split && len(halves) == 2 {
					spreadsSplit++
					lInfo := info
					lInfo.pageW, lInfo.pageH = halfW, halfH
					rInfo := info
					rInfo.pageW, rInfo.pageH = halfW, halfH
					work = append(work,
						imgWork{srcPage: srcIdx, spreadHalf: 1, info: lInfo, img: halves[0], effDPI: dpi},
						imgWork{srcPage: srcIdx, spreadHalf: 2, info: rInfo, img: halves[1], effDPI: dpi},
					)
					continue
				}
			}

			work = append(work, imgWork{
				srcPage: srcIdx,
				info:    info,
				img:     im,
				effDPI:  dpi,
			})
		}

		wLen := len(work)
		if wLen == 0 {
			continue
		}
		batchResults := make([]convertedPageData, wLen)
		batchBase := len(results)
		workers := opts.Workers
		if workers > wLen {
			workers = wLen
		}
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
					outIdx := batchBase + k
					if pw.preloaded != nil {
						batchResults[k] = *pw.preloaded
						if opts.Progress != nil {
							progMu.Lock()
							opts.Progress(outIdx, max(nSrc, batchBase+wLen), batchResults[k].report)
							progMu.Unlock()
						}
						continue
					}
					if err := ctx.Err(); err != nil {
						batchResults[k] = convertedPageData{index: outIdx, info: pw.info, err: err}
						continue
					}
					if opts.BestEffort {
						var res convertedPageData
						perr := safeRecoverError(fmt.Sprintf("converting image %d", pw.srcPage+1), func() error {
							res = processAcquiredPageContext(ctx, outIdx+1, pw.spreadHalf, pw.info, pw.img, pw.effDPI,
								false, false, nil, opts)
							return res.err
						})
						if perr != nil {
							if ctx.Err() != nil {
								batchResults[k] = convertedPageData{index: outIdx, info: pw.info, err: perr}
								continue
							}
							batchResults[k] = convertedPageData{
								index:       outIdx,
								info:        pw.info,
								pageW:       pw.info.pageW,
								pageH:       pw.info.pageH,
								fallbackErr: perr,
								report: PageConvertReport{
									Page:              outIdx + 1,
									Kind:              PageScanned,
									SpreadHalf:        pw.spreadHalf,
									FallbackPreserved: true,
									Warnings:          []string{perr.Error()},
								},
							}
						} else {
							batchResults[k] = res
						}
					} else {
						// A panic in the OCR engine is returned as the page's
						// error instead of ending the process.
						if perr := safeRecoverError(fmt.Sprintf("converting image %d", pw.srcPage+1), func() error {
							batchResults[k] = processAcquiredPageContext(ctx, outIdx+1, pw.spreadHalf, pw.info, pw.img, pw.effDPI,
								false, false, nil, opts)
							return nil
						}); perr != nil {
							batchResults[k] = convertedPageData{index: outIdx, info: pw.info, err: perr}
						}
					}
					work[k].img = nil
					if opts.Progress != nil {
						progMu.Lock()
						opts.Progress(outIdx, max(nSrc, batchBase+wLen), batchResults[k].report)
						progMu.Unlock()
					}
				}
			}()
		}
		wg.Wait()

		var chkPending map[int][]convertedPageData
		var chkOrder []int
		if chk != nil {
			chkPending = make(map[int][]convertedPageData)
		}
		for k := 0; k < wLen; k++ {
			res := &batchResults[k]
			if res.err != nil {
				return nil, nil, nil, res.err
			}
			if chk != nil && work[k].preloaded == nil {
				sp := work[k].srcPage
				if _, seen := chkPending[sp]; !seen {
					chkOrder = append(chkOrder, sp)
				}
				snap := *res
				if len(res.figures) > 0 {
					snap.figures = append([]extractedFigure(nil), res.figures...)
				}
				chkPending[sp] = append(chkPending[sp], snap)
			}
		}
		// Persist checkpoints BEFORE registerPageMediaOnDoc clears figure/backdrop pixel buffers.
		if chk != nil && len(chkOrder) > 0 {
			for _, sp := range chkOrder {
				if serr := saveImageBatchCheckpointPage(chk, sp, chkPending[sp]); serr != nil {
					if !opts.BestEffort {
						return nil, nil, nil, fmt.Errorf("gopdf: saving checkpoint for image %d: %w", sp+1, serr)
					}
					chkWarnings = append(chkWarnings, fmt.Sprintf("checkpoint save for image %d failed: %v", sp+1, serr))
				}
			}
		}
		for k := 0; k < wLen; k++ {
			res := &batchResults[k]
			if res.fallbackErr == nil {
				if regErr := registerPageMediaOnDoc(doc, res, opts); regErr != nil {
					if !opts.BestEffort {
						return nil, nil, nil, fmt.Errorf("gopdf: encoding image page %d backdrop: %w", work[k].srcPage+1, regErr)
					}
					res.fallbackErr = regErr
					res.report.Warnings = append(res.report.Warnings, regErr.Error())
				}
			}
			results = append(results, *res)
			outSrcPages = append(outSrcPages, work[k].srcPage)
			outSpreadHalves = append(outSpreadHalves, work[k].spreadHalf)
		}
	}

	report, err := assembleConvertedDocument(ctx, doc, nil, fm, results, outSrcPages, outSpreadHalves, spreadsSplit, nil, opts)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(chkWarnings) > 0 {
		report.Warnings = append(report.Warnings, chkWarnings...)
	}
	succeeded = true
	return doc, report, chk, nil
}

// ConvertScannedImageBytes decodes single/multi-page TIFF, PNG, JPEG, WebP,
// JPEG 2000, BMP, GIF, or Netpbm bytes and converts them directly into an
// editable PDF byte slice.
func ConvertScannedImageBytes(imgData []byte, opts ScanConvertOptions) ([]byte, *ScanConvertReport, error) {
	return ConvertScannedImageBytesContext(context.Background(), imgData, opts)
}

// ConvertScannedImageBytesContext behaves like ConvertScannedImageBytes while
// honoring cancellation and deadlines on ctx.
func ConvertScannedImageBytesContext(ctx context.Context, imgData []byte, opts ScanConvertOptions) ([]byte, *ScanConvertReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	pages, dpis, err := decodeAnyScanImagePagesBounded(imgData, scanPageBound{maxSide: defaultMaxScanSide, defDPI: opts.normalized().DPI})
	if err != nil {
		return nil, nil, err
	}
	doc, report, chk, err := convertScannedImagesContextWithCheckpointer(ctx, pages, dpis, opts)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = doc.Close() }()

	out, rep, err := finalizeConvertedPDFBytes(ctx, doc, report, opts)
	if err != nil {
		return out, rep, err
	}
	cleanupImageBatchCheckpoint(chk)
	return out, rep, nil
}

// ConvertScannedImageFiles reads one or more TIFF (single or multi-page), PNG,
// JPEG, WebP, JPEG 2000, BMP, GIF, or Netpbm files from disk and converts them
// into a single editable PDF at outPath.
func ConvertScannedImageFiles(inPaths []string, outPath string, opts ScanConvertOptions) (*ScanConvertReport, error) {
	return ConvertScannedImageFilesContext(context.Background(), inPaths, outPath, opts)
}

// ConvertScannedImageFilesContext behaves like ConvertScannedImageFiles while
// honoring cancellation and deadlines on ctx.
func ConvertScannedImageFilesContext(ctx context.Context, inPaths []string, outPath string, opts ScanConvertOptions) (*ScanConvertReport, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(inPaths) == 0 {
		return nil, errors.New("gopdf: no input image files specified")
	}
	var allPages []*image.NRGBA
	var allDPIs []float64
	for _, p := range inPaths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		imgs, dpis, err := decodeAnyScanImageFilePagesBounded(p, scanPageBound{maxSide: defaultMaxScanSide, defDPI: opts.normalized().DPI})
		if err != nil {
			return nil, fmt.Errorf("gopdf: reading %s: %w", p, err)
		}
		allPages = append(allPages, imgs...)
		allDPIs = append(allDPIs, dpis...)
	}
	doc, report, chk, err := convertScannedImagesContextWithCheckpointer(ctx, allPages, allDPIs, opts)
	if err != nil {
		return nil, err
	}
	defer func() { _ = doc.Close() }()

	rep, err := finalizeConvertedPDFToFile(ctx, doc, outPath, report, opts)
	if err != nil {
		return rep, err
	}
	cleanupImageBatchCheckpoint(chk)
	return rep, nil
}
