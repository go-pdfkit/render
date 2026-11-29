package render

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-pdfkit/reader"
)

// TestTheClockIsReadByCostNotByOperationCount is the regression for a page of
// few operations that are each expensive: 400 full-page fills are 400
// operations, under the 256-operation cadence of the old check, and ran for
// seconds past a 100 ms budget. The clock here is a fake that advances one
// millisecond per reading, so the test counts readings and not seconds and is
// the same on a loaded machine: the page must have looked at the clock once
// per full-page fill, hence given up after about as many fills as the budget
// has milliseconds.
func TestTheClockIsReadByCostNotByOperationCount(t *testing.T) {
	var content strings.Builder
	for i := 0; i < 400; i++ {
		content.WriteString("0 0 100000 100000 re f\n")
	}
	d := shadedPage(t, content.String(), func(w *reader.Writer) reader.Dict { return reader.Dict{} })

	defer func(f func() time.Time) { clock = f }(clock)
	at := time.Unix(1000, 0)
	reads := 0
	clock = func() time.Time { reads++; at = at.Add(time.Millisecond); return at }

	const budget = 5
	img, err := Page(d, 1, Options{Scale: 1, MaxDuration: budget * time.Millisecond})
	if !errors.Is(err, ErrTimedOut) {
		t.Fatalf("400 full-page fills against a %d ms budget came back with %v after %d clock readings", budget, err, reads)
	}
	if img == nil {
		t.Fatal("nothing came back; half a page is worth more than none")
	}
	// One reading to set the deadline, then about one per fill until the
	// budget is gone, plus the closing look. The page stops reading the clock
	// the moment it has run out, so this cannot grow with the 400 fills.
	if reads > budget+4 {
		t.Errorf("%d clock readings for a %d ms budget: the page kept drawing after it ran out", reads, budget)
	}
}

func TestChargeIgnoresNegativeAndHugeCosts(t *testing.T) {
	r := &renderer{deadline: time.Unix(5, 0)}
	defer func(f func() time.Time) { clock = f }(clock)
	clock = func() time.Time { return time.Unix(1, 0) }
	if r.charge(-1 << 40) {
		t.Fatal("a negative cost ran the page out")
	}
	for i := 0; i < 8; i++ {
		r.charge(1 << 62)
	}
	if r.work < 0 {
		t.Fatalf("the work counter overflowed to %d", r.work)
	}
	clock = func() time.Time { return time.Unix(9, 0) }
	if !r.charge(costCheckEvery) {
		t.Fatal("a page past its deadline was not stopped by a full charge")
	}
	if !r.charge(0) {
		t.Fatal("once run out the page must stay run out")
	}
}
