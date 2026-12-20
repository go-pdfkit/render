package render

import (
	"bytes"
	"compress/zlib"
	"errors"
	"testing"

	"github.com/go-gfx/gfx/raster"
	"github.com/go-pdfkit/reader"
)

// globalsOf is a FlateDecode stream that inflates to n zero bytes.
func globalsOf(t *testing.T, n int) *reader.Stream {
	t.Helper()
	var b bytes.Buffer
	zw := zlib.NewWriter(&b)
	if _, err := zw.Write(make([]byte, n)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return &reader.Stream{Dict: reader.Dict{"Filter": reader.Name("FlateDecode")}, Raw: b.Bytes()}
}

func TestJBIG2GlobalsTheReaderRefusesRefuseThePage(t *testing.T) {
	data := append(r17PageInfo(0, 1, 1), r17Region(1, 1)...)
	g := globalsOf(t, 64<<20)
	parms := reader.Dict{"DecodeParms": reader.Dict{"JBIG2Globals": g}}
	opts := Options{Scale: 1, MaxBytes: 4 << 20}

	_, _, err := renderPage(jbig2Page(t, data, 1, 1, parms), 1, opts)
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Page: globals the reader refused to inflate gave %v, want ErrTooLarge", err)
	}
	if _, err := Images(jbig2Page(t, data, 1, 1, parms), 1); err == nil {
		t.Fatal("Images: globals the reader refused to inflate gave no error")
	}
}

func TestJBIG2GlobalsPastTheSegmentWalkAreNotDecoded(t *testing.T) {
	data := append(r17PageInfo(0, 1, 1), r17Region(1, 1)...)
	var globals []byte
	for i := 0; i < maxJBIG2Segments; i++ {
		globals = append(globals, jbig2Segment(uint32(i+10), 0, false, []byte{0}, false, nil, 0)...)
	}
	// What the walk cannot reach, the decoder would: it is not handed over.
	globals = append(globals, r17PageInfo(5, 8000, 8000)...)
	if ok, _ := jbig2Admits(globals, 1, 1, 4<<20, false); ok {
		t.Fatal("globals whose walk spent its segments were admitted")
	}
	decoded := false
	was := jbig2Decode
	jbig2Decode = func(d, g []byte) (*raster.Image, error) {
		decoded = true
		return was(d, g)
	}
	defer func() { jbig2Decode = was }()
	_, _, _ = renderPage(jbig2Page(t, data, 1, 1, reader.Dict{"DecodeParms": reader.Dict{
		"JBIG2Globals": &reader.Stream{Dict: reader.Dict{}, Raw: globals}}}), 1,
		Options{Scale: 1, MaxBytes: 4 << 20})
	if decoded {
		t.Fatal("the decoder was handed segments the walk never priced")
	}
}
