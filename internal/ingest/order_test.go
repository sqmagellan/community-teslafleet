package ingest

import (
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

// TestOlderRecordDoesNotOverwriteNewer guards the 2026-10-25, 2026-12-05 and
// 2026-12-07 stuck-gear drives. Each began with two telemetry sockets open
// from the car at once (Wi-Fi going stale while cellular connected), and Gear
// then read P (or invalid) for the whole drive. A car can deliver a record late
// on one socket after a newer one went out on the other, and it can resend
// records the server never acked. Gear is sent on change only, so a stale P
// that lands after the D is never corrected until the car parks. The record's
// createdAt decides which value is current, not the order records arrive in.
func TestOlderRecordDoesNotOverwriteNewer(t *testing.T) {
	st := store.New("VIN1")
	now := time.Date(2026, 12, 7, 18, 46, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	c := &Consumer{store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), seenVINs: map[string]bool{}}

	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T18:45:51Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateD"}}]}`))
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T18:45:44Z","isResend":true,"data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateP"}},{"key":"VehicleSpeed","value":{"doubleValue":0}}]}`))
	snap, _ := st.Snapshot("VIN1")
	g, ok := snap.Field(store.FieldGear)
	if !ok || store.GearString(g.Value) != "D" {
		t.Fatalf("Gear = %v, want D: an older record overwrote a newer one", g.Value)
	}
	// A field the newer record did not carry still takes the older value: it
	// is the newest reading of that field the gateway has.
	if sp, ok := snap.Num(store.FieldVehicleSpeed); !ok || sp != 0 {
		t.Errorf("VehicleSpeed = %v,%v; want 0 from the older record", sp, ok)
	}

	// A later record still wins, and so does one with the same timestamp.
	now = time.Date(2026, 12, 7, 19, 22, 0, 0, time.UTC)
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:21:50Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateP"}}]}`))
	if snap, _ := st.Snapshot("VIN1"); store.GearString(snap.Fields[store.FieldGear].Value) != "P" {
		t.Error("a newer P did not replace D")
	}
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:21:50Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateR"}}]}`))
	if snap, _ := st.Snapshot("VIN1"); store.GearString(snap.Fields[store.FieldGear].Value) != "R" {
		t.Error("a record with the same createdAt was dropped")
	}

	// A newer invalid clears the field (so the guard below is reached), and an
	// older invalid must not clear a newer value.
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:21:51Z","data":[{"key":"Gear","value":{"invalid":true}}]}`))
	if snap, _ := st.Snapshot("VIN1"); snap.Fields[store.FieldGear].Value != nil {
		t.Fatal("a newer invalid did not clear the field")
	}
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:21:52Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateR"}}]}`))
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:15:00Z","data":[{"key":"Gear","value":{"invalid":true}}]}`))
	if snap, _ := st.Snapshot("VIN1"); store.GearString(snap.Fields[store.FieldGear].Value) != "R" {
		t.Error("an older invalid cleared a newer value")
	}

	// No createdAt (older fleet-telemetry, hand-built tests): arrival order,
	// and it keeps the held timestamp so a later stale record is still dropped.
	c.handleV([]byte(`{"vin":"VIN1","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateN"}}]}`))
	if snap, _ := st.Snapshot("VIN1"); store.GearString(snap.Fields[store.FieldGear].Value) != "N" {
		t.Error("a record without createdAt was dropped")
	}
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:21:00Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateP"}}]}`))
	if snap, _ := st.Snapshot("VIN1"); store.GearString(snap.Fields[store.FieldGear].Value) != "N" {
		t.Error("an unstamped record erased the held timestamp")
	}

	// Car clock guards. A record far older than the held one (clock stepped
	// back) is taken in arrival order, and so is anything after a held
	// timestamp far ahead of the gateway's clock.
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T18:00:00Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateD"}}]}`))
	if snap, _ := st.Snapshot("VIN1"); store.GearString(snap.Fields[store.FieldGear].Value) != "D" {
		t.Error("a record from a clock stepped back 80 min was dropped")
	}
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T20:00:00Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateP"}}]}`))
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:22:00Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateD"}}]}`))
	if snap, _ := st.Snapshot("VIN1"); store.GearString(snap.Fields[store.FieldGear].Value) != "D" {
		t.Error("a held timestamp far ahead of the gateway clock still ordered readings")
	}
}
