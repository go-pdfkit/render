package render

import (
	"reflect"
	"runtime"
	"testing"
)

// The cache of fonts written in place is keyed by the address of their
// dictionary, which is an identity only while the dictionary lives. Every entry
// holds the dictionary its key is the address of, so the address cannot be
// handed to another map while the entry exists.
func TestR17DirectFontCacheHoldsItsKeys(t *testing.T) {
	d := shadedPage(t, tfNested(0, 5), fuzzResources([]byte{15, 0, 99, 0, 99, 1}))
	_, r, err := renderPage(d, 1, Options{Scale: 1})
	if err != nil {
		t.Fatal(err)
	}
	if len(r.directFonts) == 0 {
		t.Fatal("no direct font was cached")
	}
	runtime.GC()
	var sink []map[string]int
	for range 20000 {
		sink = append(sink, map[string]int{})
	}
	for key, e := range r.directFonts {
		if e.dict == nil || reflect.ValueOf(e.dict).Pointer() != key {
			t.Errorf("entry %#x does not hold the dictionary it is keyed by", key)
		}
		for _, m := range sink {
			if reflect.ValueOf(m).Pointer() == key {
				t.Errorf("address %#x of a cached font's dictionary was handed to another map", key)
			}
		}
	}
}
