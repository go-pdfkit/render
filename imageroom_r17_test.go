package render

import (
	"errors"
	"testing"

	"github.com/go-pdfkit/reader"
)

// A picture whose dictionary asks for more than the account has left is refused
// BEFORE any codec runs, whatever the filter: the check is on the dictionary's
// size, and nothing the codec would have allocated is allocated.
func TestR17ImageOverTheAccountIsRefusedBeforeItIsDecoded(t *testing.T) {
	const side = 3000 // 9 MB at one byte a pixel, against a 1 MiB account
	raw := make([]byte, 64)
	d := imagePage(t, func(w *reader.Writer) reader.Object {
		return w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("XObject"), "Subtype": reader.Name("Image"),
			"Width": reader.Integer(side), "Height": reader.Integer(side),
			"BitsPerComponent": reader.Integer(8), "ColorSpace": reader.Name("DeviceGray"),
		}, Raw: raw})
	})
	_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: 1 << 20})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v, want ErrTooLarge", err)
	}
	if r.mem.calls != 0 {
		t.Errorf("%d reservations were asked for: the picture was read before it was refused", r.mem.calls)
	}
}
