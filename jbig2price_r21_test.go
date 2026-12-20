package render

import (
	"runtime"
	"testing"
)

// allocated is the bytes the codec allocates over one decode, which is what a
// price is an upper bound of.
func r21Allocated(data, globals []byte) uint64 {
	runtime.GC()
	var a, b runtime.MemStats
	runtime.ReadMemStats(&a)
	_, _ = jbig2Decode(data, globals)
	runtime.ReadMemStats(&b)
	return b.TotalAlloc - a.TotalAlloc
}

// TestTheWalkNeverPricesBelowTheCodec: for every segment type, with an empty
// body and with a short zero body, and repeated, a stream the walk admits is
// priced at no less than the codec allocates for it, measured in bytes.
func TestTheWalkNeverPricesBelowTheCodec(t *testing.T) {
	if testing.Short() {
		t.Skip("allocation measurements")
	}
	for typ := 0; typ < 64; typ++ {
		for _, body := range [][]byte{nil, make([]byte, 8), make([]byte, 32)} {
			for _, k := range []int{1, 7} {
				data := r17PageInfo(0, 1, 1)
				for i := 0; i < k; i++ {
					data = append(data, jbig2Segment(uint32(i+1), byte(typ), false, []byte{0}, false, body, uint32(len(body)))...)
				}
				ok, _, cost := jbig2Priced(data, 1, 1, 0, true, 0)
				if !ok {
					continue
				}
				got := r21Allocated(data, nil)
				if int64(got) > cost {
					t.Errorf("type %d body %d x%d: the codec allocated %d bytes, the walk priced %d", typ, len(body), k, got, cost)
				}
			}
		}
	}
}
