package replay

import (
	"sort"
	"testing"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

// TestRecordedDrives checks the original arrival order. Here only the
// delivery times of the last two speeds before park change. Both arrive
// after P but before the zero speed, with their original car timestamps.
func TestDelayedSpeedsAfterPark(t *testing.T) {
	evs := readFile(t, "testdata/park-speed-order.jsonl")
	var park time.Time
	var speeds []int
	for i, ev := range evs {
		if ev.Field == store.FieldGear && store.GearString(ev.Value) == "P" {
			park = ev.T
			break
		}
		if ev.Field == store.FieldVehicleSpeed {
			speeds = append(speeds, i)
		}
	}
	if park.IsZero() || len(speeds) < 2 {
		t.Fatal("fixture lacks a park preceded by two speed samples")
	}
	for j, i := range speeds[len(speeds)-2:] {
		evs[i].T = park.Add(time.Duration(j+1) * 100 * time.Millisecond)
	}
	sort.SliceStable(evs, func(i, j int) bool { return evs[i].T.Before(evs[j].T) })
	vin := evs[0].VIN
	p := NewPlayer(evs, vin)
	driving := func(at time.Time) bool {
		p.AdvanceTo(at)
		s, _ := p.Store.Snapshot(vin)
		return store.Derive(s, config.State{}, at).Driving
	}
	if !driving(park.Add(-time.Second)) {
		t.Fatal("drive ended before the park")
	}
	for i := 1; i <= 180; i++ {
		if driving(park.Add(time.Duration(i) * time.Second)) {
			t.Fatalf("late pre-park speed revived the drive %d s after P", i)
		}
	}
}
