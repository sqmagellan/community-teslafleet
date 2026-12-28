package store

import (
	"strconv"
	"strings"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
)

// Derived is the high-level interpretation of a snapshot.
type Derived struct {
	State    string // online | asleep | offline
	Driving  bool
	Charging bool
}

// Derive computes the Fleet-API top-level state plus driving/charging flags.
// With Sentry on, the car stays online forever — that is fine, polling the
// emulator is free. report_asleep_when_idle lets TeslaMate still log sleep.
func Derive(s Snapshot, cfg config.State, now time.Time) Derived {
	d := Derived{}
	// A restored DetailedChargeState Charging (or charging power) is what the
	// car was doing when the last process stopped. If the charge ended during
	// the downtime the update was lost, so trusting it would pin the car
	// charging, and online, until its next charge. Only non-restored values
	// sent since this process started decide driving and charging.
	d.Driving, d.Charging = isDriving(s, now), isCharging(s)

	grace := time.Duration(cfg.OnlineGraceSeconds) * time.Second
	stale := time.Duration(cfg.StaleAfterSeconds) * time.Second
	freshV := !s.LastV.IsZero() && now.Sub(s.LastV) < grace
	staleV := s.LastV.IsZero() || now.Sub(s.LastV) > stale

	switch {
	case d.Driving || d.Charging:
		d.State = "online"
	case cfg.ReportAsleepWhenIdle && staleV && s.Connectivity != "offline":
		// Idle for a long time: report asleep so TeslaMate logs a sleep, even
		// though Sentry keeps the modem connected.
		d.State = "asleep"
	case s.Connectivity == "online" || freshV:
		d.State = "online"
	case s.Connectivity == "offline" && staleV:
		d.State = "offline"
	default:
		d.State = "asleep"
	}
	return d
}

// movingSpeed is the VehicleSpeed (raw telemetry units, mph or km/h) that counts
// as the car moving. It sits well above the ~0.6 mph residual Tesla leaves
// behind when parking. movingHold is how long the car still counts as driving
// after the last such reading, so a red light does not split a drive in two.
const (
	movingSpeed = 3.0
	movingHold  = 2 * time.Minute
)

func isDriving(s Snapshot, now time.Time) bool {
	// Gear first. A plain speed>0 test is NOT used: Tesla stops streaming
	// VehicleSpeed at a small non-zero residual when parking (e.g. 0.6 mph) and
	// never sends a clean 0, so it stayed true forever after a drive, which
	// pinned the car "driving/online" and the speed sensor non-zero while parked.
	// Gear reliably streams P on park.
	//
	// The raw entry, not s.Field: a car shutting down after it parks sends
	// Gear "invalid", held as nil, and s.Field reports that as no gear at all.
	// The backstop below then ignored the park and revived the drive for the
	// rest of movingHold, so HA showed D for up to 2 minutes after a park and
	// TeslaMate opened a 50 m phantom drive (2026-10 to 2026-12-08).
	g, rawHasGear := s.Fields[FieldGear]
	hasGear := rawHasGear && !g.restored
	if hasGear && isMovingGear(GearString(g.Value)) {
		return true
	}
	// Backstop: the car sometimes never sends Gear D. On 2026-10-25 a car woken
	// by a climate command reported P and then drove 3 miles with Gear still P,
	// while VehicleSpeed and Location streamed; TeslaMate saw a parked car and
	// missed the drive. So a real speed reading that arrived AFTER the gear
	// took its current value also counts. A gear CHANGE after it (the car
	// parking) still wins, and so does an explicit charging verdict. The same P
	// sent again does not: a car enrolled with resend_interval_seconds on Gear
	// re-sends the value it holds, and a stuck P re-sent mid-drive must not end
	// the drive (2026-12-08).
	if s.MovingAt.IsZero() || (hasGear && !s.MovingAt.After(g.Since())) || isCharging(s) {
		return false
	}
	// Car-clock veto: when both the qualifying speed sample and the gear
	// transition carry trusted car timestamps from the same clock epoch, a speed
	// sample at or before the shift cannot trigger the backstop even if it
	// arrived later over another socket or in the same payload.
	if hasGear && !s.MovingSourceAt.IsZero() && !g.ChangedSourceAt.IsZero() &&
		g.ChangedSourceAt.Sub(s.MovingSourceAt) <= maxReorder &&
		!s.MovingSourceAt.After(g.ChangedSourceAt) {
		return false
	}
	if now.Sub(s.MovingAt) <= movingHold {
		return true
	}
	// Telemetry is sent on change only, so a steady speed can go quiet for
	// longer than the hold. While the last speed is still a moving one and the
	// car is still streaming something, it is still driving. Stopping always
	// passes through a reading below movingSpeed, and a car that drops off the
	// network stops refreshing LastV. The car must still be getting somewhere
	// (LastMove: Location or Odometer changed). A Gear P the car re-sends
	// unchanged while parked, or a cabin temperature that keeps changing, must
	// not keep a drive alive whose low-speed reading was lost.
	sp, ok := s.liveNum(FieldVehicleSpeed)
	return ok && sp >= movingSpeed && !s.LastMove.IsZero() && now.Sub(s.LastMove) <= movingHold
}

func isMovingGear(g string) bool {
	switch g {
	case "D", "R", "N":
		return true
	}
	return false
}

// ShiftState is the gear to report to consumers (Fleet API shift_state, the
// streaming CSV). It is the car's own Gear, except while only the speed
// backstop says the car is driving: Gear then still reads P or nothing, and
// TeslaMate treats a P frame as parked, so report D.
func ShiftState(s Snapshot, d Derived) string {
	g := ""
	if fv, ok := s.Field(FieldGear); ok {
		g = GearString(fv.Value)
	}
	if d.Driving && !isMovingGear(g) {
		return "D"
	}
	return g
}

func isCharging(s Snapshot) bool {
	// An explicit DetailedChargeState is the vehicle's own verdict and outranks
	// any power reading. Without this, a disconnected car that is still reporting
	// residual DC power reads as "charging" and TeslaMate opens a phantom charge
	// session that never closes.
	if v, ok := s.liveField(FieldChargeState); ok {
		switch ChargeStateString(v.Value) {
		case "Charging":
			return true
		case "Disconnected", "Complete", "NoPower", "Stopped":
			return false
		}
	}
	// DCChargingPower decays to a small residual rather than a clean 0, so it
	// needs the same floor ChargerPower() applies. AC power does reach 0.
	if p, ok := s.liveNum(FieldDCChargingPower); ok && p >= dcPowerFloor {
		return true
	}
	if p, ok := s.liveNum(FieldACChargingPower); ok && p > 0 {
		return true
	}
	return false
}

// CableTypeString normalizes a ChargingCableType enum ("CableTypeSAE") to the
// bare form the Fleet API reports for conn_charge_cable ("SAE"). Returns "" when
// the value is absent or not a string.
func CableTypeString(v any) string {
	s := asString(v)
	if s == "" {
		return ""
	}
	return strings.TrimPrefix(s, "CableType")
}

// ChargeStateString normalizes a DetailedChargeState enum ("DetailedChargeStateDisconnected")
// to the plain value TeslaMate expects ("Disconnected"/"Charging"/"Stopped"/"Complete").
func ChargeStateString(v any) string {
	return strings.TrimPrefix(asString(v), "DetailedChargeState")
}

// SentryEnabled maps a SentryMode enum ("SentryModeStateIdle"/"...Armed"/"...Off")
// to a bool: armed/aware/panic = on; off/idle = off.
func SentryEnabled(v any) bool {
	switch strings.TrimPrefix(asString(v), "SentryModeState") {
	case "", "Off", "Idle":
		return false
	}
	return true
}

// HvacOn reports whether an HvacPower value means the climate system is running,
// plus whether the value could be classified at all. An unrecognized value returns
// ok=false so a caller can leave the field absent instead of publishing a confident
// "off" — HvacPowerStateUnknown is what a car sends when it does not know either.
//
// Preconditioning counts as on: the compressor is running and the pack is being
// heated or cooled, which is what every consumer of "is climate on" is asking about.
func HvacOn(v any) (bool, bool) {
	if b, ok := ToBool(v); ok {
		return b, true
	}
	switch strings.TrimPrefix(asString(v), "HvacPowerState") {
	case "On", "Precondition", "OverheatProtect":
		return true, true
	case "Off":
		return false, true
	}
	return false, false
}

// GearString normalizes a decoded Gear value to "P"/"D"/"R"/"N" or "".
// Handles plain ("D"), prefixed ("ShiftStateD", "DriveStateR"), and numeric
// fleet-telemetry v0.9.5 ShiftState proto values (2=P, 3=R, 4=N, 5=D).
// Unknown, Invalid, and SNA return "".
func GearString(v any) string {
	s := strings.ToUpper(strings.TrimSpace(asString(v)))
	if s == "" {
		return ""
	}
	s = strings.TrimPrefix(s, "SHIFTSTATE")
	s = strings.TrimPrefix(s, "DRIVESTATE")
	switch s {
	case "P", "D", "R", "N":
		return s
	// fleet-telemetry protos/vehicle_data.proto enum ShiftState:
	// 0=Unknown, 1=Invalid, 2=P, 3=R, 4=N, 5=D, 6=SNA.
	case "2":
		return "P"
	case "3":
		return "R"
	case "4":
		return "N"
	case "5":
		return "D"
	}
	return ""
}

// ToFloat extracts a float64 from a decoded JSON value (float64, string, int, bool→0/1).
func ToFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return 0, false
		}
		return f, true
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

// ToBool extracts a bool from a decoded value.
func ToBool(v any) (bool, bool) {
	switch x := v.(type) {
	case bool:
		return x, true
	case string:
		b, err := strconv.ParseBool(strings.TrimSpace(x))
		if err != nil {
			return false, false
		}
		return b, true
	case float64:
		return x != 0, true
	}
	return false, false
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(x)
	default:
		return ""
	}
}
