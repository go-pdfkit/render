package render

import (
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

// The sampler counts what is not yet collected. A draw that allocates a great
// deal and keeps none of it must not read as a page holding that much, and a
// draw that really holds it must.
func TestWatchHeapCountsLiveBytesNotGarbage(t *testing.T) {
	prev := debug.SetGCPercent(-1) // no collection unless asked: garbage piles up
	defer debug.SetGCPercent(prev)
	const chunk, rounds = 1 << 20, 64
	var sink []byte
	churn := func(keep bool) uint64 {
		stop := watchHeap(8 << 20)
		var held [][]byte
		for i := 0; i < rounds; i++ {
			b := make([]byte, chunk)
			b[0] = byte(i)
			if keep {
				held = append(held, b)
			} else {
				sink = b
			}
			time.Sleep(300 * time.Microsecond) // the sampler gets to look
		}
		got := stop()
		runtime.KeepAlive(held)
		return got
	}
	// A sampler that never confirmed would read all 64 MiB of garbage; one that
	// does reads what the churn allocated between its collection and its read
	// (a few chunks, more when the machine is loaded: 17.8 MB was measured on a
	// shared machine against the 16 MB this once asserted). Half of what was
	// allocated separates the two with a wide margin on either side.
	if got := churn(false); got > rounds*chunk/2 {
		t.Errorf("garbage read as live: %d bytes held after the draw, one chunk kept", got)
	}
	runtime.GC()
	if got := churn(true); got < 48<<20 {
		t.Errorf("64 MiB kept alive read as %d bytes", got)
	}
	_ = sink
}
