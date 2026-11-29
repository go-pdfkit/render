package render

// Security round 2: work a file can ask for that no budget counted. Every
// assertion counts operations, clock reads or calls, never wall time, so none
// of them depends on the load of the machine.

import (
	"image"
	"image/color"
	"math"
	"testing"
	"time"

	"github.com/go-gfx/gfx/geometry"
	"github.com/go-gfx/gfx/raster"
	"github.com/go-gfx/gfx/vector"
	"github.com/go-pdfkit/reader"
)

func tilingPage(t *testing.T, fill string, step float64, matrix reader.Array) *reader.Document {
	t.Helper()
	return shadedPage(t, "/Pattern cs /P1 scn "+fill, func(w *reader.Writer) reader.Dict {
		return reader.Dict{"Pattern": reader.Dict{"P1": w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("Pattern"), "PatternType": reader.Integer(1),
			"PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
			"BBox": nums(0, 0, 1, 1), "XStep": reader.Real(step), "YStep": reader.Real(step),
			"Matrix":    matrix,
			"Resources": reader.Dict{},
		}, Raw: []byte("0 0 1 1 re f")})}}
	})
}

// A tile count whose int product wraps (ISO 32000-2 8.7.3.1: the steps and the
// matrix are the file's) is refused before one tile is run.
func TestTileCountThatWrapsAnIntIsRefused(t *testing.T) {
	for _, step := range []float64{1e-6, 2e-6, 1e-5} {
		d := tilingPage(t, "0 0 100 100 re f", step, nums(0.02857, 0, 0, 0.02857, 0, 0))
		done := make(chan *renderer, 1)
		go func() {
			_, r, _ := renderPage(d, 1, Options{Scale: 1})
			done <- r
		}()
		select {
		case r := <-done:
			// The count is refused as a count of tiles to replay, and the area is
			// drawn from one cached period instead: at most (maxCellOverlap+1)
			// cells of three operations each, never one per tile.
			if r.ops > 3*(maxCellOverlap+1)*(maxCellOverlap+1)+16 {
				t.Errorf("step %g: %d operations ran for a pattern whose tiles cannot be counted", step, r.ops)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("step %g: the tile loop did not end", step)
		}
	}
}

// Past the clock, the tile loop stops: a few thousand tiles are not run one by
// one after the budget is gone.
func TestTileLoopStopsWhenTheBudgetIsGone(t *testing.T) {
	d := tilingPage(t, "0 0 60 60 re f", 1, nums(1, 0, 0, 1, 0, 0))
	defer func(f func() time.Time) { clock = f }(clock)
	at := time.Unix(1000, 0)
	clock = func() time.Time { at = at.Add(time.Hour); return at }
	_, r, _ := renderPage(d, 1, Options{Scale: 1, MaxDuration: time.Minute})
	if !r.ranOut {
		t.Fatal("the page did not record that it ran out")
	}
	if r.ops > 100 {
		t.Fatalf("%d operations ran after the budget was gone, want a few", r.ops)
	}
}

// The tile loop meets the operation ceiling although its content is empty.
func TestTileLoopCountsOperations(t *testing.T) {
	d := tilingPage(t, "0 0 60 60 re f", 1, nums(1, 0, 0, 1, 0, 0))
	_, r, err := renderPage(d, 1, Options{Scale: 1})
	if err != nil {
		t.Fatal(err)
	}
	if r.ops < 3000 {
		t.Fatalf("only %d operations counted for about 3700 tiles", r.ops)
	}
}

func TestPageSizeRefusesNaNAndInfiniteScales(t *testing.T) {
	d := shadedPage(t, "0 0 10 10 re f", func(w *reader.Writer) reader.Dict { return reader.Dict{} })
	// An infinite scale gives an infinite extent; DPI is the other way in.
	for _, o := range []Options{{Scale: math.Inf(1)}, {DPI: math.Inf(1)}, {Scale: 1e300}} {
		if _, err := Page(d, 1, o); err == nil {
			t.Errorf("%+v was accepted", o)
		}
	}
	// A NaN is no scale at all and falls back to the default: it draws.
	if _, err := Page(d, 1, Options{Scale: math.NaN()}); err != nil {
		t.Errorf("a NaN scale: %v", err)
	}
}

func TestReachClampsWhatTheFileChooses(t *testing.T) {
	big := math.Pow(2, 80)
	if got := reach(-big, -big, big, big, 10, 20); got != image.Rect(0, 0, 10, 20) {
		t.Errorf("huge box reached %v", got)
	}
	if got := reach(math.NaN(), 0, 5, 5, 10, 20); !got.Empty() {
		t.Errorf("a NaN corner reached %v", got)
	}
	if got := reach(math.Inf(-1), 0, math.Inf(1), 5, 10, 20); got.Empty() {
		t.Errorf("an infinite span reached nothing")
	}
}

// A path costs by its segments before it is rasterised: a path of many segments
// reads the clock although it paints one pixel.
func TestPathIsChargedBySegments(t *testing.T) {
	defer func(f func() time.Time) { clock = f }(clock)
	reads := 0
	clock = func() time.Time { reads++; return time.Unix(9, 0) }
	r := &renderer{deadline: time.Unix(5, 0)}
	p := &userPath{}
	for i := 0; i < costCheckEvery/pathCost+1; i++ {
		p.lineTo(0, 0)
	}
	if !r.chargePath(p) {
		t.Fatal("a path past the budget was not stopped")
	}
	if reads != 1 {
		t.Fatalf("clock read %d times, want 1", reads)
	}
	small := &renderer{deadline: time.Unix(5, 0)}
	reads = 0
	q := &userPath{}
	q.moveTo(0, 0)
	q.lineTo(1, 1)
	if small.chargePath(q) || reads != 0 {
		t.Fatalf("a two-segment path read the clock (%d)", reads)
	}
}

// A mesh stops being rasterised when the page runs out, triangle by triangle,
// and each triangle is charged the pixels it reaches before it is walked.
func TestMeshIsChargedPerTriangle(t *testing.T) {
	m := &mesh{}
	for i := 0; i < 50; i++ {
		m.triangles = append(m.triangles, triangle{x: [3]float64{0, 100, 0}, y: [3]float64{0, 0, 100}})
	}
	calls, charged := 0, 0
	out := m.rasterise(geometry.Matrix{Xx: 1, Yy: 1}, 0, 0, 100, 100, func(n int) bool {
		calls++
		charged += n
		return calls >= 3
	})
	if calls != 3 {
		t.Fatalf("charge asked %d times, want it to stop the mesh at 3", calls)
	}
	if charged < 100*100/2 {
		t.Fatalf("a half-page triangle was charged %d pixels", charged)
	}
	if out == nil {
		t.Fatal("no raster")
	}
	// Corners at infinity or NaN draw nothing and charge nothing.
	m2 := &mesh{triangles: []triangle{{x: [3]float64{0, math.Inf(1), 0}, y: [3]float64{0, 0, math.NaN()}}}}
	m2.rasterise(geometry.Matrix{Xx: 1, Yy: 1}, 0, 0, 10, 10, func(n int) bool {
		t.Errorf("a triangle at infinity was charged %d", n)
		return false
	})
}

// expiredClock makes every reading an hour later than the last, so the budget
// is gone at the first look after it was set.
func expiredClock(t *testing.T) *int {
	t.Helper()
	reads := 0
	prev := clock
	t.Cleanup(func() { clock = prev })
	at := time.Unix(1000, 0)
	clock = func() time.Time { reads++; at = at.Add(time.Hour); return at }
	return &reads
}

func TestGroupCopyAndComposeAreCharged(t *testing.T) {
	r := &renderer{img: raster.New(300, 300)}
	dev := rasterDevice{r}
	g := &gstate{fillAlpha: 0.5}

	// The copy of the page the group keeps costs its area.
	r.deadline = time.Unix(2000, 0)
	reads := expiredClock(t)
	if dev.beginGroup(g, geometry.Matrix{Xx: 1, Yy: 1}, [4]float64{}, false) {
		t.Fatal("a group opened after the budget was gone")
	}
	if *reads != 1 {
		t.Fatalf("clock read %d times", *reads)
	}

	// Composing it costs a row at a time and stops when the time is gone.
	r.deadline, r.ranOut = time.Time{}, false
	if !dev.beginGroup(g, geometry.Matrix{Xx: 1, Yy: 1}, [4]float64{}, false) {
		t.Fatal("no group")
	}
	r.deadline = time.Unix(2000, 0)
	*reads = 0
	dev.endGroup(g)
	if *reads != 1 || !r.ranOut {
		t.Fatalf("compose: reads=%d ranOut=%v, want it to stop at the first look", *reads, r.ranOut)
	}
	if len(r.groups) != 0 {
		t.Fatal("the group was left open")
	}
}

func TestATriangleOutsideThePatchCostsNothing(t *testing.T) {
	m := &mesh{triangles: []triangle{{x: [3]float64{500, 600, 500}, y: [3]float64{0, 0, 100}}}}
	m.rasterise(geometry.Matrix{Xx: 1, Yy: 1}, 0, 0, 10, 10, func(n int) bool {
		t.Errorf("charged %d for a triangle off the patch", n)
		return false
	})
}

// The device refuses to rasterise a path it cannot afford, for a fill and for a
// stroke alike, without a gfx call.
func TestDeviceRefusesAPathPastTheBudget(t *testing.T) {
	expiredClock(t)
	p := &userPath{}
	p.moveTo(0, 0)
	for i := 0; i < 2*costCheckEvery/pathCost; i++ {
		p.lineTo(50, 50)
	}
	for _, stroke := range []bool{false, true} {
		r := &renderer{img: raster.New(100, 100), deadline: time.Unix(2000, 0)}
		dev := rasterDevice{r}
		g := &gstate{fill: color.RGBA{A: 255}, stroke: color.RGBA{A: 255}, fillAlpha: 1, strokeAlpha: 1, lineWidth: 1}
		if stroke {
			dev.strokePath(g, p, geometry.Matrix{Xx: 1, Yy: 1}, nil)
		} else {
			dev.fillPath(g, p, geometry.Matrix{Xx: 1, Yy: 1}, vector.NonZero, nil)
		}
		if !r.ranOut {
			t.Errorf("stroke=%v: the path was not charged", stroke)
		}
		for _, b := range r.img.Pix {
			if b != 0 {
				t.Fatalf("stroke=%v: pixels were painted", stroke)
			}
		}
	}
}
