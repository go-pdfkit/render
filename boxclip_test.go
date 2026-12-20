package render

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/go-gfx/gfx/geometry"
	"github.com/go-gfx/gfx/raster"
	"github.com/go-gfx/gfx/vector"
	"github.com/go-pdfkit/reader"
)

// drawnBox clips to a box the way clipToBox did before it said the shape was a
// rectangle: by rasterising the outline. It is what clipToBox is compared with.
func drawnBox(r *renderer, g *gstate, box [4]float64) {
	p := &userPath{}
	p.moveTo(box[0], box[1])
	p.lineTo(box[2], box[1])
	p.lineTo(box[2], box[3])
	p.lineTo(box[0], box[3])
	p.closePath()
	r.device().clipPath(g, p, g.ctm, vector.NonZero, [4]float64{}, false)
}

// A box clips to the same pixels, by the same amounts, whether it is carried as
// four numbers or rasterised: at every edge, whichever way round its corners
// are, however far off the page, and when a corner is not a place at all.
func TestABoxClipsAsItsOutlineDoes(t *testing.T) {
	inf, nan := math.Inf(1), math.NaN()
	boxes := [][4]float64{
		{5, 5, 15, 15},
		{5.25, 6.5, 15.125, 17.75},
		{0.1, 0.2, 0.3, 0.7},       // inside one pixel
		{7.3, 2.1, 7.9, 30.6},      // inside one column
		{15.125, 17.75, 5.25, 6.5}, // both reversed
		{15.125, 6.5, 5.25, 17.75}, // one reversed
		{4, 4, 4, 20},              // no width
		{-10, -10, 50, 50},         // all of the page
		{-10.5, 3.3, 8.8, 60},      // across two edges
		{60, 60, 70, 70},           // off the page
		{-1e9, -1e9, 1e9, 1e9},
		{nan, 5, 15, 15},
		{5, 5, nan, 15},
		{5, nan, 15, nan},
		{5, 5, inf, 15},
		{-inf, -inf, inf, inf},
	}
	matrices := map[string]geometry.Matrix{
		"as is":     {Xx: 1, Yy: 1},
		"flipped":   {Xx: 1, Yy: -1, Y0: 40},
		"mirrored":  {Xx: -1.1, Yy: 0.9, X0: 39.7, Y0: 0.3},
		"shrunk":    {Xx: 0.013, Yy: 0.017, X0: 8.4, Y0: 9.6},
		"flattened": {Xx: 1, Yy: 0, Y0: 12.5},
		"turned":    {Xx: 0.8, Yx: 0.6, Xy: -0.6, Yy: 0.8, X0: 12},
	}
	under := map[string]*[4]float64{"on the page": nil, "in a clip": {3.5, 4.5, 22.25, 19.75}}
	for name, m := range matrices {
		for where, first := range under {
			for _, box := range boxes {
				r := &renderer{img: raster.New(40, 40)}
				a, b := &gstate{ctm: geometry.Matrix{Xx: 1, Yy: 1}}, &gstate{ctm: geometry.Matrix{Xx: 1, Yy: 1}}
				if first != nil {
					drawnBox(r, a, *first)
					drawnBox(r, b, *first)
				}
				a.ctm, b.ctm = m, m
				r.clipToBox(a, box)
				drawnBox(r, b, box)
			pixels:
				for y := 0; y < 40; y++ {
					for x := 0; x < 40; x++ {
						if got, want := a.clip.at(x, y), b.clip.at(x, y); got != want {
							t.Errorf("%s, %s, %v: %v let through at %d,%d, and %v by the outline", name, where, box, got, x, y, want)
							break pixels
						}
					}
				}
			}
		}
	}
}

// A corner can be a number and still be too far for the outline, whose edges are
// lost when the slope between them is worked out: the box then let nothing
// through. Carried as four numbers it lets through what the same box does with
// its far corners brought near, on the same side of the page.
func TestABoxWithAFarCornerClipsAsANearOne(t *testing.T) {
	const far, near = 1e300, 1e6
	same := geometry.Matrix{Xx: 1, Yy: 1}
	for _, c := range []struct {
		name      string
		m         geometry.Matrix
		box, like [4]float64
	}{
		{"all round", same, [4]float64{-far, -far, far, far}, [4]float64{-near, -near, near, near}},
		{"two edges on the page", same, [4]float64{-far, 5.5, 20.5, far}, [4]float64{-near, 5.5, 20.5, near}},
		{"a band", same, [4]float64{-math.MaxFloat64, 2, math.MaxFloat64, 9.5}, [4]float64{-near, 2, near, 9.5}},
		{"beyond the page", same, [4]float64{far, far, 1.1 * far, 1.1 * far}, [4]float64{near, near, 2 * near, 2 * near}},
		{"made far by the matrix", geometry.Matrix{Xx: 1e200, Yy: 1e200}, [4]float64{-10, -10, 50, 50}, [4]float64{-near, -near, near, near}},
	} {
		r := &renderer{img: raster.New(40, 40)}
		a, b := &gstate{ctm: c.m}, &gstate{ctm: same}
		r.clipToBox(a, c.box)
		drawnBox(r, b, c.like)
	pixels:
		for y := 0; y < 40; y++ {
			for x := 0; x < 40; x++ {
				if got, want := a.clip.at(x, y), b.clip.at(x, y); got != want {
					t.Errorf("%s: %v let through at %d,%d, want %v", c.name, got, x, y, want)
					break pixels
				}
			}
		}
	}
}

// A corner that is a number can be put past the last one by the matrix, on one
// axis alone. The outline loses that corner and lets nothing through, and the
// box has to agree with it: as four numbers it would let through a band of the
// page. An infinite corner in the file does not show this, because the zero in
// the matrix makes its other coordinate not a number, which is refused later.
func TestABoxTheMatrixOverflowsClipsAsItsOutline(t *testing.T) {
	const huge = 1e200
	wide := geometry.Matrix{Xx: huge, Yy: 1}
	tall := geometry.Matrix{Xx: 1, Yy: huge}
	for _, c := range []struct {
		name string
		m    geometry.Matrix
		box  [4]float64
	}{
		{"right", wide, [4]float64{5 / huge, 5, huge, 15}},
		{"left", wide, [4]float64{-huge, 5, 15 / huge, 15}},
		{"left and right", wide, [4]float64{-huge, 5, huge, 15}},
		{"bottom", tall, [4]float64{5, 5 / huge, 15, huge}},
		{"top", tall, [4]float64{5, -huge, 15, 15 / huge}},
		{"top and bottom", tall, [4]float64{5, -huge, 15, huge}},
	} {
		r := &renderer{img: raster.New(40, 40)}
		a, b := &gstate{ctm: c.m}, &gstate{ctm: c.m}
		r.clipToBox(a, c.box)
		drawnBox(r, b, c.box)
	pixels:
		for y := 0; y < 40; y++ {
			for x := 0; x < 40; x++ {
				if got, want := a.clip.at(x, y), b.clip.at(x, y); got != want {
					t.Errorf("%s: %v let through at %d,%d, and %v by the outline", c.name, got, x, y, want)
					break pixels
				}
			}
		}
	}
}

// A box that holds all of what is already let through narrows nothing, so the
// clip is left as it was; one that cuts into it, or only touches the pixels at
// its edge in part, adds its link.
func TestABoxAroundTheClipAddsNoLink(t *testing.T) {
	for _, c := range []struct {
		box  [4]float64
		kept bool
	}{
		{[4]float64{10, 10, 20, 20}, true},
		{[4]float64{0, 0, 40, 40}, true},
		{[4]float64{10.5, 10, 20, 20}, false},
		{[4]float64{10, 10.5, 20, 20}, false},
		{[4]float64{10, 10, 19.5, 20}, false},
		{[4]float64{10, 10, 20, 19.5}, false},
		{[4]float64{30, 30, 40, 40}, false},
	} {
		r := &renderer{img: raster.New(40, 40)}
		g := &gstate{ctm: geometry.Matrix{Xx: 1, Yy: 1}}
		r.clipToBox(g, [4]float64{10, 10, 20, 20})
		was := g.clip
		if was == nil {
			t.Fatal("no clip was made")
		}
		r.clipToBox(g, c.box)
		if kept := g.clip == was; kept != c.kept {
			t.Errorf("%v: the clip was left alone = %v, want %v", c.box, kept, c.kept)
		}
	}

	// With nothing clipped yet there is nothing to leave alone: the box is the
	// clip, even when it is the page.
	r := &renderer{img: raster.New(40, 40)}
	g := &gstate{ctm: geometry.Matrix{Xx: 1, Yy: 1}}
	r.clipToBox(g, [4]float64{30, 30, 50, 50})
	if g.clip.at(5, 5) != 0 || g.clip.at(35, 35) != 1 {
		t.Errorf("the first box let through %v outside it and %v inside", g.clip.at(5, 5), g.clip.at(35, 35))
	}
}

// Paths are lent in nesting order: an inner stream never gets the one an outer
// stream is still building, and the next stream gets it back empty.
func TestAPathLentToAStreamIsItsOwn(t *testing.T) {
	r := &renderer{}
	outer := r.borrowPath()
	outer.moveTo(1, 2)
	inner := r.borrowPath()
	if inner == outer {
		t.Fatal("two streams were lent one path")
	}
	inner.moveTo(3, 4)
	inner.lineTo(5, 6)
	r.returnPath()
	if len(outer.segs) != 1 {
		t.Errorf("the outer path has %d segments, want its 1", len(outer.segs))
	}
	if again := r.borrowPath(); again != inner || len(again.segs) != 0 {
		t.Errorf("the path returned came back the same = %v, with %d segments", again == inner, len(again.segs))
	}
	r.returnPath()

	// What outlives the stream is not in the account, so it is kept small.
	for i := 0; i <= keptSegs; i++ {
		outer.lineTo(float64(i), 0)
	}
	outer.device(geometry.Matrix{Xx: 1, Yy: 1})
	r.returnPath()
	if outer.segs != nil || outer.mapped.Len() != 0 {
		t.Errorf("a long path was kept: room for %d segments, %d mapped", cap(outer.segs), outer.mapped.Len())
	}
	if r.pathsUsed != 0 {
		t.Errorf("%d paths still out", r.pathsUsed)
	}
}

// allocatedBy is what one page allocates in all, whoever it is charged to.
func allocatedBy(t *testing.T, content string, build func(w *reader.Writer) reader.Dict) int64 {
	t.Helper()
	d := shadedPage(t, content, build)
	before := totalAlloc()
	if _, err := Page(d, 1, Options{Scale: 4}); err != nil {
		t.Fatal(err)
	}
	return int64(totalAlloc() - before)
}

// Using the same thing again costs the state it needs and not a picture of its
// box. A page here is 400 by 400 pixels, so a float32 grid of it is 640 kB, and
// the content is a few bytes a use: at a grid each, kilobytes make hundreds of
// megabytes with nothing held for the account to refuse.
func TestUsingABoxAgainMakesNoGrid(t *testing.T) {
	const grid = 400 * 400 * 4
	form := func(w *reader.Writer) reader.Dict {
		return reader.Dict{"XObject": reader.Dict{"F": w.Add(&reader.Stream{Dict: reader.Dict{
			"Type": reader.Name("XObject"), "Subtype": reader.Name("Form"),
			"BBox": nums(0, 0, 99.5, 99.5),
		}, Raw: []byte("0 0 1 1 re f")})}}
	}
	for _, c := range []struct {
		name, use string
		build     func(w *reader.Writer) reader.Dict
	}{
		{"a form", "/F Do ", form},
		{"a shading", "/S sh ", func(*reader.Writer) reader.Dict {
			return reader.Dict{"Shading": reader.Dict{"S": reader.Dict{
				"ShadingType": reader.Integer(2), "ColorSpace": reader.Name("DeviceGray"),
				"Coords": nums(0, 0, 100, 0),
				"Function": reader.Dict{"FunctionType": reader.Integer(2), "N": reader.Integer(1),
					"Domain": nums(0, 1), "C0": nums(0), "C1": nums(1)},
			}}}
		}},
	} {
		const more = 20
		once := allocatedBy(t, c.use, c.build)
		many := allocatedBy(t, strings.Repeat(c.use, 1+more), c.build)
		if each := (many - once) / more; each > grid/10 {
			t.Errorf("%s: %d bytes for each use after the first, and a grid is %d", c.name, each, grid)
		}
	}
}

// A cached tiling reads the shape it fills after it has drawn its cell, and the
// cell's content is free to use the rasteriser the shape came from.
func TestACachedTilingKeepsTheShapeItFills(t *testing.T) {
	pattern := func(content string) func(w *reader.Writer) reader.Dict {
		return func(w *reader.Writer) reader.Dict {
			return reader.Dict{"Pattern": reader.Dict{"P": w.Add(&reader.Stream{Dict: reader.Dict{
				"PatternType": reader.Integer(1), "PaintType": reader.Integer(1), "TilingType": reader.Integer(1),
				"BBox": nums(0, 0, 1, 1), "XStep": reader.Integer(1), "YStep": reader.Integer(1),
				"Resources": reader.Dict{},
			}, Raw: []byte(content)})}}
		}
	}
	// A triangle, so that the shape is a grid and not a rectangle; the cell is
	// filled by a rectangle, then by two triangles over the same one. The steps
	// are one unit, so that the triangle's box takes more than maxTiles of them.
	if 80*80 <= maxTiles {
		t.Fatalf("a box of 80 by 80 cells is replayed and not cached: maxTiles is %d", maxTiles)
	}
	const fill = "/Pattern cs /P scn 10 10 m 90 10 l 50 90 l f"
	var pages []string
	for _, cell := range []string{
		"1 0 0 rg 0 0 1 1 re f",
		"1 0 0 rg 0 0 1 1 re f 0 0 m 1 0 l 1 1 l f 0 0 m 0 1 l 1 1 l f",
	} {
		img, err := Page(shadedPage(t, fill, pattern(cell)), 1, Options{Scale: 2})
		if err != nil {
			t.Fatal(err)
		}
		if c := img.At(100, 120); c.R < 250 || c.G > 5 {
			t.Errorf("%q: the middle of the triangle is %v, want red", cell, c)
		}
		wantWhite(t, img, 24, 40)
		wantWhite(t, img, 176, 40)
		pages = append(pages, fmt.Sprint(img.Pix))
	}
	if pages[0] != pages[1] {
		t.Error("what the cell draws with changed the shape that was filled")
	}
}
