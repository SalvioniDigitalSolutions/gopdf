// Package consensus combines any two local gopdf.OCREngine implementations
// (for example, macOS Apple Vision + Tesseract) into a single consensus engine.
//
// Running two complementary local engines side by side improves accuracy on
// challenging scans (handwriting, low-contrast stamps, receipts, curved scans,
// and dense CJK) while degrading gracefully whenever either engine errors.
package consensus

import (
	"context"
	"errors"
	"fmt"
	"image"
	"math"
	"sort"
	"strings"
	"sync"
	"unicode"

	"github.com/SalvioniDigitalSolutions/gopdf"
)

const (
	defaultMinIoU            = 0.30
	maxBoostedConfidence     = 0.99
	minSecondaryRecoveryConf = 0.55
)

// Options configures a multi-engine consensus OCR adapter.
//
// Defaults applied by DefaultOptions (and by New when all optional tuning
// fields are left at their zero values):
//   - MinIoU = 0.30
//   - Parallel = true
//   - PreferPrimaryOnTie = true
type Options struct {
	// Primary is the primary OCR engine (required).
	Primary gopdf.OCREngine
	// Secondary is an optional second OCR engine. When nil, Engine acts as a
	// direct passthrough to Primary.
	Secondary gopdf.OCREngine
	// MinIoU is the minimum bounding-box Intersection-over-Union in (0, 1]
	// used to pair words across engines. Zero defaults to 0.30.
	MinIoU float64
	// SecondaryBonus is added to secondary word candidate scores when the two
	// engines disagree on the text of a matched word box.
	SecondaryBonus float64
	// PreferPrimaryOnTie breaks exact score ties in favor of Primary when true,
	// or Secondary when false.
	PreferPrimaryOnTie bool
	// Parallel runs Primary and Secondary concurrently when true.
	Parallel bool
}

// DefaultOptions returns Options initialized with the recommended consensus
// defaults (MinIoU = 0.30, Parallel = true, PreferPrimaryOnTie = true).
func DefaultOptions(primary, secondary gopdf.OCREngine) Options {
	return Options{
		Primary:            primary,
		Secondary:          secondary,
		MinIoU:             defaultMinIoU,
		PreferPrimaryOnTie: true,
		Parallel:           true,
	}
}

// Engine runs up to two local OCR engines and merges their word boxes and
// readings by box overlap, agreement confidence boosting, and plausibility
// scoring.
type Engine struct {
	opts Options
}

type contextOCREngine interface {
	RecognizeLayoutContext(ctx context.Context, img image.Image) (gopdf.OCRPageLayout, error)
}

type contextOrientationOCREngine interface {
	DetectOrientationContext(ctx context.Context, img image.Image) (int, error)
}

type contextScriptOCREngine interface {
	DetectScriptContext(ctx context.Context, img image.Image) (gopdf.OCRScriptInfo, error)
	RecognizeWithLanguagesContext(ctx context.Context, img image.Image, langs []string) (gopdf.OCRPageLayout, error)
}

var (
	_ gopdf.OCREngine             = (*Engine)(nil)
	_ gopdf.LayoutOCREngine       = (*Engine)(nil)
	_ gopdf.OrientationOCREngine  = (*Engine)(nil)
	_ gopdf.ScriptOCREngine       = (*Engine)(nil)
	_ contextOCREngine            = (*Engine)(nil)
	_ contextOrientationOCREngine = (*Engine)(nil)
	_ contextScriptOCREngine      = (*Engine)(nil)
)

// New validates opts and returns a consensus Engine. Primary must be non-nil;
// if Secondary is nil, the returned engine acts as a clean passthrough to
// Primary.
func New(opts Options) (*Engine, error) {
	if opts.Primary == nil {
		return nil, errors.New("consensus: Primary OCR engine must not be nil")
	}
	norm := normalizeOptions(opts)
	return &Engine{opts: norm}, nil
}

func normalizeOptions(opts Options) Options {
	out := opts
	// When the caller leaves all tuning fields at their zero values, apply the
	// documented defaults (MinIoU=0.30, Parallel=true, PreferPrimaryOnTie=true).
	if out.MinIoU == 0 && out.SecondaryBonus == 0 && !out.Parallel && !out.PreferPrimaryOnTie {
		out.MinIoU = defaultMinIoU
		out.Parallel = true
		out.PreferPrimaryOnTie = true
		return out
	}
	if out.MinIoU <= 0 {
		out.MinIoU = defaultMinIoU
	} else if out.MinIoU > 1 {
		out.MinIoU = 1
	}
	return out
}

// Recognize reads the words in an image. It satisfies gopdf.OCREngine.
func (e *Engine) Recognize(img image.Image) ([]gopdf.OCRWord, error) {
	layout, err := e.RecognizeLayout(img)
	if err != nil {
		return nil, err
	}
	if len(layout.Words) == 0 {
		return nil, nil
	}
	out := make([]gopdf.OCRWord, len(layout.Words))
	for i, w := range layout.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

// RecognizeLayout reads the words and structural layout in an image using
// consensus alignment across configured sub-engines. It satisfies
// gopdf.LayoutOCREngine.
func (e *Engine) RecognizeLayout(img image.Image) (gopdf.OCRPageLayout, error) {
	return e.RecognizeLayoutContext(context.Background(), img)
}

// RecognizeLayoutContext runs Primary and Secondary (concurrently when
// Parallel is true), respecting ctx cancellation and degrading gracefully if
// one sub-engine fails while the other succeeds.
func (e *Engine) RecognizeLayoutContext(ctx context.Context, img image.Image) (gopdf.OCRPageLayout, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("consensus: %w", err)
	}
	if img == nil {
		return gopdf.OCRPageLayout{}, nil
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return gopdf.OCRPageLayout{}, nil
	}
	if e.opts.Secondary == nil {
		return runEngineLayout(ctx, e.opts.Primary, img)
	}

	return e.runConsensus(ctx,
		func(c context.Context) (gopdf.OCRPageLayout, error) {
			return runEngineLayout(c, e.opts.Primary, img)
		},
		func(c context.Context) (gopdf.OCRPageLayout, error) {
			return runEngineLayout(c, e.opts.Secondary, img)
		},
	)
}

// DetectOrientation delegates coarse 90-degree page rotation detection to
// whichever sub-engine implements gopdf.OrientationOCREngine (or
// gopdf.ScriptOCREngine as fallback).
func (e *Engine) DetectOrientation(img image.Image) (int, error) {
	return e.DetectOrientationContext(context.Background(), img)
}

// DetectOrientationContext delegates coarse 90-degree page rotation detection
// while honoring ctx cancellation and deadlines.
func (e *Engine) DetectOrientationContext(ctx context.Context, img image.Image) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, fmt.Errorf("consensus: %w", err)
	}
	if img == nil {
		return 0, nil
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return 0, nil
	}

	var firstErr error
	for _, eng := range []gopdf.OCREngine{e.opts.Primary, e.opts.Secondary} {
		if eng == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("consensus: %w", err)
		}
		if coe, ok := eng.(contextOrientationOCREngine); ok {
			deg, err := coe.DetectOrientationContext(ctx, img)
			if err == nil {
				return deg, nil
			}
			if ctx.Err() != nil {
				return 0, fmt.Errorf("consensus: %w", ctx.Err())
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if oe, ok := eng.(gopdf.OrientationOCREngine); ok {
			deg, err := oe.DetectOrientation(img)
			if err == nil {
				return deg, nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	for _, eng := range []gopdf.OCREngine{e.opts.Primary, e.opts.Secondary} {
		if eng == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return 0, fmt.Errorf("consensus: %w", err)
		}
		if cse, ok := eng.(contextScriptOCREngine); ok {
			info, err := cse.DetectScriptContext(ctx, img)
			if err == nil {
				return info.RotationDeg, nil
			}
			if ctx.Err() != nil {
				return 0, fmt.Errorf("consensus: %w", ctx.Err())
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if se, ok := eng.(gopdf.ScriptOCREngine); ok {
			info, err := se.DetectScript(img)
			if err == nil {
				return info.RotationDeg, nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return 0, firstErr
}

// DetectScript delegates script and orientation detection to whichever
// sub-engine implements gopdf.ScriptOCREngine.
func (e *Engine) DetectScript(img image.Image) (gopdf.OCRScriptInfo, error) {
	return e.DetectScriptContext(context.Background(), img)
}

// DetectScriptContext delegates script and orientation detection while
// honoring ctx cancellation and deadlines.
func (e *Engine) DetectScriptContext(ctx context.Context, img image.Image) (gopdf.OCRScriptInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRScriptInfo{}, fmt.Errorf("consensus: %w", err)
	}
	if img == nil {
		return gopdf.OCRScriptInfo{}, nil
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return gopdf.OCRScriptInfo{}, nil
	}

	var (
		firstErr  error
		haveEmpty bool
	)
	for _, eng := range []gopdf.OCREngine{e.opts.Primary, e.opts.Secondary} {
		if eng == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return gopdf.OCRScriptInfo{}, fmt.Errorf("consensus: %w", err)
		}
		var (
			info gopdf.OCRScriptInfo
			err  error
		)
		if cse, ok := eng.(contextScriptOCREngine); ok {
			info, err = cse.DetectScriptContext(ctx, img)
		} else if se, ok := eng.(gopdf.ScriptOCREngine); ok {
			info, err = se.DetectScript(img)
		} else {
			continue
		}
		if err != nil {
			if ctx.Err() != nil {
				return gopdf.OCRScriptInfo{}, fmt.Errorf("consensus: %w", ctx.Err())
			}
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if info.Script != "" || info.RotationDeg != 0 {
			return info, nil
		}
		haveEmpty = true
	}
	if haveEmpty {
		return gopdf.OCRScriptInfo{}, nil
	}
	return gopdf.OCRScriptInfo{}, firstErr
}

// RecognizeWithLanguages delegates language-specific recognition to any
// sub-engine implementing gopdf.ScriptOCREngine and merges consensus with the
// other sub-engine when available.
func (e *Engine) RecognizeWithLanguages(img image.Image, langs []string) (gopdf.OCRPageLayout, error) {
	return e.RecognizeWithLanguagesContext(context.Background(), img, langs)
}

// RecognizeWithLanguagesContext delegates language-specific recognition while
// honoring ctx cancellation and running consensus across configured engines.
func (e *Engine) RecognizeWithLanguagesContext(ctx context.Context, img image.Image, langs []string) (gopdf.OCRPageLayout, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("consensus: %w", err)
	}
	if img == nil {
		return gopdf.OCRPageLayout{}, nil
	}
	b := img.Bounds()
	if b.Dx() <= 0 || b.Dy() <= 0 {
		return gopdf.OCRPageLayout{}, nil
	}

	runOne := func(c context.Context, eng gopdf.OCREngine) (gopdf.OCRPageLayout, error) {
		if err := c.Err(); err != nil {
			return gopdf.OCRPageLayout{}, fmt.Errorf("consensus: %w", err)
		}
		if cse, ok := eng.(contextScriptOCREngine); ok {
			lay, err := cse.RecognizeWithLanguagesContext(c, img, langs)
			if err != nil {
				return gopdf.OCRPageLayout{}, err
			}
			return cloneLayout(lay), nil
		}
		if se, ok := eng.(gopdf.ScriptOCREngine); ok {
			lay, err := se.RecognizeWithLanguages(img, langs)
			if err != nil {
				return gopdf.OCRPageLayout{}, err
			}
			if err := c.Err(); err != nil {
				return gopdf.OCRPageLayout{}, fmt.Errorf("consensus: %w", err)
			}
			return cloneLayout(lay), nil
		}
		return runEngineLayout(c, eng, img)
	}

	if e.opts.Secondary == nil {
		return runOne(ctx, e.opts.Primary)
	}
	return e.runConsensus(ctx,
		func(c context.Context) (gopdf.OCRPageLayout, error) { return runOne(c, e.opts.Primary) },
		func(c context.Context) (gopdf.OCRPageLayout, error) { return runOne(c, e.opts.Secondary) },
	)
}

func (e *Engine) runConsensus(
	ctx context.Context,
	runPrimary func(context.Context) (gopdf.OCRPageLayout, error),
	runSecondary func(context.Context) (gopdf.OCRPageLayout, error),
) (gopdf.OCRPageLayout, error) {
	var (
		lay1, lay2 gopdf.OCRPageLayout
		err1, err2 error
	)

	if e.opts.Parallel {
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			lay2, err2 = runSecondary(ctx)
		}()
		lay1, err1 = runPrimary(ctx)
		wg.Wait()
	} else {
		lay1, err1 = runPrimary(ctx)
		if err := ctx.Err(); err != nil {
			return gopdf.OCRPageLayout{}, fmt.Errorf("consensus: %w", err)
		}
		lay2, err2 = runSecondary(ctx)
	}

	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("consensus: %w", err)
	}
	if err1 != nil && err2 != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("consensus: primary failed (%v); secondary failed (%w)", err1, err2)
	}
	if err1 != nil {
		return lay2, nil
	}
	if err2 != nil {
		return lay1, nil
	}
	return mergeConsensusLayouts(lay1, lay2, e.opts), nil
}

func runEngineLayout(ctx context.Context, eng gopdf.OCREngine, img image.Image) (gopdf.OCRPageLayout, error) {
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("consensus: %w", err)
	}
	if ce, ok := eng.(contextOCREngine); ok {
		lay, err := ce.RecognizeLayoutContext(ctx, img)
		if err != nil {
			return gopdf.OCRPageLayout{}, err
		}
		return cloneLayout(lay), nil
	}
	if le, ok := eng.(gopdf.LayoutOCREngine); ok {
		lay, err := le.RecognizeLayout(img)
		if err != nil {
			return gopdf.OCRPageLayout{}, err
		}
		if err := ctx.Err(); err != nil {
			return gopdf.OCRPageLayout{}, fmt.Errorf("consensus: %w", err)
		}
		return cloneLayout(lay), nil
	}
	words, err := eng.Recognize(img)
	if err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, fmt.Errorf("consensus: %w", err)
	}
	layWords := make([]gopdf.OCRLayoutWord, len(words))
	for i, w := range words {
		layWords[i] = gopdf.OCRLayoutWord{OCRWord: w}
	}
	return gopdf.OCRPageLayout{Words: layWords}, nil
}

func cloneLayout(lay gopdf.OCRPageLayout) gopdf.OCRPageLayout {
	out := lay
	if len(lay.Words) > 0 {
		out.Words = make([]gopdf.OCRLayoutWord, len(lay.Words))
		copy(out.Words, lay.Words)
	}
	return out
}

type matchCandidate struct {
	pi      int
	si      int
	quality float64
}

// mergeConsensusLayouts aligns words from primary and secondary layouts by box
// overlap, boosts confidence on matching readings, picks higher-scoring
// readings on disagreement, recovers missed high-confidence words from
// secondary, and preserves clean reading-order Block/Paragraph/Line IDs.
func mergeConsensusLayouts(primary, secondary gopdf.OCRPageLayout, opts Options) gopdf.OCRPageLayout {
	minIoU := opts.MinIoU
	if minIoU <= 0 {
		minIoU = defaultMinIoU
	}

	pWords := filterValidWords(primary.Words)
	sWords := filterValidWords(secondary.Words)

	out := gopdf.OCRPageLayout{
		RotationDeg: primary.RotationDeg,
		SkewDeg:     primary.SkewDeg,
		DPI:         primary.DPI,
	}
	if out.RotationDeg == 0 {
		out.RotationDeg = secondary.RotationDeg
	}
	if out.SkewDeg == 0 {
		out.SkewDeg = secondary.SkewDeg
	}
	if out.DPI == 0 {
		out.DPI = secondary.DPI
	}

	if len(pWords) == 0 && len(sWords) == 0 {
		return out
	}
	if len(pWords) == 0 {
		var recovered []gopdf.OCRLayoutWord
		for _, sw := range sWords {
			if sw.Confidence >= minSecondaryRecoveryConf {
				recovered = append(recovered, sw)
			}
		}
		out.Words = normalizeLayoutOrder(recovered)
		return out
	}
	if len(sWords) == 0 {
		out.Words = normalizeLayoutOrder(pWords)
		return out
	}

	// Build all eligible word match pairs and pick the best 1-to-1 assignment.
	var candidates []matchCandidate
	for pi, pw := range pWords {
		for si, sw := range sWords {
			if q, ok := wordMatchQuality(pw.OCRWord, sw.OCRWord, minIoU); ok {
				candidates = append(candidates, matchCandidate{pi: pi, si: si, quality: q})
			}
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].quality != candidates[j].quality {
			return candidates[i].quality > candidates[j].quality
		}
		if candidates[i].pi != candidates[j].pi {
			return candidates[i].pi < candidates[j].pi
		}
		return candidates[i].si < candidates[j].si
	})

	pMatched := make([]int, len(pWords))
	for i := range pMatched {
		pMatched[i] = -1
	}
	sMatched := make([]bool, len(sWords))
	for _, c := range candidates {
		if pMatched[c.pi] >= 0 || sMatched[c.si] {
			continue
		}
		pMatched[c.pi] = c.si
		sMatched[c.si] = true
	}

	accepted := make([]gopdf.OCRLayoutWord, 0, len(pWords)+len(sWords)/4)
	for pi, pw := range pWords {
		si := pMatched[pi]
		if si < 0 {
			accepted = append(accepted, pw)
			continue
		}
		accepted = append(accepted, resolveMatchedPair(pw, sWords[si], opts))
	}

	// Recover words found only by secondary that have high confidence and do
	// not substantially overlap any already-accepted word.
	var recovered []gopdf.OCRLayoutWord
	for si, sw := range sWords {
		if sMatched[si] || sw.Confidence < minSecondaryRecoveryConf {
			continue
		}
		if overlapsAnyAccepted(sw.OCRWord, accepted, minIoU) {
			continue
		}
		recovered = append(recovered, sw)
		accepted = append(accepted, sw)
	}

	if len(recovered) == 0 {
		out.Words = ensureLayoutHierarchy(dropPartialLayoutIDs(accepted))
		return out
	}

	// Place recovered secondary words neatly into existing lines or fresh
	// reading-order blocks so Block/Paragraph/Line hierarchy stays clean.
	primaryCount := len(accepted) - len(recovered)
	base := accepted[:primaryCount]
	out.Words = ensureLayoutHierarchy(dropPartialLayoutIDs(integrateRecoveredWords(base, recovered)))
	return out
}

// dropPartialLayoutIDs clears Block/Paragraph/Line/WordNum on every word when
// only some words carry them, as happens when a primary engine without layout
// hierarchy is merged with a secondary that has one. Consumers group by those
// IDs as soon as any word has them, which would put every ID-less word on the
// page into one line; with none set they rebuild lines from geometry instead.
func dropPartialLayoutIDs(words []gopdf.OCRLayoutWord) []gopdf.OCRLayoutWord {
	with := 0
	for _, w := range words {
		if hasLayoutID(w) {
			with++
		}
	}
	if with == 0 || with == len(words) {
		return words
	}
	out := make([]gopdf.OCRLayoutWord, len(words))
	for i, w := range words {
		w.Block, w.Paragraph, w.Line, w.WordNum = 0, 0, 0, 0
		out[i] = w
	}
	return out
}

func filterValidWords(words []gopdf.OCRLayoutWord) []gopdf.OCRLayoutWord {
	if len(words) == 0 {
		return nil
	}
	out := make([]gopdf.OCRLayoutWord, 0, len(words))
	for _, w := range words {
		t := strings.TrimSpace(w.Text)
		if t == "" || w.W <= 0 || w.H <= 0 {
			continue
		}
		w.Text = t
		w.Confidence = clamp01(w.Confidence)
		out = append(out, w)
	}
	return out
}

func resolveMatchedPair(p, s gopdf.OCRLayoutWord, opts Options) gopdf.OCRLayoutWord {
	res := p
	// Inherit structural layout IDs from secondary if primary has none.
	if !hasLayoutID(res) && hasLayoutID(s) {
		res.Block = s.Block
		res.Paragraph = s.Paragraph
		res.Line = s.Line
		res.WordNum = s.WordNum
	}
	if res.Baseline == 0 && s.Baseline > 0 {
		res.Baseline = s.Baseline
	}
	if res.PointSize == 0 && s.PointSize > 0 {
		res.PointSize = s.PointSize
	}

	if normalizedTextEqual(p.Text, s.Text) {
		res.Confidence = boostAgreementConfidence(p.Confidence, s.Confidence)
		if chooseCleanerBox(p.OCRWord, s.OCRWord) {
			res.X, res.Y, res.W, res.H = s.X, s.Y, s.W, s.H
		}
		// Keep primary text casing unless secondary has clearly higher confidence + bonus.
		if s.Confidence+opts.SecondaryBonus > p.Confidence+0.05 {
			res.Text = s.Text
		}
		return res
	}

	pScore := candidateScore(p.Text, p.Confidence)
	sScore := candidateScore(s.Text, s.Confidence) + opts.SecondaryBonus

	pickSecondary := false
	const tieEps = 1e-9
	if sScore > pScore+tieEps {
		pickSecondary = true
	} else if math.Abs(sScore-pScore) <= tieEps && !opts.PreferPrimaryOnTie {
		pickSecondary = true
	}

	if pickSecondary {
		res.Text = s.Text
		res.Confidence = s.Confidence
		pArea := float64(p.W * p.H)
		sArea := float64(s.W * s.H)
		inflatedSameLen := pArea > 0 && sArea > 1.5*pArea && len([]rune(s.Text)) <= len([]rune(p.Text))
		if !inflatedSameLen {
			res.X, res.Y, res.W, res.H = s.X, s.Y, s.W, s.H
		}
	}
	return res
}

func normalizedTextEqual(a, b string) bool {
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}

func boostAgreementConfidence(c1, c2 float64) float64 {
	c1 = clamp01(c1)
	c2 = clamp01(c2)
	hi := math.Max(c1, c2)
	lo := math.Min(c1, c2)
	// Lift above max(c1, c2) proportionally to remaining error headroom, capped at 0.99.
	boosted := hi + (1.0-hi)*0.5*math.Max(0.20, lo)
	if boosted > maxBoostedConfidence {
		boosted = maxBoostedConfidence
	}
	return boosted
}

// chooseCleanerBox reports true when secondary's box is cleaner/tighter than
// primary's box for an agreed word.
func chooseCleanerBox(p, s gopdf.OCRWord) bool {
	pArea := float64(p.W * p.H)
	sArea := float64(s.W * s.H)
	if pArea <= 0 {
		return sArea > 0
	}
	if sArea <= 0 {
		return false
	}
	// If primary's box is substantially inflated compared to secondary's
	// reasonable box, prefer the tighter secondary box.
	if pArea > 1.35*sArea && sArea >= 0.35*pArea {
		return true
	}
	return false
}

func candidateScore(text string, conf float64) float64 {
	return clamp01(conf) + alphanumericPlausibilityBonus(text)
}

// alphanumericPlausibilityBonus rewards clean alphanumeric words (across
// Unicode scripts) and penalizes typical OCR noise strings such as "|l1_".
func alphanumericPlausibilityBonus(text string) float64 {
	text = strings.TrimSpace(text)
	if text == "" {
		return -0.50
	}

	var total, letters, digits, noise int
	for _, r := range text {
		total++
		switch {
		case unicode.IsLetter(r):
			letters++
		case unicode.IsDigit(r):
			digits++
		case isNoiseRune(r):
			noise++
		}
	}
	if total == 0 {
		return -0.50
	}

	alnum := letters + digits
	alnumRatio := float64(alnum) / float64(total)
	noiseRatio := float64(noise) / float64(total)

	bonus := 0.0
	switch {
	case alnum == total:
		if letters == total || digits == total {
			bonus += 0.12
		} else {
			// Unseparated letter+digit mix (e.g. "L0velace" or "l1") gets a
			// smaller bonus than pure alphabetic/numeric tokens.
			bonus += 0.02
		}
	case alnumRatio >= 0.75 && noise == 0:
		if hasMixedAlphaDigitSegment(text) {
			bonus += 0.04
		} else {
			bonus += 0.10
		}
	case alnumRatio >= 0.50 && noise == 0:
		bonus += 0.04
	case alnum == 0:
		if total == 1 && noise == 0 {
			bonus += 0.0
		} else {
			bonus -= 0.20
		}
	}

	if noise > 0 {
		bonus -= 0.25 * noiseRatio
		if total <= 6 {
			bonus -= 0.08
		}
	}
	return bonus
}

func isNoiseRune(r rune) bool {
	switch r {
	case '|', '_', '~', '^', '`', '\\', '¦', '¬', '\uFFFD':
		return true
	default:
		return false
	}
}

// hasMixedAlphaDigitSegment reports whether any punctuation-delimited segment
// mixes letters and digits (typical of O/0 or l/1 OCR confusions like "2O26").
func hasMixedAlphaDigitSegment(text string) bool {
	var segLetters, segDigits int
	flush := func() bool {
		mixed := segLetters > 0 && segDigits > 0
		segLetters, segDigits = 0, 0
		return mixed
	}
	for _, r := range text {
		switch {
		case unicode.IsLetter(r):
			segLetters++
		case unicode.IsDigit(r):
			segDigits++
		default:
			if flush() {
				return true
			}
		}
	}
	return flush()
}

func wordMatchQuality(a, b gopdf.OCRWord, minIoU float64) (float64, bool) {
	iou := boxIoU(a, b)
	if iou >= minIoU {
		return iou, true
	}

	// Strong center containment catches slight split/merge box mismatches on
	// the same line without cross-line false matches.
	inter := intersectionArea(a, b)
	if inter <= 0 {
		return 0, false
	}
	vOverlap := min(a.Y+a.H, b.Y+b.H) - max(a.Y, b.Y)
	minH := min(a.H, b.H)
	if minH <= 0 || float64(vOverlap) < 0.5*float64(minH) {
		return 0, false
	}

	aArea := float64(a.W * a.H)
	bArea := float64(b.W * b.H)
	if aArea <= 0 || bArea <= 0 {
		return 0, false
	}

	aInB := centerInside(a, b) && float64(inter)/aArea >= 0.65
	bInA := centerInside(b, a) && float64(inter)/bArea >= 0.65
	if aInB || bInA {
		ratio := math.Max(float64(inter)/aArea, float64(inter)/bArea)
		// Scale below minIoU so genuine high-IoU matches always take precedence.
		return ratio * minIoU * 0.99, true
	}
	return 0, false
}

func overlapsAnyAccepted(cand gopdf.OCRWord, accepted []gopdf.OCRLayoutWord, minIoU float64) bool {
	candArea := float64(cand.W * cand.H)
	if candArea <= 0 {
		return true
	}
	for _, acc := range accepted {
		if boxIoU(cand, acc.OCRWord) >= minIoU {
			return true
		}
		inter := float64(intersectionArea(cand, acc.OCRWord))
		if inter <= 0 {
			continue
		}
		accArea := float64(acc.W * acc.H)
		if inter/candArea >= 0.45 || (accArea > 0 && inter/accArea >= 0.45) {
			return true
		}
	}
	return false
}

func boxIoU(a, b gopdf.OCRWord) float64 {
	inter := float64(intersectionArea(a, b))
	if inter <= 0 {
		return 0
	}
	areaA := float64(a.W * a.H)
	areaB := float64(b.W * b.H)
	union := areaA + areaB - inter
	if union <= 0 {
		return 0
	}
	return inter / union
}

func intersectionArea(a, b gopdf.OCRWord) int {
	x0 := max(a.X, b.X)
	y0 := max(a.Y, b.Y)
	x1 := min(a.X+a.W, b.X+b.W)
	y1 := min(a.Y+a.H, b.Y+b.H)
	if x1 <= x0 || y1 <= y0 {
		return 0
	}
	return (x1 - x0) * (y1 - y0)
}

func centerInside(inner, outer gopdf.OCRWord) bool {
	cx := float64(inner.X) + float64(inner.W)/2.0
	cy := float64(inner.Y) + float64(inner.H)/2.0
	return cx >= float64(outer.X) && cx <= float64(outer.X+outer.W) &&
		cy >= float64(outer.Y) && cy <= float64(outer.Y+outer.H)
}

func clamp01(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if v < 0 {
		return 0
	}
	if v > 1 {
		return 1
	}
	return v
}

func hasLayoutID(w gopdf.OCRLayoutWord) bool {
	return w.Block > 0 || w.Paragraph > 0 || w.Line > 0
}

type layoutKey struct {
	b, p, l int
}

type mergedLine struct {
	key        layoutKey
	words      []gopdf.OCRLayoutWord
	minX, minY int
	maxX, maxY int
	medH       int
}

func buildMergedLine(k layoutKey, ws []gopdf.OCRLayoutWord) mergedLine {
	sort.SliceStable(ws, func(i, j int) bool {
		if ws[i].X != ws[j].X {
			return ws[i].X < ws[j].X
		}
		return ws[i].WordNum < ws[j].WordNum
	})
	ml := mergedLine{
		key:   k,
		words: ws,
		minX:  ws[0].X,
		minY:  ws[0].Y,
		maxX:  ws[0].X + ws[0].W,
		maxY:  ws[0].Y + ws[0].H,
	}
	heights := make([]int, len(ws))
	for i, w := range ws {
		if w.X < ml.minX {
			ml.minX = w.X
		}
		if w.Y < ml.minY {
			ml.minY = w.Y
		}
		if w.X+w.W > ml.maxX {
			ml.maxX = w.X + w.W
		}
		if w.Y+w.H > ml.maxY {
			ml.maxY = w.Y + w.H
		}
		heights[i] = w.H
	}
	sort.Ints(heights)
	ml.medH = max(1, heights[len(heights)/2])
	return ml
}

func ensureLayoutHierarchy(words []gopdf.OCRLayoutWord) []gopdf.OCRLayoutWord {
	if len(words) == 0 {
		return nil
	}
	for _, w := range words {
		if hasLayoutID(w) {
			return words
		}
	}
	return normalizeLayoutOrder(words)
}

func normalizeLayoutOrder(words []gopdf.OCRLayoutWord) []gopdf.OCRLayoutWord {
	if len(words) == 0 {
		return nil
	}
	// If words already carry layout IDs, preserve them while ensuring clean
	// per-line WordNum ordering.
	anyID := false
	for _, w := range words {
		if hasLayoutID(w) {
			anyID = true
			break
		}
	}
	if anyID {
		return words
	}

	cp := make([]gopdf.OCRLayoutWord, len(words))
	copy(cp, words)
	sort.SliceStable(cp, func(i, j int) bool {
		if cp[i].Y != cp[j].Y {
			return cp[i].Y < cp[j].Y
		}
		return cp[i].X < cp[j].X
	})

	var lines [][]gopdf.OCRLayoutWord
	for _, w := range cp {
		placed := false
		for li := range lines {
			ref := lines[li][0]
			if sameVisualRow(ref.Y, ref.Y+ref.H, ref.H, w.Y, w.Y+w.H, w.H) {
				lines[li] = append(lines[li], w)
				placed = true
				break
			}
		}
		if !placed {
			lines = append(lines, []gopdf.OCRLayoutWord{w})
		}
	}

	out := make([]gopdf.OCRLayoutWord, 0, len(cp))
	for li, grp := range lines {
		sort.SliceStable(grp, func(i, j int) bool { return grp[i].X < grp[j].X })
		for wi, w := range grp {
			w.Block = 1
			w.Paragraph = 1
			w.Line = li + 1
			w.WordNum = wi + 1
			out = append(out, w)
		}
	}
	return out
}

func integrateRecoveredWords(base, recovered []gopdf.OCRLayoutWord) []gopdf.OCRLayoutWord {
	baseHasIDs := false
	maxBlock := 0
	for _, w := range base {
		if hasLayoutID(w) {
			baseHasIDs = true
		}
		if w.Block > maxBlock {
			maxBlock = w.Block
		}
	}
	if !baseHasIDs {
		all := make([]gopdf.OCRLayoutWord, 0, len(base)+len(recovered))
		all = append(all, base...)
		all = append(all, recovered...)
		return normalizeLayoutOrder(all)
	}

	var order []layoutKey
	byKey := make(map[layoutKey][]gopdf.OCRLayoutWord)
	for _, w := range base {
		k := layoutKey{w.Block, w.Paragraph, w.Line}
		if _, exists := byKey[k]; !exists {
			order = append(order, k)
		}
		byKey[k] = append(byKey[k], w)
	}

	lines := make([]mergedLine, 0, len(order)+len(recovered))
	for _, k := range order {
		lines = append(lines, buildMergedLine(k, byKey[k]))
	}

	var standalone []gopdf.OCRLayoutWord
	for _, rw := range recovered {
		bestLine := -1
		bestDist := math.MaxFloat64
		for li, ml := range lines {
			if !sameVisualRow(ml.minY, ml.maxY, ml.medH, rw.Y, rw.Y+rw.H, rw.H) {
				continue
			}
			// Only attach to an existing line when horizontally near it (avoid
			// merging across wide column gutters).
			var hGap float64
			if rw.X+rw.W < ml.minX {
				hGap = float64(ml.minX - (rw.X + rw.W))
			} else if rw.X > ml.maxX {
				hGap = float64(rw.X - ml.maxX)
			}
			if hGap <= 4.0*float64(max(ml.medH, rw.H)) && hGap < bestDist {
				bestDist = hGap
				bestLine = li
			}
		}
		if bestLine >= 0 {
			ml := lines[bestLine]
			rw.Block = ml.key.b
			rw.Paragraph = ml.key.p
			rw.Line = ml.key.l
			lines[bestLine] = buildMergedLine(ml.key, append(ml.words, rw))
		} else {
			standalone = append(standalone, rw)
		}
	}

	// Cluster standalone recovered words into fresh reading-order lines/blocks.
	if len(standalone) > 0 {
		sort.SliceStable(standalone, func(i, j int) bool {
			if standalone[i].Y != standalone[j].Y {
				return standalone[i].Y < standalone[j].Y
			}
			return standalone[i].X < standalone[j].X
		})
		var recLines [][]gopdf.OCRLayoutWord
		for _, rw := range standalone {
			placed := false
			for li := range recLines {
				ref := recLines[li][0]
				if sameVisualRow(ref.Y, ref.Y+ref.H, ref.H, rw.Y, rw.Y+rw.H, rw.H) {
					recLines[li] = append(recLines[li], rw)
					placed = true
					break
				}
			}
			if !placed {
				recLines = append(recLines, []gopdf.OCRLayoutWord{rw})
			}
		}
		for _, grp := range recLines {
			maxBlock++
			k := layoutKey{b: maxBlock, p: 1, l: 1}
			for i := range grp {
				grp[i].Block = k.b
				grp[i].Paragraph = k.p
				grp[i].Line = k.l
			}
			lines = append(lines, buildMergedLine(k, grp))
		}
	}

	// Sort all lines into clean top-to-bottom, left-to-right reading order.
	sort.SliceStable(lines, func(i, j int) bool {
		if lines[i].minY != lines[j].minY {
			return lines[i].minY < lines[j].minY
		}
		return lines[i].minX < lines[j].minX
	})

	var ordered []mergedLine
	for i := 0; i < len(lines); {
		row := []mergedLine{lines[i]}
		rowTop, rowBot, rowH := lines[i].minY, lines[i].maxY, lines[i].medH
		j := i + 1
		for j < len(lines) && sameVisualRow(rowTop, rowBot, rowH, lines[j].minY, lines[j].maxY, lines[j].medH) {
			row = append(row, lines[j])
			if lines[j].minY < rowTop {
				rowTop = lines[j].minY
			}
			if lines[j].maxY > rowBot {
				rowBot = lines[j].maxY
			}
			if lines[j].medH > rowH {
				rowH = lines[j].medH
			}
			j++
		}
		sort.SliceStable(row, func(a, b int) bool {
			if row[a].minX != row[b].minX {
				return row[a].minX < row[b].minX
			}
			return row[a].minY < row[b].minY
		})
		ordered = append(ordered, row...)
		i = j
	}

	out := make([]gopdf.OCRLayoutWord, 0, len(base)+len(recovered))
	for _, ml := range ordered {
		for wi, w := range ml.words {
			w.WordNum = wi + 1
			out = append(out, w)
		}
	}
	return out
}

func sameVisualRow(topA, botA, hA, topB, botB, hB int) bool {
	overlap := min(botA, botB) - max(topA, topB)
	refH := min(hA, hB)
	if refH < 1 {
		refH = 1
	}
	if overlap > 0 && float64(overlap) >= 0.45*float64(refH) {
		return true
	}
	midA := float64(topA+botA) / 2.0
	midB := float64(topB+botB) / 2.0
	return math.Abs(midA-midB) <= 0.4*float64(refH)
}

// OCRConfigFingerprint combines both engines' types and configurations with
// the voting options, for resumable conversions
// (gopdf.OCRConfigFingerprinter).
func (e *Engine) OCRConfigFingerprint() string {
	part := func(eng gopdf.OCREngine) string {
		s := fmt.Sprintf("%T", eng)
		if fp, ok := eng.(gopdf.OCRConfigFingerprinter); ok {
			s += "(" + fp.OCRConfigFingerprint() + ")"
		}
		return s
	}
	return fmt.Sprintf("consensus|%s|%s|iou=%g|bonus=%g|tie=%v",
		part(e.opts.Primary), part(e.opts.Secondary), e.opts.MinIoU, e.opts.SecondaryBonus, e.opts.PreferPrimaryOnTie)
}
