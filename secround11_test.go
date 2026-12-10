package render

import (
	"testing"
	"time"
)

// The 30 s default is a real deadline for a caller that sets none, and the
// suite draws pages that take longer than that under qemu (loong64, ppc64le,
// s390x: 30.07 s, 30.05 s, 30.09 s for the 40 000-rectangle control). The
// tests that mean "no limit" therefore run with it lifted, here and not call
// by call; TestUnsetMaxDurationIsTheDefaultDeadline puts it back and checks it.
func init() { defaultMaxDuration = -1 }

// A caller that sets no MaxDuration gets the default deadline, not none; a
// negative duration is the explicit unbounded choice (round 11). The clock is
// replaced, so nothing waits 30 s.
func TestUnsetMaxDurationIsTheDefaultDeadline(t *testing.T) {
	defer func(f func(*renderer)) { drawHook = f }(drawHook)
	defer func(f func() time.Time) { clock = f }(clock)
	defer func(d time.Duration) { defaultMaxDuration = d }(defaultMaxDuration)
	defaultMaxDuration = defaultDeadline
	if defaultDeadline != 30*time.Second {
		t.Fatalf("the default is %v, not 30 s", defaultDeadline)
	}
	now := time.Unix(1_000_000, 0)
	clock = func() time.Time { return now }
	var got time.Time
	drawHook = func(r *renderer) { got = r.deadline }
	d := shadedPage(t, "0 0 10 10 re f", emptyResources)
	for _, c := range []struct {
		name string
		opt  time.Duration
		want time.Time
	}{
		{"unset", 0, now.Add(30 * time.Second)},
		{"explicit", 3 * time.Second, now.Add(3 * time.Second)},
		{"negative", -1, time.Time{}},
	} {
		got = time.Unix(7, 0)
		if _, err := Page(d, 1, Options{Scale: 1, MaxDuration: c.opt}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !got.Equal(c.want) {
			t.Errorf("%s: deadline %v, want %v", c.name, got, c.want)
		}
	}
}
