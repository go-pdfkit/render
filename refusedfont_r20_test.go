package render

import (
	"bytes"
	"compress/zlib"
	"testing"

	"github.com/go-pdfkit/reader"
)

// A ToUnicode map that inflates past the reader's own ceiling is refused while
// pdffont reads the font. That is a page over its account, and the font is not
// drawn with whatever survived: loadFont answers nil and latches.
func TestAFontMapTheReaderRefusesLatchesThePage(t *testing.T) {
	var b bytes.Buffer
	zw := zlib.NewWriter(&b)
	if _, err := zw.Write(make([]byte, 8<<20)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	d := pageWithFontDict(t, "BT /F 12 Tf (a) Tj ET", func(w *reader.Writer) reader.Dict {
		cmap := w.Add(&reader.Stream{Dict: reader.Dict{"Filter": reader.Name("FlateDecode")}, Raw: b.Bytes()})
		return reader.Dict{"Type": reader.Name("Font"), "Subtype": reader.Name("TrueType"),
			"BaseFont": reader.Name("Bomb"), "ToUnicode": cmap}
	})
	p, err := d.Page(1)
	if err != nil {
		t.Fatal(err)
	}
	res, _ := d.GetDict(p, "Resources")
	fonts, _ := d.GetDict(res, "Font")
	r := &renderer{doc: d, fonts: map[int]*pdfFont{}}
	dict, ok := reader.ToDict(r.resolve(fonts["F"]))
	if !ok {
		t.Fatal("the font is not there")
	}
	// The reader's own ceiling, with no account hook: this is what an Outliner
	// runs under, and what only loadFont can see.
	d.SetDecodeBudget(reader.DecodeBudget{Limit: 1 << 20})
	if f := r.loadFont(dict); f != nil {
		t.Fatal("a font whose ToUnicode map the reader refused was drawn with")
	}
	if !r.mem.over {
		t.Fatal("the page is not over after the reader refused a font's ToUnicode map")
	}
}
