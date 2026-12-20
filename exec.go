package render

import (
	"math"

	"github.com/go-gfx/gfx/geometry"
	"github.com/go-gfx/gfx/vector"
	"github.com/go-pdfkit/reader"
)

// A pendingClip says that the path just painted also narrows what can be seen,
// which is what W and W* mean: the clip takes effect after the paint.
type pendingClip uint8

const (
	noClip pendingClip = iota
	clipNonZero
	clipEvenOdd
)

// run executes a content stream against a graphics state.
func (r *renderer) run(content []byte, resources reader.Dict, from gstate) {
	g := r.frame(from)
	defer r.release()
	// These are the innermost resources from here on, and a name they do not
	// provide is resolved outward -- see renderer.resChain and named().
	r.resChain = append(r.resChain, resources)
	defer func() { r.resChain = r.resChain[:len(r.resChain)-1] }()
	// Marked content does not reach across streams: a form's BDC has nothing
	// to do with the page's, and a stream that opens one and never closes it
	// must not leave the next stream hidden.
	mc, hideAt := r.mc, r.hideAt
	r.mc, r.hideAt = 0, 0
	defer func() { r.mc, r.hideAt = mc, hideAt }()
	// stack is the states a q saved. Its depth is capped at maxSaveDepth, and
	// skipped counts the q operators past the cap, so that the Q that closes one
	// of them is not taken for the Q of a level that was saved.
	stack := []gstate{}
	skipped := 0
	// The path is kept in user space, where the operators wrote it: the device
	// maps it when the painting operator arrives. It is reused from one paint to
	// the next. pathHeld is what it is reserved for in the account.
	path := r.borrowPath()
	defer r.returnPath()
	var pathHeld int64
	// Everything this stream's states own is given back when it ends, however it
	// ends: the state in force, every level still saved, and the path.
	defer func() {
		r.unreserve(g.owned)
		for i := range stack {
			r.unreserve(stack[i].owned)
		}
		r.unreserve(pathHeld)
	}()
	var start, current geometry.Point
	var open bool
	clip := noClip
	// rect is the path so far when it is exactly one `re` and nothing else:
	// the x and y of two opposite corners, in user space. isRect says it is set.
	var rect [4]float64
	var isRect bool
	segments := 0

	// One operation at a time: tokenising the whole stream first would hold every
	// operation of a stream the page may stop reading after the first.
	scan := r.doc.ContentScanner(content)
	for {
		op, more := scan.Next()
		if !more {
			r.scanEnded(scan)
			break
		}
		if r.ops++; r.ops > maxOperations {
			return
		}
		if r.overrun() {
			return
		}
		n := numbers(op.Operands)
		switch op.Operator {
		case "q":
			if len(stack) >= maxSaveDepth {
				skipped++
				break
			}
			// The saved copy keeps what the state owns, and the state goes on
			// owning nothing until it narrows or masks again.
			stack = append(stack, *g)
			g.owned, g.maskOwned, g.clipHeld = 0, false, 0
		case "Q":
			if skipped > 0 {
				skipped--
			} else if len(stack) > 0 {
				r.unreserve(g.owned)
				*g = stack[len(stack)-1]
				stack = stack[:len(stack)-1]
			}
		case "cm":
			if len(n) >= 6 {
				g.ctm = g.ctm.Mul(matrix(n))
			}
		case "w":
			if len(n) >= 1 {
				g.lineWidth = n[0]
			}
		case "J":
			if len(n) >= 1 {
				g.lineCap = lineCap(n[0])
			}
		case "j":
			if len(n) >= 1 {
				g.lineJoin = lineJoin(n[0])
			}
		case "M":
			if len(n) >= 1 {
				g.miterLimit = n[0]
			}
		case "d":
			g.dash, g.dashPhase = dashPattern(op.Operands)
		case "gs":
			r.applyExtGState(g, op.Operands, resources)

		case "m":
			isRect, segments = false, segments+1
			if len(n) >= 2 {
				current = geometry.Point{X: n[0], Y: n[1]}
				start = current
				path.moveTo(current.X, current.Y)
				open = true
			}
		case "l":
			isRect, segments = false, segments+1
			if len(n) >= 2 && open {
				current = geometry.Point{X: n[0], Y: n[1]}
				path.lineTo(current.X, current.Y)
			}
		case "c":
			isRect, segments = false, segments+1
			if len(n) >= 6 && open {
				a := geometry.Point{X: n[0], Y: n[1]}
				b := geometry.Point{X: n[2], Y: n[3]}
				current = geometry.Point{X: n[4], Y: n[5]}
				path.cubicTo(a, b, current)
			}
		case "v":
			isRect, segments = false, segments+1
			if len(n) >= 4 && open {
				b := geometry.Point{X: n[0], Y: n[1]}
				end := geometry.Point{X: n[2], Y: n[3]}
				path.cubicTo(current, b, end)
				current = end
			}
		case "y":
			isRect, segments = false, segments+1
			if len(n) >= 4 && open {
				a := geometry.Point{X: n[0], Y: n[1]}
				end := geometry.Point{X: n[2], Y: n[3]}
				path.cubicTo(a, end, end)
				current = end
			}
		case "h":
			isRect, segments = false, segments+1
			if open {
				path.closePath()
				current = start
			}
		case "re":
			// A `re` short of its four numbers builds nothing, so it must
			// not be taken for a rectangle either.
			if segments == 0 && len(n) >= 4 {
				rect, isRect = [4]float64{n[0], n[1], n[0] + n[2], n[1] + n[3]}, true
			} else {
				isRect = false
			}
			segments++
			if len(n) >= 4 {
				addRect(path, n)
				current = geometry.Point{X: n[0], Y: n[1]}
				start = current
				open = true
			}

		case "S", "s", "f", "F", "f*", "B", "B*", "b", "b*", "n":
			// Rasterising maps the path again and the rasteriser keeps edges
			// for it, so painting is reserved for twice what the path holds.
			if tmp := 2 * pathHeld; r.reserve(tmp) {
				r.paintPath(g, path, op.Operator, clip, resources, rect, isRect)
				r.unreserve(tmp)
			}
			path.reset()
			r.unreserve(pathHeld)
			pathHeld = 0
			isRect, segments = false, 0
			open = false
			clip = noClip
		case "W":
			clip = clipNonZero
		case "W*":
			clip = clipEvenOdd

		case "g", "G", "rg", "RG", "k", "K", "cs", "CS", "sc", "scn", "SC", "SCN":
			r.setColour(g, op.Operator, op.Operands, resources)

		case "BDC", "BMC":
			r.mc++
			// Only the outermost hidden layer is remembered: a layer inside
			// one that is already off cannot turn it back on.
			if r.hideAt == 0 && op.Operator == "BDC" && r.hiddenProperty(op.Operands, resources) {
				r.hideAt = r.mc
			}
		case "EMC":
			if r.hideAt == r.mc {
				r.hideAt = 0
			}
			if r.mc > 0 {
				r.mc--
			}

		case "BI":
			if r.suppressed() {
				break
			}
			r.drawInlineImage(g, op.Image, resources)
		case "BT", "ET", "Tf", "Tc", "Tw", "Tz", "TL", "Ts", "Tr",
			"Td", "TD", "Tm", "T*", "Tj", "TJ", "'", "\"":
			r.runText(g, op.Operator, op.Operands, resources)
		case "sh":
			if r.suppressed() {
				break
			}
			r.drawShading(g, op.Operands, resources)
		case "Do":
			if r.suppressed() {
				break
			}
			r.drawXObject(g, op.Operands, resources)
		}
		// The path under construction is the one allocation here that grows with
		// the operators and not with the page.
		if want := int64(len(path.segs)) * segBytes; want > pathHeld {
			if !r.reserve(want - pathHeld) {
				return
			}
			pathHeld = want
		}
	}
}

// point maps a pair of user-space numbers onto the image.
func (r *renderer) point(g *gstate, x, y float64) geometry.Point {
	return g.ctm.TransformPoint(geometry.Point{X: x, Y: y})
}

// deviceRect is a user-space rectangle in device space, or nil when the
// transform in force turns it into something that is not axis-aligned. It is
// given by two opposite corners and not by a width, because a width worked out
// from corners does not always add back up to the corner it came from.
//
// It exists so that a clip which is a rectangle -- 91% of the clips in two
// corpora of 3215 documents, and every one of the 192 on the page where this
// renderer is furthest behind poppler -- can be carried as four numbers rather
// than rasterised into a coverage grid. What vector.Rect answers is what the
// rasteriser would have put in that grid, bit for bit.
func (r *renderer) deviceRect(g *gstate, box [4]float64) *vector.Rect {
	if g.ctm.Xy != 0 || g.ctm.Yx != 0 {
		// Rotated or skewed: the four corners are still a parallelogram, but
		// not one whose coverage two ranges describe.
		return nil
	}
	a := r.point(g, box[0], box[1])
	b := r.point(g, box[2], box[3])
	if !finite(a.X, a.Y, b.X, b.Y) {
		// The rasteriser drops a vertex that is not a number or not a place, and
		// draws what the others make. Four numbers cannot say that.
		return nil
	}
	x0, x1 := a.X, b.X
	if x1 < x0 {
		x0, x1 = x1, x0
	}
	y0, y1 := a.Y, b.Y
	if y1 < y0 {
		y0, y1 = y1, y0
	}
	return &vector.Rect{X0: x0, Y0: y0, X1: x1, Y1: y1}
}

// rectangle adds the four corners of a re operator, which is a closed subpath
// of its own.
func addRect(path *userPath, n []float64) {
	x, y, w, h := n[0], n[1], n[2], n[3]
	path.moveTo(x, y)
	path.lineTo(x+w, y)
	path.lineTo(x+w, y+h)
	path.lineTo(x, y+h)
	path.closePath()
}

// paintPath draws the path that has been built, in whichever of the ten ways
// the operator asks for, and then narrows the clip if one was pending.
func (r *renderer) paintPath(g *gstate, path *userPath, op string, clip pendingClip, resources reader.Dict, rect [4]float64, isRect bool) {
	switch op {
	case "s", "b", "b*":
		path.closePath()
	}
	rule := vector.NonZero
	if op == "f*" || op == "B*" || op == "b*" {
		rule = vector.EvenOdd
	}
	dev := r.device()
	if fills(op) && !r.suppressed() {
		dev.fillPath(g, path, g.ctm, rule, resources)
	}
	if strokes(op) && !r.suppressed() {
		dev.strokePath(g, path, g.ctm, resources)
	}
	if clip == noClip {
		return
	}
	rule = vector.NonZero
	if clip == clipEvenOdd {
		rule = vector.EvenOdd
	}
	dev.clipPath(g, path, g.ctm, rule, rect, isRect)
}

// fills reports whether a painting operator fills.
func fills(op string) bool {
	switch op {
	case "f", "F", "f*", "B", "B*", "b", "b*":
		return true
	}
	return false
}

// strokes reports whether a painting operator strokes.
func strokes(op string) bool {
	switch op {
	case "S", "s", "B", "B*", "b", "b*":
		return true
	}
	return false
}

// strokeStyle turns the graphics state into the style the rasteriser wants,
// with the width and the dash pattern carried from user space into the image.
func (r *renderer) strokeStyle(g *gstate) vector.StrokeStyle {
	s := scaleOf(g.ctm)
	width := g.lineWidth * s
	// A width of zero means the thinnest line the device can draw.
	if width < 1 {
		width = 1
	}
	dash := make([]float64, len(g.dash))
	for i, d := range g.dash {
		dash[i] = d * s
	}
	return vector.StrokeStyle{
		Width:      width,
		Cap:        g.lineCap,
		Join:       g.lineJoin,
		MiterLimit: g.miterLimit,
		Dash:       dash,
		DashPhase:  g.dashPhase * s,
	}
}

// scaleOf is how much a transform magnifies lengths, on average over
// direction, which is what a stroke width has to be scaled by when the
// transform is not the same in both axes.
func scaleOf(m geometry.Matrix) float64 {
	return math.Sqrt(math.Abs(m.Determinant()))
}

// matrix reads the six numbers of a cm operator.
func matrix(n []float64) geometry.Matrix {
	return geometry.Matrix{Xx: n[0], Xy: n[1], Yx: n[2], Yy: n[3], X0: n[4], Y0: n[5]}
}

// lineCap reads the number a J operator takes.
func lineCap(v float64) vector.LineCap {
	switch int(v) {
	case 1:
		return vector.RoundCap
	case 2:
		return vector.SquareCap
	}
	return vector.ButtCap
}

// lineJoin reads the number a j operator takes.
func lineJoin(v float64) vector.LineJoin {
	switch int(v) {
	case 1:
		return vector.RoundJoin
	case 2:
		return vector.BevelJoin
	}
	return vector.MiterJoin
}

// dashPattern reads the array and phase a d operator takes.
func dashPattern(operands []reader.Object) ([]float64, float64) {
	if len(operands) < 2 {
		return nil, 0
	}
	arr, ok := reader.ToArray(operands[0])
	if !ok {
		return nil, 0
	}
	out := make([]float64, 0, len(arr))
	for _, e := range arr {
		v, ok := reader.ToFloat(e)
		if !ok {
			return nil, 0
		}
		out = append(out, v)
	}
	phase, _ := reader.ToFloat(operands[1])
	return out, phase
}

// numbers reads the operands that are numbers, in order, stopping at the first
// that is not.
func numbers(operands []reader.Object) []float64 {
	out := make([]float64, 0, len(operands))
	for _, o := range operands {
		v, ok := reader.ToFloat(o)
		if !ok {
			return out
		}
		out = append(out, v)
	}
	return out
}
