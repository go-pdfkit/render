package render

import (
	"encoding/binary"
	"runtime"
	"testing"

	"github.com/go-gfx/gfx/raster"
)

// r16rJBIG2 is the committed 16x8 generic-region stream with the page-info
// segment's width and height (bytes 11..18) rewritten.
func r16rJBIG2(w, h uint32) []byte {
	data := append([]byte(nil), jbig2Ink...)
	binary.BigEndian.PutUint32(data[11:], w)
	binary.BigEndian.PutUint32(data[15:], h)
	return data
}

// The image dictionary says 1x1 and the budget says 4 MiB; the stream's own
// page information says 8000x8000. The decoder allocates that page before
// anything compares it with the dictionary, so the page is read from the
// segment header and a page that is not this image's is never decoded.
func TestR16RJBIG2PageSizeIsNotCharged(t *testing.T) {
	for _, side := range []uint32{16, 2000, 8000} {
		d := jbig2Page(t, r16rJBIG2(side, side), 1, 1, nil)
		var before, after runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&before)
		_, _, _ = renderPage(d, 1, Options{Scale: 1, MaxBytes: 4 << 20})
		runtime.ReadMemStats(&after)
		if got := after.TotalAlloc - before.TotalAlloc; got > 16<<20 {
			t.Errorf("a stream declaring %dx%d, drawn as 1x1 under 4 MiB, allocated %.1f MiB", side, side, float64(got)/(1<<20))
		}
	}
}

// The same bomb through the extraction entry point.
func TestR16RJBIG2PageSizeIsNotChargedImages(t *testing.T) {
	d := jbig2Page(t, r16rJBIG2(8000, 8000), 1, 1, nil)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, _ = Images(d, 1)
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 16<<20 {
		t.Errorf("Images on a declared 8000x8000 page allocated %.1f MiB", float64(got)/(1<<20))
	}
}

// segment writes one segment header and its data.
func jbig2Segment(num uint32, typ byte, assoc4 bool, refs []byte, _ bool, data []byte, length uint32) []byte {
	b := binary.BigEndian.AppendUint32(nil, num)
	flags := typ
	if assoc4 {
		flags |= 0x40
	}
	b = append(b, flags)
	b = append(b, refs...)
	if assoc4 {
		b = append(b, 0, 0, 0, 1)
	} else {
		b = append(b, 1)
	}
	b = binary.BigEndian.AppendUint32(b, length)
	return append(b, data...)
}

func TestJBIG2PageSizeReadsEverySegmentHeaderShape(t *testing.T) {
	page := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 7), 9)
	page = append(page, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0) // the rest of the 19 bytes
	longRefs := func(n int) []byte {
		b := binary.BigEndian.AppendUint32(nil, uint32(n)|7<<29)
		return append(b, make([]byte, (n+8)/8)...)
	}
	filler := jbig2Segment(0, 0, false, []byte{0}, false, []byte{1, 2, 3}, 3)
	cases := []struct {
		name string
		data []byte
		w, h uint32
		ok   bool
	}{
		{"first segment", jbig2Segment(0, 48, false, []byte{0}, false, page, uint32(len(page))), 7, 9, true},
		{"four-byte page association", jbig2Segment(0, 48, true, []byte{0}, false, page, uint32(len(page))), 7, 9, true},
		{"after another segment", append(append([]byte(nil), filler...), jbig2Segment(1, 48, false, []byte{0}, false, page, uint32(len(page)))...), 7, 9, true},
		{"one-byte referred numbers", jbig2Segment(200, 48, false, []byte{2 << 5, 1, 2}, false, page, uint32(len(page))), 7, 9, true},
		{"two-byte referred numbers", jbig2Segment(300, 48, false, []byte{1 << 5, 1, 2}, false, page, uint32(len(page))), 7, 9, true},
		{"four-byte referred numbers", jbig2Segment(70000, 48, false, []byte{1 << 5, 0, 0, 0, 1}, false, page, uint32(len(page))), 7, 9, true},
		{"long-form referred count", jbig2Segment(0, 48, false, append(longRefs(9), make([]byte, 9)...), false, page, uint32(len(page))), 7, 9, true},
		{"empty", nil, 0, 0, false},
		{"cut inside the header", filler[:5], 0, 0, false},
		{"cut inside the long count", jbig2Segment(0, 48, false, []byte{7 << 5, 0}, false, nil, 0)[:7], 0, 0, false},
		{"absurd long count", jbig2Segment(0, 48, false, []byte{0xff, 0xff, 0xff, 0xff}, false, page, 11), 0, 0, false},
		{"cut before the length", filler[:9], 0, 0, false},
		{"page information too short", jbig2Segment(0, 48, false, []byte{0}, false, page[:4], 4), 0, 0, false},
		{"page information cut", jbig2Segment(0, 48, false, []byte{0}, false, page[:4], 19), 0, 0, false},
		{"unknown segment length", jbig2Segment(0, 38, false, []byte{0}, false, nil, 0xffffffff), 0, 0, false},
		{"segment longer than the stream", jbig2Segment(0, 0, false, []byte{0}, false, []byte{1}, 99), 0, 0, false},
	}
	for _, c := range cases {
		var w, h uint32
		var ok bool
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("%s: jbig2PageSize panicked: %v", c.name, r)
				}
			}()
			w, h, ok = jbig2PageSize(c.data)
		}()
		if w != c.w || h != c.h || ok != c.ok {
			t.Errorf("%s: jbig2PageSize = %d, %d, %v; want %d, %d, %v", c.name, w, h, ok, c.w, c.h, c.ok)
		}
	}
}

// A stream with no page information in its first segments is not walked for
// ever.
func TestJBIG2PageSizeStopsAfterTheSegmentsItPeeks(t *testing.T) {
	var data []byte
	for i := 0; i <= maxJBIG2SegmentsPeeked; i++ {
		data = append(data, jbig2Segment(uint32(i), 0, false, []byte{0}, false, nil, 0)...)
	}
	data = append(data, r16rJBIG2(7, 9)...)
	if _, _, ok := jbig2PageSize(data); ok {
		t.Error("a page-information segment behind the peeked headers was found")
	}
}

// A stream whose page is the dictionary's size in one dimension only is not
// decoded either.
func TestAJBIG2PageOfAnotherHeightIsNotDecoded(t *testing.T) {
	restore := jbig2Decode
	defer func() { jbig2Decode = restore }()
	called := false
	jbig2Decode = func(data, globals []byte) (*raster.Image, error) {
		called = true
		return restore(data, globals)
	}
	for _, c := range [][2]uint32{{16, 9}, {17, 8}} {
		Page(jbig2Page(t, r16rJBIG2(c[0], c[1]), 16, 8, nil), 1, Options{Scale: 1})
	}
	if called {
		t.Error("a stream declaring another page size reached the decoder")
	}
}

// A stream whose page information names the dictionary's size, but whose
// decoder answers with a picture of another size, is not this image either:
// the sample loop would index the wrong picture.
func TestAJBIG2DecoderAnswerOfAnotherSizeIsNotDrawn(t *testing.T) {
	restore := jbig2Decode
	defer func() { jbig2Decode = restore }()
	jbig2Decode = func(data, globals []byte) (*raster.Image, error) {
		return &raster.Image{W: 8, H: 8, Pix: make([]byte, 8*8*4)}, nil
	}
	d := jbig2Page(t, jbig2Ink, 16, 8, nil)
	img, err := Page(d, 1, Options{Scale: 1})
	if err != nil {
		t.Fatal(err)
	}
	if ink := inked(img); ink != 0 {
		t.Errorf("%d pixels drawn from a picture of the wrong size", ink)
	}
}

// rowBytes*height is what the sample loops multiply by y; it must fit an int on
// a 32-bit platform whatever the dictionary says.
func TestRowsFitAnInt32(t *testing.T) {
	for _, c := range []struct {
		rowBytes int64
		h        int
		want     bool
	}{{16, 1 << 26, true}, {32, 1 << 26, false}, {1, maxSampleSpan, true}, {1, maxSampleSpan + 1, false}, {1 << 31 >> 1, 4, false}} {
		if got := rowsFit(c.rowBytes, c.h); got != c.want {
			t.Errorf("rowsFit(%d, %d) = %v, want %v", c.rowBytes, c.h, got, c.want)
		}
	}
}
