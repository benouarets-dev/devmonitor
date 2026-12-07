package clock

import (
	"testing"
	"time"
)

func TestRoundTrip(t *testing.T) {
	tz := time.FixedZone("x", 3600)
	in := time.Date(2026, 12, 7, 10, 0, 0, 0, tz)
	got, ok := Parse("2026-12-07T10:00:00+01:00")
	if !ok || !got.Equal(in) {
		t.Fatalf("%v %v", got, ok)
	}
	for _, s := range []string{"2026-12-07T09:00:00Z", "2026-12-07T09:00:00.123+00:00", "2026-12-07T09:00:00.5Z"} {
		if _, ok := Parse(s); !ok {
			t.Errorf("parse %q", s)
		}
	}
	if _, ok := Parse("nope"); ok {
		t.Error("parsed garbage")
	}
	if age, ok := AgeSeconds("2026-12-07T10:00:00+01:00", in.Add(90*time.Second)); !ok || age != 90 {
		t.Errorf("age %v", age)
	}
}
