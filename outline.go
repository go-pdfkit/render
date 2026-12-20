package render

import (
	"strings"

	"github.com/go-opentype/opentype"
	"github.com/go-pdfkit/pdffont"
	"github.com/go-pdfkit/reader"
)

// maxOutlinedGlyphs is how many converted outlines one font keeps. A font
// program has at most 65 536 glyphs, but each outline is as large as the
// program makes it, so what a font retains is bounded here too. A variable so
// that a test can lower it.
var maxOutlinedGlyphs = 4096

// An Outliner reads the fonts of a document the way the renderer does, and
// hands their glyphs out as shapes instead of drawing them. It is how a tool
// that rewrites a content stream turns text into paths without a second
// implementation of which glyph a code stands for: the answer is the one this
// package draws, so a page rewritten with it looks like the page rendered.
//
// An Outliner is not safe for concurrent use.
type Outliner struct{ r *renderer }

// NewOutliner reads the fonts of d.
func NewOutliner(d *reader.Document) *Outliner {
	return &Outliner{r: &renderer{doc: d, fonts: map[int]*pdfFont{}}}
}

// Font reads the font a /Font resource entry stands for: an indirect
// reference or the dictionary itself. The same reference gives the same font,
// read once. ok is false when the entry is not a font dictionary.
func (o *Outliner) Font(entry reader.Object) (gf *GlyphFont, ok bool) {
	// Reading a font parses a font program out of somebody else's file. Page
	// turns a panic there into ErrInternal; a method handed back to a caller
	// that rewrites documents has no such entry point, so it answers "not a
	// font" instead of taking the caller's process with it.
	defer func() {
		if recover() != nil {
			gf, ok = nil, false
		}
	}()
	if ref, isRef := entry.(reader.Ref); isRef {
		if f, hit := o.r.fonts[ref.Num]; hit {
			// A refused font is remembered too, so that it is not read again:
			// it stays "not a font" however often it is asked for.
			if f == nil {
				return nil, false
			}
			return &GlyphFont{f, o.r}, true
		}
	}
	dict, ok := reader.ToDict(o.r.resolve(entry))
	if !ok {
		return nil, false
	}
	f := o.r.loadFont(dict)
	if ref, isRef := entry.(reader.Ref); isRef {
		o.r.fonts[ref.Num] = f
	}
	if f == nil {
		return nil, false
	}
	return &GlyphFont{f, o.r}, true
}

// Err says that something a font needed was refused, as opposed to missing or
// damaged: [ErrTooLarge] when a decode went past what the reader allows. It is
// nil otherwise.
//
// Looking here only when [Outliner.Font] says "not a font" is not enough. A font
// already handed out reads the document again in [GlyphFont.Vertical] and
// [GlyphFont.Type3Proc], which answer false when that read is refused, as they
// do when there is nothing to find. So a caller must look here after it has used
// a font and before it keeps what it made of the answers.
//
// A refusal stays: once Err is not nil every font read afterwards is refused
// (one already read is still handed out).
func (o *Outliner) Err() error {
	if o.r.mem.over {
		return ErrTooLarge
	}
	return nil
}

// A GlyphFont is one font of a document, ready to be asked for glyphs.
type GlyphFont struct {
	f *pdfFont
	r *renderer
}

// GlyphOp is one command of a glyph's outline.
type GlyphOp uint8

// The commands of an outline. A quadratic takes a control point and an end
// point, and a move or a line an end point: P[0] is the control or the end.
const (
	GlyphMove GlyphOp = iota
	GlyphLine
	GlyphQuad
	GlyphClose
)

// A GlyphSeg is one command of an outline and its points, in text space: one
// unit is the font size, so the glyph is placed by scaling it by the size.
type GlyphSeg struct {
	Op GlyphOp
	P  [2][2]float64
}

// Type3 says the glyphs are content streams ([GlyphFont.Type3Proc]) and not
// outlines.
func (g *GlyphFont) Type3() bool { return g.f.Kind() == pdffont.Type3 }

// Simple says codes are single bytes, which is when the word space applies.
func (g *GlyphFont) Simple() bool { return g.f.Kind() != pdffont.Composite }

// Vertical says the font is written top to bottom, which this package does not
// draw: a composite font with a vertical CMap (Identity-V, a name ending in
// -V, or a CMap stream with WMode 1). A caller that cannot reproduce what the
// renderer draws should refuse it. It is also false when the reader refused to
// decode what holds the encoding or its WMode, which [Outliner.Err] tells.
func (g *GlyphFont) Vertical() bool {
	if g.f.Kind() != pdffont.Composite {
		return false
	}
	switch enc := g.r.resolve(g.f.Font.Dict().Get("Encoding")).(type) {
	case reader.Name:
		return strings.HasSuffix(string(enc), "-V")
	case *reader.Stream:
		w, _ := reader.ToInt(g.r.resolve(enc.Dict.Get("WMode")))
		return w == 1
	}
	return false
}

// Codes splits a string shown with the font into its character codes.
func (g *GlyphFont) Codes(s []byte) []int { return g.f.Font.Codes(s) }

// Advance is how far the pen moves for a code, in text space: a fraction of
// the font size, before the character and word spacing are added.
func (g *GlyphFont) Advance(code int) float64 { return g.f.advance(code) }

// Embolden says the font stands in for a bold face the document does not carry
// and the renderer draws it heavier than its outline.
func (g *GlyphFont) Embolden() bool { return g.f.embolden }

// Outline is the shape of a code in text space, and false when the font has
// none (a code it does not carry, a font program that cannot be read, a
// Type 3 font). A stand-in for an italic is leaned here as it is drawn. The
// slice is shared: it must not be written to.
func (g *GlyphFont) Outline(code int) (out []GlyphSeg, found bool) {
	// A font program is parsed on the first glyph asked of it: see Font for why
	// a panic is an answer here and not a crash.
	defer func() {
		if recover() != nil {
			out, found = nil, false
		}
	}()
	// A Type 3 font has no face, so glyph says no for it.
	segs, ok := g.f.glyph(code)
	if !ok || len(segs) == 0 {
		return nil, false
	}
	// Keyed by the glyph, not the code: a CID font can map tens of thousands of
	// codes onto one glyph, and each would otherwise keep a copy of it.
	gi := g.f.glyphIndex(code)
	if out, hit := g.f.outlined[gi]; hit {
		return out, true
	}
	inv := 1 / g.f.perEm
	lean := 0.0
	if g.f.slant {
		lean = fauxSlant
	}
	out = make([]GlyphSeg, 0, len(segs))
	pt := func(x, y float64) [2]float64 { return [2]float64{(x + lean*y) * inv, y * inv} }
	for _, s := range segs {
		switch s.Op {
		case opentype.SegMoveTo:
			out = append(out, GlyphSeg{Op: GlyphMove, P: [2][2]float64{pt(s.P[0].X, s.P[0].Y)}})
		case opentype.SegLineTo:
			out = append(out, GlyphSeg{Op: GlyphLine, P: [2][2]float64{pt(s.P[0].X, s.P[0].Y)}})
		case opentype.SegQuadTo:
			out = append(out, GlyphSeg{Op: GlyphQuad, P: [2][2]float64{
				pt(s.P[0].X, s.P[0].Y), pt(s.P[1].X, s.P[1].Y)}})
		case opentype.SegClose:
			out = append(out, GlyphSeg{Op: GlyphClose})
		}
	}
	if len(g.f.outlined) < maxOutlinedGlyphs {
		if g.f.outlined == nil {
			g.f.outlined = map[opentype.GlyphIndex][]GlyphSeg{}
		}
		g.f.outlined[gi] = out
	}
	return out, true
}

// Type3Proc is the glyph procedure of a Type 3 font for a code: a content
// stream that draws the glyph in glyph space, which [GlyphFont.FontMatrix]
// maps to text space. It is false when the font has none for the code, and when
// the reader refused to decode it, which [Outliner.Err] tells.
func (g *GlyphFont) Type3Proc(code int) (*reader.Stream, bool) {
	// Only a Type 3 font has /CharProcs, and a code with no name finds nothing
	// in them: both read as no procedure.
	name, _ := g.f.Font.GlyphName(code)
	return reader.ToStream(g.r.resolve(g.f.Font.CharProcs().Get(reader.Name(name))))
}

// FontMatrix is a Type 3 font's glyph space to text space.
func (g *GlyphFont) FontMatrix() [6]float64 { return g.f.Font.FontMatrix() }

// Resources is the /Resources of a Type 3 font, nil when it has none.
func (g *GlyphFont) Resources() reader.Dict { return g.f.Font.Type3Resources() }
