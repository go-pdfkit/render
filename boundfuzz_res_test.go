package render

import (
	"bytes"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"math"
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
// kind % 14 (round 7):
//
//	10 form that draws itself, padded to w*h/4 bytes
//	11 axial shading whose function is sampled, of 62 inputs
//	12 axial shading whose function stitches 64 sampled functions with
//	   w*h/4-byte tables (flag bit 0: all 64 are one stream)
//	13 64 tiling patterns /P<n>x0../P<n>x63 with w*h/4-byte content (flag
//	   bit 0: all 64 names are one stream)
//
// Flag bit 0 on a picture of kind 2 makes the mask the picture itself. A form
// is also named /GS<n>, an ExtGState whose soft mask it is.
func fuzzResources(cfg []byte) func(w *reader.Writer) reader.Dict {
	return func(w *reader.Writer) reader.Dict {
		xo, pat, shd, egs, fonts := reader.Dict{}, reader.Dict{}, reader.Dict{}, reader.Dict{}, reader.Dict{}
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
			// A stream of w*h/4 spaces stored deflated, for the kinds that decode
			// a stream of the file's choosing again and again.
			padded := func(prefix string) []byte {
				var z bytes.Buffer
				zw := zlib.NewWriter(&z)
				_, _ = zw.Write(append([]byte(prefix), bytes.Repeat([]byte(" "), pw*ph/4)...))
				_ = zw.Close()
				return z.Bytes()
			}
			switch e[0] % 16 {
			case 14, 15:
				// Round 8: a font whose program (14) or whose /ToUnicode CMap (15)
				// is a stream inflating to w*h/4 bytes, named /F<n>. Flag bit 0
				// writes the dictionary in place, which has no object number to
				// cache the font by.
				data := w.Add(&reader.Stream{Dict: reader.Dict{"Filter": reader.Name("FlateDecode")}, Raw: padded("")})
				fd := reader.Dict{"Type": reader.Name("Font"), "Subtype": reader.Name("TrueType"),
					"BaseFont": reader.Name("Fuzz"), "FirstChar": reader.Integer(0), "LastChar": reader.Integer(0),
					"Widths": nums(500), "Encoding": reader.Name("WinAnsiEncoding")}
				if e[0]%16 == 14 {
					fd["FontDescriptor"] = w.Add(reader.Dict{"Type": reader.Name("FontDescriptor"),
						"FontName": reader.Name("Fuzz"), "Flags": reader.Integer(32), "FontFile2": data})
				} else {
					fd["ToUnicode"] = data
				}
				if flags&1 != 0 {
					fonts[reader.Name(fmt.Sprint("F", n))] = fd
				} else {
					fonts[reader.Name(fmt.Sprint("F", n))] = w.Add(fd)
				}
			case 11:
				// A sampled function of 62 inputs under a shading: one evaluation
				// would walk 1<<62 corners.
				var domain, size reader.Array
				for k := 0; k < 62; k++ {
					domain = append(domain, reader.Integer(0), reader.Integer(1))
					size = append(size, reader.Integer(1))
				}
				fn := w.Add(&reader.Stream{Dict: reader.Dict{"FunctionType": reader.Integer(0),
					"Domain": domain, "Range": nums(0, 1), "Size": size,
					"BitsPerSample": reader.Integer(8)}, Raw: []byte{0}})
				shd[sh] = reader.Dict{"ShadingType": reader.Integer(2), "ColorSpace": reader.Name("DeviceGray"),
					"Coords": nums(0, 0, 100, 0), "Function": fn}
			case 12:
				// A stitching function of 64 sampled functions, each a stream of
				// its own whose table inflates to w*h/4 bytes (flag bit 0: all 64
				// name ONE stream, the shared case).
				const parts = 64
				table := padded("")
				mk := func() reader.Object {
					return w.Add(&reader.Stream{Dict: reader.Dict{"FunctionType": reader.Integer(0),
						"Domain": nums(0, 1), "Range": nums(0, 1), "Size": reader.Array{reader.Integer(2)},
						"BitsPerSample": reader.Integer(8), "Filter": reader.Name("FlateDecode")}, Raw: table})
				}
				one := mk()
				var fns, bounds, encode reader.Array
				for k := 0; k < parts; k++ {
					if flags&1 != 0 {
						fns = append(fns, one)
					} else {
						fns = append(fns, mk())
					}
					if k > 0 {
						bounds = append(bounds, reader.Integer(k))
					}
					encode = append(encode, reader.Integer(0), reader.Integer(1))
				}
				shd[sh] = reader.Dict{"ShadingType": reader.Integer(2), "ColorSpace": reader.Name("DeviceGray"),
					"Coords": nums(0, 0, 100, 0), "Domain": nums(0, parts),
					"Function": reader.Dict{"FunctionType": reader.Integer(3), "Domain": nums(0, parts),
						"Functions": fns, "Bounds": bounds, "Encode": encode}}
			case 13:
				// 64 tiling patterns, each a stream of its own whose content
				// inflates to w*h/4 bytes, named /P<n>x0../P<n>x63 for a content
				// stream that selects them one inside the next (flag bit 0: one
				// pattern under all 64 names, the re-selected case).
				content := padded("0 0 1 1 re f ")
				mk := func() reader.Object {
					return w.Add(&reader.Stream{Dict: reader.Dict{
						"Type": reader.Name("Pattern"), "PatternType": reader.Integer(1),
						"PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
						"Filter": reader.Name("FlateDecode"),
						"BBox":   nums(0, 0, 10, 10), "XStep": reader.Integer(10), "YStep": reader.Integer(10)},
						Raw: content})
				}
				one := mk()
				for k := 0; k < 64; k++ {
					if flags&1 != 0 {
						pat[reader.Name(fmt.Sprint("P", n, "x", k))] = one
					} else {
						pat[reader.Name(fmt.Sprint("P", n, "x", k))] = mk()
					}
				}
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
				// reader v0.21.1 bounds CCITT output by the caller's limit, so
				// the picture is no longer clamped: big sizes reach the filter.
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
		return reader.Dict{"XObject": xo, "Pattern": pat, "Shading": shd, "ExtGState": egs, "Font": fonts}
	}
}

// allocMultiple is how many times MaxBytes the process may allocate to draw one
// page WITHOUT the account having granted it. The account does not count what a
// decoder or the rasteriser allocates for itself, so the bound is a stated
// multiple and not zero. The dotted stroke the fourth round found was 810 MB
// against a 256 MiB account, 3 times, but 200 times a 4 MiB one, which is the
// limit this fuzzer sets.
//
// What the account granted is taken off because MaxBytes bounds what is held AT
// ONCE, and a reservation is the proof that it was: a form whose box is turned
// needs a real clip grid each time it is drawn, so a page that draws it 24,000
// times allocates 295 MB and never holds more than 0.5 MB. Judged on the plain
// sum, that page is a failure of the test and not of the renderer. The peak of
// the account and the live heap are still judged whole, below.
//
// A grant that allocates nothing is not taken off (reserveUnbacked): the edges
// the rasteriser keeps from one paint to the next, and a tile's content, which
// is decoded once. Credited, they hid the scratch of a dashed stroke, made anew
// by each stroke: 128 MB at 4 MiB, the last of the seeds.
//
// One thing still makes this looser than it reads, on the side of silence: a
// path is reserved at twice its size (segBytes). Work that is repeated for no
// reason may therefore escape this oracle; repeat_alloc_test.go and
// boxclip_test.go pin the places where it was found.
//
// Measured on 2026-12-20: the worst seed allocates about 20 MB outside the
// account, at 4 MiB and at 256 KiB alike.
const allocMultiple = 24

// heapMultiple is how many times MaxBytes the heap may stand at once, sampled
// while the page draws (garbage not yet collected included), and heapSlack and
// allocSlack are what a page costs whatever its limit: the surfaces the page
// itself is, which the account's limit does not govern. They are what make a
// 256 KiB pass possible at all, and they are small beside the 24 MiB a
// self-referential form reaches with the account silenced.
const (
	// 8 and not the 2 the content copies alone would give: tightened to 2 in
	// round 10 it passed the resource seeds (5.5 times worst) and failed
	// FuzzPageResources seed 34, whose live heap is 54.3 MB at MaxBytes 4 MiB
	// (13 times), because the decoders' and the rasteriser's own working
	// storage is outside the account (see Options.MaxBytes). It stays 8 until
	// that storage is charged.
	heapMultiple = 8
	heapSlack    = 20 << 20 // a page's coverage grids (float64 per pixel, fill and stroke) and one curve at the flattener's cap: 19.1 MB measured, fuzzer input 0b9a853d
	allocSlack   = 24 << 20
)

// confirmedHeap is one look at the heap: it reads the objects-not-yet-swept
// count and, when that stands more than gate above base, calls collect (which is
// [runtime.GC]) and returns what that collection marked live.
//
// It is not the first count read a second time: the page goes on drawing between
// the collection and the read, and that count takes in all it has dropped since.
// A NetBSD runner read 65.7 MB so, on 2026-12-20, for a page that holds 5.
func confirmedHeap(s []metrics.Sample, base, gate uint64, collect func()) uint64 {
	metrics.Read(s)
	v := s[0].Value.Uint64()
	if v > base && v-base > gate {
		collect()
		live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
		metrics.Read(live)
		v = live[0].Value.Uint64()
	}
	return v
}

// watchHeap samples the heap while a page draws and returns, from stop, the
// highest it stood above where it began. It reads runtime/metrics, which does
// not stop the world, every 100 microseconds: a copy that lives for a
// millisecond is seen.
//
// The sample counts every object not yet swept, garbage included, so a page
// that allocates and drops many short-lived buffers reads high without holding
// anything. A sample that rises above gate is therefore confirmed: the sampler
// runs a collection and keeps only what that collection marked. What is
// reported past gate is live heap; below gate it is the raw sample, which is
// only ever compared with gate and logged. A gate of math.MaxUint64 never
// confirms.
func watchHeap(gate uint64) (stop func() uint64) {
	// (the body of one look is confirmedHeap, which a test can also call
	// itself, in step with its own allocations)
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	runtime.GC()
	metrics.Read(sample)
	base := sample[0].Value.Uint64()
	done, out := make(chan struct{}), make(chan uint64)
	go func() {
		s := []metrics.Sample{{Name: sample[0].Name}}
		var hi uint64
		for {
			if v := confirmedHeap(s, base, gate, runtime.GC); v > hi {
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

// countGranted has the account of the next page drawn add up what it grants, on
// top of whatever drawHook a test has set, and returns how to read the sum and
// how to put the hook back. What reserveUnbacked was granted is left out: no
// allocation stands behind it, so it excuses none.
func countGranted() (granted func(*renderer) int64, restore func()) {
	was := drawHook
	var sum, last int64
	drawHook = func(r *renderer) {
		if was != nil {
			was(r)
		}
		probe := r.mem.probe
		r.mem.probe = func(call int, n int64) {
			if probe != nil {
				probe(call, n)
			}
			// The probe is told before the account decides, and after a refusal it
			// is told nothing more: only the last one asked for can be a refused
			// one, and it is added when the next is asked for.
			sum, last = sum+last, n
		}
	}
	return func(r *renderer) int64 {
		if r.mem.over {
			return sum - r.mem.unbacked
		}
		return sum + last - r.mem.unbacked
	}, func() { drawHook = was }
}

// boundViolations draws page 1 of d under MaxBytes limit and a one-second
// budget and returns every promise the draw broke, in words. It returns none
// when the page could not be opened at all, which is not what is judged.
func boundViolations(d *reader.Document, limit int64) []string {
	granted, restore := countGranted()
	defer restore()
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	stop := watchHeap(heapMultiple*uint64(limit) + heapSlack)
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
	if got := int64(after.TotalAlloc-before.TotalAlloc) - granted(r); got > allocMultiple*limit+allocSlack {
		bad = append(bad, fmt.Sprintf("%d bytes allocated that the account did not grant, for a %d byte limit (%.1f times)", got, limit, float64(got)/float64(limit)))
	}
	return bad
}

// refusedByCeiling draws page 1 of d with the account and the document's own
// decode budget silenced and reports whether the page was refused as too large:
// the reader's per-operation delivery ceiling is the only bound left then.
func refusedByCeiling(d *reader.Document, limit int64) bool {
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	drawHook = func(r *renderer) {
		r.mem.limit = 0
		r.doc.SetDecodeBudget(reader.DecodeBudget{Limit: 1 << 30})
	}
	_, _, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: limit, MaxDuration: time.Second})
	return errors.Is(err, ErrTooLarge)
}

// nestedScn selects the patterns /P<n>x0 to /P<n>x<count-1> one inside the
// next, each under a q, as a page that re-selects its pattern does.
func nestedScn(n, count int) string {
	var b strings.Builder
	for k := 0; k < count; k++ {
		fmt.Fprintf(&b, "/P%dx%d scn q ", n, k)
	}
	return b.String()
}

// tfNested selects font /F<n> and shows a glyph, count times, each under a q.
func tfNested(n, count int) string {
	return strings.Repeat(fmt.Sprintf("q BT /F%d 12 Tf (a) Tj ET ", n), count)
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
		// Round 7: a sampled function of 62 inputs; a stitching function of 64
		// sampled functions of 1 MiB tables, distinct and shared; 64 tiling
		// patterns of 1 MiB content, selected one inside the next, distinct and
		// shared (the re-selected pattern).
		{e(11, 0, 0, 0), "/Sh0 sh"},
		{e(12, 2047, 2047, 0), "/Sh0 sh"},
		{e(12, 2047, 2047, 1), "/Sh0 sh"},
		{e(13, 2047, 2047, 0), "/Pattern cs " + nestedScn(0, 64) + "0 0 10 10 re f"},
		{e(13, 2047, 2047, 1), "/Pattern cs " + nestedScn(0, 64) + "0 0 10 10 re f"},
		// Round 8: a font program and a ToUnicode CMap of 1 MiB selected 400
		// times under q, the font indirect and written in place.
		{e(14, 2047, 2047, 0), tfNested(0, 400)},
		{e(14, 2047, 2047, 1), tfNested(0, 400)},
		{e(15, 2047, 2047, 0), tfNested(0, 400)},
		{e(15, 2047, 2047, 1), tfNested(0, 400)},
		// 16 MiB streams, eight distinct fonts, each selected under q.
		{e(14, 8191, 8191, 0) + e(14, 8191, 8191, 0) + e(14, 8191, 8191, 0) + e(14, 8191, 8191, 1), tfNested(0, 20) + tfNested(1, 20) + tfNested(2, 20) + tfNested(3, 20)},
		{e(15, 8191, 8191, 0) + e(15, 8191, 8191, 0) + e(15, 8191, 8191, 0) + e(15, 8191, 8191, 1), tfNested(0, 20) + tfNested(1, 20) + tfNested(2, 20) + tfNested(3, 20)},
		{"", "[0.01] 0 d 0 50 m 1000000 50 l S"},
		{"", "0 0 m 1000000000 1000000000 -1000000000 1000000000 100 0 c f"},
		// The fuzzer's find of 2026-12-20: what is drawn again and again at no
		// cost to the account. A soft mask, a shading, a tiled pattern, a function
		// of 64 parts and a form that draws itself, then the form and the mask
		// under a turned matrix, where each drawing needs a clip grid of its own.
		{e(7, 0, 0, 1), strings.Repeat("/GS0 gs ", 500)},
		{e(9, 10, 10, 0), strings.Repeat("/Sh0 sh ", 500)},
		{e(8, 10, 10, 0), "/Pattern cs /P0 scn " + strings.Repeat("0 0 100 100 re f ", 230)},
		{e(13, 10, 10, 0), "/Pattern cs /P0x0 scn " + strings.Repeat("0 0 100 100 re f ", 230)},
		{e(12, 10, 10, 0), strings.Repeat("/Sh0 sh ", 500)},
		{e(10, 10, 10, 0), strings.Repeat("/Fm0 Do ", 500)},
		{e(10, 10, 10, 0), "0.8 0.6 -0.6 0.8 40 0 cm " + strings.Repeat("/Fm0 Do ", 490)},
		{e(7, 0, 0, 1), "0.8 0.6 -0.6 0.8 40 0 cm " + strings.Repeat("/GS0 gs ", 490)},
		// As many dashed strokes as the content holds, each cut into thousands of
		// dashes: 128 MB of scratch made anew by each stroke before gfx v0.45.1.
		{"", strings.Repeat("[0.01] 0 d 0 50 m 1000000 50 l S ", 121)},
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
				// The input is printed: on a CI runner the corpus file the fuzzer
				// writes is lost with the machine, and the log is all that is left.
				t.Fatalf("MaxBytes %d: %s\ncfg %q\ncontent %q", limit, strings.Join(bad, "; "), cfg, content)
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
			stop := watchHeap(math.MaxUint64)
			runtime.ReadMemStats(&a)
			granted, restore := countGranted()
			_, r, _ := renderPage(d, 1, Options{Scale: 1, MaxBytes: limit, MaxDuration: time.Second})
			restore()
			runtime.ReadMemStats(&b)
			worstHeap = max(worstHeap, float64(stop())/float64(limit))
			if r != nil {
				worst = max(worst, float64(int64(b.TotalAlloc-a.TotalAlloc)-granted(r))/float64(limit))
			}
			if bad := boundViolations(d, limit); len(bad) > 0 {
				t.Errorf("seed %d, MaxBytes %d, %q: %s", i, limit, s[1][:min(len(s[1]), 60)], strings.Join(bad, "; "))
			}
		}
		t.Logf("MaxBytes %d: worst allocation outside the account %.2f times, worst heap %.2f times (bounds %d and %d, plus %d and %d)",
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
				// Silenced means BOTH bounds off: the account, and the document's
				// own budget the page installs (the second line of defence, which
				// keeps the heap down by itself when the account is silent).
				drawHook = func(r *renderer) {
					r.mem.limit = 0
					r.doc.SetDecodeBudget(reader.DecodeBudget{Limit: 1 << 30})
				}
				live = boundViolations(d, limit)
			}()
			if len(live) > 0 {
				flagged++
			}
			// A self-referential form (kind 10) whose padding is 4 MiB or more.
			if len(s[0]) >= 6 && s[0][0] == 10 && s[0][1] >= 0x0f {
				// It decodes once now and every level shares the copy, so with the
				// account silenced it is the account's own peak that gives it away,
				// and not a heap of one copy per level.
				j := strings.Join(live, ";")
				if !strings.Contains(j, "the heap reached") && !strings.Contains(j, "the account peaked at") && refusedByCeiling(d, limit) {
					// A THIRD guard now stops it before the account is needed:
					// the reader's per-operation delivery ceiling refuses the
					// repeated decodes and the page says so (ErrTooLarge).
					selfForm++
				} else if !strings.Contains(j, "the heap reached") && !strings.Contains(j, "the account peaked at") {
					t.Errorf("limit %d: self-referential form seed %d drawn with no account and the oracle did not report it: %v", limit, i, live)
				} else {
					selfForm++
				}
			}
			// Kinds 12 and 13 hold 64 distinct decoded streams at once: with the
			// account silenced the oracle must say so. It has three independent
			// ways to: the account's own peak and the total allocated (both
			// counted, so deterministic) and the heap sampled while the page
			// draws. The heap report alone was asserted before, and it depends on
			// GC timing and on the sampler getting the CPU while the draw runs: it
			// failed twice on riscv64 under qemu (limit 4194304, seed 27) where the
			// oracle had reported "account peaked 32506259 ... 170530208 allocated
			// (40.7x)". Any of the three is a detection, which is what this test
			// is about; the heap report itself stays asserted, on a page whose
			// copy lives for the whole draw, by
			// TestTheOracleReportsAPageDrawnWithNoAccount.
			if len(s[0]) >= 6 && (s[0][0] == 12 || s[0][0] == 13) && s[0][5]&1 == 0 && s[0][1] >= 0x07 {
				j := strings.Join(live, ";")
				if !strings.Contains(j, "the heap reached") && !strings.Contains(j, "the account peaked at") && !strings.Contains(j, "bytes allocated for a") {
					t.Errorf("limit %d: seed %d holds 64 decoded streams, the account silenced, and the oracle reported nothing: %v", limit, i, live)
				}
			}
		}
		t.Logf("MaxBytes %d, account silenced: %d of %d seeds reported, %d of them self-referential forms", limit, flagged, len(seeds), selfForm)
		if flagged == 0 || selfForm == 0 {
			t.Errorf("limit %d: with the account silenced the oracle reported %d seeds (%d self-referential): it is blind", limit, flagged, selfForm)
		}
	}
}
