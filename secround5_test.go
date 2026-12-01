package render

// Security-review round 5: what a page holds while it draws is what the account
// says it holds. The decoded content of a form, a pattern, a soft mask's form, a
// glyph procedure and an appearance is bounded by room() when it is inflated,
// and reserved for as long as it is held.

import (
	"bytes"
	"compress/zlib"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-pdfkit/reader"
)

// selfForm is a form that draws itself, its content padded to pad bytes.
func selfForm(t *testing.T, pad int) *reader.Document {
	t.Helper()
	body := append([]byte("0 0 50 50 re W n /Fm0 Do "), bytes.Repeat([]byte(" "), pad)...)
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(body)
	zw.Close()
	return flatePage(t, []byte("/Fm0 Do"), func(w *reader.Writer) reader.Dict {
		form := w.Add(&reader.Stream{Dict: reader.Dict{"Type": reader.Name("XObject"), "Subtype": reader.Name("Form"),
			"Filter": reader.Name("FlateDecode"),
			"BBox":   reader.Array{reader.Integer(0), reader.Integer(0), reader.Integer(100), reader.Integer(100)}},
			Raw: z.Bytes()})
		return reader.Dict{"XObject": reader.Dict{"Fm0": form}}
	})
}

// liveHeap is what the process holds after a collection.
func liveHeap() uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// A form that draws itself nests to maxFormDepth. Each level used to keep its
// own decoded copy of the content, bounded by room() but not reserved, so the
// live heap was depth times what MaxBytes allows (50.6 MiB under 4 MiB, with
// err=nil). The page now decodes a stream once, charges that one copy, and every
// level shares it: the account and the heap both hold ONE copy, however deep
// the form nests, and a copy that does not fit is refused.
func TestDecodedFormContentIsReserved(t *testing.T) {
	const limit = 4 << 20
	for _, tc := range []struct {
		name    string
		pad     int
		refused bool
	}{
		{"one copy does not fit", 5 << 20, true},
		{"one copy fits and is shared down every level", 3 << 20, false},
		{"a few hundred KiB shared", 700 << 10, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := selfForm(t, tc.pad)
			base := liveHeap()
			var worst uint64
			defer func(f func(*renderer)) { drawHook = f }(drawHook)
			drawHook = func(r *renderer) {
				r.mem.probe = func(int, int64) {
					if h := liveHeap(); h > base && h-base > worst {
						worst = h - base
					}
				}
			}
			_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: limit, MaxDuration: 30 * time.Second})
			t.Logf("err=%v account peak=%d live heap above baseline=%d", err, r.mem.peak, worst)
			if got := errors.Is(err, ErrTooLarge); got != tc.refused {
				t.Errorf("refused = %v, want %v (err=%v)", got, tc.refused, err)
			}
			if worst > 2*limit {
				t.Errorf("UNCHARGED: %d bytes live under a %d byte MaxBytes while the account peaked at %d", worst, limit, r.mem.peak)
			}
			if r.mem.peak > limit {
				t.Errorf("the account went past its limit: peak %d", r.mem.peak)
			}
			if !tc.refused && r.mem.peak < int64(tc.pad) {
				t.Errorf("the one copy is not in the account: peak %d for a copy of %d", r.mem.peak, tc.pad)
			}
			if !tc.refused && r.mem.peak > 2*int64(tc.pad) {
				t.Errorf("the levels each hold a copy: peak %d for a copy of %d", r.mem.peak, tc.pad)
			}
			if r.mem.under {
				t.Errorf("DOUBLE RELEASE")
			}
		})
	}
}

// What the account holds when a page ends, over forms, clips, a tiling pattern
// and a soft mask under a rotated matrix: every reservation is given back exactly
// once. (Round 4's probe saw a constant leftover: it is the page's own decoded
// content, which is held for the whole page and is released with it.)
func TestAccountBalancesAtPageEnd(t *testing.T) {
	rot := "0.8 0.6 -0.6 0.8 20 0 cm "
	content := "q " + rot + "/Fm1 Do q 5 5 50 50 re W n /Fm1 Do /GS1 gs /Fm1 Do Q " +
		"/Pattern cs /P1 scn 0 0 80 80 re f q 0 0 30 30 re W n q 2 2 20 20 re W* n /Fm2 Do Q Q Q " +
		"q " + rot + "0 0 40 40 re W n q q q /Fm2 Do Q Q"
	build := func(w *reader.Writer) reader.Dict {
		box := reader.Array{reader.Integer(0), reader.Integer(0), reader.Integer(60), reader.Integer(60)}
		inner := w.Add(&reader.Stream{Dict: reader.Dict{"Type": reader.Name("XObject"), "Subtype": reader.Name("Form"), "BBox": box,
			"Matrix": nums(0.9, 0.1, -0.1, 0.9, 1, 1)},
			Raw: []byte("q 1 1 30 30 re W n 1 0 0 rg 0 0 60 60 re f Q 0 0 m 30 60 l 60 0 l h W n 0 0 60 60 re f")})
		group := w.Add(&reader.Stream{Dict: reader.Dict{"Type": reader.Name("XObject"), "Subtype": reader.Name("Form"), "BBox": box,
			"Group":     reader.Dict{"S": reader.Name("Transparency"), "CS": reader.Name("DeviceGray")},
			"Resources": reader.Dict{"XObject": reader.Dict{"Fm1": inner}}},
			Raw: []byte("0.5 g 0 0 60 60 re f q 0.7 0.7 -0.7 0.7 10 0 cm /Fm1 Do Q")})
		return reader.Dict{
			"XObject": reader.Dict{"Fm1": inner, "Fm2": group},
			"ExtGState": reader.Dict{"GS1": reader.Dict{"SMask": reader.Dict{"Type": reader.Name("Mask"),
				"S": reader.Name("Luminosity"), "G": group}, "ca": reader.Real(0.5)}},
			"Pattern": reader.Dict{"P1": w.Add(&reader.Stream{Dict: reader.Dict{
				"Type": reader.Name("Pattern"), "PatternType": reader.Integer(1),
				"PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
				"BBox": nums(0, 0, 10, 10), "XStep": reader.Real(7), "YStep": reader.Real(9),
				"Matrix":    nums(0.8, 0.6, -0.6, 0.8, 0, 0),
				"Resources": reader.Dict{"XObject": reader.Dict{"Fm1": inner}},
			}, Raw: []byte("q 0 0 5 5 re W n /Fm1 Do Q 0 0 m 10 5 l 0 10 l h W n 0 0 1 rg 0 0 10 10 re f")})},
		}
	}
	d := shadedPage(t, content, build)
	_, r, err := renderPage(d, 1, Options{Scale: 1})
	var cached int64
	for _, m := range r.softMasks {
		cached += int64(len(m))
	}
	t.Logf("err=%v reservations=%d peak=%d used at end=%d (cached soft masks hold %d, page content %d)",
		err, r.mem.calls, r.mem.peak, r.mem.used, cached, len(content))
	if r.mem.under {
		t.Errorf("DOUBLE RELEASE: the account went below zero")
	}
	// Held for the page by design: the cached soft masks and r.masked, the coverage buffer mask() keeps at its high-water
	// mark (8 bytes a pixel of the largest clipped fill). That buffer was round
	// 4's "constant leftover": 28 800 bytes for a 60 by 60 clipped fill.
	if want := cached + int64(cap(r.masked))*8; r.mem.used != want {
		t.Errorf("IMBALANCE: %d bytes still reserved at page end, %d explained by cached masks, the page's content and the mask buffer", r.mem.used, want)
	}
	// What is left must not grow with the number of times a piece is drawn.
	for _, piece := range []string{
		"q " + rot + "/Fm1 Do Q ",
		"q " + rot + "5 5 50 50 re W n /Fm1 Do Q ",
		"q " + rot + "/GS1 gs /Fm1 Do Q ",
		"q " + rot + "/Pattern cs /P1 scn 0 0 20 20 re f Q ",
		"q " + rot + "/Fm2 Do Q ",
		"q " + rot + "0 0 40 40 re W n q q q /Fm2 Do Q Q ",
	} {
		var left [3]int64
		for k, n := range []int{1, 2, 4} {
			text := strings.Repeat(piece, n)
			dd := shadedPage(t, text, build)
			_, rr, _ := renderPage(dd, 1, Options{Scale: 1})
			var kept int64
			for _, m := range rr.softMasks {
				kept += int64(len(m))
			}
			left[k] = rr.mem.used - kept - int64(cap(rr.masked))*8
			if rr.mem.under {
				t.Errorf("DOUBLE RELEASE in %q", piece)
			}
		}
		if left != [3]int64{} {
			t.Errorf("a piece left bytes reserved after 1, 2, 4 draws of %q: %v", piece, left)
		}
	}
	if testing.Short() {
		return
	}
	// And refusing each reservation in turn must never drive the account under.
	calls := r.mem.calls
	// Every reservation of the first hundred and the last hundred, and one in
	// stride between: the page makes some twelve thousand, a render is 25 ms,
	// and refusing them all took five minutes, past the lane's ten.
	stride := calls/300 + 1
	for i := 1; i <= calls; i++ {
		if i > 100 && i <= calls-100 && i%stride != 0 {
			continue
		}
		func() {
			defer func(f func(*renderer)) { drawHook = f }(drawHook)
			drawHook = func(r *renderer) { r.mem.failAt = i }
			_, r2, _ := renderPage(d, 1, Options{Scale: 1})
			if r2.mem.under {
				t.Errorf("DOUBLE RELEASE when reservation %d of %d is refused", i, calls)
			}
		}()
	}
}

// With the account silenced, a form that draws itself has to be reached through
// Images too: its account is imagesMaxBytes, one limit for everything a call holds.
func TestImagesHoldsTheContentItDecodes(t *testing.T) {
	defer func(v int64) { imagesMaxBytes = v }(imagesMaxBytes)
	imagesMaxBytes = 4 << 20
	for _, tc := range []struct {
		pad     int
		refused bool
	}{{5 << 20, true}, {20 << 10, false}} {
		_, err := Images(selfForm(t, tc.pad), 1)
		t.Logf("pad %d: err=%v", tc.pad, err)
		if got := errors.Is(err, ErrTooMuchToDecode); got != tc.refused {
			t.Errorf("pad %d: refused = %v, want %v (err=%v)", tc.pad, got, tc.refused, err)
		}
	}
}

// A tiling pattern whose step is tiny used to paint nothing past 4096 tiles. It
// is now one cell rendered into a bitmap and laid over the area.
func TestATinyStepPatternCoversTheArea(t *testing.T) {
	pattern := func(step float64) func(w *reader.Writer) reader.Dict {
		return func(w *reader.Writer) reader.Dict {
			return reader.Dict{"Pattern": reader.Dict{"P1": w.Add(&reader.Stream{Dict: reader.Dict{
				"Type": reader.Name("Pattern"), "PatternType": reader.Integer(1),
				"PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
				"BBox": nums(0, 0, 4, 4), "XStep": reader.Real(step), "YStep": reader.Real(step),
				"Resources": reader.Dict{},
			}, Raw: []byte("1 0 0 rg 0 0 4 4 re f")})}}
		}
	}
	d := shadedPage(t, "/Pattern cs /P1 scn 10 10 60 60 re f", pattern(0.05))
	// A clock, so that a replay of the million cells would end by running out
	// of time (and paint too little) instead of running for minutes.
	img, r, err := renderPage(d, 1, Options{Scale: 1, MaxDuration: 3 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("pixel (40,60) = %v, (5,5) = %v", img.At(40, 60), img.At(5, 5))
	red := 0
	for y := 35; y < 85; y++ {
		for x := 15; x < 65; x++ {
			cr, cg, cb, _ := img.At(x, y).RGBA()
			if cr>>8 > 200 && cg>>8 < 60 && cb>>8 < 60 {
				red++
			}
		}
	}
	t.Logf("tiles asked for: %d; red pixels in the 50x50 core: %d of 2500; used at end %d", int(60/0.05*60/0.05), red, r.mem.used)
	if red < 2400 {
		t.Errorf("the area is not covered: %d of 2500 pixels are the pattern's colour", red)
	}
	// Cached against replayed: the same pattern at a step that replays, drawn
	// with the limit lowered so it takes the cached path.
	for _, step := range []float64{4, 5} {
		d := shadedPage(t, "/Pattern cs /P1 scn 10 10 60 60 re f", pattern(step))
		want, _, _ := renderPage(d, 1, Options{Scale: 1})
		defer func(v int) { maxTiles = v }(maxTiles)
		maxTiles = 4
		got, _, _ := renderPage(d, 1, Options{Scale: 1})
		var diff, n int
		for i := 0; i < len(want.Pix) && i < len(got.Pix); i++ {
			dd := int(want.Pix[i]) - int(got.Pix[i])
			if dd < 0 {
				dd = -dd
			}
			diff += dd
			n++
		}
		maxTiles = 4096
		mean := float64(diff) / float64(n)
		t.Logf("step %v: mean channel difference cached vs replayed: %.3f of 255", step, mean)
		if mean > 6 {
			t.Errorf("step %v: the cached tiling differs from the replayed one by %.2f of 255 on average", step, mean)
		}
	}
}
