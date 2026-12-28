package store

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
)

// TestIsDriving_SpeedBackstop guards the 2026-10-25 miss: the car reported
// Gear P, then drove with Gear never leaving P while VehicleSpeed streamed.
// Speed that arrives after the gear reading must count as driving; a P that
// arrives after it (parking) must not, and neither must an old reading.
func TestIsDriving_SpeedBackstop(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	type step struct {
		at    time.Duration
		field string
		value any
	}
	cases := []struct {
		name  string
		steps []step
		check time.Duration
		want  bool
	}{
		{"gear P, then moving: driving", []step{{0, FieldGear, "ShiftStateP"}, {30 * time.Second, FieldVehicleSpeed, 25.0}}, 40 * time.Second, true},
		{"no gear at all, moving: driving", []step{{0, FieldVehicleSpeed, 25.0}}, 10 * time.Second, true},
		{"stopped at a light inside the hold: driving", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldVehicleSpeed, 25.0}, {20 * time.Second, FieldVehicleSpeed, 0.0}}, 90 * time.Second, true},
		{"moving, then P (parked): not driving", []step{{0, FieldVehicleSpeed, 25.0}, {30 * time.Second, FieldGear, "P"}}, 40 * time.Second, false},
		{"last moving reading past the hold: not driving", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldVehicleSpeed, 25.0}, {20 * time.Second, FieldVehicleSpeed, 0.6}}, 10*time.Second + movingHold + time.Second, false},
		{"parked residual after P: not driving", []step{{0, FieldGear, "P"}, {5 * time.Second, FieldVehicleSpeed, 0.621}}, 10 * time.Second, false},
		{"gear invalid, moving: driving", []step{{0, FieldGear, "P"}, {5 * time.Second, FieldGear, nil}, {10 * time.Second, FieldVehicleSpeed, 25.0}}, 15 * time.Second, true},
		{"steady speed past the hold, still streaming: driving", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldVehicleSpeed, 62.0}, {5 * time.Minute, FieldLocation, map[string]any{"latitude": 1.0, "longitude": 2.0}}}, 5*time.Minute + 10*time.Second, true},
		{"steady speed past the hold, stream silent: not driving", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldVehicleSpeed, 62.0}}, 10*time.Second + movingHold + time.Second, false},
		{"parked without a new P: driving only until the hold ends", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldVehicleSpeed, 25.0}, {20 * time.Second, FieldVehicleSpeed, 0.621}, {3 * time.Minute, FieldLocation, map[string]any{"latitude": 1.0, "longitude": 2.0}}}, 3*time.Minute + 5*time.Second, false},
		{"stuck P re-sent mid-drive: still driving", []step{{0, FieldGear, "ShiftStateP"}, {10 * time.Second, FieldVehicleSpeed, 62.0}, {40 * time.Second, FieldGear, "ShiftStateP"}}, 50 * time.Second, true},
		{"stuck P re-sent at steady speed past the hold, location moving: still driving", []step{{0, FieldGear, "ShiftStateP"}, {10 * time.Second, FieldVehicleSpeed, 62.0}, {2*time.Minute + 50*time.Second, FieldLocation, map[string]any{"latitude": 1.0, "longitude": 2.0}}, {3 * time.Minute, FieldGear, "ShiftStateP"}}, 3*time.Minute + 5*time.Second, true},
		{"low-speed reading lost at park, only P re-sent: not driving after the hold", []step{{0, FieldGear, "ShiftStateP"}, {10 * time.Second, FieldVehicleSpeed, 62.0}, {60 * time.Second, FieldGear, "ShiftStateP"}, {90 * time.Second, FieldGear, "ShiftStateP"}, {120 * time.Second, FieldGear, "ShiftStateP"}, {150 * time.Second, FieldGear, "ShiftStateP"}, {180 * time.Second, FieldGear, "ShiftStateP"}}, 3*time.Minute + 5*time.Second, false},
		{"parked, then the car invalidates Gear as it shuts down: not driving", []step{{0, FieldGear, "D"}, {10 * time.Second, FieldVehicleSpeed, 20.0}, {60 * time.Second, FieldVehicleSpeed, 4.0}, {70 * time.Second, FieldVehicleSpeed, 1.0}, {75 * time.Second, FieldGear, "ShiftStateP"}, {83 * time.Second, FieldGear, nil}, {86 * time.Second, FieldVehicleSpeed, nil}}, 90 * time.Second, false},
		{"stuck P, Gear invalid mid-drive, still moving: driving", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldGear, nil}, {20 * time.Second, FieldVehicleSpeed, 30.0}}, 25 * time.Second, true},
		{"stuck P, speed, then Gear invalid mid-drive: still driving", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldVehicleSpeed, 30.0}, {20 * time.Second, FieldGear, nil}, {25 * time.Second, FieldLocation, map[string]any{"latitude": 1.0, "longitude": 2.0}}}, 30 * time.Second, true},
		{"stuck P, Gear invalid mid-drive, steady speed past the hold, location moving: still driving", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldVehicleSpeed, 62.0}, {20 * time.Second, FieldGear, nil}, {2*time.Minute + 30*time.Second, FieldLocation, map[string]any{"latitude": 1.0, "longitude": 2.0}}, {2*time.Minute + 40*time.Second, FieldLocation, map[string]any{"latitude": 1.01, "longitude": 2.0}}}, 2*time.Minute + 45*time.Second, true},
		{"stuck P goes invalid and comes back mid-drive: still driving", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldVehicleSpeed, 30.0}, {20 * time.Second, FieldGear, nil}, {50 * time.Second, FieldGear, "ShiftStateP"}}, 55 * time.Second, true},
		{"D, slow, P, invalid, P again: parked", []step{{0, FieldGear, "D"}, {10 * time.Second, FieldVehicleSpeed, 30.0}, {20 * time.Second, FieldVehicleSpeed, 1.0}, {25 * time.Second, FieldGear, "P"}, {30 * time.Second, FieldGear, nil}, {60 * time.Second, FieldGear, "P"}}, 65 * time.Second, false},
		{"drove with D, Gear invalid mid-drive: still driving", []step{{0, FieldGear, "D"}, {10 * time.Second, FieldVehicleSpeed, 30.0}, {20 * time.Second, FieldGear, nil}}, 30 * time.Second, true},
		{"low-speed reading lost at park, cabin temperature still changing: not driving after the hold", []step{{0, FieldGear, "ShiftStateP"}, {10 * time.Second, FieldVehicleSpeed, 62.0}, {60 * time.Second, FieldInsideTemp, 20.0}, {120 * time.Second, FieldInsideTemp, 21.0}, {180 * time.Second, FieldInsideTemp, 22.0}}, 3*time.Minute + 5*time.Second, false},
		{"low-speed reading lost at park, Location re-sent unchanged: not driving after the hold", []step{{0, FieldGear, "ShiftStateP"}, {10 * time.Second, FieldVehicleSpeed, 62.0}, {60 * time.Second, FieldLocation, map[string]any{"latitude": 1.0, "longitude": 2.0}}, {180 * time.Second, FieldLocation, map[string]any{"latitude": 1.0, "longitude": 2.0}}}, 3*time.Minute + 5*time.Second, false},
		{"steady speed past the hold, odometer climbing: driving", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldVehicleSpeed, 62.0}, {2 * time.Minute, FieldOdometer, 1000.0}, {4 * time.Minute, FieldOdometer, 1002.0}}, 4*time.Minute + 30*time.Second, true},
		{"P re-sent in another representation mid-drive: still driving", []step{{0, FieldGear, "ShiftStateP"}, {10 * time.Second, FieldVehicleSpeed, 62.0}, {40 * time.Second, FieldGear, "P"}}, 50 * time.Second, true},
		{"gear D, moving, then P (parked): not driving", []step{{0, FieldGear, "ShiftStateD"}, {10 * time.Second, FieldVehicleSpeed, 25.0}, {40 * time.Second, FieldGear, "ShiftStateP"}}, 50 * time.Second, false},
		{"P re-sent while parked, residual speed: not driving", []step{{0, FieldGear, "P"}, {5 * time.Second, FieldVehicleSpeed, 0.6}, {35 * time.Second, FieldGear, "P"}}, 40 * time.Second, false},
		{"charging inside the hold: not driving", []step{{0, FieldGear, "P"}, {10 * time.Second, FieldVehicleSpeed, 25.0}, {30 * time.Second, FieldChargeState, "DetailedChargeStateCharging"}}, 40 * time.Second, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New("VIN")
			for _, st := range tc.steps {
				at := t0.Add(st.at)
				s.SetClock(func() time.Time { return at })
				s.SetField("VIN", st.field, st.value)
			}
			snap, _ := s.Snapshot("VIN")
			if got := isDriving(snap, t0.Add(tc.check)); got != tc.want {
				t.Errorf("isDriving = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestChangedAt: a value re-sent unchanged keeps ChangedAt; a different value moves it.
func TestChangedAt(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	s := New("VIN")
	set := func(at time.Duration, v any) FieldValue {
		s.SetClock(func() time.Time { return t0.Add(at) })
		s.SetField("VIN", FieldGear, v)
		snap, _ := s.Snapshot("VIN")
		return snap.Fields[FieldGear]
	}
	if f := set(0, "ShiftStateP"); !f.ChangedAt.Equal(t0) {
		t.Fatalf("first value: ChangedAt = %v, want %v", f.ChangedAt, t0)
	}
	if f := set(30*time.Second, "ShiftStateP"); !f.ChangedAt.Equal(t0) || !f.UpdatedAt.Equal(t0.Add(30*time.Second)) {
		t.Fatalf("re-sent value: ChangedAt %v UpdatedAt %v", f.ChangedAt, f.UpdatedAt)
	}
	if f := set(60*time.Second, "ShiftStateD"); !f.ChangedAt.Equal(t0.Add(60 * time.Second)) {
		t.Fatalf("new value: ChangedAt = %v", f.ChangedAt)
	}
	// The same gear in another representation is not a change.
	if f := set(90*time.Second, "D"); !f.ChangedAt.Equal(t0.Add(60 * time.Second)) {
		t.Fatalf("D after ShiftStateD: ChangedAt = %v, want unchanged", f.ChangedAt)
	}
	// Location is a map: compared by value, never a panic, and an equal map keeps ChangedAt.
	loc := func(at time.Duration) FieldValue {
		s.SetClock(func() time.Time { return t0.Add(at) })
		s.SetField("VIN", FieldLocation, map[string]any{"latitude": 1.0, "longitude": 2.0})
		snap, _ := s.Snapshot("VIN")
		return snap.Fields[FieldLocation]
	}
	loc(100 * time.Second)
	if f := loc(110 * time.Second); !f.ChangedAt.Equal(t0.Add(100 * time.Second)) {
		t.Fatalf("equal Location: ChangedAt = %v", f.ChangedAt)
	}
	// ChangedAt survives the state file (JSON).
	in := FieldValue{Value: "ShiftStateP", UpdatedAt: t0.Add(time.Minute), ChangedAt: t0, Count: 2}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out FieldValue
	if err := json.Unmarshal(b, &out); err != nil || !out.ChangedAt.Equal(t0) {
		t.Fatalf("round trip: ChangedAt %v err %v", out.ChangedAt, err)
	}
	if got := (FieldValue{UpdatedAt: t0}).Since(); !got.Equal(t0) {
		t.Fatalf("legacy Since = %v, want UpdatedAt", got)
	}
}

func TestShiftState(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	cfg := config.State{OnlineGraceSeconds: 60, StaleAfterSeconds: 660}
	s := New("VIN")
	s.SetClock(func() time.Time { return now.Add(-30 * time.Second) })
	s.SetField("VIN", FieldGear, "ShiftStateP")
	s.SetClock(func() time.Time { return now.Add(-5 * time.Second) })
	s.SetField("VIN", FieldVehicleSpeed, 40.0)
	snap, _ := s.Snapshot("VIN")
	d := Derive(snap, cfg, now)
	if !d.Driving || d.State != "online" {
		t.Fatalf("Derive = %+v, want driving and online", d)
	}
	if got := ShiftState(snap, d); got != "D" {
		t.Errorf("backstop ShiftState = %q, want D", got)
	}

	// The car's own gear is passed through untouched otherwise.
	s.SetClock(func() time.Time { return now })
	s.SetField("VIN", FieldGear, "ShiftStateR")
	snap, _ = s.Snapshot("VIN")
	if got := ShiftState(snap, Derive(snap, cfg, now)); got != "R" {
		t.Errorf("ShiftState with gear R = %q, want R", got)
	}
	s.SetField("VIN", FieldGear, "ShiftStateP")
	snap, _ = s.Snapshot("VIN")
	d = Derive(snap, cfg, now)
	if d.Driving {
		t.Error("P after the speed reading still reads as driving")
	}
	if got := ShiftState(snap, d); got != "P" {
		t.Errorf("parked ShiftState = %q, want P", got)
	}
}

func TestIsDriving_CarClockVeto(t *testing.T) {
	t0 := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	t.Run("stuck P resent mid-drive keeps ChangedSourceAt so driving continues", func(t *testing.T) {
		s := New("VIN")
		now := t0
		s.SetClock(func() time.Time { return now })
		s.SetFieldAt("VIN", FieldGear, "ShiftStateP", t0)
		now = t0.Add(10 * time.Second)
		s.SetFieldAt("VIN", FieldVehicleSpeed, 30.0, t0.Add(10*time.Second))
		now = t0.Add(60 * time.Second)
		s.SetFieldAt("VIN", FieldGear, "ShiftStateP", t0.Add(60*time.Second))
		snap, _ := s.Snapshot("VIN")
		if !isDriving(snap, t0.Add(70*time.Second)) {
			t.Fatal("re-sent P cleared driving despite speed after original shift")
		}
	})

	t.Run("late pre-park speed on second socket is vetoed by car timestamp", func(t *testing.T) {
		s := New("VIN")
		now := t0.Add(20 * time.Second)
		s.SetClock(func() time.Time { return now })
		s.SetFieldAt("VIN", FieldGear, "ShiftStateP", t0.Add(15*time.Second))
		now = t0.Add(21 * time.Second)
		s.SetFieldAt("VIN", FieldVehicleSpeed, 25.0, t0.Add(10*time.Second))
		snap, _ := s.Snapshot("VIN")
		if isDriving(snap, t0.Add(25*time.Second)) {
			t.Fatal("late pre-park speed revived drive after Gear=P")
		}
	})

	t.Run("same-payload Gear=P and speed>3 is vetoed", func(t *testing.T) {
		s := New("VIN")
		now := t0.Add(20 * time.Second)
		s.SetClock(func() time.Time { return now })
		s.SetFieldsAt("VIN", []FieldUpdate{
			{Field: FieldGear, Value: "ShiftStateP"},
			{Field: FieldVehicleSpeed, Value: 5.0},
		}, t0.Add(15*time.Second))
		snap, _ := s.Snapshot("VIN")
		if isDriving(snap, t0.Add(20*time.Second)) {
			t.Fatal("same-timestamp Gear=P and speed triggered backstop")
		}
	})

	t.Run("real park with skewed P stamp falls back without false provenance", func(t *testing.T) {
		s := New("VIN")
		now := t0.Add(10 * time.Second)
		s.SetClock(func() time.Time { return now })
		s.SetFieldAt("VIN", FieldVehicleSpeed, 25.0, t0.Add(10*time.Second))
		now = t0.Add(20 * time.Second)
		// >MaxSourceSkew (+45s): ignored as untrusted -> ChangedSourceAt=0, ChangedAt=20s.
		s.SetFieldAt("VIN", FieldGear, "ShiftStateP", now.Add(45*time.Second))
		snap, _ := s.Snapshot("VIN")
		if isDriving(snap, t0.Add(25*time.Second)) {
			t.Fatal("park with untrusted P stamp stayed driving")
		}
		if !snap.Fields[FieldGear].ChangedSourceAt.IsZero() {
			t.Errorf("ChangedSourceAt = %v, want zero for skewed stamp", snap.Fields[FieldGear].ChangedSourceAt)
		}
	})

	t.Run("P stamped +20s ahead clears once later moving speed arrives", func(t *testing.T) {
		s := New("VIN")
		now := t0
		s.SetClock(func() time.Time { return now })
		s.SetFieldAt("VIN", FieldGear, "ShiftStateP", t0.Add(20*time.Second))
		now = t0.Add(25 * time.Second)
		s.SetFieldAt("VIN", FieldVehicleSpeed, 30.0, t0.Add(25*time.Second))
		snap, _ := s.Snapshot("VIN")
		if !isDriving(snap, t0.Add(30*time.Second)) {
			t.Fatal("later moving speed did not overcome +20s P stamp")
		}
	})
}
