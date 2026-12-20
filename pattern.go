package render

import (
	"image/color"
	"math"

	"github.com/go-gfx/gfx/geometry"
	"github.com/go-gfx/gfx/raster"
	"github.com/go-pdfkit/reader"
)

// A pattern is what a page uses instead of a colour when what it wants is not
// one: a gradient, or a little drawing repeated over an area. Both are named
// through the Pattern colour space and then used as a fill or a stroke.
type pattern struct {
	// shading is set for a shading pattern, the second kind.
	shading *shading
	// content, resources, bbox, xstep and ystep are what a tiling pattern —
	// the first kind, and by far the commoner — is made of.
	content   []byte
	resources reader.Dict
	bbox      []float64
	xstep     float64
	ystep     float64
	// matrix maps the pattern's own space onto the page's, which is the
	// default space of the page rather than whatever transform is in force.
	matrix geometry.Matrix
	// uncoloured says the pattern draws in the colour the page names rather
	// than in colours of its own.
	uncoloured bool
	colour     color.RGBA
}

// readPattern reads a pattern out of the page's resources.
func (r *renderer) readPattern(name reader.Name, resources reader.Dict) *pattern {
	e := r.named(resources, "Pattern", name)
	if e == nil {
		return nil
	}
	entry := r.resolve(e)
	dict, ok := reader.ToDict(entry)
	stream, isStream := reader.ToStream(entry)
	if isStream {
		dict, ok = stream.Dict, true
	}
	if !ok {
		return nil
	}
	p := &pattern{matrix: geometry.Identity()}
	if m, ok := matrixOf(r.floatArray(dict.Get("Matrix"))); ok {
		p.matrix = m
	}
	kind, _ := reader.ToInt(r.resolve(dict.Get("PatternType")))
	switch kind {
	case 2:
		p.shading = r.readShading(dict.Get("Shading"), resources)
		if p.shading == nil {
			return nil
		}
		return p
	case 1:
		if !isStream {
			return nil
		}
		data, img, err := r.salvaged(stream)
		if err != nil || img != "" {
			return nil
		}
		p.content = data
		p.resources, _ = r.doc.GetDict(dict, "Resources")
		if p.resources == nil {
			p.resources = resources
		}
		p.bbox = r.floatArray(dict.Get("BBox"))
		if len(p.bbox) < 4 {
			return nil
		}
		p.xstep, _ = reader.ToFloat(r.resolve(dict.Get("XStep")))
		p.ystep, _ = reader.ToFloat(r.resolve(dict.Get("YStep")))
		if p.xstep == 0 {
			p.xstep = p.bbox[2] - p.bbox[0]
		}
		if p.ystep == 0 {
			p.ystep = p.bbox[3] - p.bbox[1]
		}
		if paint, _ := reader.ToInt(r.resolve(dict.Get("PaintType"))); paint == 2 {
			p.uncoloured = true
		}
		return p
	}
	return nil
}

// paintShading puts a shading on the page wherever a coverage grid says to.
// The grid is the shape being filled, or nil when the sh operator asked for the
// shading on its own, which covers the whole of the box.
func (r *renderer) paintShading(g *gstate, sh *shading, m geometry.Matrix, cov []float64, ox, oy, w, h int, alpha float64) {
	inv, ok := m.Invert()
	if !ok || alpha <= 0 {
		return
	}
	var drawn *meshRaster
	if sh.mesh != nil {
		// A colour for every pixel of the box, for as long as it takes to paint.
		held := int64(w) * int64(h) * 4
		if !r.reserve(held) {
			return
		}
		defer r.unreserve(held)
		drawn = sh.mesh.rasterise(m, ox, oy, w, h, r.charge)
	}
	for y := 0; y < h; y++ {
		if r.charge(w) {
			return
		}
		for x := 0; x < w; x++ {
			a := alpha
			if cov != nil {
				a *= cov[y*w+x]
			}
			if g.clip != nil {
				a *= g.clip.at(ox+x, oy+y)
			}
			if g.softMask != nil {
				a *= maskLevel(g.softMask[(oy+y)*r.img.W+(ox+x)])
			}
			if a <= 0 {
				continue
			}
			p := inv.TransformPoint(geometry.Point{X: float64(ox+x) + 0.5, Y: float64(oy+y) + 0.5})
			var c color.RGBA
			var ok bool
			if drawn != nil {
				if c, ok = drawn.at(ox+x, oy+y); !ok || !sh.insideBBox(p.X, p.Y) {
					c, ok = sh.away()
				}
			} else {
				c, ok = sh.at(p.X, p.Y)
			}
			if !ok {
				continue
			}
			r.img.Set(ox+x, oy+y, blend(r.img.At(ox+x, oy+y), c, a))
			r.markPixel(ox+x, oy+y, a)
		}
	}
}

// wholeClip is the box the sh operator paints over: that of the clip and not
// the page, since nothing is painted past it, so a shading under a one-point
// clip costs one point, whatever the size of the page.
//
// It is a box and not a grid of ones. A page may ask for a shading again and
// again, and a grid made each time is eight bytes a pixel each time, to say
// nothing that the box does not.
func (r *renderer) wholeClip(g *gstate) (ox, oy, w, h int) {
	if g.clip != nil {
		return g.clip.ox, g.clip.oy, g.clip.w, g.clip.h
	}
	return 0, 0, r.img.W, r.img.H
}

// drawShading is the sh operator: paint a shading over everything the clip
// allows, in the space the current transform names.
func (r *renderer) drawShading(g *gstate, operands []reader.Object, resources reader.Dict) {
	if len(operands) == 0 {
		return
	}
	name, ok := reader.ToName(operands[0])
	if !ok {
		return
	}
	e := r.named(resources, "Shading", name)
	if e == nil {
		return
	}
	sh := r.readShading(e, resources)
	if sh == nil {
		return
	}
	r.device().shade(g, sh)
}

// paintCoverage puts a rasterised shape on the page in the colour in force --
// or, when that colour is a PATTERN, by running the pattern's own content
// through the shape.
//
// It is one function because it is one rule: a pattern IS a colour, so every
// place that paints with a colour has to honour it. Written out at each call
// site instead, it was honoured when filling a path and forgotten when filling
// a glyph, so a tiling pattern set as the text colour drew solid grey letters
// where poppler drew patterned ones -- 31% of the pixels of the page that
// measures it.
func (r *renderer) paintCoverage(g *gstate, p *pattern, cov []float64, ox, oy, w, h int, c color.RGBA, alpha float64, resources reader.Dict) {
	if p != nil {
		// cov is the rasteriser's own scratch, which a pattern's content writes
		// over as it runs: whoever reads it after that keeps a copy, and the
		// others -- a shading runs no content, and tiles are drawn through a
		// clip made before the first of them -- need none.
		r.fillWithPattern(g, p, cov, ox, oy, w, h, alpha, resources)
		return
	}
	r.paint(g, cov, ox, oy, w, h, c, alpha)
}

// fillWithPattern paints a coverage grid with a pattern rather than a colour.
func (r *renderer) fillWithPattern(g *gstate, p *pattern, cov []float64, ox, oy, w, h int, alpha float64, resources reader.Dict) {
	// A pattern is placed in the page's own space, not in whatever transform
	// is in force where it is used: its own matrix maps pattern space onto
	// that, and the page's own transform maps it onto the image.
	m := r.base.Mul(p.matrix)
	if p.shading != nil {
		r.paintShading(g, p.shading, m, cov, ox, oy, w, h, alpha)
		return
	}
	r.tile(g, p, m, cov, ox, oy, w, h, alpha)
}

// maxTiles bounds how many times one pattern may be drawn, so that a pattern
// whose step is tiny cannot ask for the whole afternoon.
var maxTiles = 4096

// tile runs a tiling pattern's content once for every place it lands inside
// the shape being filled.
func (r *renderer) tile(g *gstate, p *pattern, m geometry.Matrix, cov []float64, ox, oy, w, h int, alpha float64) {
	// A pattern drawn from inside a cell that is being cached is not drawn,
	// whatever its own step: the cell runs its content several times, and each
	// level of nesting would multiply the cells of the one above.
	if r.depth >= maxFormDepth || r.inCell {
		return
	}
	inv, ok := m.Invert()
	if !ok {
		return
	}
	// Which tiles can reach the box being filled: the box's corners, in the
	// pattern's own space, say how far the tiling has to run.
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, c := range [][2]float64{{0, 0}, {1, 0}, {1, 1}, {0, 1}} {
		q := inv.TransformPoint(geometry.Point{
			X: float64(ox) + c[0]*float64(w),
			Y: float64(oy) + c[1]*float64(h),
		})
		minX, minY = math.Min(minX, q.X), math.Min(minY, q.Y)
		maxX, maxY = math.Max(maxX, q.X), math.Max(maxY, q.Y)
	}
	xstep, ystep := math.Abs(p.xstep), math.Abs(p.ystep)
	if xstep < 1e-6 || ystep < 1e-6 {
		return
	}
	// The tile range and its product are judged as floats, BEFORE anything
	// becomes an int: the extents come from the file (ISO 32000-1:2008 8.7.3.1,
	// XStep, YStep, BBox and Matrix are all the file's numbers), and the
	// product of two ints that each fit can wrap past maxTiles to a small or
	// negative count. A NaN or an infinity fails every comparison below, so it
	// is refused as well.
	fi0 := math.Floor((minX - p.bbox[2]) / xstep)
	fi1 := math.Ceil((maxX - p.bbox[0]) / xstep)
	fj0 := math.Floor((minY - p.bbox[3]) / ystep)
	fj1 := math.Ceil((maxY - p.bbox[1]) / ystep)
	nx, ny := fi1-fi0+1, fj1-fj0+1
	if !(nx*ny <= float64(maxTiles)) {
		// Too many cells to replay one by one, and a pattern fills its area
		// however fine it is: draw one period and read the shape from it. A
		// range that is not a number lands here too, and is refused there.
		r.tileCached(g, p, m, inv, cov, ox, oy, w, h, alpha)
		return
	}
	// The decoded content stays held for as long as the tiles run.
	held := int64(len(p.content))
	if !r.reserve(held) {
		return
	}
	defer r.unreserve(held)
	// The COUNT is bounded above, but where the run starts is not: two numbers
	// of 1e30 differ by zero in a float64, so a count of one can sit anywhere,
	// and converting a float outside the range of an int is not defined in Go
	// (and on a 32-bit build wraps). Every index must fit an int32.
	const maxTileIndex = 1 << 30
	for _, f := range [...]float64{fi0, fi1, fj0, fj1} {
		if !(f >= -maxTileIndex && f <= maxTileIndex) {
			return
		}
	}
	i0, i1, j0, j1 := int(fi0), int(fi1), int(fj0), int(fj1)
	// Everything the tiles draw goes through the shape being filled, so the
	// clip is narrowed to it first. The pattern's content begins from a clean
	// colour — black, in no pattern — because a pattern is not drawn inside
	// itself: leaving the pattern in force would have every fill in its own
	// cell start the whole thing again.
	inner := r.patternState(g, p, alpha)
	r.narrow(&inner, cov, ox, oy, w, h, true)
	// The shape's grid is the tiles' to share, and goes when they are done.
	defer func() { r.unreserve(inner.owned) }()
	r.depth++
	defer func() { r.depth-- }()
	// One state is lent for all the tiles: run copies it, and a state of its own
	// for each would be garbage by the next.
	cell := r.frame(gstate{})
	defer r.release()
	for j := j0; j <= j1; j++ {
		for i := i0; i <= i1; i++ {
			// Each tile is one operation and one area of drawing, so a
			// pattern of thousands of empty tiles meets the operation
			// ceiling and the clock like any other content does.
			if r.ops++; r.ops > maxOperations || r.ranOut || r.charge(w*h) {
				return
			}
			*cell = inner.clone()
			cell.ctm = m.Mul(geometry.Matrix{Xx: 1, Yy: 1,
				X0: float64(i) * xstep, Y0: float64(j) * ystep})
			// ISO 32000-1:2008 8.7.3.1, Table 75: the /BBox "shall be used to
			// clip the pattern cell", or one tile's overhang lands on its neighbour's.
			r.clipToBox(cell, [4]float64{p.bbox[0], p.bbox[1], p.bbox[2], p.bbox[3]})
			r.run(p.content, p.resources, *cell)
		}
	}
}

// patternState is the graphics state a pattern's content begins from, built on
// the state g that used it.
func (r *renderer) patternState(g *gstate, p *pattern, alpha float64) gstate {
	inner := g.clone()
	inner.fillAlpha, inner.strokeAlpha = alpha, alpha
	inner.fill, inner.stroke = color.RGBA{A: 255}, color.RGBA{A: 255}
	inner.fillSpace, inner.strokeSpace = deviceGray, deviceGray
	inner.fillPattern, inner.strokePattern = nil, nil
	// A pattern's content runs in the DEFAULT graphics state, not in the one
	// that used it (8.7.3.1: "the graphics state shall be initialised to its
	// default values" -- the transform and what it is drawn through
	// excepted). The colour above is that rule already; the text state is the
	// same rule and was missing.
	//
	// What it costs: a page that sets `2 Tr` -- fill AND stroke -- before
	// drawing text through a pattern had every glyph of the PATTERN stroked
	// as well, in a colour the pattern never set. Measured on the page that
	// draws an X and an O through a tiling pattern of red letters: 1349
	// glyphs painted red and 1372 painted black over them, and the page came
	// out with no red in it at all where poppler drew 4% of its pixels red.
	inner.text = textState{}
	inner.lineWidth, inner.miterLimit = 1, 10
	inner.lineCap, inner.lineJoin = 0, 0
	inner.dash, inner.dashPhase = nil, 0
	if p.uncoloured {
		inner.fill, inner.stroke = p.colour, p.colour
		inner.fillSpace, inner.strokeSpace = deviceRGB, deviceRGB
		inner.fixedColour = true
	}
	return inner
}

// maxCellOverlap is how many neighbours a cell's box is drawn into on the cached
// path: the cell is drawn once for each, and a box reaching further is cut there.
const maxCellOverlap = 4

// maxCellPixels bounds the bitmap one cell is rendered to.
const maxCellPixels = 1 << 22

// tileCached paints a pattern whose cells are too many to replay (ISO 32000-1
// 8.7.3.1: the cell is replicated "as many times as necessary" to fill the
// area) by drawing ONE period of the tiling into a bitmap, reserved in the
// account for as long as it is held, and reading every pixel of the shape from
// it. The cost is the pixels of the shape, not the cells.
func (r *renderer) tileCached(g *gstate, p *pattern, m, inv geometry.Matrix, cov []float64, ox, oy, w, h int, alpha float64) {
	// (tile has already refused the depth and a pattern inside a cached cell.)
	if _, raster := r.device().(rasterDevice); !raster {
		return
	}
	r.inCell = true
	defer func() { r.inCell = false }()
	xstep, ystep := math.Abs(p.xstep), math.Abs(p.ystep)
	bw, bh := p.bbox[2]-p.bbox[0], p.bbox[3]-p.bbox[1]
	// How many pixels of the page one step is: the bitmap keeps that resolution.
	sx := math.Hypot(m.Xx, m.Xy) * xstep
	sy := math.Hypot(m.Yx, m.Yy) * ystep
	fcw, fch := math.Max(1, math.Round(sx)), math.Max(1, math.Round(sy))
	if !(sx > 0 && sy > 0 && bw > 0 && bh > 0 && fcw*fch <= maxCellPixels) {
		return
	}
	cw, ch := int(fcw), int(fch)
	kx, ky := math.Ceil(bw/xstep)-1, math.Ceil(bh/ystep)-1
	// A cell that overlaps itself more than maxCellOverlap times is drawn that
	// many times and no more: the period is covered by what the nearest
	// neighbours paint, and the rest of the overlap is an approximation of a
	// pattern whose step is far finer than the pixel it lands on.
	if !(kx <= maxCellOverlap) {
		kx = maxCellOverlap
	}
	if !(ky <= maxCellOverlap) {
		ky = maxCellOverlap
	}
	// The paper, the grid of how much was painted, and what composing reads.
	held := int64(cw) * int64(ch) * 8
	if !r.reserve(held) {
		return
	}
	defer r.unreserve(held)
	content := int64(len(p.content))
	if !r.reserveUnbacked(content) { // decoded once, and kept by the decode cache
		return
	}
	defer r.unreserve(content)
	// The shape is read after the cell has been drawn, and drawing the cell
	// writes over the rasteriser's scratch, which is where it came from.
	shape := int64(len(cov)) * 8
	if !r.reserve(shape) {
		return
	}
	defer r.unreserve(shape)
	cov = append([]float64(nil), cov...)
	paper := raster.New(cw, ch)
	fill(paper, black)
	painted := make([]float32, cw*ch)

	// Pattern space onto the bitmap: the period starts at the box's corner.
	toCell := geometry.Scale(float64(cw)/xstep, float64(ch)/ystep).
		Mul(geometry.Translate(-p.bbox[0], -p.bbox[1]))
	inner := r.patternState(g, p, 1)
	inner.clip, inner.softMask = nil, nil
	wasImg, wasPainted, wasBase := r.img, r.painted, r.base
	wasTm, wasTlm := r.tm, r.tlm
	wasDev := r.dev
	r.img, r.painted, r.base = paper, painted, toCell
	r.dev = rasterDevice{r}
	r.depth++
	func() {
		for dj := -int(ky); dj <= 0; dj++ {
			for di := -int(kx); di <= 0; di++ {
				// At most (maxCellOverlap+1)^2 cells, and run stops at the budget.
				r.ops++
				cell := inner.clone()
				cell.ctm = toCell.Mul(geometry.Translate(float64(di)*xstep, float64(dj)*ystep))
				r.clipToBox(&cell, [4]float64{p.bbox[0], p.bbox[1], p.bbox[2], p.bbox[3]})
				r.run(p.content, p.resources, cell)
			}
		}
	}()
	r.depth--
	r.dev = wasDev
	r.img, r.painted, r.base = wasImg, wasPainted, wasBase
	r.tm, r.tlm = wasTm, wasTlm

	n := len(painted)
	for y := 0; y < h; y++ {
		// The pixels of a row cost like any other fill; once the clock is gone
		// the page stops at its next operation.
		r.charge(w)
		for x := 0; x < w; x++ {
			a := cov[y*w+x] * alpha
			if g.clip != nil {
				a *= g.clip.at(ox+x, oy+y)
			}
			if g.softMask != nil {
				a *= maskLevel(g.softMask[(oy+y)*r.img.W+(ox+x)])
			}
			if a <= 0 {
				continue
			}
			q := inv.TransformPoint(geometry.Point{X: float64(ox+x) + 0.5, Y: float64(oy+y) + 0.5})
			u, v := (q.X-p.bbox[0])/xstep, (q.Y-p.bbox[1])/ystep
			u, v = u-math.Floor(u), v-math.Floor(v)
			// A coordinate beyond what a float can place gives no number, and an
			// int of it is whatever the machine makes of it: wrapped into the
			// bitmap, it reads some pixel of it and never outside.
			k := (int(v*float64(ch))*cw+int(u*float64(cw)))%n + n
			k %= n
			cover := float64(painted[k])
			if cover <= 0 {
				continue
			}
			c := color.RGBA{A: 255}
			c.R = uint8(math.Min(255, math.Round(float64(paper.Pix[k*4])/cover)))
			c.G = uint8(math.Min(255, math.Round(float64(paper.Pix[k*4+1])/cover)))
			c.B = uint8(math.Min(255, math.Round(float64(paper.Pix[k*4+2])/cover)))
			r.img.Set(ox+x, oy+y, blend(r.img.At(ox+x, oy+y), c, a*cover))
			r.markPixel(ox+x, oy+y, a*cover)
		}
	}
}
