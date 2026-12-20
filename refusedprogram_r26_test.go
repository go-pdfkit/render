package render

import (
	"bytes"
	"compress/zlib"
	"errors"
	"testing"

	"github.com/go-pdfkit/pdffont"
	"github.com/go-pdfkit/reader"
)

// programCase is a font whose embedded program is asked for under a budget.
type programCase struct {
	name string
	// second puts a program that reads under FontFile3, which Program falls
	// back to: the refusal of the first is a refusal all the same.
	second bool
	limit  int64
	over   bool
}

// programCases starts with the control, which says the refusals come from the
// budget and not from the file.
func programCases() []programCase {
	return []programCase{
		{"the program fits", false, 2 * int64(len(sansStandIn.regular.ttf)), false},
		{"the program is refused", false, 4096, true},
		{"another program follows the refused one", true, 4096, true},
	}
}

// open makes the document of a case, under its budget, and gives its font entry.
func (c programCase) open(t *testing.T) (*reader.Document, reader.Object) {
	t.Helper()
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	if _, err := zw.Write(sansStandIn.regular.ttf); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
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
	return d, fonts["F"]
}

// An embedded font program is decoded by Program, after the font dictionary has
// been read, so a refusal of it appears on the font only then. An Outliner has
// no account hook to see it any other way: the font used to come back with a
// stand-in's outlines and Err used to say nothing had been refused.
func TestAnOutlinerSaysAFontProgramWasRefused(t *testing.T) {
	for _, c := range programCases() {
		t.Run(c.name, func(t *testing.T) {
			d, entry := c.open(t)
			o := NewOutliner(d)
			for _, ask := range []string{"first", "second"} {
				gf, ok := o.Font(entry)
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

// attachProgram says a refusal itself. loadFont looks at the account again once
// it has chosen a stand-in, so its answer alone does not tell whether
// attachProgram stopped at the refusal or went on to the next program.
func TestAttachProgramSaysTheProgramWasRefused(t *testing.T) {
	for _, c := range programCases() {
		t.Run(c.name, func(t *testing.T) {
			d, entry := c.open(t)
			r := NewOutliner(d).r
			dict, ok := reader.ToDict(r.resolve(entry))
			if !ok {
				t.Fatal("the font is not there")
			}
			f := &pdfFont{Font: pdffont.Read(d, dict)}
			if r.latch(f.Font.Err()); r.mem.over {
				t.Fatal("the dictionary was refused, and not the program")
			}
			if got := r.attachProgram(f); got == c.over {
				t.Errorf("attachProgram says %v, want refused %v", got, c.over)
			}
			if (f.program == nil) != c.over {
				t.Errorf("program read: %v, want refused %v", f.program != nil, c.over)
			}
		})
	}
}
