package render

import (
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"testing"
)

// The sampler counts what is not yet collected. A draw that allocates a great
// deal and keeps none of it must not read as a page holding that much, and a
// draw that really holds it must.
func TestWatchHeapCountsLiveBytesNotGarbage(t *testing.T) {
	prev := debug.SetGCPercent(-1) // no collection unless asked: garbage piles up
	defer debug.SetGCPercent(prev)
	const chunk, rounds = 1 << 20, 64
	var sink []byte
	// The looks are taken by the test itself, one after each allocation, and
	// not by a sampler running beside it: a sampler that is starved on a loaded
	// machine reads after the churn has allocated many more chunks than it
	// looked at, and what it reports then depends on the scheduler. Here the
	// sequence is fixed, whatever the load.
	churn := func(keep bool) uint64 {
		const gate = 8 << 20
		s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
		runtime.GC()
		metrics.Read(s)
		base := s[0].Value.Uint64()
		var held [][]byte
		var hi uint64
		for i := 0; i < rounds; i++ {
			b := make([]byte, chunk)
			b[0] = byte(i)
			if keep {
				held = append(held, b)
			} else {
				sink = b
			}
			if v := confirmedHeap(s, base, gate, runtime.GC); v > hi {
				hi = v
			}
		}
		runtime.KeepAlive(held)
		if hi > base {
			return hi - base
		}
		return 0
	}
	// A sampler that never confirmed would read all 64 MiB of garbage; one that
	// does reads what was live, one chunk, or the garbage that was still below
	// the gate. Half of what was allocated separates the two.
	if got := churn(false); got > rounds*chunk/2 {
		t.Errorf("garbage read as live: %d bytes held after the draw, one chunk kept", got)
	}
	runtime.GC()
	if got := churn(true); got < 48<<20 {
		t.Errorf("64 MiB kept alive read as %d bytes", got)
	}
	_ = sink
}

// The page does not stop for the look: what it allocates and drops between the
// collection and the read is garbage too. Here it drops 64 MiB there, every
// time, which a starved sampler sees only on a loaded machine.
func TestConfirmedHeapLeavesOutWhatWasDroppedAfterTheCollection(t *testing.T) {
	prev := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prev)
	const chunk, gate = 1 << 20, 8 << 20
	var sink []byte
	drop := func() {
		for i := 0; i < 64; i++ {
			sink = make([]byte, chunk)
		}
	}
	s := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	runtime.GC()
	metrics.Read(s)
	base := s[0].Value.Uint64()
	drop() // past the gate, so that the look confirms
	collected := false
	got := confirmedHeap(s, base, gate, func() {
		runtime.GC()
		drop()
		collected = true
	})
	if !collected {
		t.Fatal("64 MiB past a gate of 8 were not confirmed")
	}
	if got > base+gate {
		t.Errorf("%d bytes read as live above the base, one chunk of %d kept", got-base, chunk)
	}
	_ = sink
}
