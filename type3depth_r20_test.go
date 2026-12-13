package render

import (
	"fmt"
	"testing"

	"github.com/go-pdfkit/reader"
)

// pageWithType3Chain builds a page whose first Type 3 glyph shows a glyph of a
// second Type 3 font, which shows one of a third, and so on for n fonts: the
// last one fills the page. Every glyph procedure is a distinct stream, so the
// cycle check (which only knows a procedure it is already inside) never fires:
// what stops a long chain is the depth bound.
func pageWithType3Chain(t *testing.T, n int) *reader.Document {
	t.Helper()
	w := reader.NewWriter("1.7")
	pagesRef := w.Reserve()
	fonts := reader.Dict{}
	for i := 0; i < n; i++ {
		glyph := "1000 0 d0 0 0 1000 1000 re f"
		if i+1 < n {
			glyph = fmt.Sprintf("1000 0 d0 BT /F%d 1000 Tf (A) Tj ET", i+1)
		}
		proc := w.Add(&reader.Stream{Dict: reader.Dict{}, Raw: []byte(glyph)})
		fonts[reader.Name(fmt.Sprintf("F%d", i))] = w.Add(reader.Dict{
			"Type": reader.Name("Font"), "Subtype": reader.Name("Type3"),
			"FontBBox":   reader.Array{reader.Integer(0), reader.Integer(0), reader.Integer(1000), reader.Integer(1000)},
			"FontMatrix": reader.Array{reader.Real(0.001), reader.Integer(0), reader.Integer(0), reader.Real(0.001), reader.Integer(0), reader.Integer(0)},
			"CharProcs":  reader.Dict{"square": proc},
			"Encoding": reader.Dict{"Type": reader.Name("Encoding"),
				"Differences": reader.Array{reader.Integer(65), reader.Name("square")}},
			"FirstChar": reader.Integer(65), "LastChar": reader.Integer(65),
			"Widths": reader.Array{reader.Integer(1000)},
		})
	}
	page := w.Add(reader.Dict{
		"Type": reader.Name("Page"), "Parent": pagesRef,
		"MediaBox": reader.Array{reader.Integer(0), reader.Integer(0), reader.Integer(100), reader.Integer(100)},
		"Contents": w.Add(&reader.Stream{Dict: reader.Dict{},
			Raw: []byte("BT /F0 100 Tf 0 0 Td (A) Tj ET")}),
		"Resources": reader.Dict{"Font": fonts},
	})
	w.Put(pagesRef, reader.Dict{"Type": reader.Name("Pages"),
		"Kids": reader.Array{page}, "Count": reader.Integer(1)})
	out, err := w.Finish(reader.Dict{"Root": w.Add(reader.Dict{
		"Type": reader.Name("Catalog"), "Pages": pagesRef})})
	if err != nil {
		t.Fatal(err)
	}
	d, err := reader.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// A chain of Type 3 fonts is followed as far as the depth bound allows and no
// further: a short one reaches the square at its end, a chain past
// maxFormDepth does not.
func TestAType3ChainStopsAtTheDepthBound(t *testing.T) {
	short := draw(t, pageWithType3Chain(t, 4), Options{})
	wantBlack(t, short, 50, 50)
	long := draw(t, pageWithType3Chain(t, maxFormDepth+3), Options{})
	wantWhite(t, long, 50, 50)
}
