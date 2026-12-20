package render

import (
	"testing"

	"github.com/go-pdfkit/reader"
)

// A picture is packed to one byte a pixel only when nothing is applied to its
// pixels afterwards: no mask of its own, no mask by another, not wider than a byte.
func TestAPictureThatIsMaskedOrIsAMaskIsNotPacked(t *testing.T) {
	d, _ := ocDoc(t, func(g []reader.Object) reader.Object {
		return reader.Dict{"OCGs": reader.Array{g[0]}}
	}, 1)
	r := &renderer{doc: d}
	stream := &reader.Stream{Dict: reader.Dict{}}
	for _, tc := range []struct {
		name string
		dict reader.Dict
		want bool
	}{
		{"plain", reader.Dict{"BitsPerComponent": reader.Integer(8)}, true},
		{"sixteen bits", reader.Dict{"BitsPerComponent": reader.Integer(16)}, false},
		{"an image mask", reader.Dict{"ImageMask": reader.Bool(true)}, false},
		{"not an image mask", reader.Dict{"ImageMask": reader.Bool(false)}, true},
		{"a soft mask", reader.Dict{"SMask": stream}, false},
		{"a stencil mask", reader.Dict{"Mask": stream}, false},
		{"a colour-key mask", reader.Dict{"Mask": reader.Array{reader.Integer(0), reader.Integer(1)}}, true},
	} {
		if got := r.mayPackOneByte(tc.dict); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
}
