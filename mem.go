package render

import (
	"errors"
	"unsafe"

	"github.com/go-gfx/gfx/vector"
	"github.com/go-pdfkit/reader"
)

// ErrTooLarge says the page asked for more memory than [Options.MaxBytes]
// allows. The image returned with it holds what had been drawn by then, as
// with [ErrTimedOut].
var ErrTooLarge = errors.New("render: the page asked for more memory than Options.MaxBytes allows")

// ErrInternal says drawing the page failed in a way that was not the file's
// fault to describe: a panic in this package or in the rasteriser was caught at
// the entry point and turned into this error, so a caller drawing somebody
// else's file keeps its process (and, under GOOS=js, its tab). The panic value
// is in the message.
var ErrInternal = errors.New("render: internal error while drawing the page")

// Memory accounting.
//
// Three rounds of review each found one more allocation a content stream could
// size and nothing counted: a coverage grid kept for every q level, a page of
// float32 for every soft mask, a copy of the paper for every group. Fixing each
// where it was found leaves the next one to be found the same way, so the bound
// is kept in ONE place instead. Every allocation whose size a file chooses --
// the clip grids, the soft masks and their scratch paper, a group's saved
// pixels, a decoded picture, the path under construction, the scratch grids of
// a shading -- is reserved here BEFORE it is made, and given back when its
// owner goes. A reservation past the limit is refused: the allocation is not
// made, the page stops being drawn, and Page answers ErrTooLarge.
//
// What is counted is what the renderer allocates beyond the page image itself
// (which MaxPixels already bounds) and beyond what the decoders and the
// rasteriser allocate for their own working storage, which are bounded by the
// input and by the page respectively. The peak is exposed to tests as
// renderer.mem.peak.
type account struct {
	// limit is the most that may be held at once; zero or less means unlimited
	// (the counters still run, so a test can read the peak).
	limit, used, peak int64
	// over records that a reservation was refused. Every loop that draws asks
	// for it through overrun and charge, so the page ends at the next
	// operation, and Page reports ErrTooLarge.
	over bool
	// under records a release of more than was held, which only a bug in the
	// pairing of reserve and unreserve can cause.
	under bool
	// calls counts the reservations asked for, and failAt, when set, refuses the
	// one numbered so: a test walks every reservation in a page and refuses each
	// in turn, which no limit can do when two of them ask for the same size.
	calls, failAt int
	// probe, when set, is told each reservation as it is asked for. A test uses
	// it to read what the process had allocated at that moment, so it can say
	// that a refused reservation was followed by no allocation of its size.
	probe func(call int, n int64)
}

// segBytes is what a path segment is counted as: the segment itself, doubled
// because append grows by doubling, so the count is never below the real cost.
var segBytes = int64(2 * unsafe.Sizeof(userSeg{}))

// reserve asks to hold n more bytes. It says false, and holds nothing, when that
// would pass the limit or when the page has already been refused; the caller
// must then not make the allocation. n is an int64 because it is the product of
// numbers a file chose, and the product of two ints does not fit a 32-bit one.
func (r *renderer) reserve(n int64) bool {
	m := &r.mem
	if m.over {
		return false
	}
	m.calls++
	if m.probe != nil {
		m.probe(m.calls, n)
	}
	if n < 0 || m.calls == m.failAt || (m.limit > 0 && n > m.limit-m.used) {
		m.over = true
		return false
	}
	m.used += n
	if m.used > m.peak {
		m.peak = m.used
	}
	return true
}

// unreserve gives n bytes back. The count never goes below zero, so a release
// that was not preceded by its reservation cannot raise the limit.
func (r *renderer) unreserve(n int64) {
	if r.mem.used -= n; r.mem.used < 0 {
		r.mem.used = 0
		// A test reads this: giving back what was never granted is a bug that
		// the clamp would otherwise hide.
		r.mem.under = true
	}
}

// room is what the account has left, for a decoder that can stop while it
// works. Zero means no limit, which is what the reader reads it as too.
func (r *renderer) room() int64 {
	if r.mem.limit <= 0 {
		return 0
	}
	if left := r.mem.limit - r.mem.used; left > 0 {
		return left
	}
	return 1
}

// pageBytes is what an allocation of bytesPerPixel for every pixel of the page
// costs, in the int64 it cannot overflow.
func (r *renderer) pageBytes(bytesPerPixel int64) int64 {
	return int64(r.img.W) * int64(r.img.H) * bytesPerPixel
}

// edgeBytes is what one edge the rasteriser keeps is counted as: the edge is
// four float64, doubled because append grows by doubling, as segBytes is.
const edgeBytes = 64

// maxEdgeBudget keeps the budget handed to the rasteriser inside an int on
// every target.
const maxEdgeBudget = 1 << 30

// armEdges tells the rasteriser how many edges the account has room for, so a
// path cannot make it hold more than the page may. With no limit the
// rasteriser keeps the budget it works out from the surface.
func (r *renderer) armEdges() int {
	if r.mem.limit <= 0 {
		r.rz.SetEdgeBudget(0)
		return 0
	}
	n := (r.mem.limit - r.mem.used) / edgeBytes
	if n < 1 {
		n = 1
	}
	if n > maxEdgeBudget {
		n = maxEdgeBudget
	}
	r.rz.SetEdgeBudget(int(n))
	return int(n)
}

// minEdgeBudget is the least the rasteriser's own budget can be: a stop below it
// was made by the account, not by the rasteriser's own policy.
const minEdgeBudget = 1 << 14

// settleEdges charges the edges the rasteriser holds after a paint against the
// account, for the instant it holds them, so the peak shows them, and refuses
// the page when the account was what stopped the path.
func (r *renderer) settleEdges(budget int) {
	n := int64(r.rz.EdgeCount()) * edgeBytes
	if r.reserve(n) {
		r.unreserve(n)
	}
	if budget > 0 && budget < minEdgeBudget && r.rz.Truncated() {
		r.mem.over = true
	}
}

// fillEdges is Rasterizer.Fill under the account.
func (r *renderer) fillEdges(p *vector.Path, rule vector.FillRule) (cov []float64, ox, oy, w, h int, ok bool) {
	budget := r.armEdges()
	cov, ox, oy, w, h, ok = r.rz.Fill(p, rule, r.img.W, r.img.H)
	r.settleEdges(budget)
	return
}

// strokeEdges is Rasterizer.StrokeWith under the account.
func (r *renderer) strokeEdges(p *vector.Path, style vector.StrokeStyle) (cov []float64, ox, oy, w, h int, ok bool) {
	budget := r.armEdges()
	cov, ox, oy, w, h, ok = r.rz.StrokeWith(p, style, r.img.W, r.img.H)
	r.settleEdges(budget)
	return
}

// defaultMaxBytes is the limit when Options.MaxBytes is zero: 256 MiB of
// headroom, which is what a page of ordinary size needs for everything it
// allocates at once, plus sixteen bytes for every pixel of the page, which is
// four page-sized RGBA copies (a group's paper, a soft mask's paper and the
// float grids that go with them) at the size the page really is. A4 at 300 dots
// to the inch is 8.7 million pixels and so about 400 MiB.
func defaultMaxBytes(pixels int64) int64 {
	return 256<<20 + 16*pixels
}

// owns records that the graphics state in force holds n more bytes, which are
// given back when the state is dropped: see gstate.owned.
func (r *renderer) owns(g *gstate, n int64) bool {
	if !r.reserve(n) {
		return false
	}
	g.owned += n
	return true
}

// maxSaveDepth is how many q operators may be open at once in one content
// stream. The format's implementation-limits annex (ISO 32000, Annex C) gives
// a figure for this nesting that this change did not open; the number here is
// this package's own choice, large enough that no ordinary file reaches it and
// small enough that a page cannot be made to hold a gigabyte of saved states,
// which two hundred thousand of them did. A q past the limit is ignored, and so
// is the Q that closes it, so the pairs after it still match.
const maxSaveDepth = 256

// imageBytes is what drawing a picture is reserved for: the pixels it decodes
// into, once more when it names a mask, which is read into a grid of its own.
// A picture the decoder will refuse for its size costs nothing, since nothing
// is allocated for it; Width and Height are the file's numbers, so they are
// bounded before they are multiplied.
func (r *renderer) imageBytes(dict reader.Dict) int64 {
	w := int64(intOr(resolve(r.doc, dict.Get("Width")), 0))
	h := int64(intOr(resolve(r.doc, dict.Get("Height")), 0))
	if w <= 0 || h <= 0 || w > 1<<28 || h > 1<<28 {
		return 0
	}
	bpp := int64(4)
	if r.mayPackOneByte(dict) {
		bpp = 1
	}
	n := w * h * bpp
	if n > maxImageBytes {
		return 0
	}
	for _, key := range []reader.Name{"SMask", "Mask"} {
		if _, ok := reader.ToStream(resolve(r.doc, dict.Get(key))); ok {
			return 2 * n
		}
	}
	return n
}
