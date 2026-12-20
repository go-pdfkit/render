package render

import (
	"image"
	"image/color"
	"math"

	"github.com/go-gfx/gfx/geometry"
	"github.com/go-gfx/gfx/vector"
	"github.com/go-pdfkit/reader"
)

// drawXObject handles Do, which draws something named in the resources: a form
// — a piece of content with its own transform and resources — or an image,
// which a later wave will decode.
func (r *renderer) drawXObject(g *gstate, operands []reader.Object, resources reader.Dict) {
	if len(operands) == 0 || r.depth >= maxFormDepth {
		return
	}
	name, ok := reader.ToName(operands[0])
	if !ok {
		return
	}
	entry := r.named(resources, "XObject", name)
	if entry == nil {
		return
	}
	stream, ok := reader.ToStream(r.resolve(entry))
	if !ok {
		return
	}
	// A form or an image may be on a layer of its own, named on the stream
	// rather than by a BDC around the Do.
	if entry, named := stream.Dict["OC"]; named && r.oc.hidden(r, entry) {
		return
	}
	switch sub, _ := reader.ToName(r.resolve(stream.Dict.Get("Subtype"))); sub {
	case "Form":
		r.drawForm(g, stream, resources)
	case "Image":
		r.drawImageXObject(g, stream, resources)
	}
}

// drawForm runs a form's own content inside the state that drew it, under its
// own matrix and its own bounding box.
func (r *renderer) drawForm(g *gstate, stream *reader.Stream, parent reader.Dict) {
	// (A stream that is a picture comes back with no content, and draws nothing.)
	content, _, held, err := r.salvagedHeld(stream)
	if err != nil {
		return
	}
	defer held()
	inner := r.frame(g.clone())
	defer r.release()
	if arr, ok := reader.ToArray(r.resolve(stream.Dict.Get("Matrix"))); ok && len(arr) == 6 {
		n := make([]float64, 6)
		for i := range n {
			v, ok := reader.ToFloat(r.resolve(arr[i]))
			if !ok {
				return
			}
			n[i] = v
		}
		inner.ctm = inner.ctm.Mul(matrix(n))
	}
	// A form's bounding box clips what it draws, which files rely on, and it
	// is also as far as the form can reach.
	box, hasBox := r.rectangle(stream.Dict.Get("BBox"))
	if hasBox {
		r.clipToBox(inner, box)
	}
	resources, ok := r.doc.GetDict(stream.Dict, "Resources")
	if !ok {
		resources = parent
	}
	// A pattern named inside a form is placed in the form's own space, not
	// the page's: the form's matrix and the transform that drew it both count.
	// Without this a pattern used in a figure lands wherever the page's origin
	// happens to be, which is nearly always off the shape it was meant to fill.
	was := r.base
	r.base = inner.ctm
	r.depth++
	if r.isGroup(stream) && (g.fillAlpha < 1 || g.softMask != nil) {
		r.runGroup(g, content, resources, *inner, box, hasBox)
	} else {
		r.run(content, resources, *inner)
	}
	r.depth--
	r.base = was
}

// isGroup reports whether a form says it is a transparency group, which is a
// file saying that what is inside it belongs together.
func (r *renderer) isGroup(stream *reader.Stream) bool {
	group, ok := r.doc.GetDict(stream.Dict, "Group")
	if !ok {
		return false
	}
	kind, _ := reader.ToName(r.resolve(group.Get("S")))
	return kind == "Transparency"
}

// runGroup draws a transparency group as one thing. Everything inside it goes
// on at full strength against a copy of the page, and then the whole of it is
// laid over the page at the strength in force where it was used — the alpha,
// and the soft mask, and both together.
//
// The difference this makes is the difference between a shadow that fades and
// fifty overlapping shapes each fading on their own, which is what drawing the
// contents one mark at a time comes to: every overlap doubles up and the thing
// comes out darker at its seams than anywhere else.
func (r *renderer) runGroup(g *gstate, content []byte, resources reader.Dict, inner gstate, box [4]float64, hasBox bool) {
	// Inside a group the alpha starts again at one and the mask is set aside,
	// since both are about to be applied to the result instead.
	inner.fillAlpha, inner.strokeAlpha, inner.softMask = 1, 1, nil
	dev := r.device()
	if !dev.beginGroup(g, inner.ctm, box, hasBox) {
		// The state would have handed what it owns to the run that never came.
		r.unreserve(inner.owned)
		return
	}
	r.run(content, resources, inner)
	// A group is closed even after the time ran out, since the page it drew
	// into has to be put back together; endGroup charges what it composes.
	dev.endGroup(g)
}

// boxBounds is the part of the image a rectangle in user space can reach.
func boxBounds(m geometry.Matrix, box [4]float64, w, h int) image.Rectangle {
	minX, minY := math.Inf(1), math.Inf(1)
	maxX, maxY := math.Inf(-1), math.Inf(-1)
	for _, c := range [][2]float64{{box[0], box[1]}, {box[2], box[1]}, {box[2], box[3]}, {box[0], box[3]}} {
		p := m.TransformPoint(geometry.Point{X: c[0], Y: c[1]})
		minX, minY = math.Min(minX, p.X), math.Min(minY, p.Y)
		maxX, maxY = math.Max(maxX, p.X), math.Max(maxY, p.Y)
	}
	return reach(minX, minY, maxX, maxY, w, h)
}

// reach is the part of a w by h image a box in device space can touch. The
// corners come from the file, so each is clamped as a float before it becomes
// an int, where converting a NaN or an out-of-range float is not defined in
// Go; a NaN anywhere means the box touches nothing.
func reach(minX, minY, maxX, maxY float64, w, h int) image.Rectangle {
	if math.IsNaN(minX) || math.IsNaN(minY) || math.IsNaN(maxX) || math.IsNaN(maxY) {
		return image.Rectangle{}
	}
	const lim = 1 << 30
	c := func(f float64) int { return int(math.Max(-lim, math.Min(lim, f))) }
	return image.Rect(c(math.Floor(minX)), c(math.Floor(minY)),
		c(math.Ceil(maxX))+1, c(math.Ceil(maxY))+1).Intersect(image.Rect(0, 0, w, h))
}

// clipToBox narrows the clip to a rectangle in the current user space, given by
// two opposite corners.
//
// It tells the device the shape IS a rectangle, so that a form, a soft mask or a
// pattern's cell whose box stays upright clips with four numbers. It once said
// nothing, and each use then rasterised the box and kept a grid of it: a content
// stream of four kilobytes that used one form over and over made a hundred
// megabytes of them.
func (r *renderer) clipToBox(g *gstate, box [4]float64) {
	p := &r.boxPath
	p.reset()
	p.moveTo(box[0], box[1])
	p.lineTo(box[2], box[1])
	p.lineTo(box[2], box[3])
	p.lineTo(box[0], box[3])
	p.closePath()
	r.device().clipPath(g, p, g.ctm, vector.NonZero, box, true)
}

// drawImageXObject decodes an image and puts it on the page. A stencil mask
// carries no colours of its own: it paints whatever the fill colour is, which
// is how a scanned page or a logo is drawn in one ink.
func (r *renderer) drawImageXObject(g *gstate, stream *reader.Stream, resources reader.Dict) {
	// What the picture holds is reserved as it is made, at its real size: see hold.
	defer r.dropPicture()
	s := r.decodeImage(stream.Dict, stream.Raw, resources)
	if s == nil {
		return
	}
	if mask, ok := reader.ToBool(r.resolve(stream.Dict.Get("ImageMask"))); ok && mask {
		paintStencil(s, g.fill)
	}
	r.device().image(g, s)
}

// paintStencil fills in the colour a one-bit mask is drawn in.
func paintStencil(s *sampled, c color.RGBA) {
	s.expand()
	for i := 0; i+3 < len(s.pix); i += 4 {
		s.pix[i], s.pix[i+1], s.pix[i+2] = c.R, c.G, c.B
	}
}

// drawInlineImage puts an image written into the content stream itself on the
// page. Its dictionary uses the abbreviated names an inline image is written
// with, which the reader expands.
func (r *renderer) drawInlineImage(g *gstate, im *reader.InlineImage, resources reader.Dict) {
	dict := im.Expanded()
	defer r.dropPicture()
	s := r.decodeImage(dict, im.Raw, resources)
	if s == nil {
		return
	}
	if mask, ok := reader.ToBool(r.resolve(dict.Get("ImageMask"))); ok && mask {
		paintStencil(s, g.fill)
	}
	r.device().image(g, s)
}
