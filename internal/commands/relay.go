// Package commands relays Home Assistant button/switch presses to signed Tesla
// commands via the vehicle-command proxy. It holds a cmd-scoped OAuth token and
// refreshes it itself (refresh_token grant against auth.tesla.com).
package commands

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
	"github.com/LasseLegarth/community-teslafleet/internal/teslaoauth"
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

// locator supplies a vehicle's last-known GPS, needed by commands like
// window_control (close) and trigger_homelink. Implemented by *store.Store.
type locator interface {
	Snapshot(vin string) (store.Snapshot, bool)
}

type Relay struct {
	tm        *teslaoauth.TokenManager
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
		tm: teslaoauth.NewTokenManager(
			cfg.AuthHost, cfg.AuthPath, cfg.ClientID, cfg.ClientSecret,
			cfg.RefreshToken, cfg.TokenCache, log,
		),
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
	return r
}

// WarmToken refreshes the OAuth access token if needed and logs any error.
// Called asynchronously at startup so auth.tesla.com latency never blocks boot.
func (r *Relay) WarmToken() {
	if _, err := r.tm.Token(); err != nil {
		r.log.Error("initial token refresh failed, will retry when a token is needed", "err", err)
	}
}

// KeepTokenFresh renews the OAuth access token shortly before it expires, until
// ctx ends, so no command waits for auth.tesla.com.
func (r *Relay) KeepTokenFresh(ctx context.Context) { r.tm.KeepFresh(ctx) }

// AccessToken returns a valid Tesla access token, refreshing if needed.
//
// This relay owns the OAuth credential. Tesla rotates the refresh token on every
// use, so two components refreshing the same one independently is not a race
// that can be tuned away -- whichever loses spends a token the other still
// holds, and the account is stranded. The onboarding wizard calls this rather
// than running its own refresh.
func (r *Relay) AccessToken() (string, error) { return r.tm.Token() }

// SetRefreshToken adopts an operator-supplied refresh token: persisted to the
// cache and used from the next call on, with no restart. It replaces both the
// in-memory copy and the file, which used to drift apart -- the wizard wrote the
// file while the relay kept serving the token it read at startup.
func (r *Relay) SetRefreshToken(tok string) error {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return fmt.Errorf("empty refresh token")
	}
	return r.tm.Adopt(tok)
}

// Shutdown stops accepting new refreshes and waits for any in-flight token
// rotation to finish persisting before exit.
func (r *Relay) Shutdown(ctx context.Context) error { return r.tm.Shutdown(ctx) }

// CredentialStatus reports "ok", or what is wrong with the OAuth credential.
// /healthz shows it.
func (r *Relay) CredentialStatus() string { return r.tm.Status() }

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
