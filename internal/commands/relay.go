// Package commands relays Home Assistant button/switch presses to signed Tesla
// commands via the vehicle-command proxy. It holds a cmd-scoped OAuth token and
// refreshes it itself (refresh_token grant against auth.tesla.com).
package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/enroll"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

// Wake-then-command timing. Variables (not consts) so tests can shrink them.
//
// A woken car takes 10-60 s to connect. Its telemetry connection is the first
// sign of life and costs nothing to watch, so the store is checked often and
// the Fleet API is only the backup: fleet-telemetry can miss a connect event
// (teslamotors/fleet-telemetry#244). There is no settling pause after either
// one. A car that is online but not yet taking commands answers "offline or
// asleep", and the command is tried again every wakeRetryInterval until
// wakeTimeout, which covers the whole wake-and-retry sequence.
var (
	wakeStoreInterval = 250 * time.Millisecond
	wakePollInterval  = 3 * time.Second
	wakeRetryInterval = time.Second
	wakeTimeout       = 40 * time.Second
	// precheckTimeout bounds the "is it awake?" question asked before a
	// command. Past it, sending the command is the faster way to find out.
	precheckTimeout = 3 * time.Second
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
	// PIN-gated commands — only exposed when the PIN is configured.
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

// locator supplies a vehicle's last-known GPS, needed by commands like
// window_control (close) and trigger_homelink. Implemented by *store.Store.
type locator interface {
	Snapshot(vin string) (store.Snapshot, bool)
}

type Relay struct {
	tm        *tokenManager
	proxy     string
	client    *http.Client
	apiClient *http.Client // TLS-verifying client for the public Fleet API (navigation)
	fleetAPI  string
	valetPIN  string
	speedPIN  string
	drivePIN  string
	log       *slog.Logger
	knownVINs map[string]bool
	store     locator
	wakeGroup singleflight.Group // coalesces concurrent wakes per VIN

	proxyHealth *proxyHealth
	// limits are per-car number bounds read from fetched vehicle_data.
	limits carLimits

	coolerMu sync.Mutex
	coolers  map[string]SeatCoolers

	// Wake budget per car per rolling hour. Every wake is billed and costs
	// range, and a looping caller can otherwise wake a car all night.
	// maxWakes <= 0 means no limit.
	wakeMu   sync.Mutex
	maxWakes int
	wakeLog  map[string]*window
}

// NewRelay builds the command relay. knownVINs is the set of configured VINs;
// commands for any VIN not in this set are rejected so an unvalidated VIN can
// never be interpolated into a proxy URL. store supplies GPS for location-gated
// commands (may be nil).
func NewRelay(cfg config.Commands, knownVINs []string, st locator, log *slog.Logger) *Relay {
	tc, err := ProxyTLSConfig(cfg)
	if err != nil {
		log.Error("command proxy TLS config is unusable; every command will fail until it is fixed",
			"err", err, "proxy_ca_file", cfg.ProxyCAFile)
		tc = FailClosedTLS()
	}
	if cfg.ProxyInsecureSkipVerify {
		log.Warn("!!! proxy_insecure_skip_verify is ON: the vehicle-command proxy's certificate is NOT checked. " +
			"Anyone on that network path can read the OAuth token and change commands. " +
			"Set proxy_ca_file (TGW_TESLA_PROXY_CA_FILE) and turn this off.")
	}
	known := make(map[string]bool, len(knownVINs))
	for _, vin := range knownVINs {
		known[vin] = true
	}
	r := &Relay{
		tm:        newTokenManager(cfg, log),
		proxy:     strings.TrimRight(cfg.ProxyURL, "/"),
		client:    NewProxyClient(tc),
		apiClient: &http.Client{Timeout: 30 * time.Second},
		fleetAPI:  strings.TrimRight(cfg.FleetAPIURL, "/"),
		valetPIN:  cfg.ValetPIN,
		speedPIN:  cfg.SpeedLimitPIN,
		drivePIN:  cfg.PinToDrivePIN,
		log:       log,
		knownVINs: known,
		store:     st,
		maxWakes:  cfg.MaxWakesPerHour,

		proxyHealth: &proxyHealth{insecure: cfg.ProxyInsecureSkipVerify},
	}
	// Eager refresh so we know at startup whether the token is valid (and persist
	// the rotated token immediately). Commands won't work without a valid token.
	if _, err := r.tm.token(); err != nil {
		log.Error("initial token refresh FAILED — commands disabled until a valid refresh_token is provided", "err", err)
	}
	return r
}

// Result is the terminal outcome of one command message.
//
// Commands are otherwise fire-and-forget. Several paths -- an unrecognized payload, a
// close with no known GPS, an unknown command key -- log a warning and return without
// sending anything, leaving the caller to assume the command was applied. Result makes
// that refusal observable.
//
// What each outcome claims:
//
//	OutcomeSent     the command was accepted. For a signed command the proxy passes on
//	                the car's own answer, so this means the car said yes, or said it
//	                was already in the requested state (see alreadyThere). It is not
//	                proof of effect: the car answers before a window has moved.
//	OutcomeRejected the gateway sent nothing.
//	OutcomeFailed   a send was attempted and returned an error, the car could not be
//	                woken, or the car answered result:false ("car refused: ...").
type Result struct {
	Key     string `json:"key"`
	Payload string `json:"payload"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

const (
	OutcomeSent     = "sent"
	OutcomeRejected = "rejected"
	OutcomeFailed   = "failed"
)

// Handle maps an HA command (key + payload) to a Tesla command and sends it, and
// reports the terminal outcome as a Result.
//
// The result is a named return whose outcome defaults to rejected. Every early return
// in the switch below sends nothing, so each one reports the honest default without
// being changed individually, and a path that forgets to classify itself cannot claim
// to have sent anything.
func (r *Relay) Handle(vin, key, payload string) Result {
	return r.HandleQueued(vin, key, payload, 0)
}

// HandleQueued is Handle for a command that already waited in a queue. The
// wait is reported in the outcome log line with the other phase timings.
func (r *Relay) HandleQueued(vin, key, payload string, queued time.Duration) (res Result) {
	tr := newTrace(queued)
	send := func(name string, body map[string]any) error { return r.sendCommand(tr, vin, name, body) }
	res = Result{Key: key, Payload: payload, Outcome: OutcomeRejected,
		Reason: "rejected before dispatch"}
	// An empty knownVINs set means zero-config auto-discovery: accept any VIN. A
	// non-empty set acts as an explicit allow-list.
	//
	// The VIN is interpolated into the proxy URL path. With no allow-list it
	// was unchecked, so a VIN carrying "/" or "?" could address a different
	// command than the key names.
	if !urlSafeVIN(vin) {
		r.log.Warn("rejecting command for malformed VIN", "vin", vin, "key", key)
		res.Reason = "malformed VIN"
		return res
	}
	if len(r.knownVINs) > 0 && !r.knownVINs[vin] {
		r.log.Warn("rejecting command for unknown VIN", "vin", vin, "key", key)
		res.Reason = "unknown VIN"
		return res
	}
	var err error
	// bad records a payload this handler will not act on. Every actuator below
	// parses its payload explicitly and drops what it does not recognize: the
	// lock bug was "anything that isn't LOCK means unlock", and the same shape
	// was repeated across the switches, covers and selects. A retained MQTT
	// topic, a trailing newline, or a typo must never resolve to one of the two
	// physical states by default. The refusal is also named in the Result, so a
	// dropped command is visible to the caller and not only to the log.
	bad := func(expected string) {
		r.log.Warn("ignoring command with unrecognized payload",
			"vin", vin, "key", key, "payload", payload, "expected", expected)
		res.Reason = "unrecognized payload " + strconv.Quote(payload) + ", expected " + expected
	}
	switch key {
	// --- buttons ---
	case "flash_lights":
		err = send("flash_lights", nil)
	case "honk":
		err = send("honk_horn", nil)
	case "wake":
		err = r.wake(tr, vin)
		if errors.Is(err, errWakeBudget) {
			res.Reason = err.Error()
			return res
		}
	// --- covers ---
	// actuate_trunk is a toggle, and on a Model 3/Y the front one can only open.
	// Any payload used to reach it, so a CLOSE for the frunk opened it. Each
	// request is now checked against DoorState and sent only if it would move
	// the lid the way it asks.
	case "frunk":
		open, ok := coverOpen(payload)
		if !ok {
			bad("OPEN/CLOSE")
			return
		}
		if !open {
			res.Reason = "the frunk cannot be closed remotely"
			return res
		}
		if isOpen, known := r.lidOpen(vin, "TrunkFront"); known && isOpen {
			res.Reason = "the frunk is already open"
			return res
		}
		err = send("actuate_trunk", map[string]any{"which_trunk": "front"})
	case "trunk":
		open, ok := coverOpen(payload)
		if !ok {
			bad("OPEN/CLOSE")
			return
		}
		isOpen, known := r.lidOpen(vin, "TrunkRear")
		switch {
		case !known:
			res.Reason = "trunk state unknown, and actuate_trunk toggles"
			return res
		case isOpen == open:
			res.Reason = "the trunk is already " + map[bool]string{true: "open", false: "closed"}[open]
			return res
		}
		err = send("actuate_trunk", map[string]any{"which_trunk": "rear"})
	case "charge_port":
		open, ok := coverOpen(payload)
		if !ok {
			bad("OPEN/CLOSE")
			return
		}
		if open {
			err = send("charge_port_door_open", nil)
		} else {
			err = send("charge_port_door_close", nil)
		}
	case "windows":
		open, ok := coverOpen(payload)
		if !ok {
			bad("OPEN/CLOSE")
			return
		}
		if open {
			err = send("window_control", map[string]any{"command": "vent", "lat": 0, "lon": 0})
		} else {
			lat, lon, ok := r.latlon(vin)
			if !ok {
				// Tesla geofences window CLOSE to the owner's position, so it cannot be
				// sent without one. Previously this returned silently.
				r.log.Warn("close windows needs GPS but none known", "vin", vin)
				res.Reason = "close windows needs GPS but none known"
				return res
			}
			err = send("window_control", map[string]any{"command": "close", "lat": lat, "lon": lon})
		}
	case "charge_max_range":
		err = send("charge_max_range", nil)
	case "charge_standard":
		err = send("charge_standard", nil)
	case "remote_start":
		// Enables keyless driving: only the button's own PRESS payload counts.
		if !strings.EqualFold(strings.TrimSpace(payload), "PRESS") {
			bad("PRESS")
			return
		}
		err = send("remote_start_drive", nil)
	case "homelink":
		lat, lon, ok := r.latlon(vin)
		if !ok {
			r.log.Warn("homelink needs GPS but none known", "vin", vin)
			res.Reason = "homelink needs GPS but none known"
			return res
		}
		err = send("trigger_homelink", map[string]any{"lat": lat, "lon": lon})
	case "media_toggle":
		err = send("media_toggle_playback", nil)
	case "media_next":
		err = send("media_next_track", nil)
	case "media_prev":
		err = send("media_prev_track", nil)
	case "media_vol_up":
		err = send("media_volume_up", nil)
	case "media_vol_down":
		err = send("media_volume_down", nil)

	// --- switches ---
	case "charging":
		on, ok := onOff(payload)
		if !ok {
			bad("ON/OFF")
			return
		}
		if on {
			err = send("charge_start", nil)
		} else {
			err = send("charge_stop", nil)
		}
	case "sentry":
		on, ok := onOff(payload)
		if !ok {
			bad("ON/OFF")
			return
		}
		err = send("set_sentry_mode", map[string]any{"on": on})
	case "climate_mode":
		// Accept the vocabulary publisher.go ADVERTISES. It declares
		// modes: ["off","heat_cool"] on mode_command_topic, so Home Assistant
		// publishes the literal "heat_cool" -- a token onOff() does not know,
		// because onOff only understands ON/OFF.
		//
		// e2be601 applied onOff() here uniformly while hardening every actuator's
		// payload parsing. That was right for the lock and WRONG for this case: the
		// pre-existing "anything that is not off means on" was correct for a mode
		// whose two advertised values are off and heat_cool. The effect was that
		// every climate.set_hvac_mode: heat_cool from HA was refused with
		// "ignoring command with unrecognized payload ... expected=ON/OFF" and
		// returned without sending anything -- HA showed the mode as set while no
		// command reached the car. Measured 2026-09-16: 13 rejections, all
		// payload=heat_cool.
		//
		// Strictness is kept: an unrecognized payload is still refused. ON/OFF is
		// still accepted, so nothing that already worked regresses.
		switch strings.ToLower(strings.TrimSpace(payload)) {
		case "off":
			err = send("auto_conditioning_stop", nil)
		case "heat_cool", "on":
			err = send("auto_conditioning_start", nil)
		default:
			bad("off/heat_cool")
			return
		}
	case "steering_wheel_heater":
		on, ok := onOff(payload)
		if !ok {
			bad("ON/OFF")
			return
		}
		err = send("remote_steering_wheel_heater_request", map[string]any{"on": on})
	case "cabin_overheat":
		// set_cabin_overheat_protection always writes the mode as well as on/off, so
		// ON (fan_only false) switches a car the owner set to "No A/C" back to A/C.
		// FAN_ONLY arms it in No A/C mode; ON keeps its old meaning.
		var on, fanOnly bool
		if strings.EqualFold(strings.TrimSpace(payload), "fan_only") {
			on, fanOnly = true, true
		} else {
			var ok bool
			if on, ok = onOff(payload); !ok {
				bad("ON/OFF/FAN_ONLY")
				return
			}
		}
		err = send("set_cabin_overheat_protection", map[string]any{"on": on, "fan_only": fanOnly})
	case "preconditioning_max":
		on, ok := onOff(payload)
		if !ok {
			bad("ON/OFF")
			return
		}
		err = send("set_preconditioning_max", map[string]any{"on": on, "manual_override": true})
	case "guest_mode":
		on, ok := onOff(payload)
		if !ok {
			bad("ON/OFF")
			return
		}
		err = send("guest_mode", map[string]any{"enable": on})

	// --- lock ---
	case "lock":
		switch strings.ToUpper(strings.TrimSpace(payload)) {
		case "LOCK":
			err = send("door_lock", nil)
		case "UNLOCK":
			err = send("door_unlock", nil)
		default:
			bad("LOCK/UNLOCK")
			return
		}

	// --- numbers ---
	case "charge_limit":
		pct, e := parseNum(payload)
		if e != nil {
			r.log.Warn("bad charge_limit payload", "payload", payload)
			res.Reason = "bad charge_limit payload"
			return res
		}
		if msg, bad := r.outOfRange(vin, key, pct); bad {
			r.log.Warn("number command out of range", "vin", vin, "key", key, "value", pct)
			res.Reason = msg
			return res
		}
		err = send("set_charge_limit", map[string]any{"percent": int(pct)})
	case "charging_amps":
		a, e := parseNum(payload)
		if e != nil {
			r.log.Warn("bad charging_amps payload", "payload", payload)
			res.Reason = "bad charging_amps payload"
			return res
		}
		if msg, bad := r.outOfRange(vin, key, a); bad {
			r.log.Warn("number command out of range", "vin", vin, "key", key, "value", a)
			res.Reason = msg
			return res
		}
		err = send("set_charging_amps", map[string]any{"charging_amps": int(a)})
	case "climate_temp":
		t, e := parseNum(payload)
		if e != nil {
			r.log.Warn("bad climate_temp payload", "payload", payload)
			res.Reason = "bad climate_temp payload"
			return res
		}
		if msg, bad := r.outOfRange(vin, key, t); bad {
			r.log.Warn("number command out of range", "vin", vin, "key", key, "value", t)
			res.Reason = msg
			return res
		}
		err = send("set_temps", map[string]any{"driver_temp": t, "passenger_temp": t})

	// --- selects ---
	case "climate_keeper":
		mode, ok := lookupOption(payload, climateKeeperModes)
		if !ok {
			bad("off/keep/dog/camp")
			return
		}
		err = send("set_climate_keeper_mode", map[string]any{"climate_keeper_mode": mode})

	// --- software updates ---
	case "software_update":
		// HA 'update' install press → install now (offset 0). Only the
		// advertised payload_install value counts; anything else used to start
		// an install.
		if !strings.EqualFold(strings.TrimSpace(payload), "INSTALL") {
			bad("INSTALL")
			return
		}
		err = send("schedule_software_update", map[string]any{"offset_sec": 0})
	case "cancel_update":
		err = send("cancel_software_update", nil)

	// --- navigation (direct Fleet API; not proxy-routed) ---
	case "navigate":
		err = r.navigate(tr, vin, payload)

	// --- PIN-gated ---
	case "valet":
		if r.valetPIN == "" {
			r.log.Warn("valet command but no valet_pin configured")
			res.Reason = "valet_pin not configured"
			return res
		}
		on, ok := onOff(payload)
		if !ok {
			bad("ON/OFF")
			return
		}
		err = send("set_valet_mode", map[string]any{"on": on, "password": r.valetPIN})
	case "speed_limit":
		if r.speedPIN == "" {
			r.log.Warn("speed_limit command but no speed_limit_pin configured")
			res.Reason = "speed_limit_pin not configured"
			return res
		}
		on, ok := onOff(payload)
		if !ok {
			bad("ON/OFF")
			return
		}
		if on {
			err = send("speed_limit_activate", map[string]any{"pin": r.speedPIN})
		} else {
			err = send("speed_limit_deactivate", map[string]any{"pin": r.speedPIN})
		}
	case "speed_limit_value":
		// Discovery hides this entity without a PIN; the topic is still
		// subscribed, so the gate has to be here too.
		if r.speedPIN == "" {
			r.log.Warn("speed_limit_value command but no speed_limit_pin configured")
			res.Reason = "speed_limit_pin not configured"
			return res
		}
		v, e := parseNum(payload)
		if e != nil {
			r.log.Warn("bad speed_limit_value payload", "payload", payload)
			res.Reason = "bad speed_limit_value payload"
			return res
		}
		if msg, bad := r.outOfRange(vin, key, v); bad {
			r.log.Warn("number command out of range", "vin", vin, "key", key, "value", v)
			res.Reason = msg
			return res
		}
		err = send("speed_limit_set_limit", map[string]any{"limit_mph": v})
	case "pin_to_drive":
		if r.drivePIN == "" {
			r.log.Warn("pin_to_drive command but no pin_to_drive_pin configured")
			res.Reason = "pin_to_drive_pin not configured"
			return res
		}
		on, ok := onOff(payload)
		if !ok {
			bad("ON/OFF")
			return
		}
		err = send("set_pin_to_drive", map[string]any{"on": on, "password": r.drivePIN})

	default:
		if pos, ok := seatPositions[key]; ok {
			lvl, lok := lookupOption(payload, seatHeaterLevels)
			if !lok {
				bad("off/low/medium/high")
				return
			}
			err = send("remote_seat_heater_request", map[string]any{"seat_position": pos, "level": lvl})
			break
		}
		if pos, ok := seatCoolerPositions[key]; ok {
			lvl, lok := lookupOption(payload, seatCoolerLevels)
			if !lok {
				bad("off/low/medium/high")
				return
			}
			// The MQTT subscription also accepts commands for undiscovered keys.
			if !r.SeatCoolers(vin).Allows(key) {
				res.Reason = "no cooling level reported for this seat"
				return
			}
			err = send("remote_seat_cooler_request", map[string]any{"seat_position": pos, "seat_cooler_level": lvl})
			break
		}
		r.log.Warn("unknown command key", "key", key)
		res.Reason = "unknown command key"
		return res
	}
	if err != nil {
		r.log.Error("command failed", append([]any{"vin", vin, "key", key, "err", err}, tr.attrs()...)...)
		res.Outcome = OutcomeFailed
		res.Reason = err.Error()
	} else {
		r.log.Info("command sent", append([]any{"vin", vin, "key", key}, tr.attrs()...)...)
		res.Outcome = OutcomeSent
		res.Reason = ""
	}
	return res
}

// vehicleSummary is the subset of GET /api/1/vehicles/{vin} we consume.
type vehicleSummary struct {
	DisplayName string `json:"display_name"`
	State       string `json:"state"` // online | asleep | offline
}

// getVehicle fetches the vehicle summary from the Fleet API. Does not wake the
// car. Requires commands.fleet_api_url.
// vehicleDataEndpoints is the endpoint set requested from the real Fleet API.
// location_data is deliberately NOT requested: GPS comes from telemetry for free,
// and asking for it would make the call depend on a scope this seed does not need.
const vehicleDataEndpoints = "charge_state;climate_state;vehicle_config;vehicle_state;gui_settings;drive_state"

// VehicleData fetches the REAL Fleet API vehicle_data document for one VIN.
//
// This is the only paid Fleet API call in the gateway (about $0.002 a call). It
// exists because telemetry is delta-only: a field the car has not changed since
// enrollment is never sent at all, so slow-moving values (charge_limit_soc and
// sentry_mode before their first change, trim_badging, a parked odometer) are
// missing from the emulated document rather than merely stale. One real document
// seeds them, after which the stream keeps them current for free.
//
// It deliberately does NOT wake the car. Tesla answers 408 for a sleeping vehicle
// and that is returned as an error here, because waking a car to read it spends
// range on something a seed can simply wait for -- callers fetch opportunistically
// while the car is already online.
// AccessToken returns a valid Tesla access token, refreshing if needed.
//
// This relay owns the OAuth credential. Tesla rotates the refresh token on every
// use, so two components refreshing the same one independently is not a race
// that can be tuned away -- whichever loses spends a token the other still
// holds, and the account is stranded. The onboarding wizard calls this rather
// than running its own refresh.
func (r *Relay) AccessToken() (string, error) { return r.tm.token() }

// SetRefreshToken adopts an operator-supplied refresh token: persisted to the
// cache and used from the next call on, with no restart. It replaces both the
// in-memory copy and the file, which used to drift apart -- the wizard wrote the
// file while the relay kept serving the token it read at startup.
func (r *Relay) SetRefreshToken(tok string) error {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return fmt.Errorf("empty refresh token")
	}
	return r.tm.adopt(tok)
}

func (r *Relay) VehicleData(vin string) (map[string]any, error) {
	if r.fleetAPI == "" {
		return nil, fmt.Errorf("fleet_api_url not set")
	}
	if !urlSafeVIN(vin) {
		return nil, fmt.Errorf("malformed VIN")
	}
	tok, err := r.tm.token()
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	// The endpoint list MUST be percent-encoded. Sent with literal semicolons,
	// Tesla reads only the first entry and silently returns a document containing
	// charge_state alone -- measured: every other section came back absent, which
	// looks exactly like a car that reports nothing rather than a malformed request.
	reqURL := fmt.Sprintf("%s/api/1/vehicles/%s/vehicle_data?endpoints=%s",
		r.fleetAPI, vin, url.QueryEscape(vehicleDataEndpoints))
	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := r.apiClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// A full vehicle_data document is far larger than the command responses this
	// client otherwise reads, so the cap is raised rather than reused -- truncating
	// it would produce a decode error that looks like an API fault.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Response map[string]any `json:"response"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if out.Response == nil {
		return nil, fmt.Errorf("vehicle_data had no response object")
	}
	r.limits.recordLimits(vin, out.Response)
	return out.Response, nil
}

// TelemetryConfig returns the vehicle's ACTIVE fleet_telemetry_config as Tesla
// holds it, including the `synced` flag.
//
// Two reasons this is worth having. Tesla's own setup guide (fleet-telemetry
// README, step 12) says to poll it until `synced` is true, because an accepted
// POST only means the config was queued. And it is the ONLY backup of the
// config a car is running: nothing on this side records what was last pushed,
// so without reading it first, a bad enroll is unrecoverable — a wrong `ca`
// stops the car validating the telemetry server and there is nothing to restore.
//
// A GET is free; it is not a vehicle_data request and does not wake the car.
func (r *Relay) TelemetryConfig(vin string) (map[string]any, error) {
	return r.TelemetryConfigContext(context.Background(), vin)
}

// TelemetryConfigContext is TelemetryConfig with a context that cancels the
// request (the periodic config check stops with the gateway).
func (r *Relay) TelemetryConfigContext(ctx context.Context, vin string) (map[string]any, error) {
	if r.fleetAPI == "" {
		return nil, fmt.Errorf("fleet_api_url not set")
	}
	if !urlSafeVIN(vin) || (len(r.knownVINs) > 0 && !r.knownVINs[vin]) {
		return nil, fmt.Errorf("unknown VIN")
	}
	tok, err := r.tm.token()
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	urlStr := fmt.Sprintf("%s/api/1/vehicles/%s/fleet_telemetry_config", r.fleetAPI, url.PathEscape(vin))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := r.apiClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out map[string]any
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Relay) getVehicleContext(ctx context.Context, vin string) (vehicleSummary, error) {
	var vs vehicleSummary
	if r.fleetAPI == "" {
		return vs, fmt.Errorf("fleet_api_url not set")
	}
	if !urlSafeVIN(vin) {
		return vs, fmt.Errorf("malformed VIN")
	}
	tok, err := r.tm.token()
	if err != nil {
		return vs, fmt.Errorf("token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/1/vehicles/%s", r.fleetAPI, vin), nil)
	if err != nil {
		return vs, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := r.apiClient.Do(req)
	if err != nil {
		return vs, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return vs, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out struct {
		Response vehicleSummary `json:"response"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return vs, err
	}
	out.Response.DisplayName = strings.TrimSpace(out.Response.DisplayName)
	out.Response.State = strings.TrimSpace(out.Response.State)
	return out.Response, nil
}

// VehicleDisplayName fetches the car's owner-given name from the Fleet API.
// Does not wake the car. Returns "" if unavailable.
func (r *Relay) VehicleDisplayName(vin string) (string, error) {
	vs, err := r.getVehicleContext(context.Background(), vin)
	if err != nil {
		return "", err
	}
	return vs.DisplayName, nil
}

// vehicleState returns the vehicle's top-level connectivity state
// ("online"/"asleep"/"offline") from the Fleet API. Does not wake the car.
func (r *Relay) vehicleState(ctx context.Context, vin string) (string, error) {
	vs, err := r.getVehicleContext(ctx, vin)
	if err != nil {
		return "", err
	}
	return vs.State, nil
}

// lidOpen reads one DoorState flag (TrunkFront or TrunkRear) from the store.
func (r *Relay) lidOpen(vin, sub string) (open, known bool) {
	if r.store == nil {
		return false, false
	}
	snap, ok := r.store.Snapshot(vin)
	// Restored state came from the state file, not the car: the lid may have
	// moved while the gateway was down, and actuate_trunk toggles.
	if !ok || snap.Restored {
		return false, false
	}
	open, known = snap.BoolMap(store.FieldDoorState)[sub]
	return open, known
}

// latlon returns the vehicle's last-known GPS from the store.
func (r *Relay) latlon(vin string) (float64, float64, bool) {
	if r.store == nil {
		return 0, 0, false
	}
	snap, ok := r.store.Snapshot(vin)
	if !ok {
		return 0, 0, false
	}
	return snap.Location()
}

// parseNum parses a numeric payload. NaN and ±Inf parse as floats but are
// not values any command takes; int() of them is undefined.
func parseNum(p string) (float64, error) {
	f, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
	if err != nil {
		return 0, err
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, fmt.Errorf("not a finite number: %q", p)
	}
	return f, nil
}

// urlSafeVIN reports whether vin is non-empty ASCII letters and digits only,
// so it cannot change the shape of a URL it is placed in.
func urlSafeVIN(vin string) bool {
	if vin == "" || len(vin) > 32 {
		return false
	}
	for i := 0; i < len(vin); i++ {
		c := vin[i]
		alnum := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9'
		if !alnum {
			return false
		}
	}
	return true
}

// navigate sends a destination (address or "lat,lon") to the car. navigation_request
// is NOT end-to-end-signed, so it cannot go through the vehicle-command proxy — it is
// POSTed directly to the regional Fleet API with the OAuth token.
func (r *Relay) navigate(tr *cmdTrace, vin, destination string) error {
	destination = strings.TrimSpace(destination)
	if destination == "" {
		return fmt.Errorf("empty destination")
	}
	if r.fleetAPI == "" {
		return fmt.Errorf("commands.fleet_api_url not set — navigation unavailable")
	}
	tok, err := r.tracedToken(tr)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	body := map[string]any{
		"type":         "share_ext_content_raw",
		"locale":       "en-US",
		"timestamp_ms": strconv.FormatInt(time.Now().UnixMilli(), 10),
		"value":        map[string]any{"android.intent.extra.TEXT": destination},
	}
	b, _ := json.Marshal(body)
	urlStr := fmt.Sprintf("%s/api/1/vehicles/%s/command/navigation_request", r.fleetAPI, vin)
	req, err := http.NewRequest(http.MethodPost, urlStr, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	tr.attempts++
	start := time.Now()
	defer func() { tr.firstSend = time.Since(start) }()
	resp, err := r.apiClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	if no := refusal(rb); no != nil {
		return no
	}
	return nil
}

// command is sendCommand without an outcome log line to time.
func (r *Relay) command(vin, name string, body map[string]any) error {
	return r.sendCommand(newTrace(0), vin, name, body)
}

// sendCommand sends a signed command through the proxy. If the car is asleep
// (the proxy returns "vehicle unavailable: vehicle is offline or asleep"), it
// wakes the car and sends the command again until the car takes it or
// wakeTimeout has passed since the wake, so a command to a sleeping car still
// lands. Repeating after an explicit asleep error is safe even for momentary
// commands (honk/flash): the proxy returns it when the car could not be
// reached, so the command provably did not execute and cannot double-fire. Any
// other error, a refusal included, is returned as-is without another attempt.
//
// When telemetry already says the car is not online, the Fleet API is asked
// first, and a car it confirms asleep is woken straight away. The first
// attempt would only have spent 2-4 s finding that out.
func (r *Relay) sendCommand(tr *cmdTrace, vin, name string, body map[string]any) error {
	urlStr := fmt.Sprintf("%s/api/1/vehicles/%s/command/%s", r.proxy, vin, name)
	send := func() error {
		tr.attempts++
		start, tokenBefore := time.Now(), tr.token
		err := r.postTraced(tr, urlStr, body)
		if tr.attempts == 1 {
			tr.firstSend = time.Since(start) - (tr.token - tokenBefore)
		}
		var no *refusedError
		if errors.As(err, &no) && no.harmless(name) {
			r.log.Info("car is already in the requested state", "vin", vin, "cmd", name, "reason", no.reason)
			return nil
		}
		return err
	}

	var err error
	if state, asleep := r.confirmedAsleep(tr, vin); asleep {
		err = fmt.Errorf("vehicle is offline or asleep (Fleet API state %q)", state)
		r.log.Info("car is offline, waking before the first attempt", "vin", vin, "cmd", name, "state", state)
	} else {
		if err = send(); !isAsleepErr(err) {
			return err
		}
		r.log.Info("command hit a sleeping car, waking before retry", "vin", vin, "cmd", name)
	}

	wakeStart := time.Now()
	wErr := r.ensureAwake(vin)
	tr.wake = time.Since(wakeStart)
	if wErr != nil {
		return fmt.Errorf("%s: car asleep and wake failed: %w (original: %v)", name, wErr, err)
	}

	deadline := wakeStart.Add(wakeTimeout)
	for {
		isRetry, start := tr.attempts > 0, time.Now()
		err = send()
		asleep := isAsleepErr(err)
		again := asleep && time.Now().Add(wakeRetryInterval).Before(deadline)
		if again {
			time.Sleep(wakeRetryInterval)
		}
		if isRetry {
			tr.retry += time.Since(start)
		}
		switch {
		case again:
		case asleep:
			return fmt.Errorf("%s: car woke but still took no command within %s (%d attempts): %w",
				name, wakeTimeout, tr.attempts, err)
		default:
			return err
		}
	}
}

// confirmedAsleep reports whether the car is known not to be online: telemetry
// does not say it is connected, and the Fleet API agrees. Everything short of
// that (no telemetry for this car, no Fleet API URL, an error, no answer in
// time) is false, and the command goes out normally.
func (r *Relay) confirmedAsleep(tr *cmdTrace, vin string) (state string, asleep bool) {
	if r.store == nil || r.fleetAPI == "" {
		return "", false
	}
	snap, ok := r.store.Snapshot(vin)
	if !ok || snap.Connectivity == "online" {
		return "", false
	}
	start := time.Now()
	defer func() { tr.precheck = time.Since(start) }()
	ctx, cancel := context.WithTimeout(context.Background(), precheckTimeout)
	defer cancel()
	state, err := r.vehicleState(ctx, vin)
	if err != nil {
		r.log.Warn("could not check whether the car is awake; sending the command anyway", "vin", vin, "err", err)
		return "", false
	}
	return state, state == "asleep" || state == "offline"
}

// errWakeBudget means a wake was refused locally and nothing was sent.
var errWakeBudget = errors.New("wake budget used up")

func (r *Relay) wake(tr *cmdTrace, vin string) error {
	if !r.takeWake(vin) {
		return fmt.Errorf("%w: %d wakes in the last hour", errWakeBudget, r.maxWakes)
	}
	start := time.Now()
	defer func() { tr.wake = time.Since(start) }()
	return r.postTraced(tr, fmt.Sprintf("%s/api/1/vehicles/%s/wake_up", r.proxy, vin), nil)
}

// takeWake spends one wake from the car's hourly budget.
func (r *Relay) takeWake(vin string) bool {
	if r.maxWakes <= 0 {
		return true
	}
	r.wakeMu.Lock()
	defer r.wakeMu.Unlock()
	if r.wakeLog == nil {
		r.wakeLog = map[string]*window{}
	}
	w := r.wakeLog[vin]
	if w == nil {
		w = &window{max: r.maxWakes, span: time.Hour}
		r.wakeLog[vin] = w
	}
	return w.allow(time.Now())
}

// isAsleepErr reports whether a command error is Tesla's "car is asleep/offline"
// condition. The vehicle-command proxy returns HTTP 500 wrapping
// "vehicle unavailable: vehicle is offline or asleep"; the status code alone is
// not distinctive, so the message text is matched. A refusal came from a car
// that is awake, whatever words it used.
func isAsleepErr(err error) bool {
	var no *refusedError
	if err == nil || errors.As(err, &no) {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "vehicle is offline or asleep")
}

// ensureAwake wakes the vehicle and blocks until it is online (or a timeout).
// Concurrent callers for the same VIN share one wake via singleflight, so a
// burst of commands against a sleeping car triggers a single wake_up. Returns
// nil once the car is online.
func (r *Relay) ensureAwake(vin string) error {
	_, err, _ := r.wakeGroup.Do(vin, func() (any, error) {
		return nil, r.wakeAndWait(vin)
	})
	return err
}

// wakeAndWait sends wake_up and waits for the car to come online, whichever
// shows it first: its telemetry connection (checked every wakeStoreInterval)
// or the Fleet API (asked every wakePollInterval). The API is polled on its own
// goroutine so a slow answer cannot hide a connection that is already up.
func (r *Relay) wakeAndWait(vin string) error {
	start := time.Now()
	if err := r.wake(newTrace(0), vin); err != nil {
		return fmt.Errorf("wake_up: %w", err)
	}
	wait := time.Until(start.Add(wakeTimeout))
	if r.fleetAPI == "" {
		// Nothing to poll. Give the telemetry connection half the budget, then
		// let the caller's attempts find out whether the car actually woke.
		wait = time.Until(start.Add(wakeTimeout / 2))
	}
	ctx, cancel := context.WithTimeout(context.Background(), wait)
	defer cancel()

	states := make(chan string)
	if r.fleetAPI != "" {
		go r.pollState(ctx, vin, wakePollInterval, states)
	}
	tick := time.NewTicker(wakeStoreInterval)
	defer tick.Stop()
	var lastState string
	for {
		select {
		case lastState = <-states:
			if lastState == "online" {
				r.log.Info("car is awake", "vin", vin, "via", "fleet_api", "after_ms", time.Since(start).Milliseconds())
				return nil
			}
		case <-tick.C:
			if r.connectedSince(vin, start) {
				r.log.Info("car is awake", "vin", vin, "via", "telemetry", "after_ms", time.Since(start).Milliseconds())
				return nil
			}
		case <-ctx.Done():
			if r.fleetAPI == "" {
				return nil
			}
			return fmt.Errorf("car did not come online within %s (last state %q)", wakeTimeout, lastState)
		}
	}
}

// pollState asks the Fleet API for the car's state at every interval and passes
// each answer on, until ctx ends.
func (r *Relay) pollState(ctx context.Context, vin string, interval time.Duration, states chan<- string) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		state, err := r.vehicleState(ctx, vin)
		if err != nil {
			if ctx.Err() == nil {
				r.log.Warn("wake poll: state check failed", "vin", vin, "err", err)
			}
			continue
		}
		select {
		case states <- state:
		case <-ctx.Done():
			return
		}
	}
}

// connectedSince reports whether the car opened a telemetry connection after t.
// The time matters: an "online" from before the wake is the state that just
// turned out to be wrong.
func (r *Relay) connectedSince(vin string, t time.Time) bool {
	if r.store == nil {
		return false
	}
	snap, ok := r.store.Snapshot(vin)
	return ok && snap.Connectivity == "online" && snap.ConnAt.After(t)
}

// EnrollResult captures Tesla's response to fleet_telemetry_config.
type EnrollResult struct {
	Updated *int                `json:"updated_vehicles,omitempty"`
	Skipped map[string][]string `json:"skipped_vehicles,omitempty"`
	Raw     string              `json:"raw,omitempty"`
}

// SkippedSummary formats skipped VINs and reasons in deterministic order.
func (e EnrollResult) SkippedSummary() []string {
	reasons := make([]string, 0, len(e.Skipped))
	for r := range e.Skipped {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	var out []string
	for _, r := range reasons {
		for _, vin := range e.Skipped[r] {
			out = append(out, vin+" ("+r+")")
		}
	}
	return out
}

// Enroll pushes a fleet_telemetry_config to the vehicle-command proxy using the
// relay's own OAuth token (no contention with the command relay's token). payload
// is the raw fleet_telemetry_config JSON. A non-2xx response or a response with
// updated_vehicles == 0 is returned as an error.
func (r *Relay) Enroll(payload []byte) error {
	res, err := r.EnrollDetail(payload)
	if err != nil {
		return err
	}
	if res.Updated == nil {
		return fmt.Errorf("unrecognized enroll response: %s", res.Raw)
	}
	if *res.Updated == 0 {
		if sk := res.SkippedSummary(); len(sk) > 0 {
			return fmt.Errorf("updated 0 vehicles; skipped: %s", strings.Join(sk, ", "))
		}
		return fmt.Errorf("updated 0 vehicles")
	}
	return nil
}

// EnrollDetail pushes a fleet_telemetry_config and returns Tesla's parsed response.
func (r *Relay) EnrollDetail(payload []byte) (EnrollResult, error) {
	body, err := enrollBody(payload, r.vinList())
	if err != nil {
		return EnrollResult{}, err
	}
	tok, err := r.tm.token()
	if err != nil {
		return EnrollResult{}, fmt.Errorf("token: %w", err)
	}
	urlStr := fmt.Sprintf("%s/api/1/vehicles/fleet_telemetry_config", r.proxy)
	req, err := http.NewRequest(http.MethodPost, urlStr, bytes.NewReader(body))
	if err != nil {
		return EnrollResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(req)
	r.proxyHealth.note(err)
	if err != nil {
		return EnrollResult{}, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return EnrollResult{}, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out struct {
		Response *EnrollResult `json:"response"`
	}
	if err := json.Unmarshal(rb, &out); err != nil || out.Response == nil || out.Response.Updated == nil {
		return EnrollResult{Raw: strings.TrimSpace(string(rb))}, nil
	}
	return *out.Response, nil
}

// vinList returns the configured VINs in a stable order.
func (r *Relay) vinList() []string {
	out := make([]string, 0, len(r.knownVINs))
	for vin := range r.knownVINs {
		out = append(out, vin)
	}
	sort.Strings(out)
	return out
}

// enrollBody is enroll.Wrap with a relay-specific message for the no-VIN case.
func enrollBody(payload []byte, vins []string) ([]byte, error) {
	b, err := enroll.Wrap(payload, vins)
	if errors.Is(err, enroll.ErrNoVINs) {
		return nil, fmt.Errorf("enroll needs an explicit VIN list: set vehicles/TGW_VINS")
	}
	return b, err
}

// tracedToken gets an access token and adds the wait to tr.
func (r *Relay) tracedToken(tr *cmdTrace) (string, error) {
	start := time.Now()
	defer func() { tr.token += time.Since(start) }()
	return r.tm.token()
}

// postTraced sends one request to the command proxy. A 2xx answer in which the
// car says result:false is a *refusedError.
func (r *Relay) postTraced(tr *cmdTrace, urlStr string, body map[string]any) error {
	tok, err := r.tracedToken(tr)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	var b []byte
	if body != nil {
		if b, err = json.Marshal(body); err != nil {
			return fmt.Errorf("marshal body: %w", err)
		}
	}
	for attempt := 0; ; attempt++ {
		var buf io.Reader
		if b != nil {
			buf = bytes.NewReader(b)
		}
		req, err := http.NewRequest(http.MethodPost, urlStr, buf)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := r.client.Do(req)
		r.proxyHealth.note(err)
		if err != nil {
			return err
		}
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		// A 401 means the cached access token was revoked early; invalidate it
		// and refresh once so commands recover immediately instead of failing
		// for up to 8 hours.
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			r.tm.invalidateAccess(tok)
			if refreshed, terr := r.tracedToken(tr); terr == nil {
				tok = refreshed
				continue
			}
		}
		// A 429 means Tesla did not run the request, so one retry after the
		// delay it names cannot double-fire anything.
		if resp.StatusCode == http.StatusTooManyRequests && attempt == 0 {
			if d, ok := retryDelay(resp.Header, rb); ok {
				r.log.Info("rate limited by Tesla, retrying once", "after", d)
				time.Sleep(d)
				continue
			}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
		}
		if no := refusal(rb); no != nil {
			return no
		}
		return nil
	}
}

// maxRetryDelay is the longest 429 delay worth waiting out inside one
// command. A variable so tests can shrink it.
var maxRetryDelay = 10 * time.Second

var retryInRe = regexp.MustCompile(`(?i)retry in (\d+) seconds?`)

// retryDelay reads the delay from Retry-After, or from the "Retry in N
// seconds" text Tesla puts in the body. ok is false when neither is present
// or the delay is longer than maxRetryDelay.
func retryDelay(h http.Header, body []byte) (time.Duration, bool) {
	secs := -1
	if v, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil {
		secs = v
	} else if m := retryInRe.FindSubmatch(body); m != nil {
		secs, _ = strconv.Atoi(string(m[1]))
	}
	d := time.Duration(secs) * time.Second
	if secs < 0 || d > maxRetryDelay {
		return 0, false
	}
	return d, true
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

// ---- token manager ----

type tokenManager struct {
	cfg       config.Commands
	cachePath string
	log       *slog.Logger
	client    *http.Client

	mu      sync.Mutex
	access  string
	refresh string
	expiry  time.Time

	// stMu guards the two errors below, so status() does not wait behind a
	// refresh that holds mu for up to the client timeout.
	stMu sync.Mutex
	// persistErr is set when Tesla rotated the refresh token and writing the
	// new one to TokenCache failed. Commands keep working on the in-memory
	// copy, but the next restart would load a spent token. Every later token()
	// call retries the write.
	persistErr error
	// refreshErr is the last failed refresh, cleared by the next success.
	refreshErr error
}

func (t *tokenManager) setErrs(persist, refresh *error) {
	t.stMu.Lock()
	defer t.stMu.Unlock()
	if persist != nil {
		t.persistErr = *persist
	}
	if refresh != nil {
		t.refreshErr = *refresh
	}
}

// status is "ok", or says what is wrong with the credential.
func (t *tokenManager) status() string {
	t.stMu.Lock()
	defer t.stMu.Unlock()
	switch {
	case t.persistErr != nil:
		return "rotated refresh token not saved: " + t.persistErr.Error()
	case t.refreshErr != nil:
		return "refresh failing: " + t.refreshErr.Error()
	}
	return "ok"
}

// CredentialStatus reports "ok", or what is wrong with the OAuth credential.
// /healthz shows it.
func (r *Relay) CredentialStatus() string { return r.tm.status() }

func newTokenManager(cfg config.Commands, log *slog.Logger) *tokenManager {
	t := &tokenManager{
		cfg:       cfg,
		cachePath: cfg.TokenCache,
		log:       log,
		client:    &http.Client{Timeout: 20 * time.Second},
		refresh:   cfg.RefreshToken,
	}
	// Cached (rotated) refresh token takes precedence over the configured one.
	if t.cachePath != "" {
		if b, err := os.ReadFile(t.cachePath); err == nil {
			if cached := strings.TrimSpace(string(b)); cached != "" {
				t.refresh = cached
				log.Info("loaded refresh token from cache", "path", t.cachePath)
			}
		}
	}
	return t
}

// persist writes the current refresh token to the cache file (atomic rename).
// adopt replaces the refresh token and drops the cached access token, so the
// next call proves the new credential rather than coasting on the old session.
func (t *tokenManager) adopt(tok string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refresh = tok
	t.access = ""
	t.expiry = time.Time{}
	err := t.persist()
	t.setErrs(&err, nil)
	return err
}

// invalidateAccess drops a cached access token if it still matches stale, so
// an unexpected HTTP 401 triggers an immediate refresh.
func (t *tokenManager) invalidateAccess(stale string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.access == stale {
		t.access = ""
		t.expiry = time.Time{}
	}
}

func (t *tokenManager) persist() error {
	if t.cachePath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(t.cachePath), 0o755); err != nil {
		t.log.Warn("persist refresh token mkdir failed", "err", err)
		return err
	}
	tmp := t.cachePath + ".tmp"
	if err := os.WriteFile(tmp, []byte(t.refresh), 0o600); err != nil {
		t.log.Warn("persist refresh token failed", "err", err)
		return err
	}
	if err := os.Rename(tmp, t.cachePath); err != nil {
		t.log.Warn("persist refresh token rename failed", "err", err)
		return err
	}
	t.log.Info("persisted rotated refresh token", "path", t.cachePath)
	return nil
}

// token returns a valid access token, refreshing if missing or near expiry.
func (t *tokenManager) token() (string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stMu.Lock()
	unsaved := t.persistErr != nil
	t.stMu.Unlock()
	if unsaved {
		err := t.persist()
		t.setErrs(&err, nil)
	}
	if t.access != "" && time.Until(t.expiry) > 60*time.Second {
		return t.access, nil
	}
	if err := t.doRefresh(); err != nil {
		t.setErrs(nil, &err)
		return "", err
	}
	var none error
	t.setErrs(nil, &none)
	return t.access, nil
}

func (t *tokenManager) doRefresh() error {
	endpoint := strings.TrimRight(t.cfg.AuthHost, "/") + t.cfg.AuthPath + "/token"
	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("client_id", t.cfg.ClientID)
	form.Set("refresh_token", t.refresh)
	if t.cfg.ClientSecret != "" {
		form.Set("client_secret", t.cfg.ClientSecret)
	}
	resp, err := t.client.PostForm(endpoint, form)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("refresh status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return err
	}
	if out.AccessToken == "" {
		return fmt.Errorf("refresh returned no access_token")
	}
	t.access = out.AccessToken
	if out.RefreshToken != "" && out.RefreshToken != t.refresh {
		// Tesla rotates the refresh token on use; persist it so restarts survive.
		t.refresh = out.RefreshToken
		err := t.persist()
		t.setErrs(&err, nil)
		if err != nil {
			t.log.Error("rotated refresh token is only in memory; a restart now would lose the credential",
				"path", t.cachePath, "err", err)
		}
	}
	ttl := out.ExpiresIn
	if ttl <= 0 {
		ttl = 28800 // 8h default
	}
	t.expiry = time.Now().Add(time.Duration(ttl) * time.Second)
	t.log.Info("access token refreshed", "expires_in_s", ttl)
	return nil
}
