package render

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"runtime"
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
			switch e[0] % 10 {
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

// boundViolations draws page 1 of d under MaxBytes limit and a one-second
// budget and returns every promise the draw broke, in words. It returns none
// when the page could not be opened at all, which is not what is judged.
func boundViolations(d *reader.Document, limit int64) []string {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	_, r, err := renderPage(d, 1, Options{Scale: 1, MaxBytes: limit, MaxDuration: time.Second})
	took := time.Since(start)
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
	if got := after.TotalAlloc - before.TotalAlloc; got > allocMultiple*uint64(limit) {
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
	const limit = 4 << 20
	f.Fuzz(func(t *testing.T, cfg, content []byte) {
		if len(cfg) > 48 || len(content) > 1<<12 {
			return
		}
		d := shadedPage(t, string(content), fuzzResources(cfg))
		if bad := boundViolations(d, limit); len(bad) > 0 {
			t.Fatal(strings.Join(bad, "; "))
		}
	})
}

// Every seed is drawn as an ordinary test (go test runs the seed corpus of a
// fuzz target), and the worst ratio is logged so allocMultiple can be checked
// against it.
func TestResourceSeedsStayWithinTheBound(t *testing.T) {
	worst := 0.0
	for _, s := range resourceSeeds() {
		d := shadedPage(t, s[1], fuzzResources([]byte(s[0])))
		var a, b runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&a)
		_, _, _ = renderPage(d, 1, Options{Scale: 1, MaxBytes: 4 << 20, MaxDuration: time.Second})
		runtime.ReadMemStats(&b)
		worst = max(worst, float64(b.TotalAlloc-a.TotalAlloc)/(4<<20))
		if bad := boundViolations(d, 4<<20); len(bad) > 0 {
			t.Errorf("%q: %s", s[1][:min(len(s[1]), 60)], strings.Join(bad, "; "))
		}
	}
	t.Logf("worst allocation over MaxBytes: %.2f times (bound %d)", worst, allocMultiple)
}

// The oracle is only worth having if it can say no. With the account turned off
// -- no limit, so every reservation is granted -- a soft mask the size the file
// chooses is decoded in full, and the oracle must report both the allocation and
// the peak. With the account on, the same file is refused and the oracle is
// silent.
func TestTheOracleReportsAPageDrawnWithNoAccount(t *testing.T) {
	cfg := string([]byte{2, 0x05, 0xDB, 0x05, 0xDB, 0}) // a 1x1 picture, a 1500x1500 mask
	d := shadedPage(t, "q 100 0 0 100 0 0 cm /Im0 Do Q", fuzzResources([]byte(cfg)))
	const limit = 64 << 10
	if bad := boundViolations(d, limit); len(bad) != 0 {
		t.Fatalf("the account on, the oracle objected: %v", bad)
	}
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	drawHook = func(r *renderer) { r.mem.limit = 0 }
	bad := strings.Join(boundViolations(d, limit), "; ")
	for _, want := range []string{"bytes allocated for a", "the account peaked at"} {
		if !strings.Contains(bad, want) {
			t.Errorf("with the account off, the oracle did not say %q: %q", want, bad)
		}
	}
}
