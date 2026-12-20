package render

import "testing"

// reserveUnbacked is under the limit like any reservation, and adds up what was
// granted only: a refused one counted would be taken off a credit never given.
func TestReserveUnbackedCountsWhatWasGranted(t *testing.T) {
	r := &renderer{mem: account{limit: 100}}
	if !r.reserveUnbacked(60) || !r.reserve(10) {
		t.Fatal("70 bytes were refused under a limit of 100")
	}
	if r.mem.used != 70 || r.mem.unbacked != 60 {
		t.Errorf("used %d, unbacked %d, want 70 and 60", r.mem.used, r.mem.unbacked)
	}
	if r.reserveUnbacked(31) {
		t.Error("31 bytes were granted with 30 left")
	}
	if !r.mem.over || r.mem.used != 70 || r.mem.unbacked != 60 {
		t.Errorf("after a refusal: over %v, used %d, unbacked %d, want true, 70 and 60", r.mem.over, r.mem.used, r.mem.unbacked)
	}
}
