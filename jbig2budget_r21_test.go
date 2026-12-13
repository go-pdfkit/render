package render

import (
	"bytes"
	"encoding/binary"
	"errors"
	"runtime"
	"testing"

	"github.com/go-gfx/gfx/raster"
	"github.com/go-pdfkit/reader"
)

// r21Draws is a page that draws one 1x1 JBIG2 picture, with the given globals,
// as many times as asked: every draw decodes it again.
func r21Draws(t *testing.T, data, globals []byte, draws int) *reader.Document {
	t.Helper()
	wr := reader.NewWriter("1.7")
	pagesRef := wr.Reserve()
	parms := reader.Dict{}
	if globals != nil {
		parms["JBIG2Globals"] = wr.Add(&reader.Stream{Dict: reader.Dict{}, Raw: globals})
	}
	img := wr.Add(&reader.Stream{Dict: reader.Dict{
		"Type": reader.Name("XObject"), "Subtype": reader.Name("Image"),
		"Width": reader.Integer(1), "Height": reader.Integer(1),
		"ColorSpace": reader.Name("DeviceGray"), "BitsPerComponent": reader.Integer(1),
		"Filter":      reader.Name("JBIG2Decode"),
		"DecodeParms": parms,
	}, Raw: data})
	var content bytes.Buffer
	for i := 0; i < draws; i++ {
		content.WriteString("q 16 0 0 8 0 0 cm /S Do Q\n")
	}
	pageRef := wr.Add(reader.Dict{"Type": reader.Name("Page"), "Parent": pagesRef,
		"MediaBox":  nums(0, 0, 16, 8),
		"Resources": reader.Dict{"XObject": reader.Dict{"S": img}},
		"Contents":  wr.Add(&reader.Stream{Dict: reader.Dict{}, Raw: content.Bytes()})})
	wr.Put(pagesRef, reader.Dict{"Type": reader.Name("Pages"),
		"Kids": reader.Array{pageRef}, "Count": reader.Integer(1)})
	out, err := wr.Finish(reader.Dict{"Root": wr.Add(reader.Dict{
		"Type": reader.Name("Catalog"), "Pages": pagesRef})})
	if err != nil {
		t.Fatal(err)
	}
	d, err := reader.Open(out)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// r21Render renders d under the limit and says how many bytes were allocated.
func r21Render(d *reader.Document, limit int64) (uint64, error) {
	runtime.GC()
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	_, _, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: limit})
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc, err
}

// A segment of data length 0xffffffff is one the codec keeps parsing past, of
// ANY type, so a walk that stopped there priced less than the codec made: a
// 105-byte stream under a 4 MiB limit allocated 312.9 MiB (round 21). None is
// admitted, and none is decoded.
func TestAnUnknownLengthSegmentIsRefusedBeforeTheCodecSeesIt(t *testing.T) {
	first := r17PageInfo(0, 1, 1)
	unk := append([]byte(nil), first...)
	binary.BigEndian.PutUint32(unk[len(unk)-19-4:], 0xffffffff)
	withPad := append(append([]byte(nil), unk...), 0, 0, 0, 0)
	streams := map[string][]byte{
		"page-information of unknown length, then a big region": append(append([]byte(nil), withPad...), r17Region(8000, 8000)...),
		"then a big page and a big region":                      append(append(append([]byte(nil), withPad...), r17PageInfo(1, 8000, 8000)...), r17Region(8000, 8000)...),
		"a symbol dictionary of unknown length":                 append(append([]byte(nil), r17PageInfo(0, 1, 1)...), jbig2Segment(1, 0, false, []byte{0}, false, nil, 0xffffffff)...),
	}
	for name, data := range streams {
		if ok, big := jbig2Admits(data, 1, 1, 4<<20, true); ok || big {
			t.Errorf("%s: jbig2Admits = %v, %v, want a refusal that is not for size", name, ok, big)
		}
		if ok, _ := jbig2Admits(data, 1, 1, 0, false); ok {
			t.Errorf("%s: admitted as globals", name)
		}
		got, _ := r21Render(jbig2Page(t, data, 1, 1, nil), 4<<20)
		if got > 16<<20 {
			t.Errorf("%s: %d bytes allocated under a 4 MiB limit", name, got)
		}
	}
}

// Globals are decoded again at every draw, and the codec makes about 128 KiB of
// garbage for each segment of them, which nothing the account holds shows. N
// draws are charged to the page: 917 bytes of globals cost 501 MiB, and 2 558
// bytes drawn 64 times 32 GiB, with no error (round 21).
func TestGlobalsOfManySegmentsAreChargedOnEveryDraw(t *testing.T) {
	const limit = 32 << 20
	data := append(r17PageInfo(0, 1, 1), r17Region(1, 1)...)
	// 100 empty segments of eleven zero bytes each: about 16 MiB priced, which
	// a limit of 32 MiB holds once.
	globals := make([]byte, 100*11)
	if _, err := r21Render(r21Draws(t, data, globals, 1), limit); err != nil {
		t.Fatalf("one draw of 100 segments: err = %v", err)
	}
	got, err := r21Render(r21Draws(t, data, globals, 64), limit)
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("64 draws: err = %v, want ErrTooLarge", err)
	}
	if bound := uint64(jbig2SpendFactor*limit + 32<<20); got > bound {
		t.Errorf("64 draws allocated %d bytes, want at most %d", got, bound)
	}
	// Once the page is over its share, the codec is not run again: the decodes
	// that happen are those the sum of the prices allows, and no more.
	_, _, own := jbig2Priced(data, 1, 1, 0, true, 0)
	_, _, cost := jbig2Priced(globals, 1, 1, 0, false, own)
	calls := 0
	saved := jbig2Decode
	jbig2Decode = func(d, g []byte) (*raster.Image, error) {
		calls++
		return saved(d, g)
	}
	defer func() { jbig2Decode = saved }()
	if _, err = r21Render(r21Draws(t, data, globals, 64), limit); !errors.Is(err, ErrTooLarge) {
		t.Errorf("64 counted draws: err = %v", err)
	}
	if want := int(jbig2SpendFactor * limit / cost); calls == 0 || calls > want {
		t.Errorf("the codec ran %d times, want between 1 and %d", calls, want)
	}
	jbig2Decode = saved
	// 4 000 segments in one decode are refused at the first draw.
	got, err = r21Render(r21Draws(t, data, make([]byte, 4000*11), 64), limit)
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("4000 segments: err = %v, want ErrTooLarge", err)
	}
	if got > 64<<20 {
		t.Errorf("4000 segments allocated %d bytes under a 32 MiB limit", got)
	}
}

// Globals have no page to find, so the walk's only stop is the segment count:
// 4 097 headers are refused for what they are, not for size.
func TestGlobalsPastTheSegmentCountAreRefused(t *testing.T) {
	if ok, big := jbig2Admits(make([]byte, (maxJBIG2Segments-1)*11), 1, 1, 0, false); !ok || big {
		t.Errorf("%d segments: ok=%v big=%v, want admitted", maxJBIG2Segments-1, ok, big)
	}
	if ok, big := jbig2Admits(make([]byte, (maxJBIG2Segments+1)*11), 1, 1, 0, false); ok || big {
		t.Errorf("%d segments: ok=%v big=%v, want a plain refusal", maxJBIG2Segments+1, ok, big)
	}
}

// A price saturates rather than wraps: the account of a stream is a sum.
func TestAPriceSaturates(t *testing.T) {
	huge := bytes.Repeat([]byte{0xff}, 8)
	data := append(r17PageInfo(0, 1, 1), jbig2Segment(1, 38, false, []byte{0}, false, huge, uint32(len(huge)))...)
	ok, big, cost := jbig2Priced(data, 1, 1, 0, true, 0)
	if !ok || big || cost != jbig2MaxCost {
		t.Errorf("a region of 2^32 by 2^32: ok=%v big=%v cost=%d, want ok at the cap %d", ok, big, cost, jbig2MaxCost)
	}
	if _, _, cost = jbig2Priced(data, 1, 1, 0, true, jbig2MaxCost-1); cost != jbig2MaxCost {
		t.Errorf("a price added to a base near the cap: cost = %d", cost)
	}
	if ok, big, _ := jbig2Priced(data, 1, 1, 1<<20, true, 0); ok || !big {
		t.Errorf("under a limit: ok=%v big=%v, want a refusal for size", ok, big)
	}
	if ok, big, _ := jbig2Priced(r17PageInfo(0, 1, 1), 1, 1, 1<<20, true, 1<<20-1); ok || !big {
		t.Errorf("a base that leaves no room: ok=%v big=%v", ok, big)
	}
}
