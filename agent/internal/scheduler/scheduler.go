// Package scheduler computes when the next backup should run: a fixed
// interval with random jitter so many servers don't hit the Drive API in
// lockstep, persisted so restarts don't reset the clock.
package scheduler

import (
	"math/rand/v2"
	"time"
)

// Next returns base + interval + uniform jitter in [-jitter, +jitter].
func Next(base time.Time, interval, jitter time.Duration, rnd *rand.Rand) time.Time {
	var j time.Duration
	if jitter > 0 {
		if rnd == nil {
			j = time.Duration(rand.Int64N(int64(2*jitter)+1)) - jitter
		} else {
			j = time.Duration(rnd.Int64N(int64(2*jitter)+1)) - jitter
		}
	}
	return base.Add(interval + j)
}

// Plan decides the next run time on daemon start or after a run.
//
//   - stored: previously persisted next-run time (zero if none)
//   - lastRun: start of the most recent run (zero if none)
//
// A stored time in the future is honoured. A time in the past (the daemon
// was down when the run was due) yields a catch-up run shortly after start.
// With no history at all the first run happens soon after start.
func Plan(now, stored, lastRun time.Time, interval, jitter time.Duration, rnd *rand.Rand) time.Time {
	catchUp := CatchUp(now, rnd)
	switch {
	case !stored.IsZero() && stored.After(now):
		// guard against a corrupted/stale far-future value
		if stored.Sub(now) <= interval+jitter {
			return stored
		}
		return Next(now, interval, jitter, rnd)
	case !stored.IsZero():
		return catchUp
	case !lastRun.IsZero():
		n := Next(lastRun, interval, jitter, rnd)
		if n.Before(now) {
			return catchUp
		}
		return n
	default:
		return catchUp
	}
}

// CatchUp returns when to make up for a missed or interrupted run: 1 to 3
// minutes from now, so a machine that just booted has its network and clock.
func CatchUp(now time.Time, rnd *rand.Rand) time.Time {
	spread := int64(2 * time.Minute)
	if rnd == nil {
		return now.Add(time.Minute + time.Duration(rand.Int64N(spread)))
	}
	return now.Add(time.Minute + time.Duration(rnd.Int64N(spread)))
}

// Due reports whether a periodic job with the given period is due, given
// when it last ran (zero = never; never-run jobs are due after a grace
// period from daemon install, approximated by firstSeen).
func Due(now, last, firstSeen time.Time, period time.Duration) bool {
	if period <= 0 {
		return false
	}
	if last.IsZero() {
		return !firstSeen.IsZero() && now.Sub(firstSeen) >= period
	}
	return now.Sub(last) >= period
}
