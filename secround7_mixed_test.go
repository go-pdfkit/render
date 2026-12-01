package render

// Security round 7: one evaluation of a sampled function mixes at most
// 1<<maxMixedInputs corners however many inputs it declares; the inputs past
// that snap to the nearer row. These tests hold the values, not only the cost.

import (
	"bytes"
	"compress/zlib"
	"errors"
	"math"
	"testing"

	"github.com/go-pdfkit/reader"
)

// manyInputFn is a function of 16 inputs on a 2x2x...x2 grid whose one output
// is the sample's bit 15: it follows input 15 alone, so what the evaluation
// does with that input is the output.
func manyInputFn() *sampledFn {
	const n = 16
	f := &sampledFn{n: 1, bps: 8}
	for i := 0; i < n; i++ {
		f.domain = append(f.domain, 0, 1)
		f.encode = append(f.encode, 0, 1)
		f.size = append(f.size, 2)
	}
	f.rng = []float64{0, 1}
	f.decode = []float64{0, 1}
	f.samples = make([]byte, 1<<n)
	for off := range f.samples {
		if off&(1<<15) != 0 {
			f.samples[off] = 255
		}
	}
	return f
}

func evalAt(f *sampledFn, lead, last float64, nLead int) float64 {
	in := make([]float64, 16)
	for i := 0; i < nLead; i++ {
		in[i] = lead
	}
	for i := nLead; i < 16; i++ {
		in[i] = 0.5
	}
	in[15] = last
	return f.eval(in)[0]
}

func TestInputsPastTheMixingCapSnapToTheNearerRow(t *testing.T) {
	f := manyInputFn()
	// Twelve inputs on a row, then four between rows: all four mix (12 is not
	// past the cap, 4 mixing inputs are under it), so the output is the input.
	if got := evalAt(f, 0, 0.7, 12); math.Abs(got-0.7) > 1e-9 {
		t.Errorf("inputs on a row must not use the mixing allowance: got %v, want 0.7", got)
	}
	// Sixteen inputs between rows: the thirteenth and later snap.
	if got := evalAt(f, 0.5, 0.7, 0); got != 1 {
		t.Errorf("0.7 past the cap must snap up: got %v", got)
	}
	if got := evalAt(f, 0.5, 0.3, 0); got != 0 {
		t.Errorf("0.3 past the cap must snap down: got %v", got)
	}
	// Half way snaps up.
	if got := evalAt(f, 0.5, 0.5, 0); got != 1 {
		t.Errorf("0.5 past the cap must snap up: got %v", got)
	}
}

// A stream that does not fit, and one that cannot be decoded, come back from
// salvagedHeld as errors with nothing to release, not as empty content.
func TestSalvagedHeldRefusesWhatSalvagedRefuses(t *testing.T) {
	r, _ := fnRenderer(t, func(w *reader.Writer) reader.Object { return reader.Integer(1) })
	r.mem.limit = 1024
	var z bytes.Buffer
	zw := zlib.NewWriter(&z)
	zw.Write(make([]byte, 1<<16))
	zw.Close()
	big := &reader.Stream{Dict: reader.Dict{"Filter": reader.Name("FlateDecode")}, Raw: z.Bytes()}
	if data, _, release, err := r.salvagedHeld(big); !errors.Is(err, ErrTooLarge) || data != nil || release != nil {
		t.Errorf("a stream past the limit: data %d bytes, release %v, err %v", len(data), release != nil, err)
	}
	bad := &reader.Stream{Dict: reader.Dict{"Filter": reader.Name("FlateDecode")}, Raw: []byte("not zlib at all")}
	if data, _, release, err := r.salvagedHeld(bad); err == nil || data != nil || release != nil {
		t.Errorf("a stream that cannot be decoded: data %d bytes, release %v, err %v", len(data), release != nil, err)
	}
}
