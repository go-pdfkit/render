package render

import (
	"errors"
	"testing"

	"github.com/go-gfx/gfx/vector"
)

// The rasteriser keeps an edge list while it fills or strokes a path, and that
// list is sized by the path and the stroke, not by the page: a round-capped
// dashed line two hundred points wide held 702 MB against a 4 MB account. The
// account arms the rasteriser with the room it has left and charges what it
// kept.

const roundDashed = "1 J [0.05] 0 d 200 w 0 50 m 1 5000 l S"

func TestArmEdgesGivesTheRasteriserTheRoomTheAccountHas(t *testing.T) {
	var r renderer
	// No limit: the rasteriser keeps the budget it works out from the surface.
	if got := r.armEdges(); got != 0 {
		t.Errorf("an account with no limit armed %d edges", got)
	}
	r.mem.limit = 64 * 1000
	if got := r.armEdges(); got != 1000 {
		t.Errorf("room for 1000 edges armed %d", got)
	}
	r.mem.used = r.mem.limit
	if got := r.armEdges(); got != 1 {
		t.Errorf("no room at all armed %d, want 1", got)
	}
	r.mem.used = 0
	r.mem.limit = 1 << 62
	if got := r.armEdges(); got != maxEdgeBudget {
		t.Errorf("a vast account armed %d, want %d", got, maxEdgeBudget)
	}
}

func TestTheEdgesAPathHoldsAreCharged(t *testing.T) {
	r, err := drawBounded(t, "0 0 m 100 0 l 50 100 l h f", nil, Options{MaxBytes: 4 << 20})
	if err != nil {
		t.Fatal(err)
	}
	// Three edges, at edgeBytes each, on top of the path itself.
	if r.mem.peak < 3*edgeBytes {
		t.Errorf("the peak is %d, below the three edges the rasteriser held", r.mem.peak)
	}
}

func TestAStrokeThatWouldHoldMoreThanTheAccountIsRefused(t *testing.T) {
	const limit = 4 << 20
	before := totalAlloc()
	r, err := drawBounded(t, roundDashed, nil, Options{MaxBytes: limit})
	if got := totalAlloc() - before; got > 64*limit {
		t.Errorf("%d bytes allocated against a %d byte account", got, int64(limit))
	}
	if err != nil && !errors.Is(err, ErrTooLarge) {
		t.Fatalf("err = %v", err)
	}
	if r.mem.peak > limit {
		t.Errorf("the account peaked at %d, past %d", r.mem.peak, int64(limit))
	}
}

func TestARefusalByTheAccountIsNotADrawingThatLooksComplete(t *testing.T) {
	// Room for about a thousand edges: a path that needs more is stopped by the
	// account, and the page says so instead of returning half a stroke.
	_, err := drawBounded(t, roundDashed, nil, Options{MaxBytes: 64 << 10})
	if !errors.Is(err, ErrTooLarge) {
		t.Errorf("err = %v, want ErrTooLarge", err)
	}
	// A path that fits in the same room is drawn.
	if _, err := drawBounded(t, "10 10 40 40 re f", nil, Options{MaxBytes: 64 << 10}); err != nil {
		t.Errorf("a rectangle in a small account: %v", err)
	}
}

// settleEdges blames the account for a truncated path only when the budget it
// armed was below the rasteriser's own floor, and not when there was no
// account limit to arm one from.
func TestOnlyAnAccountBudgetBelowTheFloorIsBlamedForATruncation(t *testing.T) {
	for _, c := range []struct {
		name   string
		budget int
		over   bool
	}{
		{"no limit, so no budget was armed", 0, false},
		{"one below the floor", minEdgeBudget - 1, true},
		{"at the floor, which is the rasteriser's own", minEdgeBudget, false},
	} {
		var r renderer
		r.rz.SetEdgeBudget(1000)
		p := vector.NewPath().MoveTo(0, 50).LineTo(2000, 50)
		style := vector.StrokeStyle{Width: 200, Cap: vector.RoundCap, Join: vector.RoundJoin, Dash: []float64{0, 1}}
		r.rz.StrokeWith(p, style, 100, 100)
		if !r.rz.Truncated() {
			t.Fatalf("%s: the path was not truncated", c.name)
		}
		r.settleEdges(c.budget)
		if r.mem.over != c.over {
			t.Errorf("%s: over = %v, want %v", c.name, r.mem.over, c.over)
		}
	}
}

// A stroke whose box is not a number the platform can size a grid by used to
// panic inside the rasteriser (covScratch, makeslice: len out of range) on
// amd64, where a float too large for an int converts to the most negative one;
// arm64 saturates instead and never saw it. The fix is in go-gfx/gfx, and this
// pins that the pinned version has it: the page is drawn or refused, never
// ErrInternal.
func TestAStrokeBeyondTheIntegersIsNotAPanic(t *testing.T) {
	const content = "1 0 0 0 1 0cm 1000000000 0 0 0 0 0cm 0 0m 10000000000 0l B"
	if _, err := drawBounded(t, content, nil, Options{MaxBytes: 4 << 20}); errors.Is(err, ErrInternal) {
		t.Fatalf("a panic was caught: %v", err)
	}
}
