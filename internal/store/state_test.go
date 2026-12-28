package store

import (
	"testing"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
)

func TestDerive_State(t *testing.T) {
	cfg := config.State{OnlineGraceSeconds: 60, StaleAfterSeconds: 660, ReportAsleepWhenIdle: true}
	now := time.Unix(1_700_000_000, 0)

	tests := []struct {
		name     string
		mutate   func(s *Snapshot)
		wantSt   string
		wantDriv bool
		wantChg  bool
	}{
		{
			name: "online via fresh telemetry",
			mutate: func(s *Snapshot) {
				s.Connectivity = "online"
				s.LastV = now.Add(-5 * time.Second)
			},
			wantSt: "online",
		},
		{
			name: "driving forces online",
			mutate: func(s *Snapshot) {
				s.Connectivity = "offline"
				s.LastV = now.Add(-2 * time.Hour) // stale
				s.Fields[FieldGear] = FieldValue{Value: "D"}
			},
			wantSt:   "online",
			wantDriv: true,
		},
		{
			name: "charging forces online",
			mutate: func(s *Snapshot) {
				s.Connectivity = "offline"
				s.LastV = now.Add(-2 * time.Hour)
				s.Fields[FieldACChargingPower] = FieldValue{Value: float64(11)}
			},
			wantSt:  "online",
			wantChg: true,
		},
		{
			name: "asleep when idle (stale, not offline)",
			mutate: func(s *Snapshot) {
				s.Connectivity = "online"
				s.LastV = now.Add(-2 * time.Hour) // > stale
			},
			wantSt: "asleep",
		},
		{
			name: "offline when connectivity offline and stale",
			mutate: func(s *Snapshot) {
				s.Connectivity = "offline"
				s.LastV = now.Add(-2 * time.Hour)
			},
			// ReportAsleepWhenIdle requires Connectivity != "offline", so this falls
			// through to the offline branch.
			wantSt: "offline",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := Snapshot{VIN: "V", Fields: map[string]FieldValue{}}
			tc.mutate(&s)
			d := Derive(s, cfg, now)
			if d.State != tc.wantSt {
				t.Errorf("State = %q, want %q", d.State, tc.wantSt)
			}
			if d.Driving != tc.wantDriv {
				t.Errorf("Driving = %v, want %v", d.Driving, tc.wantDriv)
			}
			if d.Charging != tc.wantChg {
				t.Errorf("Charging = %v, want %v", d.Charging, tc.wantChg)
			}
		})
	}
}

func TestGearString(t *testing.T) {
	tests := []struct {
		in   any
		want string
	}{
		{"P", "P"},
		{"d", "D"},
		{" R ", "R"},
		{"N", "N"},
		{"ShiftStateD", "D"},
		{"DRIVESTATER", "R"},
		{"ShiftStateInvalid", ""},
		{"ShiftStateUnknown", ""},
		{"ShiftStateSNA", ""},
		{"0", ""},
		{"1", ""},
		{"2", "P"},
		{"3", "R"},
		{"4", "N"},
		{"5", "D"},
		{float64(5), "D"},
		{"6", ""},
		{"", ""},
		{"X", ""},
		{"9", ""},
	}
	for _, tc := range tests {
		if got := GearString(tc.in); got != tc.want {
			t.Errorf("GearString(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// TestIsDriving_IgnoresResidualSpeed guards the fix for the car showing
// "driving"/non-zero speed while parked: Tesla stops streaming VehicleSpeed at
// a small non-zero residual and never sends 0, so isDriving must rely on Gear
// (which streams P on park), not speed.
func TestIsDriving_IgnoresResidualSpeed(t *testing.T) {
	cases := []struct {
		name  string
		gear  string
		speed float64
		want  bool
	}{
		{"parked with stale residual speed", "ShiftStateP", 0.621, false},
		{"driving", "ShiftStateD", 30, true},
		{"reverse", "ShiftStateR", 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := New("VIN")
			s.SetField("VIN", FieldGear, tc.gear)
			s.SetField("VIN", FieldVehicleSpeed, tc.speed)
			snap, _ := s.Snapshot("VIN")
			if got := isDriving(snap, s.Now()); got != tc.want {
				t.Errorf("isDriving(gear=%s, speed=%v) = %v, want %v", tc.gear, tc.speed, got, tc.want)
			}
		})
	}
}

func TestDisconnectedResidualDCNotFastCharging(t *testing.T) {
	snap := Snapshot{
		VIN: "V",
		Fields: map[string]FieldValue{
			FieldChargeState:        {Value: "DetailedChargeStateDisconnected"},
			FieldDCChargingPower:    {Value: 2.5},
			FieldDCChargingEnergyIn: {Value: 14.34},
			FieldChargeEnergyIn:     {Value: 0.0},
		},
	}
	if fast, ok := snap.FastChargerPresent(); !ok || fast {
		t.Errorf("FastChargerPresent = %v,%v; want false,true when Disconnected", fast, ok)
	}
	if e, ok := snap.ChargeEnergyAdded(); !ok || e != 0.0 {
		t.Errorf("ChargeEnergyAdded = %v,%v; want 0.0,true when Disconnected", e, ok)
	}
}

func TestRestoredDisconnectedDoesNotOverrideLiveDCCharging(t *testing.T) {
	snap := Snapshot{
		VIN: "V",
		Fields: map[string]FieldValue{
			FieldChargeState:        {Value: "DetailedChargeStateDisconnected", restored: true},
			FieldDCChargingPower:    {Value: 45.0},
			FieldDCChargingEnergyIn: {Value: 18.5},
			FieldChargeEnergyIn:     {Value: 0.0},
		},
	}
	if fast, ok := snap.FastChargerPresent(); !ok || !fast {
		t.Errorf("FastChargerPresent = %v,%v; want true,true when only restored state is Disconnected", fast, ok)
	}
	if e, ok := snap.ChargeEnergyAdded(); !ok || e != 18.5 {
		t.Errorf("ChargeEnergyAdded = %v,%v; want 18.5,true for live DC session", e, ok)
	}
}

func TestConnectivity_TwoSocketsOutOfOrderDisconnect(t *testing.T) {
	s := New("VIN")
	base := s.Now()
	s.SetConnectivityWithID("VIN", "online", base, "conn-A")
	s.SetConnectivityWithID("VIN", "online", base.Add(time.Second), "conn-B")
	// conn-A's newer disconnect arrives before conn-B's slightly older disconnect.
	s.SetConnectivityWithID("VIN", "offline", base.Add(4*time.Second), "conn-A")
	snap, _ := s.Snapshot("VIN")
	if snap.Connectivity != "online" {
		t.Fatalf("after conn-A disconnect while conn-B open: %q, want online", snap.Connectivity)
	}
	s.SetConnectivityWithID("VIN", "offline", base.Add(3*time.Second), "conn-B")
	snap, _ = s.Snapshot("VIN")
	if snap.Connectivity != "offline" {
		t.Fatalf("after both sockets disconnected out of order: %q, want offline", snap.Connectivity)
	}
	// A stale delayed CONNECT from before conn-A's disconnect must not resurrect conn-A.
	s.SetConnectivityWithID("VIN", "online", base.Add(2*time.Second), "conn-A")
	snap, _ = s.Snapshot("VIN")
	if snap.Connectivity != "offline" {
		t.Fatalf("after stale conn-A online: %q, want offline", snap.Connectivity)
	}
}
