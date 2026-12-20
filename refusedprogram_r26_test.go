package render

import (
	"bytes"
	"compress/zlib"
	"errors"
	"testing"

	"github.com/go-pdfkit/reader"
)

// An embedded font program is decoded by Program, after the font dictionary has
// been read, so a refusal of it appears on the font only then. An Outliner has
// no account hook to see it any other way: the font used to come back with a
// stand-in's outlines and Err used to say nothing had been refused.
func TestAnOutlinerSaysAFontProgramWasRefused(t *testing.T) {
	ttf := sansStandIn.regular.ttf
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	if _, err := zw.Write(ttf); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		// second puts a program that reads under FontFile3, which Program falls
		// back to: the refusal of the first is a refusal all the same.
		second bool
		limit  int64
		over   bool
	}{
		{"the program fits", false, 2 * int64(len(ttf)), false},
		{"the program is refused", false, 4096, true},
		{"another program follows the refused one", true, 4096, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := pageWithFontDict(t, "BT /F 12 Tf (a) Tj ET", func(w *reader.Writer) reader.Dict {
				desc := reader.Dict{"Type": reader.Name("FontDescriptor"),
					"FontName": reader.Name("Sans"), "Flags": reader.Integer(32),
					"FontFile2": w.Add(&reader.Stream{
						Dict: reader.Dict{"Filter": reader.Name("FlateDecode")}, Raw: z.Bytes()})}
				if c.second {
					desc["FontFile3"] = w.Add(&reader.Stream{Dict: reader.Dict{}, Raw: []byte("small")})
				}
				return reader.Dict{"Type": reader.Name("Font"), "Subtype": reader.Name("TrueType"),
					"BaseFont": reader.Name("Sans"), "FontDescriptor": w.Add(desc)}
			})
			p, err := d.Page(1)
			if err != nil {
				t.Fatal(err)
			}
			res, _ := d.GetDict(p, "Resources")
			fonts, _ := d.GetDict(res, "Font")
			d.SetDecodeBudget(reader.DecodeBudget{Limit: c.limit})
			o := NewOutliner(d)
			for _, ask := range []string{"first", "second"} {
				gf, ok := o.Font(fonts["F"])
				if ok == c.over || (gf == nil) != c.over {
					t.Fatalf("%s ask: font %v, ok %v, want refused %v", ask, gf, ok, c.over)
				}
				if err := o.Err(); errors.Is(err, ErrTooLarge) != c.over {
					t.Fatalf("%s ask: Err is %v, want refused %v", ask, err, c.over)
				}
			}
		})
	}
}
