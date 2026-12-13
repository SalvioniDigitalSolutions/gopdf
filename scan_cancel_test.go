package gopdf

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
)

// countdownCtx reports itself cancelled once Err has been asked n times:
// a cancellation that arrives partway through a pass, without timing.
type countdownCtx struct {
	context.Context
	left atomic.Int64
}

func newCountdownCtx(n int64) *countdownCtx {
	c := &countdownCtx{Context: context.Background()}
	c.left.Store(n)
	return c
}

func (c *countdownCtx) Err() error {
	if c.left.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

func manyPageDoc(t *testing.T, pages int) []byte {
	t.Helper()
	d := New()
	for i := 0; i < pages; i++ {
		p := d.AddPage()
		p.SetFont(Helvetica, 11)
		p.Text(60, 80, "Call 555-321-7788 or write to alice@corp.example about the invoice.")
	}
	return docBytes(t, d)
}

// The passes that run after the last page of a conversion (writing,
// redaction, pseudonymization, linearization, verification) did not look
// at the context: a cancelled 120-page conversion with PII redaction
// returned only after up to 78 s.
func TestFinalizePassesStopWhenCancelled(t *testing.T) {
	src := manyPageDoc(t, 40)
	for _, tc := range []struct {
		name string
		run  func(ctx context.Context) error
	}{
		{"write", func(ctx context.Context) error {
			d := New()
			for i := 0; i < 40; i++ {
				d.AddPage()
			}
			_, err := d.WriteToContext(ctx, &bytes.Buffer{})
			return err
		}},
		{"redact", func(ctx context.Context) error {
			_, _, err := applyPIIRedactionToPDFBytesContext(ctx, src, PIIRedactOptions{BuiltinTypes: []string{"all"}}, nil)
			return err
		}},
		{"pseudonymize", func(ctx context.Context) error {
			_, _, _, err := applyPIIPseudonymizationToPDFBytesContext(ctx, src, PIIPseudonymizeOptions{BuiltinTypes: []string{"phone"}})
			return err
		}},
		{"linearize", func(ctx context.Context) error {
			_, err := linearizePDFContext(ctx, src)
			return err
		}},
		{"report scrub", func(ctx context.Context) error {
			rep := &ScanConvertReport{}
			for i := 0; i < 40; i++ {
				rep.Pages = append(rep.Pages, PageConvertReport{Words: []ConvertedWord{{Text: "555-321-7788", W: 50, H: 9}}})
			}
			_, _, err := scrubScanConvertReportPIIContext(ctx, rep, PIIRedactOptions{BuiltinTypes: []string{"all"}})
			return err
		}},
		{"verify", func(ctx context.Context) error {
			return verifyConvertedPDF(ctx, src, &ScanConvertReport{TotalPages: 40, Pages: make([]PageConvertReport, 40)}, "", false, false)
		}},
	} {
		if err := tc.run(context.Background()); err != nil {
			t.Fatalf("%s without cancel: %v", tc.name, err)
		}
		if err := tc.run(newCountdownCtx(10)); !errors.Is(err, context.Canceled) {
			t.Errorf("%s cancelled partway: err = %v, want context.Canceled", tc.name, err)
		}
	}
}
