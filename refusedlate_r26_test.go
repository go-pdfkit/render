package render

import (
	"bytes"
	"compress/zlib"
	"errors"
	"testing"

	"github.com/go-pdfkit/reader"
)

// farObject puts o in an object stream of its own writer's making that nothing
// else a page needs is in, and that decodes to far more than farLimit: the
// writer packs two hundred objects to a stream, in the order they are put.
func farObject(w *reader.Writer, o reader.Object) reader.Ref {
	ref := w.Add(o)
	w.Add(reader.String(bytes.Repeat([]byte("x"), 1<<20)))
	for i := 2; i < 200; i++ {
		w.Add(reader.Integer(0))
	}
	return ref
}

// farLimit is a budget that everything but farObject's stream fits in.
const farLimit = 1 << 16

// outlinerOn opens the font F of a one-page document under a budget.
func outlinerOn(t *testing.T, d *reader.Document, limit int64) (*Outliner, reader.Object) {
	t.Helper()
	p, err := d.Page(1)
	if err != nil {
		t.Fatal(err)
	}
	res, _ := d.GetDict(p, "Resources")
	fonts, _ := d.GetDict(res, "Font")
	if _, ok := d.GetDict(fonts, "F"); !ok {
		t.Fatal("the font is not there")
	}
	d.SetDecodeBudget(reader.DecodeBudget{Limit: limit})
	return NewOutliner(d), fonts["F"]
}

// farLimits are the two budgets every case below is run under: the first is the
// control, which says the refusal comes from the budget and not from the file.
var farLimits = []struct {
	name  string
	limit int64
	over  bool
}{{"the stream fits", 64 << 20, false}, {"the stream is refused", farLimit, true}}

// A stand-in is chosen from the font's name and its stem width, which are read
// after the program was looked for. When the reader refuses either, the face
// picked without it is not a font the caller may draw with.
func TestAStandInChosenBlindIsNotAFont(t *testing.T) {
	for _, key := range []reader.Name{"BaseFont", "StemV"} {
		for _, c := range farLimits {
			t.Run(string(key)+"/"+c.name, func(t *testing.T) {
				d := pageWithFontDictOn(t, reader.NewPackedWriter("1.7"), "", func(w *reader.Writer) reader.Dict {
					desc := reader.Dict{"Type": reader.Name("FontDescriptor"), "Flags": reader.Integer(32)}
					font := reader.Dict{"Type": reader.Name("Font"), "Subtype": reader.Name("TrueType"),
						"BaseFont": reader.Name("Sans")}
					if key == "BaseFont" {
						font[key] = farObject(w, reader.Name("Sans"))
					} else {
						desc[key] = farObject(w, reader.Integer(80))
					}
					font["FontDescriptor"] = desc
					return font
				})
				o, entry := outlinerOn(t, d, c.limit)
				if _, ok := o.Font(entry); ok == c.over {
					t.Errorf("Font says %v, want refused %v", ok, c.over)
				}
				if err := o.Err(); errors.Is(err, ErrTooLarge) != c.over {
					t.Errorf("Err is %v, want refused %v", err, c.over)
				}
			})
		}
	}
}

// A font already handed out reads the document again for a Type 3 procedure. The
// answer is the one of a code that has none, so Err is what tells a refusal. A
// stream is never in an object stream, so it is a reference to it that is.
func TestARefusedType3ProcedureIsToldByErr(t *testing.T) {
	for _, c := range farLimits {
		t.Run(c.name, func(t *testing.T) {
			d := pageWithFontDictOn(t, reader.NewPackedWriter("1.7"), "", func(w *reader.Writer) reader.Dict {
				proc := w.Add(&reader.Stream{Dict: reader.Dict{}, Raw: []byte("0 0 1 1 re f")})
				return reader.Dict{"Type": reader.Name("Font"), "Subtype": reader.Name("Type3"),
					"FontMatrix": reader.Array{reader.Real(0.001), reader.Integer(0), reader.Integer(0),
						reader.Real(0.001), reader.Integer(0), reader.Integer(0)},
					"Encoding":  reader.Dict{"Differences": reader.Array{reader.Integer(97), reader.Name("a")}},
					"CharProcs": reader.Dict{"a": farObject(w, proc)}}
			})
			o, entry := outlinerOn(t, d, c.limit)
			gf, ok := o.Font(entry)
			if !ok || o.Err() != nil {
				t.Fatalf("the font was not read: ok %v, Err %v", ok, o.Err())
			}
			if _, ok := gf.Type3Proc('a'); ok == c.over {
				t.Errorf("Type3Proc says %v, want refused %v", ok, c.over)
			}
			if err := o.Err(); errors.Is(err, ErrTooLarge) != c.over {
				t.Errorf("Err is %v, want refused %v", err, c.over)
			}
		})
	}
}

// The same for the writing mode, which Vertical reads out of the encoding.
func TestARefusedWritingModeIsToldByErr(t *testing.T) {
	for _, c := range farLimits {
		t.Run(c.name, func(t *testing.T) {
			d := pageWithFontDictOn(t, reader.NewPackedWriter("1.7"), "", func(w *reader.Writer) reader.Dict {
				mode := farObject(w, reader.Integer(1))
				return reader.Dict{"Type": reader.Name("Font"), "Subtype": reader.Name("Type0"),
					"Encoding": w.Add(&reader.Stream{Dict: reader.Dict{"WMode": mode}, Raw: []byte("%")}),
					"DescendantFonts": reader.Array{reader.Dict{"Type": reader.Name("Font"),
						"Subtype": reader.Name("CIDFontType2")}}}
			})
			o, entry := outlinerOn(t, d, c.limit)
			gf, ok := o.Font(entry)
			if !ok || o.Err() != nil {
				t.Fatalf("the font was not read: ok %v, Err %v", ok, o.Err())
			}
			if gf.Vertical() == c.over {
				t.Errorf("Vertical says %v, want %v", !c.over, c.over)
			}
			if err := o.Err(); errors.Is(err, ErrTooLarge) != c.over {
				t.Errorf("Err is %v, want refused %v", err, c.over)
			}
		})
	}
}

// Page has an account hook, but a program larger than the whole limit is refused
// by the reader's own ceiling, which does not call it. The page must be refused
// all the same, and not be drawn with a stand-in.
func TestAPageWhoseFontProgramTheCeilingRefusesIsRefused(t *testing.T) {
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	if _, err := zw.Write(make([]byte, 8<<20)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	d := pageWithFontDict(t, "BT /F 12 Tf (a) Tj ET", func(w *reader.Writer) reader.Dict {
		return reader.Dict{"Type": reader.Name("Font"), "Subtype": reader.Name("TrueType"),
			"BaseFont": reader.Name("Sans"),
			"FontDescriptor": reader.Dict{"Type": reader.Name("FontDescriptor"), "Flags": reader.Integer(32),
				"FontFile2": w.Add(&reader.Stream{
					Dict: reader.Dict{"Filter": reader.Name("FlateDecode")}, Raw: z.Bytes()})}}
	})
	if _, err := Page(d, 1, Options{}); err != nil {
		t.Fatalf("the page is refused without a limit: %v", err)
	}
	if _, err := Page(d, 1, Options{MaxBytes: 4 << 20}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("the page ends with %v, want ErrTooLarge", err)
	}
}
