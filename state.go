package render

import (
	"errors"
	"github.com/go-gfx/gfx/geometry"
	"github.com/go-gfx/gfx/raster"
	"github.com/go-gfx/gfx/vector"
	"github.com/go-pdfkit/reader"
	"image"
	"image/color"
	"time"
)

// A gstate is everything the drawing operators read and write: where things
// go, what colour they are, and what is allowed to be seen.
type gstate struct {
	ctm geometry.Matrix

	fill        color.RGBA
	stroke      color.RGBA
	fillSpace   *space
	strokeSpace *space

	// fillPattern and strokePattern stand in for the colour when the space
	// in force is the Pattern one: what is drawn is then a gradient or a
	// little drawing repeated, rather than one colour.
	fillPattern   *pattern
	strokePattern *pattern

	// fixedColour says the colour cannot be changed from here on, which is
	// what running an uncoloured pattern means: such a pattern is a shape
	// only, drawn in the colour named where it was used, and every colour
	// operator inside it is to be passed over.
	fixedColour bool

	lineWidth  float64
	lineCap    vector.LineCap
	lineJoin   vector.LineJoin
	miterLimit float64
	dash       []float64
	dashPhase  float64

	fillAlpha   float64
	strokeAlpha float64

	// text is everything the show operators read besides the string.
	text textState

	// clip is the shape everything is drawn through, or nil when nothing is
	// clipped away.
	clip *clip

	// softMask is a second such grid, and multiplies alongside the clip: a
	// clip is a shape and a soft mask is a picture, but both come down to how
	// much of each pixel a mark is allowed to reach. It is a byte a pixel
	// rather than the clip's float, because a mask is read off an eight-bit
	// picture and holding it wider than it was measured would only cost
	// memory — and a page may name a great many masks.
	softMask []uint8

	// svgClip is the id of the clip an SVG device has written for this state,
	// which nests the ones before it. Only that device reads or writes it.
	svgClip string

	// owned is how many accounted bytes THIS state holds -- the clip grids it
	// narrowed to and the soft mask it drew -- as against the ones it inherited
	// and shares with the state it was copied from. They are given back when
	// the state is dropped: a Q, the end of the stream, the end of a pattern
	// tile. maskOwned says the soft mask in force is among them, so that naming
	// another one in the same state gives that one back. See mem.go.
	owned     int64
	maskOwned bool
	// clipHeld is the part of owned that is this level's clip grids: when the
	// chain is composed into one grid the links it was made of are garbage, and
	// their share is given back.
	clipHeld int64
}

// clone copies a state for a nested use: the clip is shared until something
// narrows it, which is what makes q and Q cheap, and so is the dash array, which
// is replaced and never written into. What the original owns stays with it; the
// copy owns nothing yet.
func (g gstate) clone() gstate {
	out := g
	out.owned, out.maskOwned, out.clipHeld = 0, false, 0
	return out
}

// frame lends a graphics state that lives as long as the caller keeps it, holding
// a copy of g, and release gives it back. The device takes the state by pointer,
// and a pointer given to an interface method escapes: a state declared on the
// stack of every form, glyph and tile would cost an allocation each, where a
// frame reused from the one before costs none. Frames are taken and returned in
// nesting order.
func (r *renderer) frame(g gstate) *gstate {
	if r.framesUsed == len(r.frames) {
		r.frames = append(r.frames, new(gstate))
	}
	f := r.frames[r.framesUsed]
	r.framesUsed++
	*f = g
	return f
}

// release returns the frame last taken.
func (r *renderer) release() { r.framesUsed-- }

// keptSegs is how many segments of storage a path may come back with and still
// be kept for the next stream. The account counts a path only while its stream
// runs, so what outlives that has to be small.
const keptSegs = 64

// borrowPath lends an empty path to one content stream, and returnPath gives it
// back. A pattern runs its cell's stream thousands of times and a page its forms,
// each needing a path no larger than the last one did. Paths are taken and
// returned in nesting order, as frames are.
func (r *renderer) borrowPath() *userPath {
	if r.pathsUsed == len(r.paths) {
		r.paths = append(r.paths, &userPath{})
	}
	p := r.paths[r.pathsUsed]
	r.pathsUsed++
	p.reset()
	return p
}

// returnPath takes back the path last lent, without its storage when that has
// grown past what is worth keeping.
func (r *renderer) returnPath() {
	r.pathsUsed--
	p := r.paths[r.pathsUsed]
	p.mapped = vector.Path{}
	if cap(p.segs) > keptSegs {
		p.segs = nil
	}
}

// A renderer draws one page.
type renderer struct {
	// frames are the graphics states lent by frame(), framesUsed of them out.
	frames     []*gstate
	framesUsed int
	// paths are the outlines lent by borrowPath(), pathsUsed of them out.
	paths     []*userPath
	pathsUsed int
	// groups are the transparency groups open, innermost last: see rasterGroup.
	groups []rasterGroup
	// inCell says a tiling pattern's cell is being drawn into a bitmap: see
	// tileCached.
	inCell bool

	doc *reader.Document
	img *raster.Image
	rz  vector.Rasterizer

	// dev is where marks go, set on first use: see device().
	dev device
	// glyphPath is the outline buffer drawGlyph reuses from one glyph to the
	// next, and is nil while a glyph is being drawn.
	glyphPath *userPath

	// depth bounds how far one form may draw another.
	depth int

	// held is what the picture being drawn has reserved so far, which dropPicture
	// gives back when it is on the page: see hold.
	held int64

	// resChain is the resource dictionaries in force, outermost first.
	//
	// A form XObject's /Resources is not required to be COMPLETE, and a name
	// it does not provide is resolved in the resources that were in force
	// where the form was painted. This renderer had half of that rule: an
	// ABSENT /Resources fell back to the parent, a present one replaced it
	// wholesale, so a name the form did not list resolved to nothing and was
	// silently not drawn.
	//
	// qpdf ships a fixture for exactly this, and it is in the conformance
	// corpus: form-xobjects-some-resources2.pdf draws six 15x15 images and we
	// drew TWO, 8.54% of the page's pixels away from poppler at a worst
	// square mean of 130 levels. See go-pdfkit/render#102.
	//
	// Each stream that brings its own resources pushes them -- a form, a Type
	// 3 glyph procedure, a pattern cell, an annotation's appearance, a soft
	// mask -- and named() walks this innermost-first. maxFormDepth bounds how
	// deep it goes.
	resChain []reader.Dict

	// inlines counts the inline images [Images] has returned, so that each
	// gets a name of its own. There is no resource name to use.
	inlines int

	// decoded is the page's decode cache: see salvaged. decodedHeld is what it
	// has reserved, given back at the page's end by dropDecoded.
	streamCache map[*reader.Stream]*decodedStream
	decodedHeld int64
	// fontHeld is what the fonts read for this page have reserved (their
	// program and their maps), given back at the page's end; directFonts caches
	// a font written in place in a resource dictionary by the identity of that
	// dictionary, so a Tf that names it again, or a hundred q-saved states that
	// do, share one font. fontLoads counts the fonts actually read.
	fontHeld    int64
	directFonts map[uintptr]directFont
	fontLoads   int
	// decodedBytes counts every byte the document's filters were about to
	// produce for this page, through the charge hook; see chargeDecode.
	decodedBytes int64
	// jbig2Spent is the sum of what every JBIG2 decode of this page was priced
	// at, draw after draw; see decodeJBIG2.
	jbig2Spent int64
	// lastImageFilter is where the filter chain of the picture decodeBase read
	// last stopped; see imageFilterOf.
	lastImageFilter string

	// drawingProcs holds the object numbers of the Type 3 glyph procedures
	// currently being drawn, so that one cannot draw itself.
	//
	// A depth bound is the wrong instrument for this, and the corpus says so.
	// gh-safedocs' ContentStreamCycleType3insideType3.pdf is 2.4 KB and was the
	// slowest page of 3 208: 1 897 ms against poppler's 51 ms, 37x. Nothing was
	// unbounded -- maxFormDepth stopped the recursion at 12 and maxOperations at
	// 4.19 million marks -- but a depth bound is EXPONENTIAL IN BREADTH. A glyph
	// procedure that shows three glyphs of its own font runs 3^12 times, so the
	// page spent its whole operation budget and the 1.9 s WAS that budget.
	//
	// Refusing re-entry makes it linear: each procedure runs at most once per
	// chain. poppler does exactly this (Gfx.cc, charProcDrawing), and the reason
	// to follow it here is that it is the narrow fix -- a cycle has no meaning,
	// while a file may legitimately show the same glyph twice in a row, which a
	// set that empties on the way out still allows.
	//
	// A slice rather than a map because maxFormDepth caps it at 12 entries, and
	// scanning twelve ints beats allocating a map on every page that has a Type 3
	// font. Only a procedure reached through a reference can be named this way; a
	// direct stream has no object number and keeps the depth bound alone, which
	// is also where poppler leaves it.
	drawingProcs []int
	// tm is where the next glyph goes and tlm where the current line
	// began; both belong to the page rather than to the graphics state,
	// which is what the specification says.
	tm, tlm geometry.Matrix

	// base is the space a pattern is placed in, however the transform has
	// changed since: the transform the page started in, or — inside a form —
	// the one the form's content started in.
	base geometry.Matrix

	// fonts are the ones already read, by the object they were read from.
	fonts map[int]*pdfFont

	// softMasks are the ones already drawn, since a file names one graphics
	// state and uses it over and over.
	softMasks map[softMaskKey][]uint8

	// triples caches what a colour space made of a three-byte sample triple, for
	// the page rather than for one picture: see tripleCache for the 10.5x
	// regression that taught the difference. Each picture takes a generation, so
	// nothing is cleared between them and a page with no such picture never
	// allocates the table at all.
	triples tripleCache

	// iccSpaces are the ICCBased spaces already read, by the object their
	// profile came from.
	//
	// A file names one colour space and uses it everywhere, and reading an
	// ICCBased one means decompressing the profile stream and parsing it. On one
	// page of the corpus -- 2047_2047_5488.pdf, an 801 KB French tax form --
	// colourSpace was entered 389 times, and TWO objects accounted for 235 of
	// them: 155 and 80. The page spent 43% of its time in compress/flate,
	// reading the same two profiles again and again, and took 775 ms against
	// poppler's 95.
	//
	// The key is the profile stream's object number, so this cannot answer for
	// the wrong profile. A declined profile is cached as nil, since declining it
	// costs the same read.
	iccSpaces map[int]*space

	// masked is the buffer mask() writes into, kept so that a page does not
	// allocate a coverage grid for every mark it makes through a clip. It is
	// safe to reuse although paint() is re-entrant -- a pattern's tile draws
	// through paint again -- because the buffer's whole life is inside one
	// paint: mask fills it, Composite reads it, record reads it, and nothing
	// between those recurses.
	//
	// A government form clips two thousand times and an arXiv figure six
	// thousand; on the corpus's worst page, a 2.4 KB file whose Type 3 glyph
	// fills with a pattern that shows the same glyph, this one allocation was
	// 900 MB of 2.2 GB.
	masked []float64

	// boxPath is the outline of the box clipToBox is clipping to, reused from one
	// to the next: no device keeps a path past the call that hands it over.
	boxPath userPath

	// painted records how much of each pixel has been marked, and is set only
	// while a soft mask of the second kind is being drawn — which is the one
	// kind that asks not what came out but whether anything did.
	painted []float32

	// mem is the one account every allocation a file can size is charged to.
	mem account

	// ops counts what has been drawn, so a file cannot ask for an unbounded
	// amount of work.
	ops int

	// deadline is when this page stops being drawn, or the zero time when it
	// may take as long as it takes. checked is how many operations ago the
	// clock was last looked at, since asking the machine the time is dear
	// beside drawing a line.
	deadline time.Time
	checked  int
	// work is how many pixels have been drawn since the clock was last looked
	// at; see charge.
	work int
	// ranOut records that the time passed, so that what comes back can say
	// the page is unfinished rather than pretend it is done.
	ranOut bool

	// oc is which of the document's layers are not to be shown. It is empty
	// when the document has no optional content, and when the caller asked
	// for every layer.
	oc optional
	// mc is how deeply marked content is nested in the stream being run, and
	// hideAt the depth at which a layer that is off began — zero when nothing
	// is hidden. Marked content does not span streams, so both are saved and
	// restored around a nested one.
	mc, hideAt int

	// seen is the XObjects a walk of the resources has already entered, and
	// budget is how many pixels it may still decode. Both belong to [Images],
	// which walks the resources itself rather than running a content stream
	// and so is bounded by neither maxOperations nor the size of the page.
	seen   map[reader.Ref]bool
	budget int
	// bounded says a budget is being kept at all. Page keeps no picture — it
	// draws each one and lets it go — so only Images spends.
	bounded bool
	// refused is why the walk stopped, and is set instead of decoding the
	// picture that would have gone past the budget.
	refused error
}

// timeCheckEvery is how many operations pass between looks at the clock. A
// page of a hundred thousand operations then asks the machine the time four
// hundred times, which costs nothing measurable; asking on every operation
// would cost more than some of the operations do.
const timeCheckEvery = 256

// overrun says whether the page has been drawing for longer than it was given.
// It is asked once an operation and looks at the clock far less often.
func (r *renderer) overrun() bool {
	if r.mem.over {
		return true
	}
	if r.deadline.IsZero() {
		return false
	}
	if r.ranOut {
		return true
	}
	if r.checked++; r.checked < timeCheckEvery {
		return false
	}
	r.checked = 0
	return r.late()
}

// costCheckEvery is how many pixels of drawing pass between looks at the
// clock. Counting operations alone lets a page of a few hundred full-page
// fills run far past its budget, since each fill is worth thousands of simple
// operations; counting pixels makes the overshoot a bounded amount of drawing
// (about this many pixels), whatever the operations are.
const costCheckEvery = 1 << 16

// charge records that n pixels are about to be drawn, looks at the clock once
// enough have been, and says whether the page has run out, in which case the
// caller must draw nothing more. n is clamped so that one huge request cannot
// overflow the counter.
func (r *renderer) charge(n int) bool {
	if r.mem.over {
		return true
	}
	if r.deadline.IsZero() {
		return false
	}
	if r.ranOut {
		return true
	}
	if n < 0 {
		n = 0
	}
	if r.work += min(n, 1<<30); r.work < costCheckEvery {
		return false
	}
	r.work = 0
	return r.late()
}

// clock is the time source of the deadline; a test replaces it so that a
// budget is tested without waiting on, or depending on, the machine's clock.
var clock = time.Now

// late looks at the clock now and records that the page ran out when it did.
// It is also asked once when a page ends, since a page of fewer operations
// than timeCheckEvery would otherwise never be measured against its budget.
func (r *renderer) late() bool {
	if r.deadline.IsZero() {
		return false
	}
	if r.ranOut || clock().After(r.deadline) {
		r.ranOut = true
		return true
	}
	return false
}

// maxFormDepth is how deeply forms may nest before the page gives up.
const maxFormDepth = 12

// maxOperations bounds how much one page may be asked to draw.
const maxOperations = 1 << 22

// defaultMaxDuration is the deadline of a page whose caller set none.
const defaultDeadline = 30 * time.Second

// defaultMaxDuration is a variable only so that this package's own tests can
// draw pages that are slow under emulation without a deadline; nothing else
// assigns it.
var defaultMaxDuration = defaultDeadline

// paint puts one coverage grid on the page in one colour, through the clip.
func (r *renderer) paint(g *gstate, cov []float64, ox, oy, w, h int, c color.RGBA, alpha float64) {
	if len(cov) == 0 || alpha <= 0 {
		return
	}
	if r.charge(w * h) {
		return
	}
	if alpha < 1 || g.clip != nil || g.softMask != nil {
		if cov = r.mask(g, cov, ox, oy, w, h, alpha); cov == nil {
			return
		}
	}
	vector.Composite(r.img, cov, ox, oy, w, h, vector.SolidPaint{Color: c})
	r.record(cov, ox, oy, w, h)
}

// record notes how much of each pixel a mark covered, for a soft mask that
// asks how much was painted rather than how it came out.
func (r *renderer) record(cov []float64, ox, oy, w, h int) {
	if r.painted == nil {
		return
	}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			r.markPixel(ox+x, oy+y, cov[y*w+x])
		}
	}
}

// markPixel adds one mark's coverage to what is already there, the way one
// coat of paint over another leaves less of the paper showing.
func (r *renderer) markPixel(x, y int, a float64) {
	if r.painted == nil || a <= 0 {
		return
	}
	i := y*r.img.W + x
	was := float64(r.painted[i])
	r.painted[i] = float32(was + a*(1-was))
}

// mask multiplies a coverage grid by the clip and the alpha, into a buffer of
// its own: the rasteriser hands back its own scratch, which a tiling pattern
// reads again for the next tile, so this must not write through it.
//
// The buffer is r.masked rather than a fresh allocation. See its declaration for
// why reuse is safe under re-entry.
func (r *renderer) mask(g *gstate, cov []float64, ox, oy, w, h int, alpha float64) []float64 {
	if cap(r.masked) < len(cov) {
		// The buffer is kept for the page, so what it grows by is held for the
		// page; nil says the account would not stretch, and nothing is drawn.
		if !r.reserve(int64(len(cov)-cap(r.masked)) * 8) {
			return nil
		}
		r.masked = make([]float64, len(cov))
	}
	out := r.masked[:len(cov)]
	copy(out, cov)
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			i := y*w + x
			v := out[i] * alpha
			if g.clip != nil {
				v *= g.clip.at(ox+x, oy+y)
			}
			if g.softMask != nil {
				v *= maskLevel(g.softMask[(oy+y)*r.img.W+(ox+x)])
			}
			out[i] = v
		}
	}
	return out
}

// maskLevel turns one of a mask's bytes into how much it lets through.
func maskLevel(v uint8) float64 { return float64(v) / 255 }

// A clip is what a page is allowed to draw on: the box it has narrowed itself
// down to, and how much of each pixel inside that box is allowed through.
//
// It is kept as a box rather than as a value for every pixel of the page
// because a page narrows its clip over and over — a real government form does
// it two thousand one hundred and forty times, and an arXiv figure six
// thousand seven hundred — and a full page of floats each time is four
// kilobytes per hundred pixels of paper, whether or not the shape covers any
// of it. Measured before this: that form allocated 4 226 MB, and one figure
// asked for 97 333 MB to draw a single page.
type clip struct {
	// ox, oy, w, h is the box of the whole chain: the intersection of every
	// shape in it, so one test rejects a pixel no shape needs to be asked
	// about. A clip whose box is empty lets nothing through at all, which is
	// what a page asks for when it clips to a shape that covers no pixel.
	ox, oy, w, h int
	// cov is THIS shape's coverage, one value a pixel over the box the chain
	// had when it was added -- sox, soy, sw, sh. That box contains the chain
	// box, here and in every clip added after, because a chain box only ever
	// shrinks: so a pixel inside the chain box is inside every link's grid
	// and no link needs a bounds test of its own.
	cov              []float32
	sox, soy, sw, sh int
	// rect, when set, is this link's shape as an axis-aligned rectangle, and
	// cov is then nil: its coverage is worked out rather than stored. Most
	// clips a PDF sets are `re W n` -- 91% of 63038 over two corpora -- and
	// what vector.Rect returns is what the rasteriser would have put in the
	// grid, bit for bit, so the picture does not change.
	rect *vector.Rect
	// wx, wy, ww, wh is the part of that rectangle it covers ENTIRELY, where
	// the answer is 1 and no arithmetic is needed. A clip is asked once per
	// pixel painted through it, and most of those are nowhere near an edge:
	// without this the rectangle form is SLOWER than the grid it replaces,
	// because a grid answers with one load.
	wx, wy, ww, wh int
	// under is the clip this one narrowed, or nil. A clip is not composed
	// with it when it is made; they are multiplied at the pixels that are
	// PAINTED, of which a page has far fewer.
	under *clip
	// depth is how many links this chain has, so that a page which narrows
	// itself without end is flattened rather than walked.
	depth int
}

// clipDepth is how long a chain may get before narrow composes it into one
// grid. A page that says `W n` repeatedly without a `Q` between would
// otherwise make every painted pixel walk the lot.
//
// Composing costs the box once; walking costs the chain at every painted
// pixel. Eight is where a page with an ordinary amount of nesting never
// composes and a pathological one composes early.
const clipDepth = 8

// at is how much of one pixel of the image the clip lets through. Everything
// outside the box is outside the clip.
func (c *clip) at(x, y int) float64 {
	if c == nil {
		return 1
	}
	if x < c.ox || y < c.oy || x >= c.ox+c.w || y >= c.oy+c.h {
		return 0
	}
	// Every link in a chain carries a grid: narrow gives one to each, and
	// flatten to what it composes. The one clip that has none is the empty
	// one, whose box is empty and which the test above has already answered
	// for -- so there is no nil to check for here.
	v := 1.0
	for k := c; k != nil; k = k.under {
		if k.rect != nil {
			if x >= k.wx && x < k.wx+k.ww && y >= k.wy && y < k.wy+k.wh {
				continue // whole: multiplying by one
			}
			// Through float32 and back, because a link that stores a grid
			// stores it as float32: a rectangle that answered in float64
			// would differ from the same shape rasterised.
			v *= float64(float32(k.rect.At(x, y)))
			if v == 0 {
				return 0
			}
			continue
		}
		v *= float64(k.cov[(y-k.soy)*k.sw+(x-k.sox)])
		if v == 0 {
			// Nothing further can raise it, and a shape that hides a pixel
			// is the commonest reason a chain is walked at all.
			return 0
		}
	}
	return v
}

// flatten composes a chain into one grid over its own box, for when walking it
// at every painted pixel would cost more than composing it once.
func (c *clip) flatten() *clip {
	out := &clip{ox: c.ox, oy: c.oy, w: c.w, h: c.h,
		sox: c.ox, soy: c.oy, sw: c.w, sh: c.h, depth: 1}
	out.cov = make([]float32, c.w*c.h)
	for y := 0; y < c.h; y++ {
		for x := 0; x < c.w; x++ {
			out.cov[y*c.w+x] = float32(c.at(c.ox+x, c.oy+y))
		}
	}
	return out
}

// narrowRect intersects the clip with a rectangle whose coverage is worked out
// rather than rasterised. It is narrow's twin: the same box, the same chain,
// four numbers instead of w*h of them.
func (r *renderer) narrowRect(g *gstate, rect *vector.Rect, ox, oy, w, h int, ok bool) {
	wx, wy, ww, wh, _ := rect.Whole(r.img.W, r.img.H)
	if c := g.clip; ok && c != nil && wx <= c.ox && wy <= c.oy &&
		wx+ww >= c.ox+c.w && wy+wh >= c.oy+c.h {
		// It covers the whole of what is already let through, so it narrows
		// nothing: a form drawn inside itself sets the same box at every level,
		// and a link each time would only be walked, and then composed into a
		// grid that says what the clip below already did.
		return
	}
	next, done := r.narrowBox(g, ox, oy, w, h, ok)
	if done {
		return
	}
	next.rect = rect
	next.wx, next.wy, next.ww, next.wh = wx, wy, ww, wh
	r.push(g, next)
}

// narrowBox works out the box a narrowing leaves and builds the link for it,
// or settles the whole thing when nothing is left. It is where narrow and
// narrowRect agree about what a clip's box is, so that they cannot drift.
func (r *renderer) narrowBox(g *gstate, ox, oy, w, h int, ok bool) (next *clip, done bool) {
	if !ok {
		// The shape covered no pixel, so nothing may be drawn from here on.
		g.clip = &clip{}
		return nil, true
	}
	box := image.Rect(ox, oy, ox+w, oy+h)
	if g.clip != nil {
		box = box.Intersect(image.Rect(g.clip.ox, g.clip.oy,
			g.clip.ox+g.clip.w, g.clip.oy+g.clip.h))
	}
	box = box.Intersect(image.Rect(0, 0, r.img.W, r.img.H))
	if box.Empty() {
		g.clip = &clip{}
		return nil, true
	}
	next = &clip{ox: box.Min.X, oy: box.Min.Y, w: box.Dx(), h: box.Dy(),
		sox: box.Min.X, soy: box.Min.Y, sw: box.Dx(), sh: box.Dy(),
		under: g.clip, depth: 1}
	if g.clip != nil {
		next.depth = g.clip.depth + 1
	}
	return next, false
}

// push puts a finished link in force, composing the chain first when it has
// grown past what is worth walking at every painted pixel.
func (r *renderer) push(g *gstate, next *clip) {
	if next.depth > clipDepth {
		// The composed grid is one more page-box of float32 the state holds.
		n := int64(next.w) * int64(next.h) * 4
		if !r.owns(g, n) {
			g.clip = &clip{}
			return
		}
		next = next.flatten()
		// The links this level made are no longer reachable from the state.
		g.owned -= g.clipHeld
		r.unreserve(g.clipHeld)
		g.clipHeld = n
	}
	g.clip = next
}

// narrow intersects the clip with one coverage grid: what was already hidden
// stays hidden, and everything outside the new shape joins it.
func (r *renderer) narrow(g *gstate, cov []float64, ox, oy, w, h int, ok bool) {
	next, done := r.narrowBox(g, ox, oy, w, h, ok)
	if done {
		return
	}
	// Only this shape is stored. What the clip already in force allows is not
	// multiplied in here: a page composes far more pixels into its clips than
	// it ever paints through them -- 32 million against 226 thousand on the
	// form this was measured on -- so the product is left to the pixels that
	// are painted.
	// The grid belongs to the state that narrowed to it, and goes with it at the
	// Q that drops the state: a page that opens a level and clips in it, two
	// hundred thousand times, would otherwise hold a grid for every one. When
	// the account will not stretch to it nothing may be drawn through this
	// shape, which an empty clip says.
	held := int64(next.w) * int64(next.h) * 4
	if !r.owns(g, held) {
		g.clip = &clip{}
		return
	}
	g.clipHeld += held
	next.cov = make([]float32, next.w*next.h)
	for y := 0; y < next.h; y++ {
		row := (next.oy + y - oy) * w
		for x := 0; x < next.w; x++ {
			next.cov[y*next.w+x] = float32(cov[row+next.ox+x-ox])
		}
	}
	r.push(g, next)
}

// salvaged decodes a stream and keeps whatever the filter chain managed to
// produce, which is not the same as keeping whatever bytes are left.
//
// 263 streams in 212 of the 1 633 real forms — 13.0% of them — cannot be
// decoded cleanly, and a strict decode hands back nothing for all 263. This
// package already draws a page as far as it got when its time runs out, and a
// damaged stream is the same situation arriving a different way: half a figure
// is worth more to somebody reading a form than none of it.
//
// What must never happen is bytes no filter decoded being painted as though
// they were content. reader.Decoded keeps those in a separate field, set
// instead of Data rather than beside it, so this reads Data and cannot reach
// them. That is a type doing the work, not a flag anyone has to remember.
//
// ⛔ ONE DECODE PER OBJECT PER PAGE. Every user of a stream's decoded bytes
// comes through here -- form and pattern content, function sample tables, soft
// masks, glyph procedures, appearances, ICC profiles, meshes -- and the first
// call decodes, charges the result to the account ONCE, and caches it by the
// stream (the document hands out one *Stream per object, so the pointer is the
// object reference). Every later call, from a `scn` that re-selects the same
// pattern, a q/Q-saved state or a function referenced forty times, gets the same
// slice and decodes nothing. The charge is given back at the page's end
// (dropDecoded). Before this each use decoded and held its own copy, so the
// bytes live were a multiple of what the account said (rounds 5 and 6).
//
// A failed decode is cached as well, so a damaged stream is not inflated again
// at every use.
func (r *renderer) salvaged(stream *reader.Stream) ([]byte, reader.Name, error) {
	if e, ok := r.streamCache[stream]; ok {
		return e.data, e.img, e.err
	}
	data, img, err := r.decodeUncached(stream)
	if err == nil {
		n := int64(len(data))
		if r.reserve(n) {
			r.decodedHeld += n
		} else {
			data, img, err = nil, "", ErrTooLarge
		}
	}
	if r.streamCache == nil {
		r.streamCache = map[*reader.Stream]*decodedStream{}
	}
	r.streamCache[stream] = &decodedStream{data: data, img: img, err: err}
	return data, img, err
}

// decodedStream is one cached decode.
type decodedStream struct {
	data []byte
	img  reader.Name
	err  error
}

// dropDecoded gives back what the decode cache reserved, at the page's end.
func (r *renderer) dropDecoded() {
	r.unreserve(r.decodedHeld)
	r.decodedHeld = 0
	r.streamCache = nil
	r.unreserve(r.fontHeld)
	r.fontHeld = 0
}

// decodeUncached is the decode itself; salvaged is the only caller.
func (r *renderer) decodeUncached(stream *reader.Stream) ([]byte, reader.Name, error) {
	// Bounded by what the account has left, so a form that inflates past it stops
	// while it inflates: what it produces is never more than the account holds.
	lim := r.room()
	dec := r.doc.DecodeStreamRecoveringLimit(stream, lim)
	if dec.Cause != nil && len(dec.Data) == 0 && errors.Is(dec.Cause, reader.ErrOverBudget) &&
		!errors.Is(dec.Cause, ErrTimedOut) {
		// The decode stopped AT the account's limit, or the page's charge hook
		// refused it, or the document's delivery ceiling did (the page has drawn
		// more of this file than it may; with no limit set that is the only
		// refusal there is): the stream is larger than the page may hold, which is
		// a refusal, not a damaged file, and must not read as a form that draws
		// nothing.
		r.mem.over = true
		return nil, "", ErrTooLarge
	}
	r.decodeSpent(len(dec.Data))
	if len(dec.Data) == 0 && dec.Cause != nil {
		return nil, "", dec.Cause
	}
	return dec.Data, dec.Image, nil
}

// salvagedHeld is salvaged for content that is run while it is held: a form, a
// soft mask's form, a glyph procedure, an appearance. The decode is bounded by
// room(), but a bound is not a reservation: a form that draws itself holds one
// decoded copy per level, and twelve levels of a copy the bound allows each hold
// twelve times what the account says. The bytes are reserved here, given back by
// the release the caller defers, and a page whose copy does not fit is refused
// (ErrTooLarge) instead of drawn. release is never nil when err is nil.
func (r *renderer) salvagedHeld(stream *reader.Stream) (data []byte, img reader.Name, release func(), err error) {
	data, img, err = r.salvaged(stream)
	if err != nil {
		return nil, "", nil, err
	}
	// The copy is the cache's, charged once there: a form that draws itself holds
	// the same slice at every level, not one copy per level.
	return data, img, func() {}, nil
}

// named resolves one name in one resource category, in the resources in force:
// the innermost dictionary first, then outward.
//
// It replaces seven lookups that each read the category out of ONE dictionary.
// Each of them is a place where a form with incomplete resources lost a name:
// XObject, Font, ColorSpace, Pattern, Shading, ExtGState and Properties.
//
// A nil comes back for a name no dictionary in force provides, which is what
// the callers already handled: the entry does not resolve and nothing is drawn.
// The dictionary the caller holds is tried FIRST and the chain behind it. It
// is passed rather than read off the chain so that the parameter every one of
// these functions already takes keeps meaning what it says -- a lookup whose
// first dictionary is implicit is a lookup nobody can call directly, and the
// tests do call them directly.
func (r *renderer) named(resources reader.Dict, category, name reader.Name) reader.Object {
	if v := in(r.doc, resources, category, name); v != nil {
		return v
	}
	for i := len(r.resChain) - 1; i >= 0; i-- {
		if v := in(r.doc, r.resChain[i], category, name); v != nil {
			return v
		}
	}
	return nil
}

// in looks one name up in one dictionary's category, and answers nil for
// "not there" -- which a present /Null is not.
func in(doc *reader.Document, resources reader.Dict, category, name reader.Name) reader.Object {
	d, ok := doc.GetDict(resources, category)
	if !ok {
		return nil
	}
	v, present := d[name]
	if !present {
		return nil
	}
	return v
}
