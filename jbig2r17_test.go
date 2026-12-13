package render

import (
	"encoding/binary"
	"runtime"
	"testing"

	"github.com/go-pdfkit/reader"
)

func r17PageInfo(num uint32, w, h uint32) []byte {
	page := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, w), h)
	page = append(page, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0)
	return jbig2Segment(num, 48, false, []byte{0}, false, page, uint32(len(page)))
}

// the generic region segment of jbig2Ink with its region size rewritten.
func r17Region(w, h uint32) []byte {
	seg := append([]byte(nil), jbig2Ink[30:]...)
	binary.BigEndian.PutUint32(seg[11:], w)
	binary.BigEndian.PutUint32(seg[15:], h)
	return seg
}

func r17Measure(t *testing.T, name string, d *reader.Document, in int) uint64 {
	t.Helper()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: 4 << 20})
	runtime.ReadMemStats(&after)
	var peak int64
	if r != nil {
		peak = r.mem.peak
	}
	got := after.TotalAlloc - before.TotalAlloc
	t.Logf("%s: stream %d bytes, MaxBytes 4 MiB: err=%v account peak=%d TotalAlloc=%.1f MiB", name, in, err, peak, float64(got)/(1<<20))
	return got
}

// A second page-information segment after a first one that matches the dictionary.
func TestR17JBIG2SecondPageInfo(t *testing.T) {
	data := append(r17PageInfo(0, 1, 1), r17PageInfo(2, 8000, 8000)...)
	data = append(data, r17Region(16, 8)...)
	if got := r17Measure(t, "second page-info 8000x8000", jbig2Page(t, data, 1, 1, nil), len(data)); got > 16<<20 {
		t.Errorf("allocated %.1f MiB", float64(got)/(1<<20))
	}
}

// A region far larger than the (matching) page.
func TestR17JBIG2RegionLargerThanPage(t *testing.T) {
	for _, side := range []uint32{8000, 16000} {
		data := append(r17PageInfo(0, 1, 1), r17Region(side, side)...)
		if got := r17Measure(t, "region larger than page", jbig2Page(t, data, 1, 1, nil), len(data)); got > 16<<20 {
			t.Errorf("region %d: allocated %.1f MiB", side, float64(got)/(1<<20))
		}
	}
}

// Page information in the globals stream.
func TestR17JBIG2PageInfoInGlobals(t *testing.T) {
	data := append(r17PageInfo(0, 1, 1), r17Region(1, 1)...)
	globals := r17PageInfo(5, 8000, 8000)
	d := jbig2Page(t, data, 1, 1, reader.Dict{"DecodeParms": reader.Dict{
		"JBIG2Globals": &reader.Stream{Dict: reader.Dict{}, Raw: globals}}})
	if got := r17Measure(t, "page-info in globals", d, len(data)+len(globals)); got > 16<<20 {
		t.Errorf("allocated %.1f MiB", float64(got)/(1<<20))
	}
}

// The dictionary and the stream agree on a size the budget cannot hold.
func TestR17JBIG2MatchingButOverBudget(t *testing.T) {
	for _, side := range []uint32{2000, 8000} {
		data := r16rJBIG2(side, side)
		if got := r17Measure(t, "matching size over budget", jbig2Page(t, data, int(side), int(side), nil), len(data)); got > 16<<20 {
			t.Errorf("side %d: allocated %.1f MiB under a 4 MiB budget", side, float64(got)/(1<<20))
		}
	}
}

// jbig2Admits reads the whole stream: every refusal it makes, by name.
func TestR17JBIG2Admits(t *testing.T) {
	ok1 := append(r17PageInfo(0, 1, 1), r17Region(1, 1)...)
	cases := []struct {
		name    string
		data    []byte
		need    bool
		room    int64
		want    bool
		w, h    int
		comment string
	}{
		{"matching", ok1, true, 0, true, 1, 1, ""},
		{"matching with room", ok1, true, 1 << 20, true, 1, 1, ""},
		{"no page-info", r17Region(1, 1), true, 0, false, 1, 1, "needed"},
		{"no page-info in globals", r17Region(1, 1), false, 0, true, 1, 1, "not needed"},
		{"empty globals", nil, false, 0, true, 1, 1, ""},
		{"empty stream", nil, true, 0, false, 1, 1, "no page"},
		{"second page differs", append(r17PageInfo(0, 1, 1), r17PageInfo(1, 2, 2)...), true, 0, false, 1, 1, ""},
		{"short page-info", jbig2Segment(0, 48, false, []byte{0}, false, []byte{1, 2, 3}, 3), true, 0, false, 1, 1, ""},
		{"short region", append(r17PageInfo(0, 1, 1), jbig2Segment(1, 38, false, []byte{0}, false, []byte{1, 2, 3}, 3)...), true, 0, false, 1, 1, ""},
		{"big region", append(r17PageInfo(0, 1, 1), r17Region(8000, 8000)...), true, 4 << 20, false, 1, 1, ""},
		{"big page", r17PageInfo(0, 8000, 8000), true, 4 << 20, false, 8000, 8000, ""},
		{"image over room", ok1, true, 3, false, 1, 1, "4 bytes a pixel"},
		{"big dictionary, no segments", nil, false, 4 << 20, false, 8000, 8000, "the image itself"},
		{"cut header", append(append([]byte(nil), ok1...), 1, 2, 3), true, 0, false, 1, 1, "trailing junk"},
		{"cut length", append(append([]byte(nil), ok1...), 0, 0, 0, 9, 38, 0, 1, 0), true, 0, false, 1, 1, ""},
		{"segment past the end", append(append([]byte(nil), ok1...), 0, 0, 0, 9, 0, 0, 1, 0xff, 0xff, 0xff, 0xff), true, 0, false, 1, 1, "unknown length: refused outright (R21)"},
	}
	for _, c := range cases {
		got, big := jbig2Admits(c.data, c.w, c.h, c.room, c.need)
		if got != c.want {
			t.Errorf("%s: jbig2Admits = %v, want %v (%s)", c.name, got, c.want, c.comment)
		}
		// Only a refusal for size says so: the page is then refused as a whole.
		wantBig := c.name == "big region" || c.name == "big page" || c.name == "image over room" || c.name == "big dictionary, no segments"
		if big != wantBig {
			t.Errorf("%s: big = %v, want %v", c.name, big, wantBig)
		}
	}
}

// A globals stream is read as far as it goes: bytes that are no segments are
// the decoder's to refuse, and a region in it is still priced.
func TestR17JBIG2GlobalsNeedNotEndCleanly(t *testing.T) {
	if ok, _ := jbig2Admits([]byte("shared segments"), 1, 1, 0, false); !ok {
		t.Error("globals that are not segments were refused by the walk")
	}
	if ok, big := jbig2Admits(append(r17Region(8000, 8000), 1, 2, 3), 1, 1, 4<<20, false); ok || !big {
		t.Errorf("a big region in globals: ok=%v big=%v", ok, big)
	}
}

// A stream of more segments than the walk allows is refused, not read in part.
func TestR17JBIG2TooManySegments(t *testing.T) {
	data := r17PageInfo(0, 1, 1)
	for i := 0; i < maxJBIG2Segments; i++ {
		data = append(data, jbig2Segment(uint32(i+1), 0, false, []byte{0}, false, nil, 0)...)
	}
	if ok, _ := jbig2Admits(data, 1, 1, 0, true); ok {
		t.Error("a stream of more than maxJBIG2Segments segments was admitted")
	}
}
