package render

import (
	"bytes"
	"errors"
	"testing"

	"github.com/go-pdfkit/reader"
)

// A page whose content the reader REFUSED (here: its per-operation delivery
// ceiling, 32 times the file plus 8 MiB) is an error from Page and from Images.
// It was a white page with no error: the refusal was dropped and the empty
// content drawn, so a caller could not tell a refused page from a blank one.
func TestR17RefusedPageContentIsAnErrorNotAWhitePage(t *testing.T) {
	d := flatePage(t, bytes.Repeat([]byte(" "), 12<<20), nil)
	if _, err := Page(d, 1, Options{Scale: 1, MaxBytes: 256 << 20}); !errors.Is(err, reader.ErrOverBudget) {
		t.Errorf("Page of a refused content: err = %v, want the reader's refusal", err)
	}
	if _, err := Images(d, 1); !errors.Is(err, reader.ErrOverBudget) {
		t.Errorf("Images of a refused content: err = %v, want the reader's refusal", err)
	}
}
