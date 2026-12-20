package render

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

// FuzzPageBounded draws any content stream on a small page under a time budget
// and a memory budget, and holds the two to what they promise: nothing panics
// out of Page (a panic caught and turned into ErrInternal is the bug, not the
// answer), the page returns inside the budget, the account never held more than
// MaxBytes, and what the process really allocated is a bounded multiple of it.
//
// The corpus in testdata/fuzz/FuzzPageBounded holds every stream a review
// found to size an allocation, and the seeds below add the ones too long to
// write out by hand.
func FuzzPageBounded(f *testing.F) {
	big := "1" + strings.Repeat("0", 150)
	huge := "1" + strings.Repeat("0", 400)
	for _, s := range []string{
		"1 0 0 rg 10 10 40 40 re f",
		"q 0 0 m 100 0 l 50 100 l h W n 0 0 100 100 re f Q",
		strings.Repeat("q 0 0 m 100 0 l 50 100 l h W n\n", 120),
		strings.Repeat("0 0 m 100 0 l 50 100 l h W n\n", 120),
		strings.Repeat("q ", 1500),
		big + " 0 0 1 0 0 cm " + big + " 0 0 1 0 0 cm 0 0 m 0 100 l 10000000000 50 l h f",
		big + " 0 0 1 0 0 cm " + big + " 0 0 1 0 0 cm 0 0 m 0 100 l 10000000000 50 l h S",
		big + " 0 0 1 0 0 cm " + big + " 0 0 1 0 0 cm 0 0 m 0 100 l 10000000000 50 l h W n 0 0 100 100 re f",
		"0 0 m 10 100 l " + huge + " 50 l h f",
		"0 0 m 10 100 l " + huge + " 50 l h W n 0 0 100 100 re f",
		"1 J [0.05] 0 d 200 w 0 50 m 100 50 l S",
		"1 J [0 0.05] 0 d 200 w 0 50 m 100 50 l S",
		"1 j 2000 w 0 50 m " + strings.Repeat("100 50 l 0 50.001 l ", 100) + "S",
		"q 100 0 0 100 0 0 cm BI /W 100000 /H 100000 /BPC 8 /CS /RGB ID abc EI Q",
		"nan inf 0 0 re f 0 0 m 1e400 1e400 l S",
	} {
		f.Add([]byte(s))
	}
	const limit = 4 << 20
	f.Fuzz(func(t *testing.T, content []byte) {
		if len(content) > 1<<12 {
			return
		}
		// On a CI runner the corpus file the fuzzer writes is lost with the
		// machine, and the log is all that is left of the input.
		defer func() {
			if t.Failed() {
				t.Logf("content %q", content)
			}
		}()
		d := shadedPage(t, string(content), emptyResources)
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: limit, MaxDuration: time.Second})
		took := time.Since(start)
		runtime.ReadMemStats(&after)
		if errors.Is(err, ErrInternal) {
			t.Fatalf("a panic was caught: %v", err)
		}
		if err != nil && !errors.Is(err, ErrTooLarge) && !errors.Is(err, ErrTimedOut) {
			return // the file could not be read at all, which is not what is judged here
		}
		if r == nil {
			return
		}
		if r.mem.peak > limit {
			t.Fatalf("the account peaked at %d, past MaxBytes %d", r.mem.peak, limit)
		}
		if took > 30*time.Second {
			t.Fatalf("a one-second page took %v", took)
		}
		// The account does not count what a decoder or the rasteriser allocates
		// for itself, so what is asserted is a stated multiple, not equality.
		if got := after.TotalAlloc - before.TotalAlloc; got > 64*limit {
			t.Fatalf("%d bytes allocated for a %d byte limit", got, int64(limit))
		}
	})
}
