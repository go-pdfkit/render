package render

import (
	"bytes"
	"errors"
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"time"

	"github.com/go-pdfkit/reader"
)

// The account: every allocation whose size a content stream chooses is reserved
// against Options.MaxBytes before it is made. These tests are the regressions
// that review round 3 found, each written to fail on the code before it.

func emptyResources(w *reader.Writer) reader.Dict { return reader.Dict{} }

// drawBounded draws content on a 100 by 100 page and hands back the renderer,
// so that the peak the account saw can be read.
func drawBounded(t *testing.T, content string, build func(w *reader.Writer) reader.Dict, opt Options) (*renderer, error) {
	t.Helper()
	if build == nil {
		build = emptyResources
	}
	d := shadedPage(t, content, build)
	if opt.Scale == 0 {
		opt.Scale = 1
	}
	_, r, err := renderPage(d, 1, opt)
	if r == nil {
		t.Fatalf("no renderer: %v", err)
	}
	return r, err
}

// drawWarm is drawBounded on a document whose objects were already read by an
// unlimited draw. The reader charges the bytes it scans to the same hook as a
// decode (that is its account: scanning is work), so a cold document's own
// objects reach a MaxBytes of a few bytes as a charge larger than the room, and
// a test that fixes the reservation to the byte has to take them out of the way.
func drawWarm(t *testing.T, content string, build func(w *reader.Writer) reader.Dict, opt Options) (*renderer, error) {
	t.Helper()
	d := shadedPage(t, content, build)
	if _, _, err := renderPage(d, 1, Options{Scale: 1}); err != nil {
		t.Fatalf("warm-up: %v", err)
	}
	opt.Scale = 1
	_, r, err := renderPage(d, 1, opt)
	if r == nil {
		t.Fatalf("no renderer: %v", err)
	}
	return r, err
}

// kept is what a finished page still holds on purpose: the buffer the mask
// multiplies into lives as long as the page does.
func kept(r *renderer) int64 { return int64(cap(r.masked)) * 8 }

func TestNestedClipsAreBoundedByMaxBytes(t *testing.T) {
	// A grid a level, kept until the Q that never comes: two thousand levels of
	// a page-sized grid is what this used to hold.
	const limit = 512 << 10
	for _, k := range []int{250, 2000} {
		content := strings.Repeat("q 0 0 m 100 0 l 50 100 l h W n\n", k)
		r, err := drawBounded(t, content, nil, Options{MaxBytes: limit, MaxDuration: time.Minute})
		if !errors.Is(err, ErrTooLarge) {
			t.Errorf("%d nested clips: err = %v, want ErrTooLarge", k, err)
		}
		if r.mem.peak > limit {
			t.Errorf("%d nested clips: peak %d is past the limit %d", k, r.mem.peak, limit)
		}
	}
}

func TestAChainOfClipsInOneLevelIsGivenBackWhenItIsComposed(t *testing.T) {
	// No q at all: the chain is composed every few links and the links it was
	// made of are garbage, so twenty thousand clips fit in a few pages' worth.
	content := strings.Repeat("0 0 m 100 0 l 50 100 l h W n\n", 20000) + "0 0 100 100 re f"
	r, err := drawBounded(t, content, nil, Options{MaxBytes: 512 << 10, MaxDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if r.mem.used != kept(r) {
		t.Errorf("%d bytes still held after the page, want %d", r.mem.used, kept(r))
	}
}

func TestOrdinaryNestingIsFreeAfterThePage(t *testing.T) {
	content := strings.Repeat("q 0 0 m 100 0 l 50 100 l h W n\n", 20) +
		strings.Repeat("Q\n", 20) + "q 0 0 m 100 0 l 50 100 l h W n 0 0 100 100 re f"
	r, err := drawBounded(t, content, nil, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if r.mem.used != kept(r) || r.mem.peak <= kept(r) {
		t.Errorf("used %d, peak %d: everything is given back, and something was counted", r.mem.used, r.mem.peak)
	}
	if got := Options.maxBytes(Options{}, 1<<20); got != defaultMaxBytes(1<<20) {
		t.Errorf("default limit %d", got)
	}
}

func TestTheSaveStackHasADepth(t *testing.T) {
	// Two hundred thousand q used to cost a gigabyte of saved states.
	content := strings.Repeat("q ", 200000)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if _, err := drawBounded(t, content, nil, Options{MaxDuration: time.Minute}); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if got := after.TotalAlloc - before.TotalAlloc; got > 160<<20 {
		t.Errorf("200000 q allocated %d MB", got>>20)
	}
}

func TestPairsStillMatchPastTheSaveDepth(t *testing.T) {
	// The q past the cap is ignored and so is the Q that closes it, so a fill
	// between them still happens, and the colour set inside the deepest level
	// stays inside it.
	n := maxSaveDepth + 40
	content := strings.Repeat("q ", n) + "1 0 0 rg 0 0 100 100 re f " + strings.Repeat("Q ", n) +
		"0 0 1 rg 0 0 10 10 re f"
	d := shadedPage(t, content, emptyResources)
	img, err := Page(d, 1, Options{Scale: 1})
	if err != nil {
		t.Fatal(err)
	}
	if c := img.At(50, 50); c.R < 200 || c.B > 50 {
		t.Errorf("middle is %v, want red", c)
	}
}

func TestAPanicInThePageIsAnError(t *testing.T) {
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	drawHook = func(*renderer) { panic("forced") }
	d := shadedPage(t, "0 0 10 10 re f", emptyResources)
	img, err := Page(d, 1, Options{Scale: 1})
	if !errors.Is(err, ErrInternal) || !strings.Contains(err.Error(), "forced") {
		t.Errorf("err = %v, want ErrInternal naming the panic", err)
	}
	if img == nil {
		t.Error("the image drawn so far should come back")
	}
}

// nilFaultsPanic makes a nil dereference on this goroutine a panic whatever
// address the kernel reports for it. The runtime panics only for an address
// below one page and throws for any other, which no recover catches; under
// qemu's ppc64le user emulation the address of a nil dereference has come back
// as 0x5d2d9c402268. Only a test that dereferences nil on purpose needs it.
func nilFaultsPanic(t *testing.T) {
	t.Helper()
	was := debug.SetPanicOnFault(true)
	t.Cleanup(func() { debug.SetPanicOnFault(was) })
}

func TestAPanicInImagesIsAnError(t *testing.T) {
	nilFaultsPanic(t)
	// A nil document panics inside the reader, which stands for any bug.
	if _, err := Images(nil, 1); !errors.Is(err, ErrInternal) {
		t.Errorf("err = %v, want ErrInternal", err)
	}
}

func TestAnInfiniteVertexIsNotAPanic(t *testing.T) {
	// The transform sends a vertex to +Inf; the rasteriser used to panic on it
	// and the panic left Page.
	big := "1" + strings.Repeat("0", 150)
	huge := "1" + strings.Repeat("0", 400)
	for name, content := range map[string]string{
		"cm overflow fill":   big + " 0 0 1 0 0 cm " + big + " 0 0 1 0 0 cm 0 0 m 0 100 l 10000000000 50 l h f",
		"cm overflow stroke": big + " 0 0 1 0 0 cm " + big + " 0 0 1 0 0 cm 0 0 m 0 100 l 10000000000 50 l h S",
		"cm overflow clip":   big + " 0 0 1 0 0 cm " + big + " 0 0 1 0 0 cm 0 0 m 0 100 l 10000000000 50 l h W n 0 0 100 100 re f",
		"literal fill":       "0 0 m 10 100 l " + huge + " 50 l h f",
		"literal clip":       "0 0 m 10 100 l " + huge + " 50 l h W n 0 0 100 100 re f",
		"literal neg fill":   "0 0 m 10 100 l -" + huge + " 50 l h f",
	} {
		_, err := drawBounded(t, content, nil, Options{MaxDuration: time.Second})
		if errors.Is(err, ErrInternal) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestAnAccountRefusesAndGivesBack(t *testing.T) {
	r := &renderer{}
	r.mem.limit = 100
	if !r.reserve(60) || r.mem.used != 60 {
		t.Fatal("60 of 100 should be granted")
	}
	if r.reserve(41) || !r.mem.over {
		t.Error("41 more should be refused, and the page marked")
	}
	if r.reserve(1) {
		t.Error("nothing is granted once the page is over")
	}
	r.unreserve(1000)
	if r.mem.used != 0 {
		t.Errorf("used %d, the count never goes below zero", r.mem.used)
	}
	r = &renderer{}
	if r.reserve(-1) || !r.mem.over {
		t.Error("a negative size is a size that overflowed")
	}
	r = &renderer{}
	if !r.reserve(1<<40) || r.mem.peak != 1<<40 {
		t.Error("no limit means the counters run and nothing is refused")
	}
}

func TestAPictureIsReservedBeforeItIsDecoded(t *testing.T) {
	content := "q 100 0 0 100 0 0 cm BI /W 100 /H 100 /BPC 8 /CS /RGB ID abc EI Q"
	r, err := drawBounded(t, content, nil, Options{MaxBytes: 1000})
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
	if r.mem.peak > 1000 {
		t.Errorf("peak %d past the limit", r.mem.peak)
	}
}

func groupResources(w *reader.Writer) reader.Dict {
	form := w.Add(&reader.Stream{Dict: reader.Dict{
		"Type": reader.Name("XObject"), "Subtype": reader.Name("Form"),
		"BBox":  nums(0, 0, 100, 100),
		"Group": reader.Dict{"S": reader.Name("Transparency")},
	}, Raw: []byte("0 g 0 0 100 100 re f")})
	return reader.Dict{
		"XObject":   reader.Dict{"F1": form},
		"ExtGState": reader.Dict{"GS0": w.Add(reader.Dict{"ca": nums(0.5)[0]})},
	}
}

func TestAGroupsPaperIsReserved(t *testing.T) {
	r, err := drawBounded(t, "/GS0 gs /F1 Do", groupResources, Options{MaxBytes: 10000})
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
	if r.mem.peak > 10000 {
		t.Errorf("peak %d past the limit", r.mem.peak)
	}
	r, err = drawBounded(t, "/GS0 gs /F1 Do", groupResources, Options{})
	if err != nil || r.mem.used != kept(r) {
		t.Errorf("err = %v, used %d: a group is given back when it closes", err, r.mem.used)
	}
}

func TestASoftMasksPaperIsReserved(t *testing.T) {
	build := func(w *reader.Writer) reader.Dict {
		mask := maskForm(w, "1 g 0 0 50 100 re f", nil, nil)
		return reader.Dict{"ExtGState": reader.Dict{"GS0": w.Add(reader.Dict{
			"SMask": reader.Dict{"S": reader.Name("Luminosity"), "G": mask},
		})}}
	}
	r, err := drawBounded(t, "/GS0 gs 0 0 100 100 re f", build, Options{MaxBytes: 10000})
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
	if r.mem.peak > 10000 {
		t.Errorf("peak %d past the limit", r.mem.peak)
	}
}

func TestMasksPastTheCacheAreGivenBack(t *testing.T) {
	const masks = maxCachedMasks + 8
	var content strings.Builder
	for i := 0; i < masks; i++ {
		fmt.Fprintf(&content, "q /GS%d gs 0 %d 100 1 re f Q ", i, i)
	}
	build := func(w *reader.Writer) reader.Dict {
		states := reader.Dict{}
		for i := 0; i < masks; i++ {
			mask := maskForm(w, fmt.Sprintf("1 g 0 0 %d 100 re f", 10+i), nil, nil)
			states[reader.Name(fmt.Sprintf("GS%d", i))] = w.Add(reader.Dict{
				"SMask": reader.Dict{"S": reader.Name("Luminosity"), "G": mask}})
		}
		return reader.Dict{"ExtGState": states}
	}
	r, err := drawBounded(t, content.String(), build, Options{MaxDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	// What stays is the cache, which is capped; the rest was released at its Q.
	if want := int64(maxCachedMasks)*100*100*4 + kept(r); r.mem.used > want {
		t.Errorf("used %d, more than the %d the cache may hold", r.mem.used, want)
	}
}

// everyReservation is a page for each place the account is asked, and the sweep
// below refuses each reservation in turn: whichever one is refused, the page
// ends cleanly, answers ErrTooLarge (or writes nothing, as SVG) and holds
// nothing it did not give back.
func everyReservation() map[string]struct {
	content string
	build   func(w *reader.Writer) reader.Dict
} {
	type page = struct {
		content string
		build   func(w *reader.Writer) reader.Dict
	}
	shading := func(w *reader.Writer) reader.Object {
		return w.Add(reader.Dict{
			"ShadingType": reader.Integer(2), "ColorSpace": reader.Name("DeviceRGB"),
			"Coords": nums(0, 0, 100, 0), "Function": rampFunction(w),
			"Extend": reader.Array{reader.Bool(true), reader.Bool(true)},
		})
	}
	group := func(w *reader.Writer) reader.Object {
		return w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("XObject"), "Subtype": reader.Name("Form"),
			"BBox":  nums(0, 0, 100, 100),
			"Group": reader.Dict{"S": reader.Name("Transparency")},
		}, Raw: []byte("0 g 10 10 30 30 re f")})
	}
	masked := func(w *reader.Writer) reader.Dict {
		return reader.Dict{
			"XObject": reader.Dict{"F1": group(w)},
			"ExtGState": reader.Dict{
				"GS0": w.Add(reader.Dict{"SMask": reader.Dict{"S": reader.Name("Luminosity"),
					"G": maskForm(w, "1 g 0 0 50 100 re f", nil, nil)}}),
				"GS1": w.Add(reader.Dict{"ca": nums(0.5)[0]}),
			},
		}
	}
	return map[string]page{
		"nested clips": {strings.Repeat("q 0 0 m 100 0 l 50 100 l h W n\n", 12) + "0 0 100 100 re f", nil},
		"a long path":  {"0 0 m " + strings.Repeat("10 20 l 30 40 l ", 20) + "f", nil},
		"sh": {"q 0 0 100 100 re W n /S1 sh Q", func(w *reader.Writer) reader.Dict {
			return reader.Dict{"Shading": reader.Dict{"S1": shading(w)}}
		}},
		"a shading pattern": {"/Pattern cs /P1 scn 10 10 80 80 re f", func(w *reader.Writer) reader.Dict {
			return reader.Dict{"Pattern": reader.Dict{"P1": w.Add(reader.Dict{
				"PatternType": reader.Integer(2), "Shading": shading(w)})}}
		}},
		"a tiling pattern": {"/Pattern cs /P1 scn 10 10 80 80 re f", func(w *reader.Writer) reader.Dict {
			return reader.Dict{"Pattern": reader.Dict{"P1": hatchPattern(w, 1, "0 0 1 rg 0 0 20 8 re f")}}
		}},
		// More than maxTiles cells, so one is drawn and the shape is filled from it.
		"a fine tiling pattern": {"/Pattern cs /P1 scn 10 10 80 80 re f", func(w *reader.Writer) reader.Dict {
			return reader.Dict{"Pattern": reader.Dict{"P1": w.Add(&reader.Stream{Dict: reader.Dict{
				"PatternType": reader.Integer(1), "PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
				"BBox": nums(0, 0, 1, 1), "XStep": reader.Integer(1), "YStep": reader.Integer(1),
				"Resources": reader.Dict{},
			}, Raw: []byte("0 0 1 rg 0 0 1 1 re f")})}}
		}},
		"a soft mask":             {"/GS0 gs 0 0 100 100 re f", masked},
		"a masked group":          {"/GS0 gs /F1 Do", masked},
		"a faded group":           {"/GS1 gs /F1 Do", masked},
		"a masked and then faded": {"/GS0 gs /GS1 gs q /F1 Do Q 0 0 50 50 re f", masked},
		"a mesh": {"/S1 sh", func(w *reader.Writer) reader.Dict {
			return reader.Dict{"Shading": reader.Dict{"S1": w.Add(&reader.Stream{Dict: reader.Dict{
				"ShadingType": reader.Integer(4), "ColorSpace": reader.Name("DeviceRGB"),
				"BitsPerCoordinate": reader.Integer(32), "BitsPerComponent": reader.Integer(8),
				"BitsPerFlag": reader.Integer(8), "Decode": meshDecode(3),
			}, Raw: freeTriangle()})}}
		}},
		"a soft mask written once": {"/GS0 gs 0 0 100 100 re f", func(w *reader.Writer) reader.Dict {
			mask := w.Add(reader.Dict{"S": reader.Name("Luminosity"),
				"G": maskForm(w, "1 g 0 0 50 100 re f", nil, nil)})
			return reader.Dict{"ExtGState": reader.Dict{"GS0": w.Add(reader.Dict{"SMask": mask})}}
		}},
		"a picture": {"q 100 0 0 100 0 0 cm /I Do Q", func(w *reader.Writer) reader.Dict {
			return reader.Dict{"XObject": reader.Dict{"I": greyImage(w)}}
		}},
		"an inline picture": {"q 100 0 0 100 0 0 cm BI /W 2 /H 1 /BPC 8 /CS /G ID \x00\xff EI Q", nil},
	}
}

func TestEveryReservationMayBeRefused(t *testing.T) {
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	for name, c := range everyReservation() {
		build := c.build
		if build == nil {
			build = emptyResources
		}
		d := shadedPage(t, c.content, build)
		drawHook = nil
		_, r, err := renderPage(d, 1, Options{Scale: 1})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		calls := r.mem.calls
		if calls == 0 {
			t.Errorf("%s: nothing was reserved", name)
		}
		for k := 1; k <= calls; k++ {
			drawHook = func(r *renderer) { r.mem.failAt = k }
			_, r, err := renderPage(d, 1, Options{Scale: 1})
			if !errors.Is(err, ErrTooLarge) {
				t.Errorf("%s, reservation %d of %d refused: err = %v", name, k, calls, err)
			}
			if r.mem.used > kept(r)+int64(r.img.W*r.img.H*8) {
				t.Errorf("%s, reservation %d refused: %d bytes held after", name, k, r.mem.used)
			}
			if r.mem.under {
				t.Errorf("%s, reservation %d refused: something was given back that was never granted", name, k)
			}
			// A cached mask is held for the page, so the count holds at least all of them.
			var cached int64
			for _, m := range r.softMasks {
				cached += int64(len(m))
			}
			if r.mem.used < cached {
				t.Errorf("%s, reservation %d refused: %d bytes of cached masks, %d held", name, k, cached, r.mem.used)
			}
			// The same page as SVG, which has devices of its own to refuse.
			var out bytes.Buffer
			err = PageSVG(d, 1, &out, SVGOptions{RasterScale: 1, MaxDuration: time.Minute})
			if err != nil && !errors.Is(err, ErrTooLarge) {
				t.Errorf("%s as SVG, reservation %d refused: %v", name, k, err)
			}
			if err != nil && out.Len() != 0 {
				t.Errorf("%s as SVG: a refused page wrote %d bytes", name, out.Len())
			}
		}
	}
}

// totalAlloc is what the process has allocated so far, which only ever grows
// and is not moved by the collector, so a difference is what a stretch of code
// allocated.
func totalAlloc() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.TotalAlloc
}

// A reservation that is refused must be followed by no allocation of its size:
// the account says no, and the code takes the no. The page is drawn once with
// nothing refused, noting how much had been allocated at each reservation, and
// then once per reservation with that one refused. A page that went on to make
// what it was refused would have allocated, by its end, the size of it more
// than the unrefused page had by that point.
func TestARefusedReservationIsFollowedByNoAllocation(t *testing.T) {
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	const slack = 24 << 10
	for name, c := range everyReservation() {
		build := c.build
		if build == nil {
			build = emptyResources
		}
		d := shadedPage(t, c.content, build)
		for _, svg := range []bool{false, true} {
			draw := func() error {
				if !svg {
					_, _, err := renderPage(d, 1, Options{Scale: 1})
					return err
				}
				return PageSVG(d, 1, &bytes.Buffer{}, SVGOptions{RasterScale: 1, MaxDuration: time.Minute})
			}
			var start uint64
			var at []uint64
			var size []int64
			drawHook = func(r *renderer) {
				start = totalAlloc()
				r.mem.probe = func(call int, n int64) {
					at = append(at, totalAlloc()-start)
					size = append(size, n)
				}
			}
			if err := draw(); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			for k := 1; k <= len(at); k++ {
				if size[k-1] < 20000 {
					continue
				}
				drawHook = func(r *renderer) { start = totalAlloc(); r.mem.failAt = k }
				_ = draw()
				if got := totalAlloc() - start; got > at[k-1]+uint64(size[k-1])/2+slack {
					t.Errorf("%s (svg %v): refusing reservation %d (%d bytes) still allocated %d by the end, %d had been by then",
						name, svg, k, size[k-1], got, at[k-1])
				}
			}
		}
	}
}

// The sweeps above refuse the reservations a page makes; this one says which
// reservations a page makes at all, so that an allocation whose reservation was
// deleted (and with it the refusal) is seen. The page is 100 by 100.
func TestEachAllocationAFileSizesIsReservedFor(t *testing.T) {
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	const px = 100 * 100
	pages := everyReservation()
	for _, c := range []struct {
		page string
		svg  bool
		want int64
		what string
		more int // how many times the page reserves that size
	}{
		{"a mesh", false, 4 * px, "the colour of every pixel of a mesh", 1},
		{"a soft mask", false, px, "a mask held by the state that names it", 1},
		{"a soft mask", false, 9 * px, "the paper a mask is drawn on", 1},
		{"a soft mask written once", false, px, "a mask kept in the cache", 1},
		// The two papers a fallback is drawn on. The sh operator paints over a box
		// and makes no grid, so there is no reservation for one: see
		// TestAShadingOverTheWholeClipMakesNoGrid.
		{"a mesh", true, 8 * px, "the papers of a shading drawn as a picture", 1},
		{"sh", true, 8 * px, "the papers of a shading drawn as a picture", 1},
		// Tiles that are replayed are drawn through a clip made of the shape, and
		// the shape is not read again; a cell that is cached is drawn first and
		// the shape read after it, so that one keeps a copy.
		{"a tiling pattern", false, 4 * 80 * 80, "the clip the tiles are drawn through", 1},
		{"a fine tiling pattern", false, 8 * 80 * 80, "the copy of the shape a cached cell fills", 1},
	} {
		page := pages[c.page]
		build := page.build
		if build == nil {
			build = emptyResources
		}
		d := shadedPage(t, page.content, build)
		var sizes []int64
		drawHook = func(r *renderer) { r.mem.probe = func(_ int, n int64) { sizes = append(sizes, n) } }
		if c.svg {
			if err := PageSVG(d, 1, &bytes.Buffer{}, SVGOptions{RasterScale: 1, MaxDuration: time.Minute}); err != nil {
				t.Fatalf("%s: %v", c.page, err)
			}
		} else if _, _, err := renderPage(d, 1, Options{Scale: 1}); err != nil {
			t.Fatalf("%s: %v", c.page, err)
		}
		found := 0
		for _, n := range sizes {
			if n == c.want {
				found++
			}
		}
		if found < c.more {
			t.Errorf("%s (svg %v): %d reservations of %d bytes for %s; reserved %v", c.page, c.svg, found, c.want, c.what, sizes)
		}
	}
}

func TestAPictureWithNoSizeCostsNothing(t *testing.T) {
	for _, dims := range []string{"/W -5 /H 10", "/W 0 /H 10", "/W 10 /H -1"} {
		content := "q 100 0 0 100 0 0 cm BI " + dims + " /BPC 8 /CS /G ID abc EI Q"
		if _, err := drawBounded(t, content, nil, Options{MaxBytes: 1000}); errors.Is(err, ErrTooLarge) {
			t.Errorf("%s: a picture with no size is not a page too large", dims)
		}
	}
}

func TestAPicturesMaskIsReservedToo(t *testing.T) {
	build := func(w *reader.Writer) reader.Dict {
		mask := w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("XObject"), "Subtype": reader.Name("Image"),
			"Width": reader.Integer(2), "Height": reader.Integer(1),
			"ColorSpace": reader.Name("DeviceGray"), "BitsPerComponent": reader.Integer(8),
		}, Raw: []byte{0x00, 0xff}})
		return reader.Dict{"XObject": reader.Dict{"I": w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("XObject"), "Subtype": reader.Name("Image"),
			"Width": reader.Integer(2), "Height": reader.Integer(1),
			"ColorSpace": reader.Name("DeviceGray"), "BitsPerComponent": reader.Integer(8),
			"SMask": mask,
		}, Raw: []byte{0x00, 0xff}})}}
	}
	r, err := drawWarm(t, "/I Do", build, Options{MaxBytes: 3})
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v: the picture is 2 bytes and its mask 2 more, which 3 does not hold (peak %d)", err, r.mem.peak)
	}
	// Each is charged at its own size, as it is made: a picture with a mask is
	// held four bytes to the pixel (2 of data and 8 of pixels), and the mask,
	// which has none of its own, one byte to the pixel (2 of data and 2 of
	// pixels): 14 holds the pair and 13 does not.
	if _, err = drawWarm(t, "/I Do", build, Options{MaxBytes: 13}); !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v: the picture and its mask are 14 bytes, which 13 does not hold", err)
	}
	if r, err = drawWarm(t, "/I Do", build, Options{MaxBytes: 14}); err != nil || r.mem.peak != 14 {
		t.Errorf("err = %v, peak %d: 14 holds the picture and its mask", err, r.mem.peak)
	}
}

func TestNothingIsDrawnOnceAReservationIsRefused(t *testing.T) {
	// The picture is refused; the fill after it must not reach the page, and
	// neither may the one after that.
	content := "q 100 0 0 100 0 0 cm BI /W 100 /H 100 /BPC 8 /CS /RGB ID abc EI Q 1 0 0 rg 0 0 100 100 re f"
	d := shadedPage(t, content, emptyResources)
	img, err := Page(d, 1, Options{Scale: 1, MaxBytes: 1000})
	if !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if c := img.At(50, 50); c.R != 255 || c.G != 255 || c.B != 255 {
		t.Errorf("the page was drawn on after it was refused: %v", c)
	}
}
