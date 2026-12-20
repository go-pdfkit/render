package render

// A picture is charged to the account at the size it really is, as it is made:
// the decoded stream, the pixels it keeps, each mask at ITS dimensions and a
// codec's grid at the size its own header gives. The first version reserved
// twice the dictionary's width and height, once, before decoding, which a file
// could undercount three ways (review round 4, findings on mem.go:208 and
// image.go:856).

import (
	"bytes"
	"compress/zlib"
	"errors"
	"image"
	"image/jpeg"
	"testing"

	"github.com/go-pdfkit/reader"
)

const drawIm1 = "q 100 0 0 100 0 0 cm /Im1 Do Q"

func imagePage(t *testing.T, pic func(w *reader.Writer) reader.Object) *reader.Document {
	t.Helper()
	return shadedPage(t, drawIm1, func(w *reader.Writer) reader.Dict {
		return reader.Dict{"XObject": reader.Dict{"Im1": pic(w)}}
	})
}

// accountedPeak draws d with an account too large to matter and says what the
// picture held at its most, then checks the account is exact: one byte less is
// refused, and the peak itself is not.
func accountedPeak(t *testing.T, d *reader.Document, want int64) {
	t.Helper()
	_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: 1 << 30})
	if err != nil {
		t.Fatalf("a large account refused it: %v", err)
	}
	if r.mem.peak != want {
		t.Errorf("the picture held %d bytes at its most, want %d", r.mem.peak, want)
	}
	if r.mem.used != 0 || r.mem.under {
		t.Errorf("%d bytes still held at the end (given back more than held: %v)", r.mem.used, r.mem.under)
	}
	if _, _, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: want - 1}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("an account one byte short of %d: err = %v", want, err)
	}
	if _, _, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: want}); err != nil {
		t.Errorf("an account of exactly %d: err = %v", want, err)
	}
}

// A soft mask is read into a grid of its own size, and the dictionary of the
// picture that names it says nothing about it: a 1 by 1 picture may name a mask
// of any size.
func TestAMaskIsChargedAtItsOwnSize(t *testing.T) {
	d := imagePage(t, func(w *reader.Writer) reader.Object {
		mask := w.Add(sr4Image(100, 100, "DeviceGray", 1, nil))
		return w.Add(sr4Image(1, 1, "DeviceGray", 1, reader.Dict{"SMask": mask}))
	})
	// The picture: one byte of data, four of pixels. The mask: 10 000 of data and
	// the one byte a pixel a picture with no mask of its own is held at.
	accountedPeak(t, d, 5+10000+10000)
}

// Three components are four bytes a pixel once held, and were reserved one.
func TestAnRGBPictureIsChargedAtFourBytesAPixel(t *testing.T) {
	d := imagePage(t, func(w *reader.Writer) reader.Object {
		return w.Add(sr4Image(100, 100, "DeviceRGB", 3, nil))
	})
	accountedPeak(t, d, 30000+40000)
}

// The bytes a filter chain produces are held as well as the pixels made of them,
// and a Flate stream is held at what it inflates to.
func TestTheDecodedStreamIsCharged(t *testing.T) {
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	if _, err := zw.Write(make([]byte, 10000)); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	d := imagePage(t, func(w *reader.Writer) reader.Object {
		pic := sr4Image(100, 100, "DeviceGray", 1, reader.Dict{"Filter": reader.Name("FlateDecode")})
		pic.Raw = z.Bytes()
		return w.Add(pic)
	})
	accountedPeak(t, d, 10000+10000)
}

// A stream that is held is refused when it does not fit, before its pixels are
// made: nothing of the picture is allocated against an account that is gone.
func TestADecodedStreamTheAccountCannotHoldIsRefused(t *testing.T) {
	d := imagePage(t, func(w *reader.Writer) reader.Object {
		return w.Add(sr4Image(100, 100, "DeviceGray", 1, nil))
	})
	if _, _, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: 100}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("10 000 bytes of stream in an account of 100: err = %v", err)
	}
}

// A stencil is one bit a pixel on file and four in memory.
func TestAStencilIsChargedAtFourBytesAPixel(t *testing.T) {
	d := imagePage(t, func(w *reader.Writer) reader.Object {
		return w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("XObject"), "Subtype": reader.Name("Image"),
			"Width": reader.Integer(64), "Height": reader.Integer(64),
			"BitsPerComponent": reader.Integer(1), "ImageMask": reader.Bool(true),
		}, Raw: make([]byte, 512)})
	})
	accountedPeak(t, d, 512+64*64*4)
}

// A JBIG2 stream is held, and so is what it decodes to.
func TestAJBIG2PictureIsChargedForTheStreamAndWhatItDecodesTo(t *testing.T) {
	d := jbig2Page(t, jbig2Ink, 16, 8, nil)
	// The stream and the decoder's page at four bytes a pixel while it runs (R17:
	// a 71-byte stream cost 320 MiB under a 4 MiB account), which is more than
	// the 16 bytes of a 16 by 8 bitmap and the pixels at one byte each that follow.
	// The walk also prices what the codec makes of each segment (jbig2SegmentFloor),
	// which is more than the account holds at any moment, so the exact-account
	// checks of accountedPeak do not apply: the peak is read from a large account.
	_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: 1 << 30})
	if err != nil {
		t.Fatal(err)
	}
	if want := int64(len(jbig2Ink)) + 4*16*8; r.mem.peak != want {
		t.Errorf("the picture held %d bytes at its most, want %d", r.mem.peak, want)
	}
	// An account that holds the stream and not the bitmap refuses at the bitmap.
	_, _, err = renderPage(d, 1, Options{Scale: 1, MaxBytes: int64(len(jbig2Ink)) + 15})
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v", err)
	}
}

// A JPEG whose frame header says more than the dictionary: image/jpeg allocates
// for the header, so the header is what is charged.
func TestAJPEGIsChargedAtTheSizeItsHeaderSays(t *testing.T) {
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	data := buf.Bytes()
	at := bytes.Index(data, []byte{0xFF, 0xC0})
	if at < 0 {
		t.Fatal("no SOF0 in the JPEG")
	}
	side := 1000
	data[at+5], data[at+6] = byte(side>>8), byte(side)
	data[at+7], data[at+8] = byte(side>>8), byte(side)
	d := imagePage(t, func(w *reader.Writer) reader.Object {
		return w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("XObject"), "Subtype": reader.Name("Image"),
			"Width": reader.Integer(1), "Height": reader.Integer(1),
			"BitsPerComponent": reader.Integer(8), "ColorSpace": reader.Name("DeviceRGB"),
			"Filter": reader.Name("DCTDecode"),
		}, Raw: data})
	})
	_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: 1 << 20})
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("a 1000 by 1000 header in a 1 by 1 dictionary, 1 MiB account: err = %v, peak %d", err, r.mem.peak)
	}
}

// The same for a JPEG 2000 codestream, whose grey form is held at less.
func TestAJPXCodestreamIsChargedAtTheSizeItsHeaderSays(t *testing.T) {
	for _, grey := range []bool{false, true} {
		was := jpxSize
		jpxSize = func([]byte) (int, int, bool) { return 1000, 1000, grey }
		d := jpxPage(t, jpxImage(t, 32, 32), 32, 32)
		_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: 4 << 20})
		jpxSize = was
		// 1000 by 1000 at eight bytes is past 4 MiB and at two is not.
		if got := errors.Is(err, ErrTooLarge); got == grey {
			t.Errorf("grey=%v: err = %v, peak %d", grey, err, r.mem.peak)
		}
	}
}

// A picture drawn twice is charged twice in turn, not twice at once: what it
// held is given back when it is on the page.
func TestAPictureGivesBackWhatItHeld(t *testing.T) {
	pic := func(w *reader.Writer) reader.Object { return w.Add(sr4Image(100, 100, "DeviceRGB", 3, nil)) }
	one := imagePage(t, pic)
	two := shadedPage(t, drawIm1+drawIm1, func(w *reader.Writer) reader.Dict {
		return reader.Dict{"XObject": reader.Dict{"Im1": pic(w)}}
	})
	_, r1, _ := renderPage(one, 1, Options{Scale: 1})
	_, r2, err := renderPage(two, 1, Options{Scale: 1})
	if err != nil || r2.mem.peak != r1.mem.peak || r2.mem.used != 0 {
		t.Errorf("one draw peaked at %d, two at %d (err %v, %d still held)", r1.mem.peak, r2.mem.peak, err, r2.mem.used)
	}
}
