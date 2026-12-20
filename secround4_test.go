package render

// Regression tests for security-review round 4. Each one was a probe that
// found something a content stream could size and nothing bounded.

import (
	"bytes"
	"compress/zlib"
	"errors"
	"runtime"
	"runtime/debug"
	"testing"
	"time"

	"github.com/go-pdfkit/reader"
)

// sr4Image is a w by h image XObject of comps bytes a pixel, all zero.
func sr4Image(width, height int, cs string, comps int, extra reader.Dict) *reader.Stream {
	dict := reader.Dict{
		"Type": reader.Name("XObject"), "Subtype": reader.Name("Image"),
		"Width": reader.Integer(width), "Height": reader.Integer(height),
		"BitsPerComponent": reader.Integer(8), "ColorSpace": reader.Name(cs),
	}
	for k, v := range extra {
		dict[k] = v
	}
	return &reader.Stream{Dict: dict, Raw: make([]byte, width*height*comps)}
}

// sr4Draw draws page 1 of d with the stack ceiling lowered, so that an
// unbounded recursion dies in a fraction of a second and not in a gigabyte: a
// stack overflow is fatal in Go and no recover can turn it into an error.
func sr4Draw(t *testing.T, d *reader.Document) (*renderer, error) {
	t.Helper()
	was := debug.SetMaxStack(16 << 20)
	defer debug.SetMaxStack(was)
	_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: 1 << 20, MaxDuration: 5 * time.Second})
	if errors.Is(err, ErrInternal) {
		t.Fatalf("a panic was caught: %v", err)
	}
	return r, err
}

// ISO 32000-1:2008 11.6.5.3, Table 145: a soft-mask image dictionary has
// "Mask: shall be absent" and "SMask: shall be absent", so a mask's own mask is
// never read. A picture that names ITSELF as its soft mask therefore draws once, where
// decoding the mask with its own mask applied recursed until the goroutine stack
// was gone.
func TestSecR4PictureThatIsItsOwnMask(t *testing.T) {
	for _, key := range []reader.Name{"SMask", "Mask"} {
		t.Run(string(key), func(t *testing.T) {
			d := shadedPage(t, "q 100 0 0 100 0 0 cm /Im1 Do Q", func(w *reader.Writer) reader.Dict {
				ref := w.Reserve()
				w.Put(ref, sr4Image(1, 1, "DeviceGray", 1, reader.Dict{key: ref}))
				return reader.Dict{"XObject": reader.Dict{"Im1": ref}}
			})
			if _, err := sr4Draw(t, d); err != nil {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

// Two pictures that are each other's mask are a cycle of length two.
func TestSecR4PicturesThatAreEachOthersMask(t *testing.T) {
	d := shadedPage(t, "q 100 0 0 100 0 0 cm /Im1 Do Q", func(w *reader.Writer) reader.Dict {
		a, b := w.Reserve(), w.Reserve()
		w.Put(a, sr4Image(1, 1, "DeviceGray", 1, reader.Dict{"SMask": b}))
		w.Put(b, sr4Image(1, 1, "DeviceGray", 1, reader.Dict{"SMask": a}))
		return reader.Dict{"XObject": reader.Dict{"Im1": a}}
	})
	if _, err := sr4Draw(t, d); err != nil {
		t.Fatalf("err = %v", err)
	}
}

// A chain of masks that is not a cycle must cost the same as no chain: only the
// first mask is read, whatever hangs off it.
func TestSecR4ChainOfMasksIsNotFollowed(t *testing.T) {
	build := func(links int) *reader.Document {
		return shadedPage(t, "q 100 0 0 100 0 0 cm /Im1 Do Q", func(w *reader.Writer) reader.Dict {
			var next reader.Object
			for i := 0; i < links; i++ {
				extra := reader.Dict(nil)
				if next != nil {
					extra = reader.Dict{"SMask": next}
				}
				next = w.Add(sr4Image(1, 1, "DeviceGray", 1, extra))
			}
			return reader.Dict{"XObject": reader.Dict{"Im1": w.Add(sr4Image(1, 1, "DeviceGray", 1, reader.Dict{"SMask": next}))}}
		})
	}
	short, _ := sr4Draw(t, build(1))
	long, _ := sr4Draw(t, build(3000))
	if short.mem.calls != long.mem.calls {
		t.Errorf("a chain of 3000 masks made %d reservations, one mask made %d", long.mem.calls, short.mem.calls)
	}
}

// Two floats of 1e30 differ by nothing, so a tiling run of ONE tile can start
// anywhere; converting such an index to an int is not defined in Go. The run is
// refused, not started at whatever the conversion happens to give.
func TestSecR4TileIndexOutOfRange(t *testing.T) {
	content := "/Pattern cs /P1 scn 0 0 100 100 re f"
	d := shadedPage(t, content, func(w *reader.Writer) reader.Dict {
		return reader.Dict{"Pattern": reader.Dict{"P1": w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("Pattern"), "PatternType": reader.Integer(1),
			"PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
			"BBox": nums(1e30, 1e30, 1e30, 1e30), "XStep": reader.Real(1), "YStep": reader.Real(1),
		}, Raw: []byte("0 0 1 rg 0 0 1 1 re f")})}}
	})
	ops, _ := reader.Operations([]byte(content))
	r, err := sr4Draw(t, d)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if r.ops != len(ops) {
		t.Errorf("%d operations ran for a page of %d: a tile was drawn at an index no int holds", r.ops, len(ops))
	}
}

// A tile's drawing is clipped to the pattern cell, so what hangs over the cell
// does not land on its neighbour.
func TestSecR4TileIsClippedToItsCell(t *testing.T) {
	d := shadedPage(t, "/Pattern cs /P1 scn 0 0 40 40 re f", func(w *reader.Writer) reader.Dict {
		return reader.Dict{"Pattern": reader.Dict{"P1": w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("Pattern"), "PatternType": reader.Integer(1),
			"PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
			"BBox": nums(0, 0, 10, 10), "XStep": reader.Real(20), "YStep": reader.Real(20),
		}, Raw: []byte("1 0 0 rg 0 0 10 10 re f 0 0 1 rg 10 0 10 10 re f")})}}
	})
	img, _, err := renderPage(d, 1, Options{Scale: 1})
	if err != nil {
		t.Fatal(err)
	}
	// Page y runs down: the filled square 0..40 occupies image rows 60..100.
	// Cell (0,0) spans x 0..10 and the blue overhang x 10..20 lies outside it,
	// in the gap between cells, which the pattern never paints.
	if c := img.At(15, 90); c.B > 200 && c.R < 50 {
		t.Errorf("pixel (15,90) is blue %v: the overhang of the cell was painted", c)
	}
}

// A method that hands a font program to a caller outside Page has no
// ErrInternal to catch a panic in it.
func TestSecR4OutlinerRecoversFromAPanic(t *testing.T) {
	nilFaultsPanic(t)
	if _, ok := (&Outliner{}).Font(reader.Dict{}); ok {
		t.Error("Font claims a font from an Outliner that holds nothing")
	}
	if segs, ok := (&GlyphFont{}).Outline(65); ok || segs != nil {
		t.Error("Outline claims a glyph from a font that holds nothing")
	}
}

// flatePage is a page whose content is the Flate stream of body and whose
// resources hold what build puts there.
func flatePage(t *testing.T, body []byte, build func(w *reader.Writer) reader.Dict) *reader.Document {
	t.Helper()
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(body)
	zw.Close()
	w := reader.NewWriter("1.7")
	pagesRef := w.Reserve()
	resources := reader.Dict{}
	if build != nil {
		resources = build(w)
	}
	page := w.Add(reader.Dict{
		"Type": reader.Name("Page"), "Parent": pagesRef,
		"MediaBox":  reader.Array{reader.Integer(0), reader.Integer(0), reader.Integer(100), reader.Integer(100)},
		"Contents":  w.Add(&reader.Stream{Dict: reader.Dict{"Filter": reader.Name("FlateDecode")}, Raw: z.Bytes()}),
		"Resources": resources,
	})
	w.Put(pagesRef, reader.Dict{"Type": reader.Name("Pages"),
		"Kids": reader.Array{page}, "Count": reader.Integer(1)})
	root := w.Add(reader.Dict{"Type": reader.Name("Catalog"), "Pages": pagesRef})
	out, err := w.Finish(reader.Dict{"Root": root})
	if err != nil {
		t.Fatal(err)
	}
	d, err := reader.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// allocated is what drawing d allocated in all, in bytes.
func allocated(t *testing.T, d *reader.Document) (uint64, *renderer) {
	t.Helper()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	r, _ := sr4Draw(t, d)
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc, r
}

// A page whose content inflates to 64 MiB, drawn under a 1 MiB account, is cut
// short while it inflates: the decoded bytes are never materialised in full, and
// no more operations run than the account had room to hold.
func TestSecR4PageContentIsBoundedWhileItInflates(t *testing.T) {
	body := bytes.Repeat([]byte("q Q\n"), 16<<20)
	d := flatePage(t, body, nil)
	got, r := allocated(t, d)
	if got > 24<<20 {
		t.Errorf("drawing allocated %d MiB for an account of 1 MiB", got>>20)
	}
	// A page whose content passes the account is refused outright (r is nil) or
	// drawn as far as the account held.
	if r != nil && r.ops > (1<<20)/4 {
		t.Errorf("%d operations ran, more than 1 MiB of content holds", r.ops)
	}
}

// An image whose /Width and /Height are one pixel and whose stream inflates to
// 64 MiB is bounded the same way.
func TestSecR4ImageStreamIsBoundedWhileItInflates(t *testing.T) {
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(make([]byte, 64<<20))
	zw.Close()
	d := shadedPage(t, "q 100 0 0 100 0 0 cm /Im1 Do Q", func(w *reader.Writer) reader.Dict {
		im := sr4Image(1, 1, "DeviceGray", 1, reader.Dict{"Filter": reader.Name("FlateDecode")})
		im.Raw = z.Bytes()
		return reader.Dict{"XObject": reader.Dict{"Im1": w.Add(im)}}
	})
	got, _ := allocated(t, d)
	if got > 24<<20 {
		t.Errorf("drawing allocated %d MiB for an account of 1 MiB", got>>20)
	}
}

// room is what the account has left for a decoder, and what an unlimited
// account says is nothing the decoder should be told.
func TestSecR4RoomIsWhatTheAccountHasLeft(t *testing.T) {
	var r renderer
	if got := r.room(); got != 0 {
		t.Errorf("unlimited account: room %d, want 0", got)
	}
	r.mem.limit, r.mem.used = 100, 30
	if got := r.room(); got != 70 {
		t.Errorf("room %d, want 70", got)
	}
	r.mem.used = 100
	if got := r.room(); got != 1 {
		t.Errorf("full account: room %d, want 1", got)
	}
	r.mem.used = 130
	if got := r.room(); got != 1 {
		t.Errorf("overdrawn account: room %d, want 1", got)
	}
}
