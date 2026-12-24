package driver

import (
	"math"
	"testing"
)

func TestRCClamp(t *testing.T) {
	got := RC{X: 1.5, Z: -2, Y: 0.25, Yaw: math.NaN()}.Clamp()
	want := RC{X: 1, Z: -1, Y: 0.25, Yaw: 0}
	if got != want {
		t.Errorf("Clamp() = %+v, want %+v", got, want)
	}
}

func TestLinkStateString(t *testing.T) {
	for s, want := range map[LinkState]string{LinkUp: "up", LinkLost: "lost", LinkClosed: "closed", 0: "unknown"} {
		if got := s.String(); got != want {
			t.Errorf("LinkState(%d).String() = %q, want %q", s, got, want)
		}
	}
}
