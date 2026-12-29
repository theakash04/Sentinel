package scheduler

import (
	"math/rand/v2"
	"testing"
	"time"
)

func TestNextJitterBounds(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	base := time.Unix(1_000_000, 0)
	iv, j := 4*time.Hour, 15*time.Minute
	var minSeen, maxSeen = iv + j, iv - j
	for i := 0; i < 10000; i++ {
		d := Next(base, iv, j, rnd).Sub(base)
		if d < iv-j || d > iv+j {
			t.Fatalf("out of bounds: %v", d)
		}
		minSeen, maxSeen = min(minSeen, d), max(maxSeen, d)
	}
	if maxSeen-minSeen < 25*time.Minute {
		t.Fatalf("jitter not spread: %v..%v", minSeen, maxSeen)
	}
	if got := Next(base, iv, 0, rnd); got != base.Add(iv) {
		t.Fatalf("zero jitter: %v", got)
	}
}

func TestPlan(t *testing.T) {
	rnd := rand.New(rand.NewPCG(3, 4))
	now := time.Unix(10_000_000, 0)
	iv, j := 4*time.Hour, 15*time.Minute
	soon := func(x time.Time) bool { return x.After(now) && x.Sub(now) <= 3*time.Minute }

	if got := Plan(now, time.Time{}, time.Time{}, iv, j, rnd); !soon(got) {
		t.Errorf("fresh install should run soon: %v", got.Sub(now))
	}
	stored := now.Add(time.Hour)
	if got := Plan(now, stored, time.Time{}, iv, j, rnd); !got.Equal(stored) {
		t.Errorf("future stored time should be kept")
	}
	if got := Plan(now, now.Add(-time.Hour), time.Time{}, iv, j, rnd); !soon(got) {
		t.Errorf("missed run should catch up soon: %v", got.Sub(now))
	}
	if got := Plan(now, now.Add(30*24*time.Hour), time.Time{}, iv, j, rnd); got.Sub(now) > iv+j {
		t.Errorf("far-future stored time should be clamped: %v", got.Sub(now))
	}
	if got := Plan(now, time.Time{}, now.Add(-time.Hour), iv, j, rnd); got.Sub(now) < 2*time.Hour {
		t.Errorf("recent run → next ≈ last+interval: %v", got.Sub(now))
	}
	if got := Plan(now, time.Time{}, now.Add(-10*time.Hour), iv, j, rnd); !soon(got) {
		t.Errorf("old last run → catch up: %v", got.Sub(now))
	}
}

func TestDue(t *testing.T) {
	now := time.Unix(10_000_000, 0)
	week := 7 * 24 * time.Hour
	if Due(now, time.Time{}, time.Time{}, week) {
		t.Error("nothing to verify yet")
	}
	if !Due(now, time.Time{}, now.Add(-8*24*time.Hour), week) {
		t.Error("first check due a week after first backup")
	}
	if Due(now, now.Add(-time.Hour), now.Add(-30*24*time.Hour), week) {
		t.Error("ran an hour ago")
	}
	if !Due(now, now.Add(-week), time.Time{}, week) {
		t.Error("a week since last")
	}
}
