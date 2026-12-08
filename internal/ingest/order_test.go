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

// TestFutureWakeTimestampDoesNotPoisonSourceAt guards fleet-telemetry#386:
// a waking car can stamp its initial record 30s to 5m in the future before NTP
// syncs. Storing that future timestamp would drop real Gear=D updates right
// after wake, and a +10m spike would become active once the gateway clock
// caught up into the skew window.
func TestFutureWakeTimestampDoesNotPoisonSourceAt(t *testing.T) {
	st := store.New("VIN1")
	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	c := &Consumer{store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), seenVINs: map[string]bool{}}

	// +43s wake spike (exact fleet-telemetry#386 example).
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:00:43Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateP"}}]}`))
	now = now.Add(3 * time.Second)
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:00:03Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateD"}}]}`))
	if snap, _ := st.Snapshot("VIN1"); store.GearString(snap.Fields[store.FieldGear].Value) != "D" {
		t.Fatal("+43s wake timestamp poisoned SourceAt and dropped Gear=D")
	}

	// +10m wake spike, then clock advances 9m40s so +10m would enter the 30s window.
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:10:03Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateP"}}]}`))
	now = now.Add(9*time.Minute + 40*time.Second)
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:09:43Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateD"}}]}`))
	if snap, _ := st.Snapshot("VIN1"); store.GearString(snap.Fields[store.FieldGear].Value) != "D" {
		t.Fatal("+10m wake timestamp survived as a dormant time-bomb and dropped Gear=D")
	}
}

// TestStaleDropKeepsLastIngestWithoutAdvancingLastV checks that a dropped
// stale packet keeps ingest liveness fresh without faking a newer observation
// timestamp.
func TestStaleDropKeepsLastIngestWithoutAdvancingLastV(t *testing.T) {
	st := store.New("VIN1")
	t0 := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	now := t0
	st.SetClock(func() time.Time { return now })
	c := &Consumer{store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), seenVINs: map[string]bool{}}

	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T18:59:59Z","data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateD"}}]}`))
	t1 := t0.Add(20 * time.Second)
	now = t1
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T18:59:50Z","isResend":true,"data":[{"key":"Gear","value":{"shiftStateValue":"ShiftStateP"}}]}`))

	snap, _ := st.Snapshot("VIN1")
	if !snap.LastV.Equal(t0) {
		t.Errorf("LastV advanced to %v on a dropped stale record, want %v", snap.LastV, t0)
	}
	if !st.LastIngest().Equal(t1) {
		t.Errorf("LastIngest = %v, want %v so /healthz sees live ingest", st.LastIngest(), t1)
	}
}

func TestStaleDisconnectIgnoredAfterNewerTelemetry(t *testing.T) {
	st := store.New("VIN1")
	now := time.Date(2026, 12, 7, 19, 0, 10, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	c := &Consumer{store: st, log: slog.New(slog.NewTextHandler(io.Discard, nil)), seenVINs: map[string]bool{}}

	c.handleConnectivity([]byte(`{"vin":"VIN1","status":"CONNECTED","createdAt":"2026-12-07T19:00:08Z"}`))
	c.handleV([]byte(`{"vin":"VIN1","createdAt":"2026-12-07T19:00:09Z","data":[{"key":"Soc","value":{"doubleValue":70}}]}`))
	c.handleConnectivity([]byte(`{"vin":"VIN1","status":"DISCONNECTED","createdAt":"2026-12-07T19:00:05Z"}`))
	if snap, _ := st.Snapshot("VIN1"); snap.Connectivity != "online" {
		t.Errorf("connectivity = %q, want online (stale DISCONNECTED should be ignored)", snap.Connectivity)
	}
	// Converse case: a real disconnect whose vehicle timestamp is AFTER the last
	// telemetry's vehicle timestamp (even though earlier than gateway receipt time
	// 19:00:10Z) MUST flip the car offline.
	c.handleConnectivity([]byte(`{"vin":"VIN1","status":"DISCONNECTED","createdAt":"2026-12-07T19:00:09.500Z"}`))
	if snap, _ := st.Snapshot("VIN1"); snap.Connectivity != "offline" {
		t.Errorf("connectivity = %q, want offline when disconnect sourceAt > telemetry sourceAt", snap.Connectivity)
	}
}
