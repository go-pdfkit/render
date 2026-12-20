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
	// unbacked adds up what was granted to reserveUnbacked: bytes that are held
	// but that no allocation made here stands behind. Only a test reads it.
	unbacked int64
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

// reserveUnbacked is reserve for bytes the caller does not go on to allocate:
// storage that exists already and is used again, such as the rasteriser's edges,
// or another holder's bytes counted a second time. The limit applies to them as
// to any others. They are added up apart because the fuzz oracle takes what the
// account granted off what the process allocated, and a grant that allocated
// nothing would hide as many bytes of an allocation nobody asked for.
func (r *renderer) reserveUnbacked(n int64) bool {
	if !r.reserve(n) {
		return false
	}
	r.mem.unbacked += n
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

// hold reserves n bytes for the picture being decoded, at the moment they are
// about to be allocated and at the size they really are: the decoded stream, the
// codec's own grid, the pixels that are kept, and each mask at ITS dimensions.
// The first version charged the dictionary's width and height once, up front,
// and was wrong three ways a file could choose: a mask is its own size, three
// components are held four bytes a pixel and not one, and a codestream may say
// more than the dictionary. What is held is given back by dropPicture.
func (r *renderer) hold(n int64) bool {
	if !r.reserve(n) {
		return false
	}
	r.held += n
	return true
}

// dropPicture gives back everything hold reserved for the picture just drawn.
func (r *renderer) dropPicture() {
	r.unreserve(r.held)
	r.held = 0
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

// chargeDecode is the charge hook the page installs on its document (see
// installDecodeBudget): the reader calls it IN FLIGHT, before each growth of any
// filter's output, with the bytes about to be made, for EVERY decode the
// document performs for this page -- the ones this package makes and the ones
// made inside pdffont (font programs, ToUnicode maps, CIDToGIDMaps), which a
// call site here cannot see. It refuses a growth that does not fit what the
// account has left, and any growth once the page has run out of time.
//
// It does not reserve: what a decode produces is reserved by whoever keeps it
// (the decode cache, hold, a font), and a second reservation here would count
// the same bytes twice. It is a ceiling on one growth, which is the most the
// hook can say, since it is never told when a decode starts or ends.
//
// The real bound, stated so that nobody reads more into it: while a filter runs
// it holds its input and its output, each at most the account's limit (the
// reader's ceiling on one filter is that limit), so one decode in flight can
// stand at about twice the limit ABOVE what the account holds, and the account's
// own figure (Peak) does not include it. What the account bounds is what the page
// KEEPS; what the process holds at the worst moment is that plus this transient,
// plus the surfaces the page is (the coverage grids, which the limit does not
// govern, see heapSlack in the fuzz oracle). That is why the oracle asserts a
// stated multiple of the limit on the LIVE heap and not Peak <= limit alone.
func (r *renderer) chargeDecode(n int64) error {
	r.decodedBytes += n
	if r.mem.over {
		return ErrTooLarge
	}
	if r.late() {
		return ErrTimedOut
	}
	if r.mem.limit > 0 && n > r.mem.limit-r.mem.used {
		r.mem.over = true
		return ErrTooLarge
	}
	return nil
}

// installDecodeBudget gives the page's document this page's budget: the
// account's limit as the ceiling of one filter's output, and chargeDecode as the
// hook. The document's budget is a plain field it reads at every decode, so the
// returned function puts back what was there; a document is read by one page at
// a time, which the reader says of SetDecodeBudget too.
func (r *renderer) installDecodeBudget() (restore func()) {
	prev := r.doc.DecodeBudget()
	b := reader.DecodeBudget{Limit: prev.Limit, Charge: r.chargeDecode}
	if r.mem.limit > 0 {
		b.Limit = r.mem.limit
	}
	r.doc.SetDecodeBudget(b)
	return func() { r.doc.SetDecodeBudget(prev) }
}

// scanEnded is what a content scan that has run out says: the scanner is the
// document's, so its trial decodes of the inline images are charged to the
// page and to the delivery ceiling, and one the ceiling refused ends the scan.
// That is the page being over its account, not a page that happened to be
// short; it is refused the way every other refused reservation is.
func (r *renderer) scanEnded(s *reader.ContentScanner) {
	r.latch(s.Err())
}

// decodeSpent charges the time a decode took that is not cached: n bytes it
// produced count as that many pixels of work, and the clock is read NOW, once
// per decode, whatever the count. An image or a JBIG2 globals stream is decoded
// at every draw that names it, so a page that names one ten thousand times pays
// for ten thousand decodes, and counting operations did not see that.
func (r *renderer) decodeSpent(n int) {
	r.charge(n)
	r.late()
}

// fontHold reserves what a font read for this page keeps, for the page: the
// font is refused (false, and the page over) when it does not fit.
func (r *renderer) fontHold(n int64) bool {
	if !r.reserve(n) {
		return false
	}
	r.fontHeld += n
	return true
}

// pageBytes is what an allocation of bytesPerPixel for every pixel of the page
// costs, in the int64 it cannot overflow.
func (r *renderer) pageBytes(bytesPerPixel int64) int64 {
	return int64(r.img.W) * int64(r.img.H) * bytesPerPixel
}

// edgeBytes is what one edge the rasteriser keeps is counted as: the edge is
// four float64, doubled because append grows by doubling, as segBytes is.
const edgeBytes = 64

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
	// The account is a CEILING on the budget, not the budget: its default is
	// 256 MiB however small the page, and a round-dotted stroke on a 100 by 100
	// page measured 228 MiB of edges (3.5 million) under it, for a page that can
	// show 51 200 at the rasteriser's own rate. The rasteriser's per-surface
	// figure is what a page of this size is worth, so the lesser of the two is
	// asked for.
	if s := surfaceEdgeBudget(r.img.W, r.img.H); n > s {
		n = s
	}
	r.rz.SetEdgeBudget(int(n))
	return int(n)
}

// surfaceEdgeBudget is the edges the rasteriser grants a stroke on a surface of
// w by h when nothing sets its budget: 256 for every unit of the half-perimeter,
// at least 2^14 and at most vector.DefaultStrokeEdgeBudget. It is the rule the
// rasteriser applies, restated because it does not export it; the sum is taken
// in float so a 32-bit int cannot overflow.
func surfaceEdgeBudget(w, h int) int64 {
	n := 256 * (float64(w) + float64(h))
	switch {
	case !(n >= minEdgeBudget):
		return minEdgeBudget
	case n > vector.DefaultStrokeEdgeBudget:
		return vector.DefaultStrokeEdgeBudget
	}
	return int64(n)
}

// minEdgeBudget is the least the rasteriser's own budget can be: a stop below it
// was made by the account, not by the rasteriser's own policy.
const minEdgeBudget = 1 << 14

// settleEdges charges the edges the rasteriser holds after a paint against the
// account, for the instant it holds them, so the peak shows them, and refuses
// the page when the account was what stopped the path.
func (r *renderer) settleEdges(budget int) {
	n := int64(r.rz.EdgeCount()) * edgeBytes
	if r.reserveUnbacked(n) {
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
