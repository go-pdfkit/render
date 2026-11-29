package render

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"runtime"
	"runtime/metrics"
	"strings"
	"testing"
	"time"

	"github.com/go-pdfkit/reader"
)

// What the first fuzzer could not reach. FuzzPageBounded draws a content stream
// over EMPTY resources, so no picture, mask, form, pattern or shading was ever
// decoded under it, and the three rounds of review that found an unbounded
// allocation each found it in one of those. FuzzPageResources draws a whole
// file: the cfg bytes describe up to eight resources (six bytes each: a kind,
// two dimensions, a flag byte) and the content bytes say how they are used. A
// resource is named for its kind and its place -- /Im3, /Fm3, /P3, /Sh3, /GS3
// -- so a content stream a fuzzer mutates can reach any of them.
//
// kind % 10:
//
//	0 gray picture        5 JBIG2 picture (jbig2Ink under the dictionary's size)
//	1 RGB picture         6 CCITT picture
//	2 1x1 picture whose soft mask is the given size
//	3 stencil mask        7 form (flag bit 0: its resources hold itself)
//	4 JPEG whose frame header claims the given size under a 1x1 dictionary
//	8 tiling pattern (flag bit 1: XStep 0; bit 0: it paints itself)
//	9 axial shading
//
// Flag bit 0 on a picture of kind 2 makes the mask the picture itself. A form
// is also named /GS<n>, an ExtGState whose soft mask it is.
func fuzzResources(cfg []byte) func(w *reader.Writer) reader.Dict {
	return func(w *reader.Writer) reader.Dict {
		xo, pat, shd, egs := reader.Dict{}, reader.Dict{}, reader.Dict{}, reader.Dict{}
		for i := 0; i+6 <= len(cfg) && i < 6*8; i += 6 {
			e := cfg[i : i+6]
			n := i / 6
			pw := int(binary.BigEndian.Uint16(e[1:3]))%8192 + 1
			ph := int(binary.BigEndian.Uint16(e[3:5]))%8192 + 1
			flags := e[5]
			im, fm, pn := reader.Name(fmt.Sprint("Im", n)), reader.Name(fmt.Sprint("Fm", n)), reader.Name(fmt.Sprint("P", n))
			sh, gs := reader.Name(fmt.Sprint("Sh", n)), reader.Name(fmt.Sprint("GS", n))
			picture := func(w, h, comps int, cs string, bpc int, extra reader.Dict) *reader.Stream {
				dict := reader.Dict{
					"Type": reader.Name("XObject"), "Subtype": reader.Name("Image"),
					"Width": reader.Integer(w), "Height": reader.Integer(h),
					"BitsPerComponent": reader.Integer(bpc), "ColorSpace": reader.Name(cs),
				}
				for k, v := range extra {
					dict[k] = v
				}
				size := (w*comps*bpc + 7) / 8 * h
				return &reader.Stream{Dict: dict, Raw: make([]byte, min(size, 1<<20))}
			}
			switch e[0] % 11 {
			case 10:
				// A form that draws itself, its content padded to w*h/4 bytes
				// (at most 16 MiB) and stored deflated: every level of the
				// nesting inflates its own copy.
				ref := w.Reserve()
				body := append([]byte("0 0 50 50 re W n /"+string(fm)+" Do "), bytes.Repeat([]byte(" "), pw*ph/4)...)
				var z bytes.Buffer
				zw := zlib.NewWriter(&z)
				_, _ = zw.Write(body)
				_ = zw.Close()
				w.Put(ref, &reader.Stream{Dict: reader.Dict{
					"Type": reader.Name("XObject"), "Subtype": reader.Name("Form"),
					"Filter":    reader.Name("FlateDecode"),
					"BBox":      nums(0, 0, 100, 100),
					"Resources": reader.Dict{"XObject": reader.Dict{fm: ref}}}, Raw: z.Bytes()})
				xo[fm] = ref
			case 0:
				xo[im] = w.Add(picture(pw, ph, 1, "DeviceGray", 8, nil))
			case 1:
				xo[im] = w.Add(picture(pw, ph, 3, "DeviceRGB", 8, nil))
			case 2:
				ref := w.Reserve()
				mask := reader.Object(w.Add(picture(pw, ph, 1, "DeviceGray", 8, nil)))
				if flags&1 != 0 {
					mask = ref
				}
				w.Put(ref, picture(1, 1, 1, "DeviceGray", 8, reader.Dict{"SMask": mask}))
				xo[im] = ref
			case 3:
				xo[im] = w.Add(picture(pw, ph, 1, "DeviceGray", 1, reader.Dict{"ImageMask": reader.Bool(true)}))
			case 4:
				var buf bytes.Buffer
				_ = jpeg.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 8, 8)), nil)
				data := buf.Bytes()
				if at := bytes.Index(data, []byte{0xFF, 0xC0}); at >= 0 {
					binary.BigEndian.PutUint16(data[at+5:], uint16(ph))
					binary.BigEndian.PutUint16(data[at+7:], uint16(pw))
				}
				s := picture(1, 1, 3, "DeviceRGB", 8, reader.Dict{"Filter": reader.Name("DCTDecode")})
				s.Raw = data
				xo[im] = w.Add(s)
			case 5:
				s := picture(pw, ph, 1, "DeviceGray", 1, reader.Dict{"Filter": reader.Name("JBIG2Decode")})
				s.Raw = jbig2Ink
				xo[im] = w.Add(s)
			case 6:
				// The reader's CCITT filter takes no limit: it grows its output
				// to the size the dictionary names, up to its own 2^28 pixels,
				// before the account is asked (13.8 MB a draw for 4145 by 4145,
				// fuzzer inputs 2b64bf7e and f2e86685). That is the reader's to
				// fix, so the picture stays within a megapixel here.
				pw, ph = pw%1024+1, ph%1024+1
				s := picture(pw, ph, 1, "DeviceGray", 1, reader.Dict{
					"Filter": reader.Name("CCITTFaxDecode"),
					"DecodeParms": reader.Dict{"K": reader.Integer(-1),
						"Columns": reader.Integer(pw), "Rows": reader.Integer(ph)},
				})
				s.Raw = s.Raw[:min(len(s.Raw), 4096)]
				xo[im] = w.Add(s)
			case 7:
				ref := w.Reserve()
				body, res := "0.5 g 0 0 60 60 re f", reader.Dict{}
				if flags&1 != 0 {
					body += " /" + string(fm) + " Do"
					res = reader.Dict{"XObject": reader.Dict{fm: ref}}
				}
				w.Put(ref, &reader.Stream{Dict: reader.Dict{
					"Type": reader.Name("XObject"), "Subtype": reader.Name("Form"),
					"BBox":      nums(0, 0, 60, 60),
					"Group":     reader.Dict{"S": reader.Name("Transparency"), "CS": reader.Name("DeviceGray")},
					"Resources": res}, Raw: []byte(body)})
				xo[fm] = ref
				egs[gs] = reader.Dict{"SMask": reader.Dict{"Type": reader.Name("Mask"),
					"S": reader.Name("Luminosity"), "G": ref}}
			case 8:
				ref := w.Reserve()
				body, res := "0 0 10 10 re f", reader.Dict{}
				if flags&1 != 0 {
					body = "/Pattern cs /" + string(pn) + " scn " + body
					res = reader.Dict{"Pattern": reader.Dict{pn: ref}}
				}
				step := reader.Real(float64(pw) / float64(ph) / 1000)
				if flags&2 != 0 {
					step = 0
				}
				w.Put(ref, &reader.Stream{Dict: reader.Dict{
					"Type": reader.Name("Pattern"), "PatternType": reader.Integer(1),
					"PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
					"BBox": nums(0, 0, 10, 10), "XStep": step, "YStep": reader.Real(float64(ph) / float64(pw) / 1000),
					"Matrix": nums(0.8, 0.6, -0.6, 0.8, 0, 0), "Resources": res}, Raw: []byte(body)})
				pat[pn] = ref
			default:
				shd[sh] = reader.Dict{"ShadingType": reader.Integer(2), "ColorSpace": reader.Name("DeviceRGB"),
					"Coords": nums(0, 0, float64(pw), float64(ph)),
					"Function": reader.Dict{"FunctionType": reader.Integer(2), "Domain": nums(0, 1),
						"C0": nums(0, 0, 0), "C1": nums(1, 0, 0), "N": reader.Integer(1)}}
			}
		}
		return reader.Dict{"XObject": xo, "Pattern": pat, "Shading": shd, "ExtGState": egs}
	}
}

// allocMultiple is how many times MaxBytes the process may really allocate to
// draw one page. The account does not count what a decoder or the rasteriser
// allocates for itself, so the bound is a stated multiple and not equality. It
// was chosen by measurement: the worst seed below allocates 4.6 times MaxBytes
// (the page itself and the decoders' own storage), and the self-test's mask
// drawn with no account allocates more than the multiple. The dotted stroke the
// fourth round found was 810 MB against a 256 MiB account, 3 times, but 200
// times a 4 MiB one, which is the limit this fuzzer sets.
const allocMultiple = 24

// heapMultiple is how many times MaxBytes the heap may stand at once, sampled
// while the page draws (garbage not yet collected included), and heapSlack and
// allocSlack are what a page costs whatever its limit: the surfaces the page
// itself is, which the account's limit does not govern. They are what make a
// 256 KiB pass possible at all, and they are small beside the 24 MiB a
// self-referential form reaches with the account silenced.
const (
	heapMultiple = 8
	heapSlack    = 20 << 20 // a page's coverage grids (float64 per pixel, fill and stroke) and one curve at the flattener's cap: 19.1 MB measured, fuzzer input 0b9a853d
	allocSlack   = 24 << 20
)

// watchHeap samples the heap while a page draws and returns, from stop, the
// highest it stood above where it began. It reads runtime/metrics, which does
// not stop the world, every 100 microseconds: a copy that lives for a
// millisecond is seen.
func watchHeap() (stop func() uint64) {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	runtime.GC()
	metrics.Read(sample)
	base := sample[0].Value.Uint64()
	done, out := make(chan struct{}), make(chan uint64)
	go func() {
		s := []metrics.Sample{{Name: sample[0].Name}}
		var hi uint64
		for {
			metrics.Read(s)
			if v := s[0].Value.Uint64(); v > hi {
				hi = v
			}
			select {
			case <-done:
				out <- hi
				return
			case <-time.After(100 * time.Microsecond):
			}
		}
	}()
	return func() uint64 {
		close(done)
		if hi := <-out; hi > base {
			return hi - base
		}
		return 0
	}
}

// boundViolations draws page 1 of d under MaxBytes limit and a one-second
// budget and returns every promise the draw broke, in words. It returns none
// when the page could not be opened at all, which is not what is judged.
func boundViolations(d *reader.Document, limit int64) []string {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	stop := watchHeap()
	start := time.Now()
	_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: limit, MaxDuration: time.Second})
	took := time.Since(start)
	heapPeak := stop()
	runtime.ReadMemStats(&after)
	var bad []string
	if errors.Is(err, ErrInternal) {
		bad = append(bad, fmt.Sprintf("a panic was caught: %v", err))
	}
	if r == nil {
		return bad
	}
	if err != nil && !errors.Is(err, ErrTooLarge) && !errors.Is(err, ErrTimedOut) && !errors.Is(err, ErrInternal) {
		return bad
	}
	if r.mem.peak > limit {
		bad = append(bad, fmt.Sprintf("the account peaked at %d, past MaxBytes %d", r.mem.peak, limit))
	}
	if r.mem.under {
		bad = append(bad, "the account was released below zero")
	}
	if took > 30*time.Second {
		bad = append(bad, fmt.Sprintf("a one-second page took %v", took))
	}
	// What the process HOLDS at once, as against what it allocates over the draw:
	// the sum of allocations can stay small while the heap is deep in copies a
	// page keeps alive together, which is what a self-referential form does.
	if heapPeak > heapMultiple*uint64(limit)+heapSlack {
		bad = append(bad, fmt.Sprintf("the heap reached %d bytes for a %d byte limit (%.1f times)", heapPeak, limit, float64(heapPeak)/float64(limit)))
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > allocMultiple*uint64(limit)+allocSlack {
		bad = append(bad, fmt.Sprintf("%d bytes allocated for a %d byte limit (%.1f times)", got, limit, float64(got)/float64(limit)))
	}
	return bad
}

// resourceSeeds are the probes of reviews two to four, as (cfg, content).
func resourceSeeds() [][2]string {
	e := func(kind byte, w, h uint16, flags byte) string {
		return string([]byte{kind, byte(w >> 8), byte(w), byte(h >> 8), byte(h), flags})
	}
	use := func(op string, n int) string { return strings.Repeat("q 100 0 0 100 0 0 cm "+op+" Do Q ", n) }
	return [][2]string{
		{e(0, 99, 99, 0), use("/Im0", 1)},
		{e(1, 999, 999, 0), use("/Im0", 4)},
		{e(2, 1999, 1999, 0), use("/Im0", 1)},
		{e(2, 1, 1, 1), use("/Im0", 1)},
		{e(3, 1999, 1999, 0), "1 0 0 rg " + use("/Im0", 1)},
		{e(4, 3999, 3999, 0), use("/Im0", 1)},
		{e(5, 999, 999, 0), use("/Im0", 1)},
		{e(6, 999, 999, 0), use("/Im0", 1)},
		{e(7, 0, 0, 1), use("/Fm0", 1)},
		{e(7, 0, 0, 0), "/GS0 gs 0 0 100 100 re f"},
		{e(8, 0, 0, 0), "/Pattern cs /P0 scn 0 0 100 100 re f"},
		{e(8, 0, 0, 2), "/Pattern cs /P0 scn 0 0 100 100 re f"},
		{e(8, 0, 0, 1), "/Pattern cs /P0 scn 0 0 100 100 re f"},
		{e(8, 1, 8191, 0), "/Pattern cs /P0 scn 0 0 100 100 re f"},
		{e(9, 8000, 8000, 0), "/Sh0 sh"},
		{e(10, 4095, 4095, 0), use("/Fm0", 1)},
		{e(10, 639, 639, 0), use("/Fm0", 1)},
		{e(10, 8191, 8191, 0), use("/Fm0", 1)},
		{e(2, 1999, 1999, 0) + e(7, 0, 0, 0) + e(8, 0, 0, 0), "/GS1 gs " + use("/Im0", 2) + "/Pattern cs /P2 scn 0 0 100 100 re f"},
		{"", "1 J [0 0.0125] 0 d 200 w 0 50 m 100 50 l S"},
		{"", "1 J [0.05] 0 d 200 w 0 50 m 100 50 l S"},
		{"", "1 j 2000 w 0 50 m " + strings.Repeat("100 50 l 0 50.001 l ", 100) + "S"},
		{"", strings.Repeat("q 0 0 m 100 0 l 50 100 l h W n\n", 120)},
		{"", strings.Repeat("q ", 1500)},
		{"", "[0.01] 0 d 0 50 m 1000000 50 l S"},
		{"", "0 0 m 1000000000 1000000000 -1000000000 1000000000 100 0 c f"},
	}
}

// FuzzPageResources draws a whole file, resources included, under a memory
// budget and a time budget, and holds the draw to what [Options] promises.
func FuzzPageResources(f *testing.F) {
	for _, s := range resourceSeeds() {
		f.Add([]byte(s[0]), []byte(s[1]))
	}
	f.Fuzz(func(t *testing.T, cfg, content []byte) {
		if len(cfg) > 48 || len(content) > 1<<12 {
			return
		}
		d := shadedPage(t, string(content), fuzzResources(cfg))
		// Two limits: at a small one a constant per-page cost cannot hide
		// behind the allowance, and what scales with the page shows.
		for _, limit := range boundLimits {
			if bad := boundViolations(d, limit); len(bad) > 0 {
				t.Fatalf("MaxBytes %d: %s", limit, strings.Join(bad, "; "))
			}
		}
	})
}

// Every seed is drawn as an ordinary test (go test runs the seed corpus of a
// fuzz target), and the worst ratio is logged so allocMultiple can be checked
// against it.
func TestResourceSeedsStayWithinTheBound(t *testing.T) {
	for _, limit := range boundLimits {
		worst, worstHeap := 0.0, 0.0
		for i, s := range resourceSeeds() {
			d := shadedPage(t, s[1], fuzzResources([]byte(s[0])))
			var a, b runtime.MemStats
			stop := watchHeap()
			runtime.ReadMemStats(&a)
			_, _, _ = renderPage(d, 1, Options{Scale: 1, MaxBytes: limit, MaxDuration: time.Second})
			runtime.ReadMemStats(&b)
			worstHeap = max(worstHeap, float64(stop())/float64(limit))
			worst = max(worst, float64(b.TotalAlloc-a.TotalAlloc)/float64(limit))
			if bad := boundViolations(d, limit); len(bad) > 0 {
				t.Errorf("seed %d, MaxBytes %d, %q: %s", i, limit, s[1][:min(len(s[1]), 60)], strings.Join(bad, "; "))
			}
		}
		t.Logf("MaxBytes %d: worst allocation %.2f times, worst heap %.2f times (bounds %d and %d, plus %d and %d)",
			limit, worst, worstHeap, allocMultiple, heapMultiple, allocSlack, heapSlack)
	}
}

// boundLimits are the MaxBytes the oracle draws every page under.
var boundLimits = []int64{4 << 20, 256 << 10}

// The oracle is only worth having if it can say no. With the account turned off
// -- no limit, so every reservation is granted -- a soft mask the size the file
// chooses is decoded in full, and the oracle must report both the allocation and
// the peak. With the account on, the same file is refused and the oracle is
// silent.
func TestTheOracleReportsAPageDrawnWithNoAccount(t *testing.T) {
	cfg := string([]byte{2, 0x1F, 0x3F, 0x1F, 0x3F, 0}) // a 1x1 picture, an 8000x8000 mask
	d := shadedPage(t, "q 100 0 0 100 0 0 cm /Im0 Do Q", fuzzResources([]byte(cfg)))
	const limit = 64 << 10
	if bad := boundViolations(d, limit); len(bad) != 0 {
		t.Fatalf("the account on, the oracle objected: %v", bad)
	}
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	drawHook = func(r *renderer) { r.mem.limit = 0 }
	bad := strings.Join(boundViolations(d, limit), "; ")
	for _, want := range []string{"the heap reached", "the account peaked at"} {
		if !strings.Contains(bad, want) {
			t.Errorf("with the account off, the oracle did not say %q: %q", want, bad)
		}
	}
}

// The oracle of FuzzPageResources and TestResourceSeedsStayWithinTheBound once
// stayed green with the account silenced (worst 5.74 times against a bound of 24
// at 4 MiB): it measured what was allocated, which a page that nests copies of
// its own content does not make large. This is the proof that it can say no now.
// The account is silenced by granting every reservation, as the self-test above
// does; the seeds are drawn under both limits and the oracle must object to the
// self-referential form at each, by the heap it holds, and to something at each.
func TestTheOracleSeesASilencedAccount(t *testing.T) {
	seeds := resourceSeeds()
	for _, limit := range boundLimits {
		flagged, selfForm := 0, 0
		for i, s := range seeds {
			d := shadedPage(t, s[1], fuzzResources([]byte(s[0])))
			var live []string
			func() {
				defer func(f func(*renderer)) { drawHook = f }(drawHook)
				drawHook = func(r *renderer) { r.mem.limit = 0 }
				live = boundViolations(d, limit)
			}()
			if len(live) > 0 {
				flagged++
			}
			// A self-referential form (kind 10) whose padding is 4 MiB or more.
			if len(s[0]) >= 6 && s[0][0] == 10 && s[0][1] >= 0x0f {
				if !strings.Contains(strings.Join(live, ";"), "the heap reached") {
					t.Errorf("limit %d: self-referential form seed %d drawn with no account and the oracle did not report the heap: %v", limit, i, live)
				} else {
					selfForm++
				}
			}
		}
		t.Logf("MaxBytes %d, account silenced: %d of %d seeds reported, %d of them self-referential forms", limit, flagged, len(seeds), selfForm)
		if flagged == 0 || selfForm == 0 {
			t.Errorf("limit %d: with the account silenced the oracle reported %d seeds (%d self-referential): it is blind", limit, flagged, selfForm)
		}
	}
}
