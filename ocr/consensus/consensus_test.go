package consensus

import (
	"bytes"
	"context"
	"errors"
	"image"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SalvioniDigitalSolutions/gopdf"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/tesseract"
	"github.com/SalvioniDigitalSolutions/gopdf/ocr/vision"
)

type mockLayoutEngine struct {
	layout    gopdf.OCRPageLayout
	err       error
	orientDeg int
	orientErr error
	script    gopdf.OCRScriptInfo
	scriptErr error
	langsSeen []string
	mu        sync.Mutex
	onCall    func(ctx context.Context) (gopdf.OCRPageLayout, error)
}

func (m *mockLayoutEngine) Recognize(img image.Image) ([]gopdf.OCRWord, error) {
	lay, err := m.RecognizeLayout(img)
	if err != nil {
		return nil, err
	}
	out := make([]gopdf.OCRWord, len(lay.Words))
	for i, w := range lay.Words {
		out[i] = w.OCRWord
	}
	return out, nil
}

func (m *mockLayoutEngine) RecognizeLayout(img image.Image) (gopdf.OCRPageLayout, error) {
	return m.RecognizeLayoutContext(context.Background(), img)
}

func (m *mockLayoutEngine) RecognizeLayoutContext(ctx context.Context, img image.Image) (gopdf.OCRPageLayout, error) {
	if m.onCall != nil {
		return m.onCall(ctx)
	}
	if err := ctx.Err(); err != nil {
		return gopdf.OCRPageLayout{}, err
	}
	if m.err != nil {
		return gopdf.OCRPageLayout{}, m.err
	}
	return m.layout, nil
}

func (m *mockLayoutEngine) DetectOrientation(img image.Image) (int, error) {
	return m.orientDeg, m.orientErr
}

func (m *mockLayoutEngine) DetectScript(img image.Image) (gopdf.OCRScriptInfo, error) {
	return m.script, m.scriptErr
}

func (m *mockLayoutEngine) RecognizeWithLanguages(img image.Image, langs []string) (gopdf.OCRPageLayout, error) {
	m.mu.Lock()
	m.langsSeen = append([]string(nil), langs...)
	m.mu.Unlock()
	return m.RecognizeLayout(img)
}

type mockPlainEngine struct {
	words []gopdf.OCRWord
	err   error
}

func (m *mockPlainEngine) Recognize(img image.Image) ([]gopdf.OCRWord, error) {
	if m.err != nil {
		return nil, m.err
	}
	return m.words, nil
}

func sampleImg() image.Image {
	return image.NewRGBA(image.Rect(0, 0, 800, 600))
}

func TestNewValidationAndDefaults(t *testing.T) {
	if _, err := New(Options{}); err == nil {
		t.Fatal("expected error when Primary is nil")
	}

	p := &mockLayoutEngine{
		layout: gopdf.OCRPageLayout{
			Words: []gopdf.OCRLayoutWord{
				{OCRWord: gopdf.OCRWord{Text: "Solo", X: 10, Y: 10, W: 40, H: 16, Confidence: 0.9}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			},
		},
	}

	// Passthrough when Secondary is nil.
	eng, err := New(Options{Primary: p})
	if err != nil {
		t.Fatalf("New passthrough: %v", err)
	}
	if eng.opts.MinIoU != defaultMinIoU || !eng.opts.Parallel || !eng.opts.PreferPrimaryOnTie {
		t.Errorf("defaults not applied: %+v", eng.opts)
	}
	lay, err := eng.RecognizeLayout(sampleImg())
	if err != nil || len(lay.Words) != 1 || lay.Words[0].Text != "Solo" {
		t.Fatalf("passthrough result = (%+v, %v)", lay, err)
	}

	// Explicit DefaultOptions override respects Parallel: false and PreferPrimaryOnTie: false.
	opts := DefaultOptions(p, p)
	opts.Parallel = false
	opts.PreferPrimaryOnTie = false
	eng2, err := New(opts)
	if err != nil {
		t.Fatalf("New explicit: %v", err)
	}
	if eng2.opts.Parallel || eng2.opts.PreferPrimaryOnTie || eng2.opts.MinIoU != defaultMinIoU {
		t.Errorf("explicit overrides lost: %+v", eng2.opts)
	}

	// Nil and empty images return empty without error.
	if got, err := eng.Recognize(nil); err != nil || len(got) != 0 {
		t.Errorf("Recognize(nil) = (%v, %v)", got, err)
	}
	if got, err := eng.RecognizeLayout(image.NewRGBA(image.Rect(0, 0, 0, 0))); err != nil || len(got.Words) != 0 {
		t.Errorf("RecognizeLayout(empty) = (%v, %v)", got, err)
	}
}

func TestConsensusAgreementBoostAndCleanerBox(t *testing.T) {
	primary := gopdf.OCRPageLayout{
		Words: []gopdf.OCRLayoutWord{
			// Inflated box from primary, agreed case-insensitively with secondary.
			{OCRWord: gopdf.OCRWord{Text: "Lovelace", X: 90, Y: 95, W: 140, H: 30, Confidence: 0.84}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			// Very high confidence pair tests cap at 0.99.
			{OCRWord: gopdf.OCRWord{Text: "Report", X: 250, Y: 100, W: 80, H: 20, Confidence: 0.985}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
		},
	}
	secondary := gopdf.OCRPageLayout{
		Words: []gopdf.OCRLayoutWord{
			// Tighter box (area 1980 vs primary 4200 -> 47% area, IoU ~0.47 >= 0.30).
			{OCRWord: gopdf.OCRWord{Text: "lovelace", X: 100, Y: 100, W: 110, H: 18, Confidence: 0.80}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: gopdf.OCRWord{Text: "Report", X: 251, Y: 100, W: 79, H: 20, Confidence: 0.99}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
		},
	}

	merged := mergeConsensusLayouts(primary, secondary, Options{MinIoU: 0.30, PreferPrimaryOnTie: true})
	if len(merged.Words) != 2 {
		t.Fatalf("got %d words, want 2: %+v", len(merged.Words), merged.Words)
	}

	w0 := merged.Words[0]
	if w0.Text != "Lovelace" {
		t.Errorf("word[0].Text = %q, want Lovelace", w0.Text)
	}
	if w0.Confidence <= 0.84 || w0.Confidence > maxBoostedConfidence {
		t.Errorf("word[0].Confidence = %v, want in (0.84, 0.99]", w0.Confidence)
	}
	// Should have selected secondary's cleaner, tighter box.
	if w0.W != 110 || w0.H != 18 {
		t.Errorf("expected tighter secondary box (110x18), got %dx%d", w0.W, w0.H)
	}

	w1 := merged.Words[1]
	if w1.Confidence > maxBoostedConfidence {
		t.Errorf("word[1].Confidence = %v, exceeds cap %v", w1.Confidence, maxBoostedConfidence)
	}
	if w1.Confidence < 0.99-1e-6 {
		t.Errorf("word[1].Confidence = %v, want ~0.99", w1.Confidence)
	}
}

func TestConsensusDisagreementWinnerSelection(t *testing.T) {
	primary := gopdf.OCRPageLayout{
		Words: []gopdf.OCRLayoutWord{
			// Garbage punctuation with slightly higher raw confidence should lose to clean word.
			{OCRWord: gopdf.OCRWord{Text: "|l1_", X: 10, Y: 20, W: 60, H: 18, Confidence: 0.88}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			// OCR digit-in-word confusion should lose to clean alphabetic reading.
			{OCRWord: gopdf.OCRWord{Text: "L0velace", X: 90, Y: 20, W: 90, H: 18, Confidence: 0.86}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
			// Exact tie case.
			{OCRWord: gopdf.OCRWord{Text: "Alpha", X: 200, Y: 20, W: 60, H: 18, Confidence: 0.85}, Block: 1, Paragraph: 1, Line: 1, WordNum: 3},
		},
	}
	secondary := gopdf.OCRPageLayout{
		Words: []gopdf.OCRLayoutWord{
			{OCRWord: gopdf.OCRWord{Text: "Invoice", X: 10, Y: 20, W: 60, H: 18, Confidence: 0.82}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: gopdf.OCRWord{Text: "Lovelace", X: 90, Y: 20, W: 90, H: 18, Confidence: 0.85}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
			{OCRWord: gopdf.OCRWord{Text: "Bravo", X: 200, Y: 20, W: 60, H: 18, Confidence: 0.85}, Block: 1, Paragraph: 1, Line: 1, WordNum: 3},
		},
	}

	mergedPrimTie := mergeConsensusLayouts(primary, secondary, Options{
		MinIoU:             0.30,
		PreferPrimaryOnTie: true,
	})
	if len(mergedPrimTie.Words) != 3 {
		t.Fatalf("got %d words, want 3", len(mergedPrimTie.Words))
	}
	if mergedPrimTie.Words[0].Text != "Invoice" {
		t.Errorf("garbage should lose to Invoice, got %q", mergedPrimTie.Words[0].Text)
	}
	if mergedPrimTie.Words[1].Text != "Lovelace" {
		t.Errorf("L0velace should lose to Lovelace, got %q", mergedPrimTie.Words[1].Text)
	}
	if mergedPrimTie.Words[2].Text != "Alpha" {
		t.Errorf("PreferPrimaryOnTie=true should pick Alpha, got %q", mergedPrimTie.Words[2].Text)
	}

	mergedSecTie := mergeConsensusLayouts(primary, secondary, Options{
		MinIoU:             0.30,
		PreferPrimaryOnTie: false,
	})
	if mergedSecTie.Words[2].Text != "Bravo" {
		t.Errorf("PreferPrimaryOnTie=false should pick Bravo, got %q", mergedSecTie.Words[2].Text)
	}

	mergedSecBonus := mergeConsensusLayouts(primary, secondary, Options{
		MinIoU:             0.30,
		SecondaryBonus:     0.05,
		PreferPrimaryOnTie: true,
	})
	if mergedSecBonus.Words[2].Text != "Bravo" {
		t.Errorf("SecondaryBonus=0.05 should pick Bravo, got %q", mergedSecBonus.Words[2].Text)
	}
}

func TestConsensusMissingWordRecoveryAndNoDuplicates(t *testing.T) {
	primary := gopdf.OCRPageLayout{
		Words: []gopdf.OCRLayoutWord{
			{OCRWord: gopdf.OCRWord{Text: "Total", X: 50, Y: 100, W: 60, H: 20, Confidence: 0.92}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			{OCRWord: gopdf.OCRWord{Text: "EUR", X: 190, Y: 100, W: 45, H: 20, Confidence: 0.90}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
		},
	}
	secondary := gopdf.OCRPageLayout{
		Words: []gopdf.OCRLayoutWord{
			{OCRWord: gopdf.OCRWord{Text: "Total", X: 50, Y: 100, W: 60, H: 20, Confidence: 0.89}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			// Missed word on the SAME line between "Total" and "EUR" (high confidence -> recover).
			{OCRWord: gopdf.OCRWord{Text: "4500", X: 120, Y: 100, W: 58, H: 20, Confidence: 0.78}, Block: 1, Paragraph: 1, Line: 1, WordNum: 2},
			// Missed standalone handwritten stamp below (high confidence -> recover in new block).
			{OCRWord: gopdf.OCRWord{Text: "APPROVED", X: 50, Y: 220, W: 110, H: 24, Confidence: 0.68}, Block: 2, Paragraph: 1, Line: 1, WordNum: 1},
			// Low-confidence noise below threshold (0.40 < 0.55 -> must be dropped).
			{OCRWord: gopdf.OCRWord{Text: "speck", X: 300, Y: 300, W: 30, H: 14, Confidence: 0.40}, Block: 3, Paragraph: 1, Line: 1, WordNum: 1},
			// Overlapping duplicate of "EUR" (must NOT be duplicated).
			{OCRWord: gopdf.OCRWord{Text: "EU", X: 192, Y: 101, W: 35, H: 18, Confidence: 0.85}, Block: 1, Paragraph: 1, Line: 1, WordNum: 3},
		},
	}

	merged := mergeConsensusLayouts(primary, secondary, Options{MinIoU: 0.30, PreferPrimaryOnTie: true})
	var gotTexts []string
	for _, w := range merged.Words {
		gotTexts = append(gotTexts, w.Text)
	}
	wantTexts := []string{"Total", "4500", "EUR", "APPROVED"}
	if strings.Join(gotTexts, " ") != strings.Join(wantTexts, " ") {
		t.Fatalf("got texts %v, want %v (full: %+v)", gotTexts, wantTexts, merged.Words)
	}

	// Verify "4500" joined line 1 in reading order with sequential WordNum 1,2,3.
	if merged.Words[0].Line != merged.Words[1].Line || merged.Words[1].Line != merged.Words[2].Line {
		t.Errorf("expected Total/4500/EUR on same line: %+v", merged.Words[:3])
	}
	if merged.Words[0].WordNum != 1 || merged.Words[1].WordNum != 2 || merged.Words[2].WordNum != 3 {
		t.Errorf("expected WordNum 1,2,3 on line 1, got %d,%d,%d",
			merged.Words[0].WordNum, merged.Words[1].WordNum, merged.Words[2].WordNum)
	}
	// Verify "APPROVED" is in a distinct block after line 1.
	if merged.Words[3].Block == merged.Words[0].Block {
		t.Errorf("expected APPROVED in separate block from line 1: %+v", merged.Words[3])
	}
}

func TestConsensusGracefulDegradation(t *testing.T) {
	goodLayout := gopdf.OCRPageLayout{
		Words: []gopdf.OCRLayoutWord{
			{OCRWord: gopdf.OCRWord{Text: "Survived", X: 10, Y: 10, W: 80, H: 18, Confidence: 0.91}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		},
	}
	boom := errors.New("engine crashed")

	// Secondary fails -> degrade cleanly to primary.
	e1, err := New(Options{
		Primary:   &mockLayoutEngine{layout: goodLayout},
		Secondary: &mockLayoutEngine{err: boom},
	})
	if err != nil {
		t.Fatal(err)
	}
	lay, err := e1.RecognizeLayout(sampleImg())
	if err != nil || len(lay.Words) != 1 || lay.Words[0].Text != "Survived" {
		t.Fatalf("secondary failure degradation = (%+v, %v)", lay, err)
	}

	// Primary fails -> degrade cleanly to secondary.
	e2, err := New(Options{
		Primary:   &mockLayoutEngine{err: boom},
		Secondary: &mockLayoutEngine{layout: goodLayout},
	})
	if err != nil {
		t.Fatal(err)
	}
	lay, err = e2.RecognizeLayout(sampleImg())
	if err != nil || len(lay.Words) != 1 || lay.Words[0].Text != "Survived" {
		t.Fatalf("primary failure degradation = (%+v, %v)", lay, err)
	}

	// Both fail -> returns error.
	e3, err := New(Options{
		Primary:   &mockLayoutEngine{err: errors.New("p err")},
		Secondary: &mockLayoutEngine{err: errors.New("s err")},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e3.RecognizeLayout(sampleImg()); err == nil {
		t.Fatal("expected error when both primary and secondary fail")
	}
}

func TestConsensusParallelExecutionAndRaceSafety(t *testing.T) {
	// Use a 2-party rendezvous channel so sequential execution would time out,
	// proving Parallel: true runs Primary and Secondary concurrently.
	started := make(chan struct{}, 2)
	release := make(chan struct{})

	makeMock := func(text string) *mockLayoutEngine {
		return &mockLayoutEngine{
			onCall: func(ctx context.Context) (gopdf.OCRPageLayout, error) {
				started <- struct{}{}
				select {
				case <-release:
				case <-ctx.Done():
					return gopdf.OCRPageLayout{}, ctx.Err()
				}
				return gopdf.OCRPageLayout{
					Words: []gopdf.OCRLayoutWord{
						{OCRWord: gopdf.OCRWord{Text: text, X: 20, Y: 20, W: 70, H: 18, Confidence: 0.90}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
					},
				}, nil
			},
		}
	}

	eng, err := New(DefaultOptions(makeMock("Parallel"), makeMock("Parallel")))
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		lay, err := eng.RecognizeLayoutContext(ctx, sampleImg())
		if err == nil && (len(lay.Words) != 1 || lay.Words[0].Text != "Parallel") {
			err = errors.New("unexpected consensus output")
		}
		done <- err
	}()

	for i := 0; i < 2; i++ {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("timed out waiting for both engines to start concurrently")
		}
	}
	close(release)

	if err := <-done; err != nil {
		t.Fatalf("parallel consensus failed: %v", err)
	}

	// Hammer the same Engine concurrently from many goroutines under -race.
	var calls atomic.Int64
	fastMock := func(text string, conf float64) *mockLayoutEngine {
		return &mockLayoutEngine{
			onCall: func(ctx context.Context) (gopdf.OCRPageLayout, error) {
				calls.Add(1)
				return gopdf.OCRPageLayout{
					Words: []gopdf.OCRLayoutWord{
						{OCRWord: gopdf.OCRWord{Text: text, X: 10, Y: 10, W: 50, H: 16, Confidence: conf}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
					},
				}, nil
			},
		}
	}
	raceEng, err := New(DefaultOptions(fastMock("Safe", 0.85), fastMock("Safe", 0.82)))
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	img := sampleImg()
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 10; k++ {
				words, err := raceEng.Recognize(img)
				if err != nil || len(words) != 1 || words[0].Text != "Safe" {
					t.Errorf("concurrent Recognize = (%+v, %v)", words, err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if calls.Load() != 320 {
		t.Errorf("expected 320 sub-engine calls, got %d", calls.Load())
	}
}

func TestConsensusContextCancellation(t *testing.T) {
	blocking := &mockLayoutEngine{
		onCall: func(ctx context.Context) (gopdf.OCRPageLayout, error) {
			<-ctx.Done()
			return gopdf.OCRPageLayout{}, ctx.Err()
		},
	}
	eng, err := New(DefaultOptions(blocking, blocking))
	if err != nil {
		t.Fatal(err)
	}

	// Pre-canceled context returns immediately.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	if _, err := eng.RecognizeLayoutContext(preCtx, sampleImg()); !errors.Is(err, context.Canceled) {
		t.Errorf("pre-canceled err = %v, want context.Canceled", err)
	}

	// Mid-flight cancellation unblocks both engines cleanly.
	midCtx, midCancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer midCancel()
	if _, err := eng.RecognizeLayoutContext(midCtx, sampleImg()); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("mid-flight timeout err = %v, want context.DeadlineExceeded", err)
	}

	// Context-aware orientation/script/language methods honor cancellation.
	if _, err := eng.DetectOrientationContext(preCtx, sampleImg()); !errors.Is(err, context.Canceled) {
		t.Errorf("DetectOrientationContext(canceled) = %v, want context.Canceled", err)
	}
	if _, err := eng.DetectScriptContext(preCtx, sampleImg()); !errors.Is(err, context.Canceled) {
		t.Errorf("DetectScriptContext(canceled) = %v, want context.Canceled", err)
	}
	if _, err := eng.RecognizeWithLanguagesContext(preCtx, sampleImg(), []string{"eng"}); !errors.Is(err, context.Canceled) {
		t.Errorf("RecognizeWithLanguagesContext(canceled) = %v, want context.Canceled", err)
	}
}

func TestConsensusCenterContainmentReplacement(t *testing.T) {
	// Primary clipped a word to a narrow garbage fragment whose center sits
	// squarely inside secondary's full-word box (IoU < 0.30, containment = 1.0).
	primary := gopdf.OCRPageLayout{
		Words: []gopdf.OCRLayoutWord{
			{OCRWord: gopdf.OCRWord{Text: "|l", X: 115, Y: 40, W: 14, H: 18, Confidence: 0.70}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		},
	}
	secondary := gopdf.OCRPageLayout{
		Words: []gopdf.OCRLayoutWord{
			{OCRWord: gopdf.OCRWord{Text: "Invoice", X: 100, Y: 40, W: 80, H: 18, Confidence: 0.91}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
		},
	}
	merged := mergeConsensusLayouts(primary, secondary, Options{MinIoU: 0.30, PreferPrimaryOnTie: true})
	if len(merged.Words) != 1 {
		t.Fatalf("got %d words, want 1: %+v", len(merged.Words), merged.Words)
	}
	if merged.Words[0].Text != "Invoice" || merged.Words[0].W != 80 {
		t.Errorf("expected full secondary word and box (Invoice, w=80), got %+v", merged.Words[0])
	}
}

func TestConsensusDelegationAndPlainEngineFallback(t *testing.T) {
	plainPrimary := &mockPlainEngine{
		words: []gopdf.OCRWord{
			{Text: "Hello", X: 10, Y: 20, W: 50, H: 18, Confidence: 0.85},
		},
	}
	richSecondary := &mockLayoutEngine{
		orientDeg: 90,
		script:    gopdf.OCRScriptInfo{RotationDeg: 90, Script: "Latin", ScriptConfidence: 12.5},
		layout: gopdf.OCRPageLayout{
			RotationDeg: 90,
			DPI:         300,
			Words: []gopdf.OCRLayoutWord{
				{OCRWord: gopdf.OCRWord{Text: "Hello", X: 10, Y: 20, W: 50, H: 18, Confidence: 0.88}, Block: 1, Paragraph: 1, Line: 1, WordNum: 1},
			},
		},
	}

	eng, err := New(DefaultOptions(plainPrimary, richSecondary))
	if err != nil {
		t.Fatal(err)
	}
	img := sampleImg()

	deg, err := eng.DetectOrientation(img)
	if err != nil || deg != 90 {
		t.Errorf("DetectOrientation = (%d, %v), want (90, nil)", deg, err)
	}
	info, err := eng.DetectScript(img)
	if err != nil || info.Script != "Latin" || info.RotationDeg != 90 {
		t.Errorf("DetectScript = (%+v, %v)", info, err)
	}
	lay, err := eng.RecognizeWithLanguages(img, []string{"deu", "eng"})
	if err != nil || len(lay.Words) != 1 || lay.Words[0].Text != "Hello" {
		t.Fatalf("RecognizeWithLanguages = (%+v, %v)", lay, err)
	}
	if lay.DPI != 300 || lay.RotationDeg != 90 {
		t.Errorf("expected secondary metadata inheritance, got DPI=%v rot=%d", lay.DPI, lay.RotationDeg)
	}
	if lay.Words[0].Block != 1 || lay.Words[0].Line != 1 {
		t.Errorf("expected layout hierarchy inherited from secondary, got %+v", lay.Words[0])
	}
	richSecondary.mu.Lock()
	langs := append([]string(nil), richSecondary.langsSeen...)
	richSecondary.mu.Unlock()
	if strings.Join(langs, ",") != "deu,eng" {
		t.Errorf("secondary langsSeen = %v, want [deu eng]", langs)
	}
}

func TestConsensusVisionPlusTesseractLiveEndToEnd(t *testing.T) {
	if !vision.Available() || !tesseract.Available() {
		t.Skip("requires both macOS Apple Vision and Tesseract installed locally")
	}

	visEng, err := vision.New(vision.Options{
		Languages: []string{"en-US"},
		Timeout:   30 * time.Second,
	})
	if err != nil {
		t.Fatalf("vision.New: %v", err)
	}
	tessEng, err := tesseract.New(tesseract.Options{
		Languages: []string{"eng"},
		DPI:       150,
		Timeout:   30 * time.Second,
	})
	if err != nil {
		t.Fatalf("tesseract.New: %v", err)
	}
	consEng, err := New(DefaultOptions(visEng, tessEng))
	if err != nil {
		t.Fatalf("consensus.New: %v", err)
	}

	// Render a crisp A4 document via gopdf.RenderPage + SystemFonts().
	doc := gopdf.New()
	p := doc.AddPageSize(gopdf.A4)
	p.SetFillColor(gopdf.Black)
	p.SetFont(gopdf.HelveticaBold, 20)
	p.Text(54, 72, "CONSENSUS OCR VERIFICATION")
	p.SetFont(gopdf.Helvetica, 12)
	p.Text(54, 140, "Combining Apple Vision and Tesseract locally improves accuracy.")
	p.Text(54, 162, "Account holder: Ada Lovelace, Reference INV-2026-9901.")

	var pdfBuf bytes.Buffer
	if _, err := doc.WriteTo(&pdfBuf); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	r, err := gopdf.NewReader(pdfBuf.Bytes())
	if err != nil {
		t.Fatalf("NewReader: %v", err)
	}
	pageImg, err := r.RenderPage(0, gopdf.RenderOpts{
		DPI:            150,
		IncludeText:    true,
		IncludeVector:  true,
		SubstituteFont: gopdf.SystemFonts(),
	})
	if err != nil {
		t.Fatalf("RenderPage: %v", err)
	}

	layout, err := consEng.RecognizeLayout(pageImg)
	if err != nil {
		t.Fatalf("consensus.RecognizeLayout: %v", err)
	}
	if len(layout.Words) < 12 {
		t.Fatalf("expected >= 12 words, got %d: %+v", len(layout.Words), layout.Words)
	}

	var all strings.Builder
	for _, w := range layout.Words {
		if all.Len() > 0 {
			all.WriteByte(' ')
		}
		all.WriteString(w.Text)
	}
	text := all.String()
	for _, want := range []string{"CONSENSUS", "VERIFICATION", "Apple", "Vision", "Tesseract", "Ada", "Lovelace", "INV-2026-9901"} {
		if !strings.Contains(strings.ToLower(text), strings.ToLower(want)) {
			t.Errorf("consensus output missing %q; got:\n%s", want, text)
		}
	}

	// Also confirm DetectOrientation delegates cleanly to Tesseract without error.
	if deg, err := consEng.DetectOrientation(pageImg); err != nil {
		t.Errorf("DetectOrientation: %v", err)
	} else if deg != 0 {
		t.Errorf("upright page DetectOrientation = %d, want 0", deg)
	}

	// End-to-end ConvertScannedBytes with consensus engine.
	scanDoc := gopdf.New()
	sp := scanDoc.AddPageSize(gopdf.A4)
	imObj, err := scanDoc.AddImage(pageImg)
	if err != nil {
		t.Fatalf("AddImage: %v", err)
	}
	sp.DrawImage(imObj, 0, 0, sp.Width(), sp.Height())
	var scanBuf bytes.Buffer
	if _, err := scanDoc.WriteTo(&scanBuf); err != nil {
		t.Fatalf("WriteTo scan: %v", err)
	}

	outBytes, report, err := gopdf.ConvertScannedBytes(scanBuf.Bytes(), gopdf.ScanConvertOptions{
		Mode: gopdf.ConvertEditable,
		OCR:  consEng,
		DPI:  150,
	})
	if err != nil {
		t.Fatalf("ConvertScannedBytes: %v", err)
	}
	if !report.Verified {
		t.Errorf("expected report.Verified == true, got %+v", report)
	}
	rOut, err := gopdf.NewReader(outBytes)
	if err != nil {
		t.Fatalf("NewReader(out): %v", err)
	}
	outText, err := rOut.PageText(0)
	if err != nil {
		t.Fatalf("PageText(out): %v", err)
	}
	for _, want := range []string{"CONSENSUS", "Ada", "Lovelace", "Tesseract"} {
		if !strings.Contains(strings.ToLower(outText), strings.ToLower(want)) {
			t.Errorf("converted PDF text missing %q; got:\n%s", want, outText)
		}
	}
}
