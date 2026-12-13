package render

import (
	"errors"
	"testing"
)

// The decoder's page is reserved before it runs, and a refusal of THAT
// reservation (the account having moved since the walk priced it) leaves the
// picture undrawn and the page refused; every reservation is refused in turn.
func TestR17JBIG2PageReservationRefused(t *testing.T) {
	d := jbig2Page(t, jbig2Ink, 16, 8, nil)
	refused := 0
	for n := 1; n <= 12; n++ {
		func() {
			defer func(f func(*renderer)) { drawHook = f }(drawHook)
			drawHook = func(r *renderer) { r.mem.failAt = n }
			_, _, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: 1 << 20})
			if errors.Is(err, ErrTooLarge) {
				refused++
			}
		}()
	}
	if refused == 0 {
		t.Error("no reservation of a JBIG2 page was refused")
	}
}
