// Package render turns a page of a PDF into pixels.
//
// It reads with github.com/go-pdfkit/reader and rasterises with
// github.com/go-gfx/gfx. Nothing outside those and the standard library is
// used, so it builds for js/wasm and for every architecture the fleet targets
// — which is what lets a PDF be shown in a browser tab with nothing on the far
// end.
package render

import (
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/go-gfx/gfx/geometry"
	"github.com/go-gfx/gfx/raster"
	"github.com/go-pdfkit/reader"
	"image/color"
)

// Options say how a page is to be drawn.
type Options struct {
	// Scale is device pixels per point. Zero means one, which is seventy-two
	// to the inch; [Options.DPI] is the same thing said the other way.
	Scale float64
	// DPI sets the scale from dots per inch. It is ignored when Scale is set.
	DPI float64
	// Background is painted before anything else. The zero value is opaque
	// white, which is what paper is.
	Background *color.RGBA
	// MaxPixels refuses a page that would come out larger than this, so a
	// media box a file made up cannot be asked to fill memory. Zero means
	// forty million, which is a little over A4 at 600 dots to the inch.
	MaxPixels int
	// MaxBytes bounds the memory the renderer holds at once beyond the page
	// image itself: the clip grids, the soft masks and the paper they are drawn
	// on, what a transparency group saves, the pictures being decoded and the
	// path being built. Each is reserved before it is made and given back when
	// it is dropped; a reservation past the limit is refused, drawing stops, and
	// Page returns what was drawn with ErrTooLarge.
	//
	// Zero means 256 MiB plus sixteen bytes for every pixel of the page, which
	// is about 400 MiB for A4 at 300 dots to the inch. What the decoders and the
	// rasteriser allocate for their own working storage is not in the count: it
	// is bounded by the size of the input and by the size of the page.
	//
	// The live heap is NOT bounded by MaxBytes alone. The page's decoded content
	// stands up to twice (held once, copied once while parsed), the coverage
	// grids add sixteen bytes per pixel of the page (fill and stroke) which
	// MaxPixels bounds and MaxBytes does not count, and the decoders' and
	// rasteriser's working storage is uncounted. The suite asserts 8*MaxBytes +
	// 20 MiB on small pages (worst measured 13 times at MaxBytes 4 MiB, on a
	// seed whose own working storage dominates); a large page adds its own
	// sixteen bytes per pixel.
	//
	// Time is bounded separately, by MaxDuration, and under GOOS=js a caller
	// cannot rely on abandoning a draw that has gone on too long: there is no
	// other thread to abandon it to, and a goroutine left running keeps the one
	// the tab has. The renderer itself must therefore stop, which is what
	// MaxDuration and MaxBytes make it do; set both when drawing a file that
	// somebody else wrote.
	MaxBytes int64
	// NoAnnotations leaves out what the page carries beside its content: the
	// notes, the highlights, the stamps, and the fields of a form. They are
	// drawn by default, because a filled-in form drawn without them is a form
	// with nothing in it.
	NoAnnotations bool
	// MaxDuration is how long the page may be drawn for. Zero means thirty
	// seconds ([defaultMaxDuration]); a negative value means as long as it
	// takes, which is what zero meant before round 11 of the security review
	// found that nothing but the operation count (4 million, each able to fill
	// the page) then bounded the work of a file somebody else wrote.
	//
	// Some pages take a very long time. Of 59 432 corpus pages drawn at half
	// as much again as their own size, 1 131 were still going after twenty
	// seconds, and one figure took two hundred and seventy-three. A caller
	// drawing somebody else's file — a browser tab, a queue of them, a server
	// — cannot afford to wait for the worst of those and has, until now, had
	// no way to say so: MaxPixels bounds what comes out, and nothing bounded
	// the work of making it.
	//
	// When the time runs out the page stops being drawn and comes back as far
	// as it got, with ErrTimedOut. That is deliberately not a blank: half a
	// page is worth more than nothing to somebody scrolling, and the error
	// says plainly that it is half.
	MaxDuration time.Duration
	// AllLayers draws every optional-content layer, including the ones the
	// document's default configuration turns off.
	//
	// The default is to draw what the document says it shows when it is
	// opened. On the corpus that is the same picture either way: 275 of the
	// 1 633 real forms use optional content and 161 hide a group, but not one
	// mark on any page of any of the 8 300 files measured falls inside a layer
	// its own configuration hides. See optional.go for the numbers and for why
	// the mechanism is read all the same.
	//
	// A caller that wants everything — a tool showing a layer panel, an
	// archive comparing what a file holds against what it displays — sets
	// this and gets the behaviour from before optional content was read.
	AllLayers bool
}

// ErrTimedOut says a page was still being drawn when its time ran out. The
// image returned with it holds what had been drawn by then.
var ErrTimedOut = errors.New("render: the page was still being drawn when its time ran out")

// maxBytes is how much memory the renderer may hold, beyond the image, at once.
func (o Options) maxBytes(pixels int64) int64 {
	if o.MaxBytes > 0 {
		return o.MaxBytes
	}
	return defaultMaxBytes(pixels)
}

// drawHook, when set, is called with the renderer just before the page's
// content runs. It is a test seam: it is how a panic is forced inside Page.
var drawHook func(*renderer)

// defaultMaxPixels is a little more than A4 at 600 dots to the inch.
const defaultMaxPixels = 40 << 20

// scale works out how many device pixels there are to a point.
func (o Options) scale() float64 {
	switch {
	case o.Scale > 0:
		return o.Scale
	case o.DPI > 0:
		return o.DPI / 72
	}
	return 1
}

// background is the colour the paper starts as.
func (o Options) background() color.RGBA {
	if o.Background != nil {
		return *o.Background
	}
	return color.RGBA{R: 255, G: 255, B: 255, A: 255}
}

// maxPixels is how large a page may be.
func (o Options) maxPixels() int {
	if o.MaxPixels > 0 {
		return o.MaxPixels
	}
	return defaultMaxPixels
}

// Page draws the i'th page of a document, counting from one.
func Page(d *reader.Document, i int, opt Options) (*raster.Image, error) {
	img, _, err := renderPage(d, i, opt)
	return img, err
}

// renderPage is Page, and hands back the renderer it used.
//
// Page cannot: the renderer is an implementation detail and returning it would
// make every field of it public API. But a test that wants to know how many
// times the colour space was asked has to read a counter that lives on it, and
// the alternative -- a package-level variable the renderer writes into -- is
// shared state between tests that happen to run in one process.
func renderPage(d *reader.Document, i int, opt Options) (*raster.Image, *renderer, error) {
	return renderPageWith(d, i, opt, nil)
}

// renderPageWith is renderPage with the device the marks go to chosen by mk,
// which is given the renderer once it exists. Nil means the rasteriser.
func renderPageWith(d *reader.Document, i int, opt Options, mk func(*renderer) device) (img *raster.Image, rr *renderer, err error) {
	// A panic in the interpreter or in the rasteriser, from a file nobody has
	// seen, must not take the caller with it: a browser tab running this under
	// GOOS=js has no process to lose but its own. It comes back as ErrInternal,
	// with whatever had been drawn.
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%w: %v", ErrInternal, p)
		}
	}()
	page, err := d.Page(i)
	if err != nil {
		return nil, nil, err
	}
	r := &renderer{doc: d, fonts: map[int]*pdfFont{},
		softMasks: map[softMaskKey][]uint8{}, iccSpaces: map[int]*space{}}
	box := r.pageBox(page)
	rotation := r.pageRotation(page)
	// A box or rotation the reader refused to inflate has latched the account:
	// the page ends as ErrTooLarge below, as every other refusal does.
	s := opt.scale()
	// A box with no extent is not a box, and a scale is never zero, so
	// rounding up always leaves at least one pixel.
	// The extent is judged as a float, BEFORE it becomes an int. A MediaBox is
	// a number in somebody's file and the scale is the caller's, so this
	// product can be any float at all -- and converting a float too large for
	// an int is not defined in Go. On a 32-bit build it does not even give a
	// large number, so the overflow would happen before the ceiling could
	// refuse it.
	wf := math.Ceil((box[2] - box[0]) * s)
	hf := math.Ceil((box[3] - box[1]) * s)
	if rotation == 90 || rotation == 270 {
		wf, hf = hf, wf
	}
	// A NaN or an infinity (a MediaBox of 1e999 or a scale of NaN) fails
	// every comparison, so it is refused here rather than reaching int(wf).
	if !(wf >= 0 && hf >= 0 && wf*hf <= float64(opt.maxPixels())) {
		return nil, nil, fmt.Errorf("render: page %d would be %.0f by %.0f pixels, past the limit of %d", i, wf, hf, opt.maxPixels())
	}
	w, h := int(wf), int(hf)
	img = raster.New(w, h)
	fill(img, opt.background())

	// A page's content is drawn as far as it decoded. 263 streams in 212 of
	// the 1 633 real forms cannot be decoded cleanly, and a strict read hands
	// back nothing for all of them; this package already draws a page as far as
	// it got when its time runs out, and a damaged stream is the same
	// situation arriving another way.
	//
	// Nothing that no filter decoded is ever run: the reader keeps those bytes
	// in Undecoded, set instead of Data rather than beside it, so taking Data
	// cannot reach them. A page whose /Contents is filtered as an image — a
	// JPEG where operators should be — arrives here with Data empty and a
	// cause, and is refused rather than run.
	// The error is returned, never dropped: PageContentDecoded gives one when the
	// reader REFUSED the content (its delivery ceiling, its budget), and a refusal
	// that became an empty page would be a white page the caller takes for the
	// document's own. A /Contents that points at an object the file does not hold
	// resolves to nothing without an error, and a page with no content is a blank
	// page — which is what this drew before and what other readers draw.
	d.BeginOperation() // the ceiling bounds this render, not the life of the document
	//
	// The decoded content is bounded by the memory limit, not by the reader's own
	// cap of 1 GiB: a few hundred bytes of Flate can name gigabytes of operators,
	// and a page that needs more than the whole account for its text is refused
	// while it inflates, not after.
	dec, err := d.PageContentDecodedLimit(i, opt.maxBytes(int64(w)*int64(h)))
	if err != nil {
		return nil, nil, err
	}
	if len(dec.Data) == 0 && dec.Cause != nil {
		return nil, nil, dec.Cause
	}
	content := dec.Data
	resources, _ := d.GetDict(page, "Resources")
	r.img = img
	rr = r
	r.mem.limit = opt.maxBytes(int64(w) * int64(h))
	// Every decode the document makes from here to the page's end is charged to
	// this account, including the ones made inside pdffont, which no call site
	// here could see. The document's own budget is put back on the way out.
	defer r.installDecodeBudget()()
	// The page's own decoded content is ONE copy, bounded above by MaxBytes and
	// held for the whole page. It is not reserved: the account is the sum of the
	// pieces that nest (a form inside a form, a tile inside a glyph), and this is
	// the one piece that does not. It is a stated factor, not a leak: with it the
	// process may hold up to twice MaxBytes of content, never depth times as much.
	if mk != nil {
		r.dev = mk(r)
	}
	if !opt.AllLayers {
		r.oc = r.readOptional()
	}
	// Zero is the default bound, not no bound: with none, only maxOperations
	// (4 million operations, each of which may fill a whole page) limited the
	// work, which is hours. A negative duration is the caller's explicit choice
	// to draw as long as it takes.
	switch {
	case opt.MaxDuration > 0:
		r.deadline = clock().Add(opt.MaxDuration)
	case opt.MaxDuration == 0 && defaultMaxDuration > 0:
		r.deadline = clock().Add(defaultMaxDuration)
	}
	// The rasteriser polls this once per pixel row, so a single fill the file
	// made enormous ends mid-way instead of after it. A row costs its width.
	// It is set whatever the options, because the account can run out as well
	// as the clock.
	r.rz.SetStop(func() bool { return r.charge(r.img.W) })
	if drawHook != nil {
		drawHook(r)
	}
	start := r.initialState(box, rotation, s)
	r.base = start.ctm
	r.run(content, resources, start)
	if !opt.NoAnnotations && !r.mem.over {
		r.drawAnnotations(page, start)
	}
	r.dropDecoded()
	if r.mem.over {
		return img, r, ErrTooLarge
	}
	if r.late() {
		return img, r, ErrTimedOut
	}
	return img, r, nil
}

// fill paints the whole image one colour.
func fill(img *raster.Image, c color.RGBA) {
	for y := 0; y < img.H; y++ {
		for x := 0; x < img.W; x++ {
			img.Set(x, y, c)
		}
	}
}

// initialState is the graphics state a page starts in: the transform that maps
// its own coordinates onto the image, and the defaults every page begins with.
func (r *renderer) initialState(box [4]float64, rotation int, s float64) gstate {
	// PDF counts upwards from the bottom left of the box; an image counts
	// downwards from its top left.
	flip := geometry.Matrix{
		Xx: s, Yx: 0, X0: -box[0] * s,
		Xy: 0, Yy: -s, Y0: box[3] * s,
	}
	w, h := (box[2]-box[0])*s, (box[3]-box[1])*s
	var turn geometry.Matrix
	switch rotation {
	case 90:
		turn = geometry.Matrix{Xx: 0, Yx: -1, X0: h, Xy: 1, Yy: 0, Y0: 0}
	case 180:
		turn = geometry.Matrix{Xx: -1, Yx: 0, X0: w, Xy: 0, Yy: -1, Y0: h}
	case 270:
		turn = geometry.Matrix{Xx: 0, Yx: 1, X0: 0, Xy: -1, Yy: 0, Y0: w}
	default:
		turn = geometry.Identity()
	}
	return gstate{
		ctm:         turn.Mul(flip),
		fill:        color.RGBA{A: 255},
		stroke:      color.RGBA{A: 255},
		fillSpace:   deviceGray,
		strokeSpace: deviceGray,
		lineWidth:   1,
		miterLimit:  10,
		fillAlpha:   1,
		strokeAlpha: 1,
	}
}

// pageBox is the area of the page that gets drawn: what it says should be
// visible, or the paper it is on.
func (r *renderer) pageBox(page reader.Dict) [4]float64 {
	for _, key := range []reader.Name{"CropBox", "MediaBox"} {
		if b, ok := r.rectangle(page.Get(key)); ok {
			return b
		}
	}
	return [4]float64{0, 0, 612, 792}
}

// pageRotation reads a page's /Rotate, normalised to a right angle.
func (r *renderer) pageRotation(page reader.Dict) int {
	n, ok := reader.ToInt(r.resolve(page.Get("Rotate")))
	if !ok || n%90 != 0 {
		return 0
	}
	deg := int(n) % 360
	if deg < 0 {
		deg += 360
	}
	return deg
}

// rectangle reads a PDF rectangle, normalised so the first corner is the lower
// left one — files do write them the other way round.
func (r *renderer) rectangle(o reader.Object) ([4]float64, bool) {
	var out [4]float64
	arr, ok := reader.ToArray(r.resolve(o))
	if !ok || len(arr) < 4 {
		return out, false
	}
	for i := 0; i < 4; i++ {
		v, ok := reader.ToFloat(r.resolve(arr[i]))
		if !ok {
			return out, false
		}
		out[i] = v
	}
	if out[0] > out[2] {
		out[0], out[2] = out[2], out[0]
	}
	if out[1] > out[3] {
		out[1], out[3] = out[3], out[1]
	}
	if out[0] == out[2] || out[1] == out[3] {
		return out, false
	}
	return out, true
}

// resolve follows an indirect reference. A document that opened cannot fail to
// resolve one except by REFUSAL: the object lives in an object stream the
// reader's budget would not inflate. That is the page being over what it may
// spend, so it is latched, and the page ends with ErrTooLarge instead of drawing
// as if the object were not there.
func (r *renderer) resolve(o reader.Object) reader.Object {
	out, err := r.doc.Resolve(o)
	r.latch(err)
	return out
}

// latch records a refusal of the reader (an over-budget decode, its delivery
// ceiling) against the page: the page is over its account, which ends the walk
// and is returned as [ErrTooLarge]. Every error the reader or pdffont gives
// must reach it or a return (see TestEveryReaderErrorReachesTheRefusalHelper). A
// page that ran out of time is not a refusal of size and is left to its clock.
func (r *renderer) latch(err error) {
	if errors.Is(err, reader.ErrOverBudget) && !errors.Is(err, ErrTimedOut) {
		r.mem.over = true
	}
}
