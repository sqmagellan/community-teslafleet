package hadiscovery

import (
	"sync"
	"time"
)

const (
	// stateDebounce is how long after a change the state is published, so the
	// fields of one telemetry record, and of records that arrive together, go
	// out as one message.
	stateDebounce = 250 * time.Millisecond
	// minStateGap is the shortest time between two state messages for one car.
	minStateGap = time.Second
)

// changeQueue holds the cars whose stored state changed since it was last
// published. The zero value is ready to use, but signals nobody.
type changeQueue struct {
	mu    sync.Mutex
	since map[string]time.Time // first change not yet published
	wake  chan struct{}        // capacity 1: signalled when a car is added
}

// add records a change. It runs on the telemetry ingest path and never blocks.
func (q *changeQueue) add(vin string) {
	q.mu.Lock()
	_, queued := q.since[vin]
	if !queued {
		if q.since == nil {
			q.since = map[string]time.Time{}
		}
		q.since[vin] = time.Now()
	}
	q.mu.Unlock()
	if !queued {
		signal(q.wake)
	}
}

// take removes and returns the cars that may be published at now, given when
// each was last published, and how long until the next one may be (0 if none is
// waiting).
//
// The debounce counts from the first change and later ones do not extend it: a
// driving car changes several times a second and would never be published.
func (q *changeQueue) take(now time.Time, last map[string]time.Time) (ready map[string]bool, next time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for vin, since := range q.since {
		at := since.Add(stateDebounce)
		if gap := last[vin].Add(minStateGap); gap.After(at) {
			at = gap
		}
		if wait := at.Sub(now); wait > 0 {
			if next == 0 || wait < next {
				next = wait
			}
			continue
		}
		if ready == nil {
			ready = map[string]bool{}
		}
		ready[vin] = true
		delete(q.since, vin)
	}
	return ready, next
}

// done forgets a car that is about to be published anyway.
func (q *changeQueue) done(vin string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.since, vin)
}

// signal wakes the reader of c if it is not already due to wake.
func signal(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}
