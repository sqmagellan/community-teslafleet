package commands

import "github.com/LasseLegarth/community-teslafleet/internal/store"

const (
	coolingLeft  = "ClimateSeatCoolingFrontLeft"
	coolingRight = "ClimateSeatCoolingFrontRight"
)

// SeatCoolers records which front seats have reported a cooling level.
type SeatCoolers struct{ Left, Right bool }

// Allows restricts only cooler commands. A reading for one seat says nothing
// about the other seat, or about another car on the same broker.
func (s SeatCoolers) Allows(key string) bool {
	switch key {
	case "seat_cooler_front_left":
		return s.Left
	case "seat_cooler_front_right":
		return s.Right
	default:
		return true
	}
}

func coolingLevelKnown(snap store.Snapshot, field string) bool {
	fv, ok := snap.Field(field)
	if !ok {
		return false
	}
	level, ok := num(fv.Value)
	return ok && (level == 0 || level == 1 || level == 2 || level == 3)
}

// SeatCoolers learns from the same store used for HA state, including restored
// readings. A later invalid sample makes the state unknown but doesn't remove
// a discovered control on MQTT reconnect. No probing or waking the car.
func (r *Relay) SeatCoolers(vin string) SeatCoolers {
	if r.store == nil {
		return SeatCoolers{}
	}
	r.coolerMu.Lock()
	defer r.coolerMu.Unlock()
	seen := r.coolers[vin]
	if seen.Left && seen.Right {
		return seen
	}
	if snap, ok := r.store.Snapshot(vin); ok {
		seen.Left = seen.Left || coolingLevelKnown(snap, coolingLeft)
		seen.Right = seen.Right || coolingLevelKnown(snap, coolingRight)
		if seen != r.coolers[vin] {
			if r.coolers == nil {
				r.coolers = make(map[string]SeatCoolers)
			}
			r.coolers[vin] = seen
		}
	}
	return seen
}
