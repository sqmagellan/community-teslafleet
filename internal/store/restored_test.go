package store

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
)

// A charge that ended while the gateway was down left DetailedChargeState
// Charging in the state file. Any reading after a restart cleared the
// whole-car Restored flag and brought that stale Charging back. Only values
// sent since the restart decide charging now.
func TestDerive_RestoredChargeStateNeedsAFreshReading(t *testing.T) {
	const vin = "5YJ3TESTVIN000001"
	path := filepath.Join(t.TempDir(), "state.json")
	old := New(vin)
	old.SetField(vin, FieldChargeState, "DetailedChargeStateCharging")
	old.SetField(vin, FieldACChargingPower, 7.0)
	if err := old.Save(path); err != nil {
		t.Fatal(err)
	}
	restart := func() *Store {
		st := New(vin)
		if _, err := st.Load(path); err != nil {
			t.Fatal(err)
		}
		return st
	}
	derive := func(st *Store) Derived {
		snap, _ := st.Snapshot(vin)
		return Derive(snap, config.State{OnlineGraceSeconds: 300, StaleAfterSeconds: 660}, time.Now())
	}

	st := restart()
	if derive(st).Charging {
		t.Error("restored Charging with nothing sent since the restart: want not charging")
	}
	st.SetField(vin, FieldInsideTemp, 21.0)
	if derive(st).Charging {
		t.Error("restored Charging after an unrelated reading: want not charging")
	}
	if snap, _ := st.Snapshot(vin); ChargeStateString(snap.Fields[FieldChargeState].Value) != "Charging" {
		t.Error("the restored value must still be held for HA and vehicle_data")
	}
	st.SetField(vin, FieldACChargingPower, 7.2)
	if !derive(st).Charging {
		t.Error("fresh charging power after a restart: want charging")
	}

	st = restart()
	st.SetField(vin, FieldChargeState, "DetailedChargeStateCharging")
	if !derive(st).Charging {
		t.Error("Charging sent again after the restart: want charging")
	}
}
