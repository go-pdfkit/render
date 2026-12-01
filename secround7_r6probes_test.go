package render

// The probes of security-review round 6, kept as tests. Each was red on the
// code of v0.x before round 7 and is green after it. The first two are the
// round-5 probe adapted to two other holders of decoded content, at reduced
// size and judged by counts: round 7 decodes a stream once per page and
// charges that copy. The third is Images tokenising a whole content stream into
// a slice; the fourth asks whether a function of 62 inputs is ACCEPTED.

import (
	"bytes"
	"compress/zlib"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/go-pdfkit/reader"
)

func r6deflate(b []byte) []byte {
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(b)
	zw.Close()
	return z.Bytes()
}

func r6live() uint64 {
	var m runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// r6worst draws page 1 and returns the highest live heap above the baseline
// seen at any reservation, with the account's own peak.
func r6worst(t *testing.T, d *reader.Document, limit int64) (worst uint64, peak int64, err error) {
	base := r6live()
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	drawHook = func(r *renderer) {
		r.mem.probe = func(int, int64) {
			if h := r6live(); h > base && h-base > worst {
				worst = h - base
			}
		}
	}
	_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: limit, MaxDuration: 60 * time.Second})
	return worst, r.mem.peak, err
}

// Every scn in the Pattern space decodes the tiling pattern again and the copy
// lives in the graphics state; q keeps the state. Sixty levels, one copy each.
func TestR6PatternContentHeldInSavedStates(t *testing.T) {
	const limit = 2 << 20
	const pad = 1 << 20
	const levels = 60
	cell := r6deflate(append([]byte("0 0 1 1 re f "), bytes.Repeat([]byte(" "), pad)...))
	body := "/Pattern cs " + strings.Repeat("/P0 scn q ", levels) + "0 0 10 10 re W n 0 0 5 5 re W n"
	d := flatePage(t, []byte(body), func(w *reader.Writer) reader.Dict {
		p := w.Add(&reader.Stream{Dict: reader.Dict{"Type": reader.Name("Pattern"),
			"PatternType": reader.Integer(1), "PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
			"Filter": reader.Name("FlateDecode"),
			"BBox":   reader.Array{reader.Integer(0), reader.Integer(0), reader.Integer(10), reader.Integer(10)},
			"XStep":  reader.Integer(10), "YStep": reader.Integer(10)},
			Raw: cell})
		return reader.Dict{"Pattern": reader.Dict{"P0": p}}
	})
	worst, peak, err := r6worst(t, d, limit)
	t.Logf("err=%v account peak=%d live heap above baseline=%d (%.1f times MaxBytes %d)",
		err, peak, worst, float64(worst)/limit, limit)
	if worst > 4*limit {
		t.Errorf("UNCHARGED: %d bytes live under a %d byte MaxBytes while the account peaked at %d", worst, limit, peak)
	}
}

// A stitching function names its parts; each part that is a sampled function
// decodes its table again, and all of them live while the shading does.
func TestR6FunctionTablesHeldNotReserved(t *testing.T) {
	const limit = 2 << 20
	const pad = 1 << 20
	const parts = 40
	table := r6deflate(make([]byte, pad))
	d := flatePage(t, []byte("/Sh0 sh"), func(w *reader.Writer) reader.Dict {
		fn := w.Add(&reader.Stream{Dict: reader.Dict{"FunctionType": reader.Integer(0),
			"Domain": reader.Array{reader.Integer(0), reader.Integer(1)},
			"Range":  reader.Array{reader.Integer(0), reader.Integer(1)},
			"Size":   reader.Array{reader.Integer(2)}, "BitsPerSample": reader.Integer(8),
			"Filter": reader.Name("FlateDecode")}, Raw: table})
		var fns, bounds, encode reader.Array
		for i := 0; i < parts; i++ {
			fns = append(fns, fn)
			if i > 0 {
				bounds = append(bounds, reader.Integer(i))
			}
			encode = append(encode, reader.Integer(0), reader.Integer(1))
		}
		stitch := reader.Dict{"FunctionType": reader.Integer(3),
			"Domain":    reader.Array{reader.Integer(0), reader.Integer(parts)},
			"Functions": fns, "Bounds": bounds, "Encode": encode}
		sh := reader.Dict{"ShadingType": reader.Integer(2), "ColorSpace": reader.Name("DeviceGray"),
			"Coords":   reader.Array{reader.Integer(0), reader.Integer(0), reader.Integer(100), reader.Integer(0)},
			"Domain":   reader.Array{reader.Integer(0), reader.Integer(parts)},
			"Function": stitch}
		return reader.Dict{"Shading": reader.Dict{"Sh0": sh}}
	})
	worst, peak, err := r6worst(t, d, limit)
	t.Logf("err=%v account peak=%d live heap above baseline=%d (%.1f times MaxBytes %d)",
		err, peak, worst, float64(worst)/limit, limit)
	if worst > 4*limit {
		t.Errorf("UNCHARGED: %d bytes live under a %d byte MaxBytes while the account peaked at %d", worst, limit, peak)
	}
}

// Images tokenises a whole content stream into a slice before it walks it, and
// an Operation is 64 bytes whatever the two bytes that wrote it. Reduced size:
// one mebibyte of content under a four-mebibyte account.
func TestR6ImagesHoldsEveryOperationUncharged(t *testing.T) {
	defer func(v int64) { imagesMaxBytes = v }(imagesMaxBytes)
	imagesMaxBytes = 4 << 20
	content := bytes.Repeat([]byte("n "), 512<<10)
	d := flatePage(t, content, nil)
	var a, b runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&a)
	_, err := Images(d, 1)
	runtime.ReadMemStats(&b)
	got := b.TotalAlloc - a.TotalAlloc
	t.Logf("err=%v: %d content bytes, %d bytes allocated under a %d byte account (%.1f times)",
		err, len(content), got, imagesMaxBytes, float64(got)/float64(imagesMaxBytes))
	if got > 4*uint64(imagesMaxBytes) {
		t.Errorf("UNCHARGED: %d bytes allocated for %d bytes of content, account %d", got, len(content), imagesMaxBytes)
	}
}

// A sampled function of m inputs is evaluated over the 1<<m corners of a cell
// (funckinds.go, eval). This asks only whether one of 62 inputs is ACCEPTED;
// it is never evaluated here.
func TestR6SampledFunctionOfManyInputsIsAccepted(t *testing.T) {
	const inputs = 62
	d := flatePage(t, []byte("0 0 1 1 re f"), nil)
	_, r, err := renderPage(d, 1, Options{Scale: 1})
	if err != nil || r == nil {
		t.Fatalf("the page did not draw: %v", err)
	}
	var domain, size reader.Array
	for i := 0; i < inputs; i++ {
		domain = append(domain, reader.Integer(0), reader.Integer(1))
		size = append(size, reader.Integer(1))
	}
	fn := &reader.Stream{Dict: reader.Dict{"FunctionType": reader.Integer(0),
		"Domain": domain, "Range": reader.Array{reader.Integer(0), reader.Integer(1)},
		"Size": size, "BitsPerSample": reader.Integer(8)}, Raw: []byte{0}}
	f := r.readFunction(fn, 0)
	s, ok := f.(*sampledFn)
	if !ok {
		t.Logf("refused: %T", f)
		return
	}
	t.Errorf("ACCEPTED: a sampled function of %d inputs; one eval walks 1<<%d corners with no clock in the loop", len(s.size), len(s.size))
}

// The most inputs a sampled function may declare is accepted, and one
// evaluation of it is bounded by corners (not 1<<32) and answers to the page's
// clock: with the deadline already past, it stops at the first charge.
func TestR7SampledFunctionOfManyInputsIsBoundedAndTimed(t *testing.T) {
	d := flatePage(t, []byte("0 0 1 1 re f"), nil)
	_, r, err := renderPage(d, 1, Options{Scale: 1})
	if err != nil || r == nil {
		t.Fatalf("the page did not draw: %v", err)
	}
	var domain, size reader.Array
	for i := 0; i < maxSampledInputs; i++ {
		domain = append(domain, reader.Integer(0), reader.Integer(1))
		// 24 inputs of two rows is the 1<<24 samples the reader will hold; the
		// other eight name a single row.
		if i < 24 {
			size = append(size, reader.Integer(2))
		} else {
			size = append(size, reader.Integer(1))
		}
	}
	table := make([]byte, 1<<12)
	fn := &reader.Stream{Dict: reader.Dict{"FunctionType": reader.Integer(0),
		"Domain": domain, "Range": reader.Array{reader.Integer(0), reader.Integer(1)},
		"Size": size, "BitsPerSample": reader.Integer(8)}, Raw: table}
	s, ok := r.readFunction(fn, 0).(*sampledFn)
	if !ok {
		t.Fatalf("a sampled function of %d inputs was refused", maxSampledInputs)
	}
	in := make([]float64, maxSampledInputs)
	// The first twelve inputs fall between rows and are mixed (4096 corners,
	// every one inside the 4096-byte table); the rest fall nearer row 0 and
	// are snapped to it.
	for i := range in {
		in[i] = 0.25
		if i < maxMixedInputs {
			in[i] = 0.5
		}
	}
	start := time.Now()
	if got := s.eval(in); len(got) != 1 {
		t.Fatalf("eval returned %v", got)
	}
	if took := time.Since(start); took > 20*time.Second {
		t.Errorf("one evaluation took %v: it walked past maxMixedInputs", took)
	}
	// With no page clock a long evaluation is still bounded by the corner cap;
	// with a deadline in the past it stops at its first charge.
	s.r = &renderer{deadline: time.Unix(1, 0)}
	defer func(f func() time.Time) { clock = f }(clock)
	clock = func() time.Time { return time.Unix(2, 0) }
	// 4096 corners an evaluation, a look at the clock every 65536 units of work.
	for i := 0; i < 32 && !s.r.ranOut; i++ {
		s.eval(in)
	}
	if !s.r.ranOut {
		t.Errorf("32 evaluations of 4096 corners never looked at the page's clock")
	}
	// Once the page has run out an evaluation walks no corner at all.
	for i := range s.samples {
		s.samples[i] = 0xff
	}
	if got := s.eval(in); len(got) != 1 || got[0] != 0 {
		t.Errorf("eval after the deadline walked corners: %v", got)
	}
	s.r = nil
	if got := s.eval(in); len(got) != 1 || got[0] == 0 {
		t.Errorf("eval with no page clock walked no corner: %v", got)
	}
	// An input past the mixed ones that falls nearer row 1 snaps up to it.
	for i := maxMixedInputs; i < len(in); i++ {
		in[i] = 0.75
	}
	if got := s.eval(in); len(got) != 1 {
		t.Errorf("eval with snapped inputs returned %v", got)
	}
}

// A grid whose sample index in bits does not fit a 32-bit int is read without
// wrapping: 1<<24 samples of 32 bits is 1<<29 bytes and 1<<29 bits is 2^32.
func TestR7SampleAtDoesNotWrapAt32Bits(t *testing.T) {
	f := &sampledFn{bps: 32, samples: make([]byte, 8)}
	f.samples[7] = 0xff
	// Sample 1<<27 starts at bit 1<<32: past the 8 bytes, so it is the zero
	// fill, where a wrapped 32-bit index would have landed on sample 0.
	if got := f.sampleAt(1 << 27); got != 0 {
		t.Errorf("sample 1<<27 of an 8-byte table = %#x, want 0", got)
	}
	if got := f.sampleAt(1); got != 0xff {
		t.Errorf("sample 1 = %#x, want 0xff", got)
	}
}
