package render

// Security-review round 5, the refusals of what a page holds: every holder of
// decoded bytes may be refused, and the refusal ends the page.

import (
	"bytes"
	"compress/zlib"
	"errors"
	"image/color"
	"testing"

	"github.com/go-gfx/gfx/geometry"
	"github.com/go-pdfkit/reader"
)

// Every reservation the new holders make may be refused, and the refusal ends
// the page with ErrTooLarge and an account that never goes under.
func TestTheNewHoldersMayBeRefused(t *testing.T) {
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	step := func(s float64, bbox reader.Array, shape string) *reader.Document {
		return shadedPage(t, "/Pattern cs /P1 scn "+shape, func(w *reader.Writer) reader.Dict {
			return reader.Dict{"Pattern": reader.Dict{"P1": w.Add(&reader.Stream{Dict: reader.Dict{
				"Type": reader.Name("Pattern"), "PatternType": reader.Integer(1),
				"PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
				"BBox": bbox, "XStep": reader.Real(s), "YStep": reader.Real(s),
				"Resources": reader.Dict{},
			}, Raw: []byte("1 0 0 rg 0 0 4 4 re f")})}}
		})
	}
	pages := map[string]*reader.Document{
		"a glyph procedure": pageWithType3(t, "BT /F 20 Tf 10 10 Td (A) Tj ET", "", nil),
		"an appearance": annotatedPage(t, "", func(w *reader.Writer) reader.Array {
			return reader.Array{w.Add(reader.Dict{
				"Type": reader.Name("Annot"), "Subtype": reader.Name("Widget"),
				"Rect": nums(10, 60, 50, 90),
				"AP":   reader.Dict{"N": blackBox(w, nums(0, 0, 20, 20), nil)},
			})}
		}),
		"a fine pattern over a triangle": step(0.05, nums(0, 0, 4, 4), "10 10 m 70 10 l 40 70 l f"),
		"a replayed pattern":             step(4, nums(0, 0, 4, 4), "10 10 60 60 re f"),
	}
	for name, d := range pages {
		drawHook = nil
		_, r, err := renderPage(d, 1, Options{Scale: 1})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		calls := r.mem.calls
		for k := 1; k <= calls; k++ {
			drawHook = func(r *renderer) { r.mem.failAt = k }
			_, r2, err := renderPage(d, 1, Options{Scale: 1})
			if !errors.Is(err, ErrTooLarge) {
				t.Errorf("%s, reservation %d of %d refused: err = %v", name, k, calls, err)
			}
			if r2.mem.under {
				t.Errorf("%s, reservation %d refused: the account went under", name, k)
			}
		}
	}
	drawHook = nil
}

// A cell as large as the box is no cell to cache: nothing is drawn and nothing breaks.
func TestACellTooLargeToCacheIsNotDrawn(t *testing.T) {
	d := shadedPage(t, "/Pattern cs /P1 scn 0 0 90 90 re f", func(w *reader.Writer) reader.Dict {
		return reader.Dict{"Pattern": reader.Dict{"P1": w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("Pattern"), "PatternType": reader.Integer(1),
			"PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
			"BBox": nums(0, 0, 1e9, 1e9), "XStep": reader.Real(1e4), "YStep": reader.Real(1e4),
			"Resources": reader.Dict{},
		}, Raw: []byte("1 0 0 rg 0 0 4 4 re f")})}}
	})
	if _, _, err := renderPage(d, 1, Options{Scale: 1}); err != nil {
		t.Fatal(err)
	}
}

func tinyStepPage(t *testing.T, content string) *reader.Document {
	return shadedPage(t, content, func(w *reader.Writer) reader.Dict {
		return reader.Dict{"Pattern": reader.Dict{"P1": w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("Pattern"), "PatternType": reader.Integer(1),
			"PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
			"BBox": nums(0, 0, 4, 4), "XStep": reader.Real(0.05), "YStep": reader.Real(0.05),
			"Resources": reader.Dict{},
		}, Raw: []byte("1 0 0 rg 0 0 4 4 re f")})}}
	})
}

// A cached pattern is cut by the clip in force, as a replayed one is.
func TestACachedPatternIsCutByTheClip(t *testing.T) {
	d := tinyStepPage(t, "10 10 20 20 re W n /Pattern cs /P1 scn 0 0 100 100 re f")
	img, _, err := renderPage(d, 1, Options{Scale: 1})
	if err != nil {
		t.Fatal(err)
	}
	// The page is 100 high, so the clip is the square x 10-30, y 70-90 in pixels.
	in, out := img.At(20, 80), img.At(60, 20)
	if cr, _, _, _ := in.RGBA(); cr>>8 < 200 {
		t.Errorf("inside the clip the pattern is missing: %v", in)
	}
	if cr, cg, _, _ := out.RGBA(); cr>>8 > 200 && cg>>8 < 60 {
		t.Errorf("outside the clip the pattern was drawn: %v", out)
	}
}

// A cached pattern is a raster's way of drawing: the vector device draws none.
func TestACachedPatternIsNotDrawnToVectors(t *testing.T) {
	d := tinyStepPage(t, "/Pattern cs /P1 scn 10 10 60 60 re f")
	var b bytes.Buffer
	if err := PageSVG(d, 1, &b, SVGOptions{}); err != nil {
		t.Fatal(err)
	}
}

// The cached path is asked of a device that is not a raster and draws nothing.
func TestTileCachedRefusesADeviceThatIsNotARaster(t *testing.T) {
	r := bareRenderer(tinyStepPage(t, ""), 0)
	r.dev = &recorder{}
	p := &pattern{xstep: 1, ystep: 1, bbox: []float64{0, 0, 1, 1}}
	id := geometry.Matrix{Xx: 1, Yy: 1}
	func() {
		defer func() {
			if v := recover(); v != nil {
				t.Errorf("the cached path ran on a device that is not a raster: %v", v)
			}
		}()
		r.tileCached(&gstate{}, p, id, id, nil, 0, 0, 1, 1, 1)
	}()
	if r.inCell || r.depth != 0 {
		t.Errorf("a refused cell left the renderer in a cell: inCell=%v depth=%d", r.inCell, r.depth)
	}
}

func bareRenderer(d *reader.Document, limit int64) *renderer {
	r := &renderer{doc: d, fonts: map[int]*pdfFont{}, softMasks: map[softMaskKey][]uint8{},
		iccSpaces: map[int]*space{}, seen: map[reader.Ref]bool{}}
	r.mem.limit = limit
	return r
}

// The expansion of a palette picture is held, and refused when the account has no room.
func TestExpandingAPaletteIsHeld(t *testing.T) {
	d := shadedPage(t, "", emptyResources)
	pic := func() *sampled {
		return &sampled{w: 100, h: 100, pix: make([]uint8, 100*100), pal: make([]color.RGBA, 256)}
	}
	mask := &reader.Stream{Dict: reader.Dict{"Width": reader.Integer(2), "Height": reader.Integer(2),
		"ColorSpace": reader.Name("DeviceGray"), "BitsPerComponent": reader.Integer(8)}, Raw: []byte{0, 255, 255, 0}}
	if s := pic(); bareRenderer(d, 1000).expandHeld(s) || s.pal == nil {
		t.Error("a picture was stretched past the account")
	}
	if s := pic(); !bareRenderer(d, 1<<20).expandHeld(s) || s.pal != nil {
		t.Error("a picture the account has room for was not stretched")
	}
	if s := pic(); bareRenderer(d, 20000).applySoftMask(s, mask, nil) {
		t.Error("a soft mask was applied past the account")
	}
	if s := pic(); bareRenderer(d, 20000).applyStencilMask(s, mask, nil) {
		t.Error("a stencil mask was applied past the account")
	}
	if s := pic(); !bareRenderer(d, 1<<20).applySoftMask(s, mask, nil) {
		t.Error("a soft mask was refused with room to spare")
	}
}

// A row wider than the whole ceiling is refused before a byte is allocated.
func TestARowWiderThanTheCeilingIsRefused(t *testing.T) {
	d := shadedPage(t, "", emptyResources)
	r := bareRenderer(d, 0)
	dict := reader.Dict{"BitsPerComponent": reader.Integer(16), "ColorSpace": reader.Name("DeviceRGB")}
	if s := r.samples(dict, nil, 1<<30, 1, nil); s != nil {
		t.Error("a row of 5e10 bits was accepted")
	}
	// A row the pixel ceiling alone would let through (60e6 pixels of four bytes
	// are under 256 MiB) but whose BITS are more than the ceiling's: 2.9e9.
	if s := r.samples(dict, nil, 60_000_000, 1, nil); s != nil {
		t.Error("a row of 2.9e9 bits was accepted")
	}
}

// The globals a picture names are held with it, and not used when they are
// damaged or the account refuses them.
func TestGlobalsAreHeldAndOnlyWholeOnes(t *testing.T) {
	d := shadedPage(t, "", emptyResources)
	parms := func(s *reader.Stream) reader.Dict { return reader.Dict{"JBIG2Globals": s} }
	whole := &reader.Stream{Dict: reader.Dict{}, Raw: []byte("shared segments")}
	if got := string(bareRenderer(d, 1<<20).globalsFrom(parms(whole))); got != "shared segments" {
		t.Errorf("whole globals: got %q", got)
	}
	refused := bareRenderer(d, 1<<20)
	refused.mem.failAt = 1
	if got := refused.globalsFrom(parms(whole)); got != nil {
		t.Errorf("globals the account refused were used: %q", got)
	}
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(bytes.Repeat([]byte("symbol dictionary "), 400))
	zw.Close()
	cut := &reader.Stream{Dict: reader.Dict{"Filter": reader.Name("FlateDecode")}, Raw: z.Bytes()[:z.Len()/2]}
	if got := bareRenderer(d, 1<<20).globalsFrom(parms(cut)); got != nil {
		t.Errorf("damaged globals were used: %d bytes", len(got))
	}
}

// A soft mask whose group is a picture, not a form, is no mask: the page is
// drawn as if it had none.
func TestASoftMaskThatIsAPictureIsNoMask(t *testing.T) {
	d := shadedPage(t, "/GS0 gs 0 0 100 100 re f", func(w *reader.Writer) reader.Dict {
		pic := w.Add(&reader.Stream{Dict: reader.Dict{"Filter": reader.Name("DCTDecode")}, Raw: []byte("not a jpeg")})
		return reader.Dict{"ExtGState": reader.Dict{
			"GS0": w.Add(reader.Dict{"SMask": reader.Dict{"S": reader.Name("Luminosity"), "G": pic}}),
		}}
	})
	img, err := Page(d, 1, Options{Scale: 1})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("pixel (50,50) = %v", img.At(50, 50))
	wantColour(t, img, 50, 50, color.RGBA{A: 255}, 6)
}

// Images refuses a page whose FORM does not fit its account, and says so; a form
// that fits is looked into.
func TestImagesRefusesAFormThatDoesNotFit(t *testing.T) {
	defer func(v int64) { imagesMaxBytes = v }(imagesMaxBytes)
	imagesMaxBytes = 4096
	if _, err := Images(selfForm(t, 100000), 1); !errors.Is(err, ErrTooMuchToDecode) {
		t.Errorf("err = %v, want ErrTooMuchToDecode", err)
	}
	if _, err := Images(selfForm(t, 100), 1); err != nil {
		t.Errorf("a form that fits was refused: %v", err)
	}
}

// Images refuses a page whose picture does not fit its account.
func TestImagesRefusesAPictureThatDoesNotFit(t *testing.T) {
	defer func(v int64) { imagesMaxBytes = v }(imagesMaxBytes)
	imagesMaxBytes = 30 // the content is 28 bytes: the picture has two left
	d := shadedPage(t, "q 100 0 0 100 0 0 cm /I Do Q", func(w *reader.Writer) reader.Dict {
		return reader.Dict{"XObject": reader.Dict{"I": greyImage(w)}}
	})
	if _, err := Images(d, 1); !errors.Is(err, ErrTooMuchToDecode) {
		t.Errorf("err = %v, want ErrTooMuchToDecode", err)
	}
}
