package commands

import (
	"strings"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
)

// Entity is a command entity exposed in Home Assistant.
type Entity struct {
	Key       string // object_id + command-topic key
	Component string // button | switch | lock | number | select | cover | climate
	Name      string
	// number
	Min, Max, Step float64
	Unit           string
	// select
	Options []string
	// cover
	DeviceClass string // door | window (cover)
	// StateKey is the value_json key reflecting current state (switch/lock/number/
	// cover). Empty → optimistic/write-only entity (HA assumes the commanded state).
	StateKey string
	// StateTmpl is a full value template for a switch/number/select whose state is
	// a raw telemetry field needing translation. It must render None (HA: unknown)
	// when the field is absent. Takes precedence over StateKey.
	StateTmpl string
}

// levelTmpl maps a 0-3 seat heater or cooler level state key onto seatLevels.
func levelTmpl(key string) string {
	return "{% set v = value_json." + key + " | default(none) %}{{ none if v is boolean else {0: 'off', 1: 'low', 2: 'medium', 3: 'high'}.get(v | float(-1)) }}"
}

// enumTmpl maps a normalized enum state key; table holds template literals.
func enumTmpl(key, table string) string {
	return "{{ {" + table + "}.get(value_json." + key + " | default('') | string) }}"
}

// Entities is the catalog of command entities published to HA and handled here.
// Excluded by design: PIN/password-gated (valet, speed-limit, pin-to-drive),
// destructive (erase_user_data), and model-specific commands that 404 on a Model 3
// (bioweapon, tonneau, sunroof).
func Entities(cfg config.Commands) []Entity {
	es := []Entity{
		// Buttons (momentary).
		{Key: "flash_lights", Component: "button", Name: "Flash lights"},
		{Key: "honk", Component: "button", Name: "Honk"},
		{Key: "wake", Component: "button", Name: "Wake up"},
		{Key: "charge_max_range", Component: "button", Name: "Charge to max range"},
		{Key: "charge_standard", Component: "button", Name: "Charge to standard"},
		{Key: "remote_start", Component: "button", Name: "Remote start"},
		{Key: "homelink", Component: "button", Name: "Trigger HomeLink"},
		{Key: "media_toggle", Component: "button", Name: "Media play/pause"},
		{Key: "media_next", Component: "button", Name: "Media next"},
		{Key: "media_prev", Component: "button", Name: "Media previous"},
		{Key: "media_vol_up", Component: "button", Name: "Volume up"},
		{Key: "media_vol_down", Component: "button", Name: "Volume down"},
		// Switches.
		{Key: "charging", Component: "switch", Name: "Charging", StateKey: "charging"},
		{Key: "sentry", Component: "switch", Name: "Sentry mode", StateKey: "sentry_mode"},
		{Key: "steering_wheel_heater", Component: "switch", Name: "Steering wheel heater",
			StateTmpl: "{% set l = value_json.HvacSteeringWheelHeatLevel | default(-1) | int(-1) %}{{ none if l < 0 else 'ON' if l > 0 else 'OFF' }}"},
		{Key: "cabin_overheat", Component: "switch", Name: "Cabin overheat protection",
			StateTmpl: enumTmpl("CabinOverheatProtectionMode", "'On': 'ON', 'FanOnly': 'ON', 'Off': 'OFF'")},
		{Key: "preconditioning_max", Component: "switch", Name: "Preconditioning (max)"},
		{Key: "guest_mode", Component: "switch", Name: "Guest mode",
			StateTmpl: enumTmpl("GuestModeEnabled", "'True': 'ON', 'False': 'OFF'")},
		// Lock.
		{Key: "lock", Component: "lock", Name: "Lock", StateKey: "lock"},
		// Climate (proper thermostat entity: on/off + target temp + current temp).
		{Key: "climate", Component: "climate", Name: "Climate"},
		// Covers. DoorState carries TrunkFront/TrunkRear, so all four have real state.
		{Key: "charge_port", Component: "cover", Name: "Charge port", DeviceClass: "door", StateKey: "charge_port"},
		{Key: "windows", Component: "cover", Name: "Windows", DeviceClass: "window", StateKey: "windows"},
		{Key: "frunk", Component: "cover", Name: "Frunk", DeviceClass: "door", StateKey: "frunk"},
		{Key: "trunk", Component: "cover", Name: "Trunk", DeviceClass: "door", StateKey: "trunk"},
		// Numbers.
		{Key: "charge_limit", Component: "number", Name: "Charge limit", Min: staticRanges["charge_limit"].Min, Max: staticRanges["charge_limit"].Max, Step: 1, Unit: "%", StateKey: "charge_limit"},
		{Key: "charging_amps", Component: "number", Name: "Charging amps", Min: staticRanges["charging_amps"].Min, Max: staticRanges["charging_amps"].Max, Step: 1, Unit: "A",
			StateTmpl: "{{ value_json.ChargeCurrentRequest | default(none) }}"},
		// Selects. State comes from telemetry, so a change made in the car shows up.
		{Key: "climate_keeper", Component: "select", Name: "Climate keeper", Options: []string{"off", "keep", "dog", "camp"},
			StateTmpl: enumTmpl("ClimateKeeperMode", "'Off': 'off', 'On': 'keep', 'Dog': 'dog', 'Party': 'camp'")},
		{Key: "seat_heater_front_left", Component: "select", Name: "Seat heater front left", Options: seatLevels, StateTmpl: levelTmpl("SeatHeaterLeft")},
		{Key: "seat_heater_front_right", Component: "select", Name: "Seat heater front right", Options: seatLevels, StateTmpl: levelTmpl("SeatHeaterRight")},
		{Key: "seat_heater_rear_left", Component: "select", Name: "Seat heater rear left", Options: seatLevels, StateTmpl: levelTmpl("SeatHeaterRearLeft")},
		{Key: "seat_heater_rear_center", Component: "select", Name: "Seat heater rear center", Options: seatLevels, StateTmpl: levelTmpl("SeatHeaterRearCenter")},
		{Key: "seat_heater_rear_right", Component: "select", Name: "Seat heater rear right", Options: seatLevels, StateTmpl: levelTmpl("SeatHeaterRearRight")},
		{Key: "seat_cooler_front_left", Component: "select", Name: "Seat cooler front left", Options: seatLevels, StateTmpl: levelTmpl(coolingLeft)},
		{Key: "seat_cooler_front_right", Component: "select", Name: "Seat cooler front right", Options: seatLevels, StateTmpl: levelTmpl(coolingRight)},
		// Software updates.
		{Key: "software_update", Component: "update", Name: "Software update"},
		{Key: "cancel_update", Component: "button", Name: "Cancel software update"},
	}
	// Navigation needs the regional Fleet API (navigation_request is not proxy-routed).
	if cfg.FleetAPIURL != "" {
		es = append(es, Entity{Key: "navigate", Component: "text", Name: "Navigate to"})
	}
	// Only expose these commands when a PIN is configured.
	if cfg.ValetPIN != "" {
		es = append(es, Entity{Key: "valet", Component: "switch", Name: "Valet mode"})
	}
	if cfg.SpeedLimitPIN != "" {
		es = append(es,
			Entity{Key: "speed_limit", Component: "switch", Name: "Speed limit"},
			Entity{Key: "speed_limit_value", Component: "number", Name: "Speed limit value", Min: staticRanges["speed_limit_value"].Min, Max: staticRanges["speed_limit_value"].Max, Step: 1, Unit: "mph"},
		)
	}
	if cfg.PinToDrivePIN != "" {
		es = append(es, Entity{Key: "pin_to_drive", Component: "switch", Name: "PIN to drive"})
	}
	return es
}

var seatLevels = []string{"off", "low", "medium", "high"}

// seatPositions maps a seat-heater entity key to the Tesla seat_position index.
var seatPositions = map[string]int{
	"seat_heater_front_left":  0,
	"seat_heater_front_right": 1,
	"seat_heater_rear_left":   2,
	"seat_heater_rear_center": 4,
	"seat_heater_rear_right":  5,
}

// seatCoolerPositions maps a seat-cooler entity key to HvacSeatCoolerPosition_E.
// This is not the seat heater numbering.
var seatCoolerPositions = map[string]int{
	"seat_cooler_front_left":  1,
	"seat_cooler_front_right": 2,
}

// onOff parses an HA switch payload. ok is false for anything unrecognized, so
// a retained topic, an empty message or a typo is dropped instead of resolving
// to "off" -- which for guest_mode, sentry and pin_to_drive means silently
// disarming the car.
func onOff(p string) (bool, bool) {
	switch strings.ToUpper(strings.TrimSpace(p)) {
	case "ON", "TRUE", "1":
		return true, true
	case "OFF", "FALSE", "0":
		return false, true
	}
	return false, false
}

// coverOpen parses an HA cover payload. STOP is not accepted: these covers are
// actuators with no midpoint, and treating STOP as CLOSE would close a trunk
// somebody asked to halt.
func coverOpen(p string) (bool, bool) {
	switch strings.ToUpper(strings.TrimSpace(p)) {
	case "OPEN":
		return true, true
	case "CLOSE", "CLOSED":
		return false, true
	}
	return false, false
}

var (
	climateKeeperModes = map[string]int{"off": 0, "keep": 1, "dog": 2, "camp": 3}
	seatHeaterLevels   = map[string]int{"off": 0, "low": 1, "medium": 2, "high": 3}
	// HvacSeatCoolerLevel_E: 0 is Unknown, so off is 1.
	seatCoolerLevels = map[string]int{"off": 1, "low": 2, "medium": 3, "high": 4}
)

// lookupOption resolves a select payload against its advertised options. A map
// miss used to yield the zero value, so an unknown climate-keeper mode turned
// the keeper OFF and an unknown seat level turned the heater off, both looking
// like a deliberate command.
func lookupOption(p string, table map[string]int) (int, bool) {
	v, ok := table[strings.ToLower(strings.TrimSpace(p))]
	return v, ok
}
