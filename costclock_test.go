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

// clockReads counts how often drawing the page reads the clock, under a budget
// an hour long so that nothing ever runs out and only the cadence is measured.
func clockReads(t *testing.T, d *reader.Document, scale float64) int {
	t.Helper()
	defer func(f func() time.Time) { clock = f }(clock)
	at := time.Unix(1000, 0)
	reads := 0
	clock = func() time.Time { reads++; at = at.Add(time.Nanosecond); return at }
	if _, err := Page(d, 1, Options{Scale: scale, MaxDuration: time.Hour}); err != nil {
		t.Fatal(err)
	}
	return reads
}

// An image and a gradient are drawn pixel by pixel outside paint, so each has
// to charge for what it draws or a page of them is read by operation count
// alone again.
func TestImagesAndShadingsChargeTheClockToo(t *testing.T) {
	img := pageWithImage(t, reader.Dict{
		"Width": reader.Integer(1), "Height": reader.Integer(1),
		"BitsPerComponent": reader.Integer(8), "ColorSpace": reader.Name("DeviceRGB"),
	}, []byte{255, 0, 0}, "")
	// The first draw of a document also reads the clock for the objects the
	// reader scans (its account is the hook's); measure the cadence on a warm one.
	clockReads(t, img, 1)
	if small, big := clockReads(t, img, 1), clockReads(t, img, 20); big-small < 2 {
		t.Errorf("a 400x400 image read the clock %d times against %d for a 20x20 one", big, small)
	}
	sh := shadedPage(t, "/S1 sh", func(w *reader.Writer) reader.Dict {
		return reader.Dict{"Shading": reader.Dict{"S1": w.Add(reader.Dict{
			"ShadingType": reader.Integer(2), "ColorSpace": reader.Name("DeviceRGB"),
			"Coords":   nums(0, 0, 100, 0),
			"Function": rampFunction(w),
			"Extend":   reader.Array{reader.Bool(true), reader.Bool(true)},
		})}}
	})
	clockReads(t, sh, 1)
	if small, big := clockReads(t, sh, 1), clockReads(t, sh, 10); big-small < 8 {
		t.Errorf("a 1000x1000 shading read the clock %d times against %d for a 100x100 one", big, small)
	}
	// And when the budget does run out in the middle of one, the rest of the
	// picture is not drawn: the clock here jumps an hour per reading.
	for name, doc := range map[string]*reader.Document{"image": img, "shading": sh} {
		scale := 20.0
		if name == "shading" {
			scale = 10
		}
		func() {
			defer func(f func() time.Time) { clock = f }(clock)
			at := time.Unix(1000, 0)
			reads := 0
			clock = func() time.Time { reads++; at = at.Add(time.Hour); return at }
			if _, err := Page(doc, 1, Options{Scale: scale, MaxDuration: time.Minute}); !errors.Is(err, ErrTimedOut) {
				t.Errorf("a large %s past its budget came back with %v", name, err)
			}
			if reads > 4 {
				t.Errorf("a large %s kept reading the clock %d times after the budget was gone", name, reads)
			}
		}()
	}
}

func TestChargeReadsTheClockOnlyOncePerBatchOfPixels(t *testing.T) {
	defer func(f func() time.Time) { clock = f }(clock)
	reads := 0
	clock = func() time.Time { reads++; return time.Unix(1, 0) }

	// No deadline: the pixels are not even counted.
	free := &renderer{}
	free.charge(costCheckEvery - 1)
	if free.work != 0 || reads != 0 {
		t.Fatalf("with no deadline work=%d reads=%d", free.work, reads)
	}

	r := &renderer{deadline: time.Unix(5, 0)}
	for i := 0; i < costCheckEvery-1; i++ {
		r.charge(1)
	}
	if reads != 0 {
		t.Fatalf("the clock was read %d times before %d pixels had been drawn", reads, costCheckEvery)
	}
	r.charge(1)
	if reads != 1 || r.work != 0 {
		t.Fatalf("after %d pixels: reads=%d work=%d, want 1 and 0", costCheckEvery, reads, r.work)
	}
}

func TestChargeIgnoresNegativeAndHugeCosts(t *testing.T) {
	r := &renderer{deadline: time.Unix(5, 0)}
	defer func(f func() time.Time) { clock = f }(clock)
	clock = func() time.Time { return time.Unix(1, 0) }
	// Largest int of the platform, so that this compiles on 32-bit as well.
	huge := int(^uint(0) >> 1)
	if r.charge(-huge) {
		t.Fatal("a negative cost ran the page out")
	}
	for i := 0; i < 8; i++ {
		r.charge(huge)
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
