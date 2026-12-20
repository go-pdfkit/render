package render

import (
	"slices"
	"testing"

	"github.com/go-pdfkit/reader"
)

// A shading asks its function for a colour once a pixel, and a page may ask for
// the shading again and again: one slice an evaluation was two hundred
// megabytes for a four-kilobyte page, with nothing held and so nothing for the
// account to refuse. An evaluation works in what the function keeps.
func TestAFunctionAllocatesNothingOnceItHasRun(t *testing.T) {
	exponential := reader.Dict{
		"FunctionType": reader.Integer(2), "N": reader.Integer(1),
		"Domain": nums(0, 1), "C0": nums(0, 0, 0), "C1": nums(1, 0.5, 0.25),
	}
	for name, build := range map[string]func(w *reader.Writer) reader.Object{
		"sampled": func(w *reader.Writer) reader.Object {
			return w.Add(&reader.Stream{Dict: reader.Dict{
				"FunctionType": reader.Integer(0), "BitsPerSample": reader.Integer(8),
				"Size":   reader.Array{reader.Integer(2)},
				"Domain": nums(0, 1), "Range": nums(0, 1, 0, 1, 0, 1),
			}, Raw: []byte{0, 0, 0, 255, 128, 64}})
		},
		"exponential": func(*reader.Writer) reader.Object { return exponential },
		"stitching": func(*reader.Writer) reader.Object {
			return reader.Dict{
				"FunctionType": reader.Integer(3), "Domain": nums(0, 1),
				"Functions": reader.Array{exponential, exponential},
				"Bounds":    nums(0.5), "Encode": nums(0, 1, 0, 1),
			}
		},
		"calculator": func(w *reader.Writer) reader.Object {
			return w.Add(&reader.Stream{Dict: reader.Dict{
				"FunctionType": reader.Integer(4),
				"Domain":       nums(0, 1), "Range": nums(0, 1, 0, 1, 0, 1),
			}, Raw: []byte("{ dup 0.5 gt { dup 2 div } { dup 3 div } ifelse dup 3 1 roll }")})
		},
	} {
		f := fnDoc(t, build)
		if f == nil {
			t.Errorf("%s was not read", name)
			continue
		}
		in := []float64{0.75}
		if got := testing.AllocsPerRun(100, func() { f.eval(in) }); got != 0 {
			t.Errorf("%s: %v allocations an evaluation", name, got)
		}
		if in[0] != 0.75 {
			t.Errorf("%s wrote over what it was given: %v", name, in)
		}
	}
}

// What an evaluation leaves in the function's own scratch must not show in the
// next one.
func TestAFunctionKeptBetweenEvaluationsAnswersAsIfNew(t *testing.T) {
	const program = "{ dup 0.5 gt { pop 1 2 3 4 {9} } { 7 } ifelse }"
	kept := calc(t, program, 3)
	for _, x := range []float64{0.9, 0.1, 0.9, 0.1, 0.1, 0.9} {
		got := slices.Clone(kept.eval([]float64{x}))
		if want := calc(t, program, 3).eval([]float64{x}); !slices.Equal(got, want) {
			t.Errorf("at %v: %v, and %v from a new one", x, got, want)
		}
	}
}

// A block chooses between the blocks it pushed itself, and leaves none behind.
func TestABlockSeesOnlyTheBlocksItPushed(t *testing.T) {
	for _, c := range []struct {
		program string
		want    []float64
	}{
		// The inner block pushes {8} and uses it for nothing; the last if is {7}'s.
		{"{ pop 5 1 {7} 1 { {8} } if if }", []float64{5, 7}},
		// The inner ifelse has one block of its own: it is passed over, and what
		// the outer program pushed is neither run nor dropped.
		{"{ pop 5 1 {7} 1 { {8} ifelse } if if }", []float64{5, 7}},
		// The chosen block uses one of its own and leaves {7} to the last if.
		{"{ pop 5 1 {7} 0 {1} { 1 {6} if pop } ifelse if }", []float64{5, 7}},
	} {
		if got := calc(t, c.program, len(c.want)).eval([]float64{0}); !closeEnough(got, c.want) {
			t.Errorf("%s gave %v, want %v", c.program, got, c.want)
		}
	}
}

// The roll is done in place; every turn of every length is checked against the
// definition, which is that the number at i goes to i+j, round the end.
func TestARollPutsEachNumberWhereTheDefinitionSays(t *testing.T) {
	for n := 1; n <= 6; n++ {
		for j := -2*n - 1; j <= 2*n+1; j++ {
			st := []float64{-1} // under the run, and not part of it
			for i := 0; i < n; i++ {
				st = append(st, float64(i))
			}
			want := slices.Clone(st)
			for i := 0; i < n; i++ {
				want[1+((i+j)%n+n)%n] = float64(i)
			}
			if got := psRoll(append(st, float64(n), float64(j))); !slices.Equal(got, want) {
				t.Errorf("%d numbers rolled by %d: %v, want %v", n, j, got, want)
			}
		}
	}
}

// The sh operator paints over a box. It used to make a grid of ones the size of
// the clip each time it ran.
func TestAShadingOverTheWholeClipMakesNoGrid(t *testing.T) {
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	pages := everyReservation()
	for _, name := range []string{"sh", "a mesh"} {
		drawHook = func(r *renderer) {
			r.mem.probe = func(_ int, n int64) {
				if n == 100*100*8 {
					t.Errorf("%s: a grid of the whole clip was reserved", name)
				}
			}
		}
		if _, _, err := renderPage(shadedPage(t, pages[name].content, pages[name].build), 1, Options{Scale: 1}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
