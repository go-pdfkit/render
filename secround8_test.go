package render

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/go-pdfkit/reader"
)

// A page with a font whose program is a real TrueType file, carried as the
// stand-in's own bytes, so the program reads and what it keeps can be counted.
func pageWithProgram(t *testing.T) (*reader.Document, reader.Dict, int) {
	t.Helper()
	ttf := sansStandIn.regular.ttf
	d := pageWithFontDict(t, "BT /F 12 Tf (a) Tj ET", func(w *reader.Writer) reader.Dict {
		file := w.Add(&reader.Stream{Dict: reader.Dict{}, Raw: ttf})
		return reader.Dict{"Type": reader.Name("Font"), "Subtype": reader.Name("TrueType"),
			"BaseFont": reader.Name("Sans"),
			"FontDescriptor": w.Add(reader.Dict{"Type": reader.Name("FontDescriptor"),
				"FontName": reader.Name("Sans"), "Flags": reader.Integer(32), "FontFile2": file})}
	})
	p, err := d.Page(1)
	if err != nil {
		t.Fatal(err)
	}
	res, _ := d.GetDict(p, "Resources")
	fonts, _ := d.GetDict(res, "Font")
	entry := fonts["F"]
	dict, ok := reader.ToDict((&renderer{doc: d}).resolve(entry))
	if !ok {
		t.Fatal("the font is not there")
	}
	return d, dict, len(ttf)
}

func TestAFontProgramTheAccountCannotHoldRefusesTheFont(t *testing.T) {
	d, dict, size := pageWithProgram(t)
	r := &renderer{doc: d, fonts: map[int]*pdfFont{}}
	if f := r.loadFont(dict); f == nil || f.program == nil {
		t.Fatalf("with no limit the font must read, got %v", f)
	}
	r = &renderer{doc: d, fonts: map[int]*pdfFont{}}
	r.mem.limit = int64(size) / 2
	if f := r.loadFont(dict); f != nil {
		t.Fatal("a program larger than the account was granted")
	}
	if !r.mem.over {
		t.Fatal("the page is not over after a refused program")
	}
}

func TestAFontTheAccountHoldsIsGivenBackAtPageEnd(t *testing.T) {
	d, dict, size := pageWithProgram(t)
	r := &renderer{doc: d, fonts: map[int]*pdfFont{}}
	r.mem.limit = 4 * int64(size)
	if r.loadFont(dict) == nil {
		t.Fatal("the font was refused")
	}
	if r.fontHeld < int64(size) || r.mem.used < r.fontHeld {
		t.Fatalf("held %d, used %d: the program is not on the account", r.fontHeld, r.mem.used)
	}
	r.dropDecoded()
	if r.fontHeld != 0 || r.mem.used != 0 || r.mem.under {
		t.Fatalf("after the drop: held %d, used %d, under %v", r.fontHeld, r.mem.used, r.mem.under)
	}
}

func TestAnOutlinerAnswersNotAFontWhenTheAccountRefusesIt(t *testing.T) {
	d, _, size := pageWithProgram(t)
	p, _ := d.Page(1)
	res, _ := d.GetDict(p, "Resources")
	fonts, _ := d.GetDict(res, "Font")
	o := NewOutliner(d)
	if err := o.Err(); err != nil {
		t.Fatalf("an outliner that has refused nothing says %v", err)
	}
	o.r.mem.limit = int64(size) / 2
	if gf, ok := o.Font(fonts["F"]); ok || gf != nil {
		t.Fatalf("a refused font was handed out: %v %v", gf, ok)
	}
	// The refusal is cached by reference. Asked again, the same font used to
	// come back as ok with nothing in it, and its first method call panicked.
	if _, isRef := fonts["F"].(reader.Ref); !isRef {
		t.Fatalf("the font entry is a %T, so the cache is not exercised", fonts["F"])
	}
	loads := o.r.fontLoads
	if gf, ok := o.Font(fonts["F"]); ok || gf != nil {
		t.Fatalf("a refused font was handed out the second time: %v %v", gf, ok)
	}
	if o.r.fontLoads != loads {
		t.Fatalf("a refused font was read again: %d loads, then %d", loads, o.r.fontLoads)
	}
	// "Not a font" is also what a damaged font answers; Err tells them apart.
	if err := o.Err(); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("the refusal is not told apart from a damaged font: %v", err)
	}
}

func TestTheChargeHookRefusesWhatDoesNotFit(t *testing.T) {
	r := &renderer{}
	r.mem.limit = 100
	r.mem.used = 40
	if err := r.chargeDecode(60); err != nil {
		t.Fatalf("a growth that fits was refused: %v", err)
	}
	if err := r.chargeDecode(61); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("a growth past the room: %v", err)
	}
	if !r.mem.over {
		t.Fatal("the page is not over")
	}
	if err := r.chargeDecode(1); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("a page already over took a growth: %v", err)
	}
	if r.decodedBytes != 122 {
		t.Fatalf("the hook counted %d bytes, want 122", r.decodedBytes)
	}
}

func TestTheChargeHookRefusesAfterTheDeadline(t *testing.T) {
	r := &renderer{deadline: time.Unix(1, 0)}
	if err := r.chargeDecode(1); !errors.Is(err, ErrTimedOut) {
		t.Fatalf("a growth after the deadline: %v", err)
	}
}

func TestADirectFontNamedAtEveryTfIsReadOnce(t *testing.T) {
	// Kind 15, written in place: no object number, so the dictionary's identity
	// is what the cache is keyed by.
	cfg := []byte{15, 0, 99, 0, 99, 1}
	d := shadedPage(t, tfNested(0, 50), fuzzResources(cfg))
	_, r, err := renderPage(d, 1, Options{Scale: 1})
	if err != nil {
		t.Fatal(err)
	}
	if r.fontLoads != 1 {
		t.Fatalf("a direct font named 50 times was read %d times", r.fontLoads)
	}
}

// A font with a ToUnicode map and no program: what it keeps is the map alone,
// so loadFont's first reservation is the only one that can refuse it.
func pageWithToUnicode(t *testing.T) (*reader.Document, reader.Dict) {
	t.Helper()
	var cmap strings.Builder
	cmap.WriteString("/CIDInit /ProcSet findresource begin 12 dict begin begincmap\n")
	cmap.WriteString("1 begincodespacerange <0000> <FFFF> endcodespacerange\n200 beginbfchar\n")
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&cmap, "<%04X> <%04X>\n", 0x100+i, 0x4E00+i)
	}
	cmap.WriteString("endbfchar endcmap end end\n")
	d := pageWithFontDict(t, "BT /F 12 Tf (a) Tj ET", func(w *reader.Writer) reader.Dict {
		tu := w.Add(&reader.Stream{Dict: reader.Dict{}, Raw: []byte(cmap.String())})
		return reader.Dict{"Type": reader.Name("Font"), "Subtype": reader.Name("Type1"),
			"BaseFont": reader.Name("Helvetica"), "ToUnicode": tu}
	})
	p, err := d.Page(1)
	if err != nil {
		t.Fatal(err)
	}
	res, _ := d.GetDict(p, "Resources")
	fonts, _ := d.GetDict(res, "Font")
	dict, ok := reader.ToDict((&renderer{doc: d}).resolve(fonts["F"]))
	if !ok {
		t.Fatal("the font is not there")
	}
	return d, dict
}

func TestWhatAFontKeepsBesideItsProgramIsOnTheAccount(t *testing.T) {
	d, dict := pageWithToUnicode(t)
	r := &renderer{doc: d, fonts: map[int]*pdfFont{}}
	f := r.loadFont(dict)
	if f == nil {
		t.Fatal("with no limit the font must read")
	}
	held := f.HeldBytes()
	if held <= 0 || r.fontHeld < held {
		t.Fatalf("the font holds %d, the page recorded %d", held, r.fontHeld)
	}
	r = &renderer{doc: d, fonts: map[int]*pdfFont{}}
	r.mem.limit = held - 1
	if r.loadFont(dict) != nil || !r.mem.over {
		t.Fatalf("a font whose map does not fit was granted (over %v)", r.mem.over)
	}
	r = &renderer{doc: d, fonts: map[int]*pdfFont{}}
	r.mem.limit = held
	if r.loadFont(dict) == nil {
		t.Fatal("a font whose map fits exactly was refused")
	}
}
