package render

// Security round 2, the rasteriser: one operator whose cost is chosen by the
// file (a dash count, a curve's flattening, many crossing edges) ends on the
// budget, through the per-row stop the rasteriser polls. The assertions count
// clock reads and outcomes, never wall time.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-pdfkit/reader"
)

func TestOneOperatorChosenByTheFileEndsOnTheBudget(t *testing.T) {
	var edges strings.Builder
	edges.WriteString("100 0 m\n")
	const n = 4000
	for i := 0; i < n; i++ {
		fmt.Fprintf(&edges, "%.4f %d l\n", 100-100*float64(i+1)/n, 100*((i+1)%2))
	}
	edges.WriteString("f*\n")
	cases := map[string]string{
		"dashes": "[0.01] 0 d 0 50 m 1000000 50 l S",
		"curve":  "0 0 m 220000000000 220000000000 -220000000000 220000000000 100 0 c f",
		"edges":  edges.String(),
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			reads := expiredClock(t)
			d := shadedPage(t, content, func(w *reader.Writer) reader.Dict { return reader.Dict{} })
			_, err := Page(d, 1, Options{Scale: 1, MaxDuration: time.Minute})
			if err != ErrTimedOut {
				t.Errorf("err = %v, want ErrTimedOut", err)
			}
			// One reading sets the deadline, one finds it passed; the rest is slack
			// for the operators that look again.
			if *reads > 16 {
				t.Errorf("the clock was read %d times for one operator", *reads)
			}
		})
	}
}

// The rasteriser's own stop is the budget: a fill on a page that is already
// out of time is cut before its rows are walked.
func TestFillStopsMidRaster(t *testing.T) {
	d := shadedPage(t, "0 0 100 100 re f", func(w *reader.Writer) reader.Dict { return reader.Dict{} })
	reads := expiredClock(t)
	// Enlarged so the fill has more rows than the clock is looked at.
	_, r, err := renderPage(d, 1, Options{Scale: 20, MaxDuration: time.Minute})
	if err != ErrTimedOut || !r.ranOut {
		t.Fatalf("err = %v, ranOut = %v", err, r != nil && r.ranOut)
	}
	if !r.rz.Stopped() {
		t.Error("the rasteriser was not stopped by the budget")
	}
	if *reads > 16 {
		t.Errorf("the clock was read %d times", *reads)
	}
}
