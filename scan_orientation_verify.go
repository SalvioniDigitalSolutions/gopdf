package gopdf

import (
	"context"
	"image"
	"unicode"
)

// confirmPageRotation checks an orientation detector's answer by reading the
// page both ways. Tesseract's OSD answered 180 with high
// confidence for upright 7pt text at 150 DPI, and for upright pages after
// watermark stripping; the converter turned them upside down and read
// garbage. The rotation is refused only when the page as it is reads clearly
// better than rotated: an engine that gives the same words either way (or
// none) leaves the detector's answer standing.
func confirmPageRotation(ctx context.Context, engine OCREngine, img *image.NRGBA, deg int) bool {
	if engine == nil || img == nil || ctx.Err() != nil {
		return true
	}
	asIs := orientationReadScore(ctx, engine, img)
	if ctx.Err() != nil {
		return true
	}
	turned := orientationReadScore(ctx, engine, rotate90(img, deg))
	return !(asIs >= 8 && asIs > turned*1.5)
}

// orientationReadScore reads img and scores how much of it reads as
// words: confidence times letters and digits. The whole page is read: a
// band of it can miss the text of a page that holds a few lines.
func orientationReadScore(ctx context.Context, engine OCREngine, img *image.NRGBA) float64 {
	b := img.Bounds()
	if b.Dx() < 16 || b.Dy() < 16 {
		return 0
	}
	crop := img
	lay, err := recognizeLayoutContext(ctx, engine, crop)
	if err != nil {
		return 0
	}
	score := 0.0
	for _, w := range lay.Words {
		conf := w.Confidence
		if conf > 1 {
			conf /= 100
		}
		if conf <= 0 || conf != conf {
			continue
		}
		n := 0
		for _, r := range w.Text {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				n++
			}
		}
		if n >= 2 {
			score += conf * float64(n)
		}
	}
	return score
}
