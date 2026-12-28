package hadiscovery

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"github.com/LasseLegarth/community-teslafleet/internal/commands"
	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

// Publisher connects to Home Assistant's MQTT broker, publishes retained
// auto-discovery configs once, then publishes state on changes and on a ticker.
type Publisher struct {
	client   paho.Client
	cfg      *config.Config
	store    *store.Store
	log      *slog.Logger
	entities []entity
	relay    *commands.Relay      // optional: command relay (may be nil)
	dispatch *commands.Dispatcher // per-car command queue; nil when relay is nil
	interval time.Duration
	stop     chan struct{}
	stopMu   sync.Mutex
	stopped  bool
	wg       sync.WaitGroup

	// discovered tracks generic per-field discovery already published, keyed by
	// VIN -> telemetry field name, so each generic sensor is announced once.
	// Only touched from the single publishState goroutine, so no lock is needed.
	discovered map[string]map[string]bool

	// announced tracks which VINs have had their device-level discovery (curated +
	// command entities) published. Touched from both the publishState loop and the
	// MQTT on-connect callback, so it is guarded by annMu.
	announced map[string]bool
	annMu     sync.Mutex
	// annRanges tracks the last number bounds and cooler support advertised
	// for each VIN. Re-announce when either changes.
	annRanges map[string]string
	// annGen counts resets. A discovery pass that started before a reset
	// does not record itself as done, so the pass after the reconnect
	// publishes again. discMu runs one discovery pass at a time, so an older
	// pass cannot overwrite a newer one's retained configs.
	annGen uint64
	discMu sync.Mutex

	// retiredCleared tracks broker+prefix+device keys whose retired v0.2 topics
	// have already been cleared once (persisted to a marker file when a data dir
	// exists). Guarded by discMu.
	retiredCleared map[string]bool
	retiredLoaded  bool
	// genericKeyOwner maps "vin|component|key" -> Tesla field name to prevent two
	// distinct raw fields that normalize to the same key from overwriting one
	// another's discovery topic. Guarded by annMu.
	genericKeyOwner map[string]string
	// rawCleared tracks legacy raw_<Field> topics cleared for fields outside
	// enroll.Fields during migration. Guarded by annMu.
	rawCleared map[string]bool

	// covered is the set of telemetry field names represented by a curated entity;
	// generic per-field discovery skips them. Computed once.
	covered map[string]bool

	// lastState is the last state document published per VIN; sticky lists the keys
	// carried forward from it when a tick's document lacks them (see carryForward).
	// lastStateBytes/lastStateAt skip redundant publishes. lastSent limits bursts.
	// Only touched from the single publishState goroutine, so no lock is needed.
	lastState      map[string]map[string]any
	lastStateBytes map[string][]byte
	lastStateAt    map[string]time.Time
	lastSent       map[string]time.Time
	lastPubGen     uint64
	sticky         []string

	changes  changeQueue
	trackers trackerQueue
}

// stateRefreshInterval bounds how long an unchanged QoS-0 state payload is
// skipped, so a dropped QoS-0 packet still self-heals without churning HA every 2s.
const stateRefreshInterval = 60 * time.Second

func NewPublisher(cfg *config.Config, st *store.Store, relay *commands.Relay, log *slog.Logger) *Publisher {
	interval := time.Duration(cfg.HA.PublishIntervalSeconds) * time.Second
	if cfg.HA.PublishIntervalSeconds <= 0 {
		interval = 2 * time.Second
	}
	var dispatch *commands.Dispatcher
	if relay != nil {
		dispatch = commands.NewRelayDispatcher(relay, commands.Limits{
			PerKeyPerHour:   cfg.Commands.MaxCommandsPerHour,
			DuplicateWindow: time.Duration(cfg.Commands.DuplicateWindowSeconds) * time.Second,
		}, log)
	}
	return &Publisher{
		cfg:            cfg,
		store:          st,
		log:            log,
		entities:       catalog(cfg.Units),
		relay:          relay,
		dispatch:       dispatch,
		interval:       interval,
		stop:           make(chan struct{}),
		discovered:     map[string]map[string]bool{},
		announced:      map[string]bool{},
		retiredCleared: map[string]bool{},
		covered:        coveredFields(),
		lastState:      map[string]map[string]any{},
		lastStateBytes: map[string][]byte{},
		lastStateAt:    map[string]time.Time{},
		lastSent:       map[string]time.Time{},
		sticky:         stickyKeys(cfg.Commands),
		changes:        changeQueue{wake: make(chan struct{}, 1)},
		trackers:       trackerQueue{wake: make(chan struct{}, 1)},
	}
}

// stickyKeys returns the state keys read by a template with no default: the
// switch/cover/lock state templates and the climate mode template, which render
// an absent key as OFF / closed / UNLOCKED / off. Derived from the command
// catalog so a new stateful entity is covered without editing a list here.
func stickyKeys(cmds config.Commands) []string {
	keys := []string{"climate_on"}
	for _, ce := range commands.Entities(cmds) {
		switch ce.Component {
		case "switch", "cover", "lock":
			if ce.StateKey != "" {
				keys = append(keys, ce.StateKey)
			}
		}
	}
	return keys
}

// carryForward copies each key in keys from prev into st when st lacks it.
//
// The car stops reporting some fields for a while (a 2026-10-13 firmware install
// dropped ChargePortDoorOpen and IsClimateOn for 22 minutes). The templates for
// those keys have no default, so every tick HA logged a template warning and
// showed a plugged-in car's charge port as closed. The last known value is the
// better answer: the store never forgets a field either, it only stops updating.
func carryForward(st, prev map[string]any, keys []string) {
	carryForwardSkip(st, prev, keys, nil)
}

func carryForwardSkip(st, prev map[string]any, keys []string, skip map[string]bool) {
	for _, k := range keys {
		if skip[k] {
			continue
		}
		if _, ok := st[k]; ok {
			continue
		}
		if v, ok := prev[k]; ok {
			st[k] = v
		}
	}
}

func (p *Publisher) connected() bool {
	return p.client != nil && p.client.IsConnectionOpen()
}

func (p *Publisher) isStopped() bool {
	select {
	case <-p.stop:
		return true
	default:
		return false
	}
}

func (p *Publisher) Start() error {
	opts := paho.NewClientOptions().
		AddBroker(p.cfg.HA.Broker).
		SetClientID(p.cfg.HA.ClientID+"-ha").
		SetAutoReconnect(true).
		SetCleanSession(true).
		SetConnectRetry(true).
		SetConnectRetryInterval(5*time.Second).
		SetWriteTimeout(5*time.Second).
		// Last Will and Testament: the broker publishes this if we vanish without a
		// clean disconnect (crash, OOM, container kill, network partition), which is
		// exactly the case where HA would otherwise keep showing stale values.
		SetWill(p.availabilityTopic(), payloadUnavailable, 1, true).
		SetOnConnectHandler(func(c paho.Client) {
			p.stopMu.Lock()
			if p.stopped {
				p.stopMu.Unlock()
				return
			}
			p.wg.Add(1)
			p.stopMu.Unlock()
			// Run availability, discovery, and subscribe in a Stop()-tracked
			// goroutine so Stop() cannot publish "offline" before "online".
			go func() {
				defer p.wg.Done()
				if p.isStopped() || !p.connected() {
					return
				}
				// Retained "online" first: publishing state before availability would
				// briefly show live values under a stale "offline".
				if tok := c.Publish(p.availabilityTopic(), 1, true, payloadAvailable); tok != nil {
					_ = p.waitToken(tok, 5*time.Second)
				}
				// Re-announce on every (re)connect so discovery survives a broker restart.
				p.resetAnnounced()
				if p.isStopped() || !p.connected() {
					return
				}
				if p.relay != nil {
					topic := p.cfg.HA.StateTopicBase + "/+/cmd/+/set"
					tok := c.Subscribe(topic, 1, p.handleCommand)
					if err := p.waitToken(tok, 10*time.Second); err != nil {
						p.log.Error("command subscribe failed", "topic", topic, "err", err)
					} else {
						p.log.Info("command relay subscribed", "topic", topic)
					}
				}
				for _, v := range p.effectiveVehicles() {
					if p.isStopped() || !p.connected() {
						return
					}
					p.ensureAnnounced(v)
				}
				p.log.Info("ha discovery published", "broker", p.cfg.HA.Broker)
			}()
		})
	if p.cfg.HA.Username != "" {
		opts.SetUsername(p.cfg.HA.Username)
		opts.SetPassword(p.cfg.HA.Password)
	}
	p.client = paho.NewClient(opts)
	// Bounded: SetConnectRetry(true) makes Connect() block until the broker comes
	// back, and Start() runs before the TeslaMate HTTP/WSS server is created. An
	// unreachable HA broker used to hold the whole gateway in startup, taking
	// TeslaMate down with an optional dependency. Paho keeps retrying in the
	// background, so a late broker still gets its discovery on connect.
	tok := p.client.Connect()
	if !tok.WaitTimeout(10 * time.Second) {
		p.log.Warn("MQTT broker not reachable yet; continuing and retrying in the background",
			"broker", p.cfg.HA.Broker)
	} else if err := tok.Error(); err != nil {
		return err
	}
	p.run()
	return nil
}

// run starts the goroutines that publish until Stop.
func (p *Publisher) run() {
	p.wg.Go(p.loop)
	p.wg.Go(p.trackerLoop)
}

func (p *Publisher) Stop() {
	p.stopMu.Lock()
	if p.stopped {
		p.stopMu.Unlock()
		return
	}
	p.stopped = true
	if p.stop != nil {
		close(p.stop)
	}
	p.stopMu.Unlock()
	p.wg.Wait()
	// A clean DISCONNECT tells the broker not to send the will, so a graceful stop
	// has to publish the offline payload itself -- otherwise the tidy shutdown path
	// is the one that leaves every HA entity looking available with values frozen at
	// the moment we exited.
	if p.connected() {
		if tok := p.client.Publish(p.availabilityTopic(), 1, true, payloadUnavailable); !tok.WaitTimeout(2 * time.Second) {
			p.log.Warn("publishing offline availability timed out")
		}
	}
	if p.client != nil {
		p.client.Disconnect(250)
	}
}

// loop publishes a car's state stateDebounce after it changes. The ticker stays
// for what no telemetry announces: state derived from elapsed time, the periodic
// refresh, discovery to repeat, and anything published while disconnected.
func (p *Publisher) loop() {
	defer p.store.OnChange(p.changes.add)()
	tick := time.NewTicker(p.interval)
	defer tick.Stop()
	due := time.NewTimer(p.interval) // when a queued car may be published
	defer due.Stop()
	for {
		select {
		case <-p.stop:
			return
		case <-tick.C:
			now := time.Now()
			p.publishState(func(vin string) bool {
				if now.Sub(p.lastSent[vin]) < minStateGap {
					return false // if it changed since, it is queued
				}
				p.changes.done(vin)
				return true
			})
		case <-p.changes.wake:
		case <-due.C:
		}
		ready, next := p.changes.take(time.Now(), p.lastSent)
		if len(ready) > 0 {
			p.publishState(func(vin string) bool { return ready[vin] })
		}
		if next > 0 {
			due.Reset(next)
		}
	}
}

// effectiveVehicles returns the configured vehicles plus an auto-built Vehicle for
// every VIN seen on the stream that is not in config — so a zero-config gateway
// publishes whatever cars appear. Configured entries win (keep display_name/template).
func (p *Publisher) effectiveVehicles() []config.Vehicle {
	out := make([]config.Vehicle, 0, len(p.cfg.Vehicles))
	inCfg := make(map[string]bool, len(p.cfg.Vehicles))
	for _, v := range p.cfg.Vehicles {
		out = append(out, v)
		inCfg[v.VIN] = true
	}
	for _, vin := range p.store.VINs() {
		if !inCfg[vin] {
			out = append(out, config.AutoVehicle(vin))
		}
	}
	return out
}

// ensureAnnounced publishes a vehicle's device-level discovery (curated + command
// entities) exactly once per (re)connect. Safe to call from both the on-connect
// callback and the publishState loop.
// resetAnnounced forgets what has been announced, so the next publish cycle
// re-announces everything for every currently-known vehicle.
//
// Both maps, not just announced: discovery configs live on the broker as retained
// messages, and when the broker loses them (a fresh persistence database, a
// replaced container, retained messages cleared by hand) the curated entities came
// back on the next reconnect while the generic per-field ones did not — they were
// published once per process, so a diagnostic entity could stay missing from Home
// Assistant until someone happened to restart the gateway. Same failure, two
// different recovery times, for no reason a user could see.
func (p *Publisher) resetAnnounced() {
	p.annMu.Lock()
	defer p.annMu.Unlock()
	p.announced = map[string]bool{}
	p.annRanges = map[string]string{}
	p.annGen++
	p.discovered = map[string]map[string]bool{}
	p.genericKeyOwner = map[string]string{}
}

// fieldDiscovered reports whether generic discovery has been published for one
// telemetry field, and markFieldDiscovered records that it has. Both take annMu
// because resetAnnounced runs on the MQTT client's connect callback while these
// run on the publish ticker.
func (p *Publisher) fieldDiscovered(vin, field string) bool {
	p.annMu.Lock()
	defer p.annMu.Unlock()
	return p.discovered[vin][field]
}

func (p *Publisher) markFieldDiscovered(vin, field string) {
	p.markFieldDiscoveredIn(p.generation(), vin, field)
}

// generation is the current reset count; see annGen.
func (p *Publisher) generation() uint64 {
	p.annMu.Lock()
	defer p.annMu.Unlock()
	return p.annGen
}

// markFieldDiscoveredIn records a field only if no reset happened since gen,
// so a publish to the broker before a reconnect does not count for the one
// after it.
func (p *Publisher) markFieldDiscoveredIn(gen uint64, vin, field string) {
	p.annMu.Lock()
	defer p.annMu.Unlock()
	if gen != p.annGen {
		return
	}
	if p.discovered[vin] == nil {
		p.discovered[vin] = map[string]bool{}
	}
	p.discovered[vin][field] = true
}

func (p *Publisher) ensureAnnounced(v config.Vehicle) {
	p.discMu.Lock()
	defer p.discMu.Unlock()
	sig := p.rangeSig(v)
	p.annMu.Lock()
	if p.announced[v.VIN] && p.annRanges[v.VIN] == sig {
		p.annMu.Unlock()
		return
	}
	gen := p.annGen
	p.annMu.Unlock()
	if err := p.publishVehicleDiscovery(v); err != nil {
		// Nothing recorded, so the next tick retries this vehicle.
		p.log.Error("vehicle discovery publish failed", "vin", v.VIN, "err", err)
		return
	}
	p.annMu.Lock()
	defer p.annMu.Unlock()
	if gen != p.annGen {
		return // a reconnect reset the bookkeeping mid-pass; publish again
	}
	p.announced[v.VIN] = true
	if p.annRanges == nil {
		p.annRanges = map[string]string{}
	}
	p.annRanges[v.VIN] = sig
}

// numberRange is the span a number command accepts for one car, the same
// one the relay enforces. fallback is used only for a key with no range.
func (p *Publisher) numberRange(vin, key string, fallback commands.Range) commands.Range {
	if p.relay != nil {
		if rg, ok := p.relay.NumberRange(vin, key); ok {
			return rg
		}
	}
	if rg, ok := commands.StaticRange(key); ok {
		return rg
	}
	return fallback
}

// rangeSig includes the seat capabilities, not the changing cooling levels.
func (p *Publisher) rangeSig(v config.Vehicle) string {
	if p.relay == nil {
		return ""
	}
	var b strings.Builder
	for _, k := range []string{"charge_limit", "charging_amps", "speed_limit_value", "climate_temp"} {
		rg := p.numberRange(v.VIN, k, commands.Range{})
		fmt.Fprintf(&b, "%s=%g..%g;", k, rg.Min, rg.Max)
	}
	coolers := p.relay.SeatCoolers(v.VIN)
	fmt.Fprintf(&b, "coolers=%t,%t;", coolers.Left, coolers.Right)
	return b.String()
}

// pubID is the public identifier for a vehicle per ha.device_identifier: the name
// slug ("name", default — keeps the VIN out of entity_ids) or the VIN ("vin").
func (p *Publisher) pubID(v config.Vehicle) string {
	if strings.EqualFold(p.cfg.HA.IdentifierMode, "vin") {
		return v.VIN
	}
	return v.Slug()
}

// uid builds an entity unique_id, mixing in the configurable salt so it can be
// bumped to escape sticky entity_ids. object_id/topics are unaffected.
func (p *Publisher) uid(v config.Vehicle, key string) string {
	base := p.pubID(v)
	if s := p.cfg.HA.UniqueIDSalt; s != "" {
		return base + "_" + s + "_" + key
	}
	return base + "_" + key
}

// setEntityID names the entity's entity_id. Home Assistant 2026.4 stopped
// reading object_id and reads default_entity_id instead: a full entity_id,
// domain included, lowercase. object_id stays for older versions, which
// slugify it to the same id.
func (p *Publisher) setEntityID(c map[string]any, component, objectID string) {
	c["object_id"] = objectID
	c["default_entity_id"] = component + "." + strings.ToLower(objectID)
}

// vinForPubID maps a public identifier (from a command topic) back to its VIN.
// Two display names can share a slug ("Road Car", "Road-Car"); such an id
// names no single car, so it resolves to none rather than to the first match.
func (p *Publisher) vinForPubID(id string) (string, bool) {
	found := ""
	for _, v := range p.effectiveVehicles() {
		if p.pubID(v) != id {
			continue
		}
		if found != "" && found != v.VIN {
			p.log.Error("two vehicles share one device id; commands for it are refused",
				"id", id, "vins", []string{found, v.VIN})
			return "", false
		}
		found = v.VIN
	}
	return found, found != ""
}

func (p *Publisher) stateTopic(id string) string {
	return fmt.Sprintf("%s/%s/state", p.cfg.HA.StateTopicBase, id)
}

// availabilityTopic is the gateway-wide LWT topic. It is retained, so a Home
// Assistant that starts while the gateway is down learns that immediately instead
// of showing the last retained state values as though they were current.
func (p *Publisher) availabilityTopic() string {
	return p.cfg.HA.StateTopicBase + "/availability"
}

const (
	payloadAvailable   = "online"
	payloadUnavailable = "offline"
)

// setAvailability points one entity at the gateway's LWT topic. Every discovery
// config gets it, including the auto-generated ones: an entity with no
// availability_topic can only ever show its last value, and a frozen value is
// indistinguishable from a current one -- which is the whole failure this fixes.
func (p *Publisher) setAvailability(c map[string]any) {
	c["availability_topic"] = p.availabilityTopic()
	c["payload_available"] = payloadAvailable
	c["payload_not_available"] = payloadUnavailable
}

func (p *Publisher) trackerTopic(id, name string) string {
	return fmt.Sprintf("%s/%s/%s", p.cfg.HA.StateTopicBase, id, name)
}

// trackerSpecs maps each device_tracker's published topic to the lat/lon keys in
// the state map produced by buildState.
var trackerSpecs = []struct{ topic, latKey, lonKey string }{
	{"location", "latitude", "longitude"},
	{"destination", "destination_latitude", "destination_longitude"},
	{"origin", "origin_latitude", "origin_longitude"},
}

// queueTrackers queues each known GPS position for its own RETAINED topic as
// {latitude, longitude, gps_accuracy}, so the device_tracker has coordinates that
// survive reconnects. When destination or origin disappears (navigation ended),
// its retained topic is cleared, and so it is once per connection while absent,
// in case navigation ended while the gateway was away.
func (p *Publisher) queueTrackers(pubID string, st map[string]any) {
	for _, t := range trackerSpecs {
		topic := p.trackerTopic(pubID, t.topic)
		if !validMQTTTopic(topic) {
			continue
		}
		lat, okLat := st[t.latKey]
		lon, okLon := st[t.lonKey]
		if !okLat || !okLon {
			if t.topic != "location" {
				p.trackers.set(topic, []byte{})
			}
			continue
		}
		payload, err := json.Marshal(map[string]any{"latitude": lat, "longitude": lon, "gps_accuracy": 5})
		if err != nil {
			continue
		}
		p.trackers.set(topic, payload)
	}
}

// deviceInfo builds the HA device registry block for a vehicle, decoding the model
// from the VIN and (best-effort) the software version from current telemetry.
func (p *Publisher) deviceInfo(v config.Vehicle) map[string]any {
	var snap store.Snapshot
	if p.store != nil {
		snap, _ = p.store.Snapshot(v.VIN)
	}
	return p.deviceInfoFromSnap(v, snap)
}

func (p *Publisher) deviceInfoFromSnap(v config.Vehicle, snap store.Snapshot) map[string]any {
	name := v.DisplayName
	if name == "" || name == v.VIN {
		name = "Tesla " + modelFromVIN(v.VIN)
	}
	dev := map[string]any{
		"identifiers":   []string{p.pubID(v)},
		"name":          name,
		"manufacturer":  "Tesla",
		"model":         modelFromVIN(v.VIN),
		"serial_number": v.VIN,
	}
	if fv, ok := snap.Field(store.FieldVersion); ok {
		if s, ok := fv.Value.(string); ok && s != "" {
			dev["sw_version"] = s
		}
	}
	return dev
}

// validMQTTTopic rejects wildcards and control characters that cause brokers
// such as Mosquitto to disconnect the publisher (fleet-telemetry#600).
func validMQTTTopic(topic string) bool {
	if topic == "" {
		return false
	}
	for i := 0; i < len(topic); i++ {
		c := topic[i]
		if c == '+' || c == '#' || c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// publishState publishes the state of the cars that include accepts, where it
// changed or is due for a refresh.
func (p *Publisher) publishState(include func(vin string) bool) {
	if !p.connected() || p.isStopped() {
		return
	}
	if gen := p.generation(); gen != p.lastPubGen {
		p.lastStateBytes = map[string][]byte{}
		p.lastStateAt = map[string]time.Time{}
		p.trackers.reset()
		p.lastPubGen = gen
	}
	defer func() {
		if len(p.trackers.unsent()) > 0 {
			signal(p.trackers.wake)
		}
	}()
	now := p.store.Now()
	for _, v := range p.effectiveVehicles() {
		if !p.connected() || p.isStopped() {
			return
		}
		if !include(v.VIN) {
			continue
		}
		// Announce device-level discovery for any vehicle that appeared on the stream
		// after the last (re)connect, so a zero-config gateway lights up in HA.
		p.ensureAnnounced(v)
		snap, _ := p.store.Snapshot(v.VIN)
		d := store.Derive(snap, p.cfg.State, now)
		// Announce generic discovery for any newly-seen, uncovered field before
		// publishing state, so HA has the entity by the time the value lands.
		p.discoverNewFields(v, snap)
		st, explicitUnknown := buildStateWith(snap, d, p.cfg.Units, p.covered)
		carryForwardSkip(st, p.lastState[v.VIN], p.sticky, explicitUnknown)
		p.lastState[v.VIN] = st
		payload, err := json.Marshal(st)
		if err != nil {
			p.log.Error("marshal state failed", "vin", v.VIN, "err", err)
			continue
		}
		pubID := p.pubID(v)
		stateTopic := p.stateTopic(pubID)
		if validMQTTTopic(stateTopic) {
			unchanged := bytes.Equal(p.lastStateBytes[v.VIN], payload)
			if !unchanged || now.Sub(p.lastStateAt[v.VIN]) >= stateRefreshInterval {
				p.client.Publish(stateTopic, 0, true, payload)
				p.lastStateBytes[v.VIN] = payload
				p.lastStateAt[v.VIN] = now
				p.lastSent[v.VIN] = time.Now()
			}
		}
		// Dedicated retained GPS topics for the device_trackers.
		p.queueTrackers(pubID, st)
	}
}

// discoverNewFields publishes a generic HA sensor discovery for each telemetry
// field present in snap that is not covered by a curated entity and not yet
// discovered for this VIN. Each field is published exactly once.
func (p *Publisher) discoverNewFields(v config.Vehicle, snap store.Snapshot) {
	var dev, origin map[string]any
	gen := p.generation()
	for name, fv := range snap.Fields {
		if p.isStopped() {
			return
		}
		if p.fieldDiscovered(v.VIN, name) || p.covered[name] {
			continue
		}
		// Skip dict/composite values that have no scalar rendering (the curated
		// composites already expose their sub-values; any other dict is noise).
		if _, isMap := fv.Value.(map[string]any); isMap {
			p.markFieldDiscoveredIn(gen, v.VIN, name)
			continue
		}
		// A nil value (the car reported the field invalid, or a restored state file
		// carried it) says nothing about its type. Leave it undiscovered so the first
		// real value decides between sensor and binary_sensor and whether the name
		// heuristic applies; the retained config would otherwise stay classless.
		if fv.Value == nil {
			continue
		}
		// Defer discovering a Time field whose first value is 0 (unset): otherwise
		// it would be locked in as a classless integer before a real epoch arrives.
		if isTimeField(name) {
			if f, ok := store.ToFloat(fv.Value); ok && f == 0 {
				continue
			}
		}
		if dev == nil {
			dev = p.deviceInfoFromSnap(v, snap)
			origin = map[string]any{"name": "community-teslafleet"}
		}
		component, cfg := p.genericDiscoveryConfig(v, name, fv.Value, dev, origin)
		key := fieldKey(name)
		// Runtime collision guard: if another distinct raw field already claimed
		// this normalized key on the same component, fall back to raw_<name> so
		// neither entity overwrites the other.
		ownerKey := v.VIN + "|" + component + "|" + key
		p.annMu.Lock()
		if p.genericKeyOwner == nil {
			p.genericKeyOwner = map[string]string{}
		}
		if prev, taken := p.genericKeyOwner[ownerKey]; taken && prev != name {
			p.annMu.Unlock()
			p.log.Warn("generic discovery key collision; falling back to raw key",
				"vin", v.VIN, "field", name, "existing", prev, "key", key)
			key = "raw_" + name
			cfg["unique_id"] = p.uid(v, key)
			p.setEntityID(cfg, component, p.pubID(v)+"_"+key)
		} else {
			p.genericKeyOwner[ownerKey] = name
			p.annMu.Unlock()
		}
		// Clear any legacy v0.2 raw_<Field> retained topic for fields not covered
		// by the static enroll.Fields retirement list before publishing the new key.
		if key != "raw_"+name {
			rawKey := p.pubID(v) + "|" + component + "|" + name
			p.annMu.Lock()
			alreadyCleared := p.rawCleared != nil && p.rawCleared[rawKey]
			p.annMu.Unlock()
			if !alreadyCleared {
				oldTopic := fmt.Sprintf("%s/%s/%s/raw_%s/config", p.cfg.HA.DiscoveryPrefix, component, p.pubID(v), name)
				if validMQTTTopic(oldTopic) {
					if tok := p.client.Publish(oldTopic, 1, true, []byte{}); p.waitToken(tok, 5*time.Second) == nil {
						p.annMu.Lock()
						if p.rawCleared == nil {
							p.rawCleared = map[string]bool{}
						}
						p.rawCleared[rawKey] = true
						p.annMu.Unlock()
					}
				}
			}
		}
		topic := fmt.Sprintf("%s/%s/%s/%s/config", p.cfg.HA.DiscoveryPrefix, component, p.pubID(v), key)
		if !validMQTTTopic(topic) {
			p.log.Warn("skipping invalid generic discovery topic", "vin", v.VIN, "field", name)
			p.markFieldDiscoveredIn(gen, v.VIN, name)
			continue
		}
		payload, err := json.Marshal(cfg)
		if err != nil {
			p.log.Error("marshal generic discovery failed", "vin", v.VIN, "field", name, "err", err)
			continue
		}
		// Retained QoS1 so HA keeps the entity definition across restarts.
		tok := p.client.Publish(topic, 1, true, payload)
		if err := p.waitToken(tok, 10*time.Second); err != nil {
			p.log.Error("generic discovery publish failed", "topic", topic, "err", err)
			continue
		}
		p.markFieldDiscoveredIn(gen, v.VIN, name)
		p.log.Debug("generic discovery published", "vin", v.VIN, "field", name)
	}
}

// genericDiscoveryConfig builds a discovery config for an uncurated telemetry field
// keyed by its Tesla field name in snake_case. Bools become binary_sensors; numerics get
// heuristic device_class/unit; everything is entity_category=diagnostic.
func (p *Publisher) genericDiscoveryConfig(v config.Vehicle, field string, val any, dev, origin map[string]any) (string, map[string]any) {
	id := p.pubID(v)
	key := fieldKey(field)
	c := map[string]any{
		"name":            fieldName(field),
		"unique_id":       p.uid(v, key),
		"state_topic":     p.stateTopic(id),
		"device":          dev,
		"origin":          origin,
		"entity_category": "diagnostic",
		"qos":             1,
	}
	p.setAvailability(c)
	if _, ok := val.(bool); ok {
		p.setEntityID(c, "binary_sensor", id+"_"+key)
		c["payload_on"] = "true"
		c["payload_off"] = "false"
		// Absent renders None (unknown); see boolTemplate.
		c["value_template"] = boolTemplate(field)
		return "binary_sensor", c
	}
	p.setEntityID(c, "sensor", id+"_"+key)
	// A Time field is a moment, whatever else its name says
	// (TpmsLastSeenPressureTime* is not a pressure): an epoch value, in
	// seconds or milliseconds, is a timestamp; any other value has no class.
	// Never attach state_class: measurement to device_class: timestamp.
	if isTimeField(field) {
		if f, ok := store.ToFloat(val); ok && f >= 1e9 {
			c["device_class"] = "timestamp"
			c["value_template"] = fmt.Sprintf("{%% set t = value_json.%s | default(none) %%}"+
				"{{ none if t is none or t | float(0) < 1e9 else "+
				"((t | float / (1000 if t | float >= 1e11 else 1)) | timestamp_custom('%%Y-%%m-%%dT%%H:%%M:%%S+00:00', false)) }}", field)
			return "sensor", c
		}
		c["value_template"] = fmt.Sprintf("{{ value_json.%s | default(none) }}", field)
		return "sensor", c
	}
	// none, not '': see valueTemplate.
	c["value_template"] = fmt.Sprintf("{{ value_json.%s | default(none) }}", field)
	// The name heuristic only applies to values that are actually numeric. Enum strings
	// carry the same words: SettingTemperatureUnit = "TemperatureUnitCelsius",
	// SettingTirePressureUnit = "PressureUnitBar". A numeric device_class on those makes
	// Home Assistant reject every state update ("has the non-numeric value").
	if _, numeric := store.ToFloat(val); numeric {
		if dc, unit := genericClassUnit(field); dc != "" {
			c["device_class"] = dc
			if unit != "" {
				c["unit_of_measurement"] = unit
			}
			c["state_class"] = "measurement"
		}
	}
	return "sensor", c
}

func (p *Publisher) retiredMarkerPath() string {
	if p.cfg == nil {
		return ""
	}
	if p.cfg.State.SnapshotPath != "" {
		return filepath.Join(filepath.Dir(p.cfg.State.SnapshotPath), "ha-retired-v030.done")
	}
	if p.cfg.Onboard.DataDir != "" {
		return filepath.Join(p.cfg.Onboard.DataDir, "ha-retired-v030.done")
	}
	return ""
}

func (p *Publisher) loadRetiredCleared() {
	if p.retiredLoaded {
		return
	}
	p.retiredLoaded = true
	if p.retiredCleared == nil {
		p.retiredCleared = map[string]bool{}
	}
	path := p.retiredMarkerPath()
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, line := range strings.Split(string(b), "\n") {
		if id := strings.TrimSpace(line); id != "" {
			p.retiredCleared[id] = true
		}
	}
}

func (p *Publisher) markRetiredCleared(id string) {
	if p.retiredCleared == nil {
		p.retiredCleared = map[string]bool{}
	}
	p.retiredCleared[id] = true
	path := p.retiredMarkerPath()
	if path == "" {
		return
	}
	var lines []string
	for k := range p.retiredCleared {
		lines = append(lines, k)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
}

// publishVehicleDiscovery publishes one vehicle's retained QoS1 discovery configs
// (curated entities + optional command entities) and waits on the paho tokens so a
// failed publish surfaces as an error instead of silently yielding missing HA
// entities. Discovery configs that fail to marshal are skipped (an empty retained
// payload would DELETE the HA entity).
func (p *Publisher) publishVehicleDiscovery(v config.Vehicle) error {
	const pubTimeout = 10 * time.Second
	publish := func(topic string, cfg map[string]any) error {
		if p.isStopped() {
			return fmt.Errorf("publisher stopping")
		}
		if !validMQTTTopic(topic) {
			return fmt.Errorf("invalid mqtt topic %q", topic)
		}
		payload := []byte{} // an explicit nil config clears retained discovery
		if cfg != nil {
			var err error
			payload, err = json.Marshal(cfg)
			if err != nil {
				p.log.Error("marshal discovery config failed — skipping", "topic", topic, "err", err)
				return err
			}
		}
		tok := p.client.Publish(topic, 1, true, payload)
		if err := p.waitToken(tok, pubTimeout); err != nil {
			return fmt.Errorf("publish %s: %w", topic, err)
		}
		return nil
	}

	// Clear retired v0.2 topics once per broker+prefix+car (not on every
	// reconnect). If a clear fails, log once and still publish the live configs.
	id := p.pubID(v)
	rkey := p.cfg.HA.Broker + "|" + p.cfg.HA.DiscoveryPrefix + "|" + id
	p.loadRetiredCleared()
	if !p.retiredCleared[rkey] {
		var clearErr error
		for _, topic := range retiredTopics(p.cfg.HA.DiscoveryPrefix, id) {
			tok := p.client.Publish(topic, 1, true, []byte{})
			if err := p.waitToken(tok, pubTimeout); err != nil {
				clearErr = fmt.Errorf("clear %s: %w", topic, err)
				break
			}
		}
		if clearErr != nil {
			p.log.Warn("clearing retired HA discovery topics failed; will retry next announce", "id", id, "err", clearErr)
		} else {
			p.markRetiredCleared(rkey)
		}
	}

	// Continue publishing remaining entities on failure so one bad topic does
	// not starve the rest of the catalog or command discovery; return the first
	// error so ensureAnnounced retries on the next tick.
	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	dev := p.deviceInfo(v)
	origin := map[string]any{"name": "community-teslafleet"}
	for _, e := range p.entities {
		cfg := p.discoveryConfig(v, e, dev, origin)
		topic := fmt.Sprintf("%s/%s/%s/%s/config", p.cfg.HA.DiscoveryPrefix, e.Component, id, e.Key)
		recordErr(publish(topic, cfg))
	}
	if p.relay != nil {
		coolers := p.relay.SeatCoolers(v.VIN)
		for _, ce := range commands.Entities(p.cfg.Commands) {
			topic := fmt.Sprintf("%s/%s/%s/cmd_%s/config", p.cfg.HA.DiscoveryPrefix, ce.Component, id, ce.Key)
			if !coolers.Allows(ce.Key) {
				// Remove stale retained discovery, including from an earlier build.
				recordErr(publish(topic, nil))
				continue
			}
			recordErr(publish(topic, p.commandDiscoveryConfig(v, ce, dev, origin)))
		}
	}
	return firstErr
}

func (p *Publisher) waitToken(tok paho.Token, timeout time.Duration) error {
	if p.stop == nil {
		if !tok.WaitTimeout(timeout) {
			return fmt.Errorf("publish timed out")
		}
		return tok.Error()
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-p.stop:
		return fmt.Errorf("publisher stopping")
	case <-tok.Done():
		return tok.Error()
	case <-timer.C:
		return fmt.Errorf("publish timed out")
	}
}

// handleCommand routes an HA command message (topic tgw/<vin>/cmd/<key>/set) to the relay.
func (p *Publisher) handleCommand(_ paho.Client, m paho.Message) {
	if p.relay == nil {
		return
	}
	// A command is a request made now. A retained one is an old request the
	// broker replays on every subscribe, which includes every reconnect.
	if m.Retained() {
		p.log.Warn("ignoring retained command message", "topic", m.Topic())
		return
	}
	// <base>/<pubID>/cmd/<key>/set. The base may span several levels
	// ("teslafleet/home"), so strip it as a prefix rather than count levels.
	rest, ok := strings.CutPrefix(m.Topic(), p.cfg.HA.StateTopicBase+"/")
	if !ok {
		return
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 4 || parts[1] != "cmd" || parts[3] != "set" {
		return
	}
	id := parts[0]
	vin, ok := p.vinForPubID(id)
	if !ok {
		p.log.Warn("command for unknown or ambiguous device id", "id", id)
		return
	}
	key, payload := parts[2], string(m.Payload())
	// The dispatcher runs the command on the car's own worker, off the paho
	// callback, so a slow command does not block incoming messages.
	p.dispatch.Submit(vin, key, payload, func(res commands.Result) { p.publishResult(id, res) })
}

// publishResult reports one command's terminal outcome back to the caller.
//
// The topic is not retained. A Result describes a single attempt, and a retained value
// would be redelivered on every reconnect as though it were current.
//
// QoS 0: a result is advisory, and blocking a command handler on a broker round-trip
// to deliver an advisory trades a real cost for a small one.
func (p *Publisher) publishResult(pubID string, res commands.Result) {
	if p.client == nil {
		return
	}
	body, err := json.Marshal(res)
	if err != nil {
		p.log.Error("command result marshal failed", "id", pubID, "err", err)
		return
	}
	topic := fmt.Sprintf("%s/%s/cmd_result", p.cfg.HA.StateTopicBase, pubID)
	// Bounded: this runs on the car's dispatcher worker, and an unbounded Wait
	// on a broker that never answers would stall every later command for it.
	tok := p.client.Publish(topic, 0, false, body)
	if !tok.WaitTimeout(5 * time.Second) {
		p.log.Warn("command result publish timed out", "topic", topic)
	} else if tok.Error() != nil {
		p.log.Error("command result publish failed", "topic", topic, "err", tok.Error())
	}
}

func (p *Publisher) commandDiscoveryConfig(v config.Vehicle, ce commands.Entity, dev, origin map[string]any) map[string]any {
	id := p.pubID(v)
	cmdTopic := fmt.Sprintf("%s/%s/cmd/%s/set", p.cfg.HA.StateTopicBase, id, ce.Key)
	c := map[string]any{
		"name":          ce.Name,
		"unique_id":     p.uid(v, "cmd_"+ce.Key),
		"command_topic": cmdTopic,
		"device":        dev,
		"origin":        origin,
		"qos":           1,
	}
	p.setEntityID(c, ce.Component, id+"_"+ce.Key)
	p.setAvailability(c)
	state := p.stateTopic(id)
	switch ce.Component {
	case "button":
		c["payload_press"] = "PRESS"
	case "switch":
		c["payload_on"] = "ON"
		c["payload_off"] = "OFF"
		if ce.StateTmpl != "" {
			c["state_topic"] = state
			c["value_template"] = ce.StateTmpl
		} else if ce.StateKey != "" {
			c["state_topic"] = state
			c["value_template"] = fmt.Sprintf("{%% set v = value_json.%s | default(none) %%}{{ none if v is none else ('ON' if v else 'OFF') }}", ce.StateKey)
		} else {
			c["optimistic"] = true // write-only: HA assumes the commanded state
		}
	case "lock":
		c["payload_lock"] = "LOCK"
		c["payload_unlock"] = "UNLOCK"
		c["state_locked"] = "LOCKED"
		c["state_unlocked"] = "UNLOCKED"
		c["state_topic"] = state
		// An absent "lock" key used to render UNLOCKED. It renders the
		// literal None now, which HA shows as unknown.
		c["value_template"] = "{% set v = value_json.lock | default(none) %}" +
			"{{ none if v is none else ('LOCKED' if v else 'UNLOCKED') }}"
	case "number":
		rg := p.numberRange(v.VIN, ce.Key, commands.Range{Min: ce.Min, Max: ce.Max})
		c["min"] = rg.Min
		c["max"] = rg.Max
		c["step"] = ce.Step
		c["mode"] = "slider"
		if ce.Unit != "" {
			c["unit_of_measurement"] = ce.Unit
		}
		if ce.StateTmpl != "" {
			c["state_topic"] = state
			c["value_template"] = ce.StateTmpl
		} else if ce.StateKey != "" {
			c["state_topic"] = state
			c["value_template"] = fmt.Sprintf("{{ value_json.%s | default(none) }}", ce.StateKey)
		} else {
			c["optimistic"] = true
		}
	case "select":
		c["options"] = ce.Options
		if ce.StateTmpl != "" {
			c["state_topic"] = state
			c["value_template"] = ce.StateTmpl
		} else {
			c["optimistic"] = true // no telemetry state: HA assumes the commanded state
		}
	case "cover":
		c["payload_open"] = "OPEN"
		c["payload_close"] = "CLOSE"
		if ce.DeviceClass != "" {
			c["device_class"] = ce.DeviceClass
		}
		if ce.StateKey != "" {
			c["state_topic"] = state
			c["state_open"] = "open"
			c["state_closed"] = "closed"
			c["value_template"] = fmt.Sprintf("{%% set v = value_json.%s | default(none) %%}{{ none if v is none else ('open' if v else 'closed') }}", ce.StateKey)
		} else {
			c["optimistic"] = true // no state key: HA assumes the commanded state
		}
	case "climate":
		// A climate entity uses dedicated mode/temperature topics, not command_topic.
		delete(c, "command_topic")
		base := fmt.Sprintf("%s/%s/cmd", p.cfg.HA.StateTopicBase, id)
		c["modes"] = []string{"off", "heat_cool"}
		c["mode_command_topic"] = base + "/climate_mode/set"
		c["mode_state_topic"] = state
		c["mode_state_template"] = "{% set v = value_json.climate_on | default(none) %}{{ none if v is none else ('heat_cool' if v else 'off') }}"
		c["temperature_command_topic"] = base + "/climate_temp/set"
		c["temperature_state_topic"] = state
		c["temperature_state_template"] = "{{ value_json.climate_setpoint | default(none) }}"
		c["current_temperature_topic"] = state
		c["current_temperature_template"] = "{{ value_json.climate_current | default(none) }}"
		c["temperature_unit"] = "C"
		rg := p.numberRange(v.VIN, "climate_temp", commands.Range{Min: 15, Max: 28})
		c["min_temp"] = rg.Min
		c["max_temp"] = rg.Max
		c["temp_step"] = 0.5
	case "update":
		c["device_class"] = "firmware"
		c["state_topic"] = state
		// installed = current Version; latest = available update or current (→ up to date).
		c["value_template"] = "{% set v = value_json.version | default(none) %}{{ none if v is none else ({'installed_version': v, 'latest_version': value_json.update_available | default(v, true)} | tojson) }}"
		c["payload_install"] = "INSTALL"
	case "text":
		c["optimistic"] = true // the typed value is sent as the command payload
	}
	return c
}

func (p *Publisher) discoveryConfig(v config.Vehicle, e entity, dev, origin map[string]any) map[string]any {
	id := p.pubID(v)
	c := map[string]any{
		"name":        e.Name,
		"unique_id":   p.uid(v, e.Key),
		"state_topic": p.stateTopic(id),
		"device":      dev,
		"origin":      origin,
		"qos":         1,
	}
	p.setEntityID(c, e.Component, id+"_"+e.Key)
	p.setAvailability(c)
	if e.DeviceClass != "" {
		c["device_class"] = e.DeviceClass
	}
	if e.Unit != "" {
		c["unit_of_measurement"] = e.Unit
	}
	if e.StateClass != "" {
		c["state_class"] = e.StateClass
	}
	if e.Category != "" {
		c["entity_category"] = e.Category
	}
	if e.Disabled {
		c["enabled_by_default"] = false
	}
	if e.Precision >= 0 {
		c["suggested_display_precision"] = e.Precision
	}
	if len(e.Options) > 0 {
		c["options"] = e.Options
	}

	switch e.Component {
	case "device_tracker":
		// GPS tracker: read a dedicated RETAINED topic carrying {latitude, longitude,
		// gps_accuracy}. No state_topic → HA derives the zone (home/not_home) from the
		// coordinates instead of from the telemetry blob. The retained topic means the
		// last position survives HA/gateway restarts.
		delete(c, "state_topic")
		c["json_attributes_topic"] = p.trackerTopic(id, e.TrackerTopic)
		c["json_attributes_template"] = "{{ value_json | tojson }}"
		c["source_type"] = "gps"
	case "binary_sensor":
		// State publishes Go bools as JSON true/false, but Jinja's default filter
		// renders True/False (capitalized), which never matches payload_on/off.
		// Normalize to lowercase "true"/"false" and let payload_on/payload_off
		// carry the device_class inversion.
		//
		// The template must render the UNDERLYING boolean, not payload_on. For
		// device_class lock, payload_on is "false" (on == unlocked), so rendering
		// payload_on when locked==true made a locked car show as unlocked in HA —
		// the inversion was applied twice.
		on, off := e.PayloadOn, e.PayloadOff
		if on == "" {
			on, off = "true", "false"
		}
		c["payload_on"] = on
		c["payload_off"] = off
		if e.ValueTmpl != "" {
			c["value_template"] = e.ValueTmpl
		} else {
			c["value_template"] = boolTemplate(e.Key)
		}
	default: // sensor
		c["value_template"] = p.valueTemplate(e)
	}
	return c
}

func (p *Publisher) valueTemplate(e entity) string {
	if e.ValueTmpl != "" {
		return e.ValueTmpl
	}
	// An absent key renders as the Jinja literal none, which HA shows as
	// "unknown" for any sensor.
	//
	// It used to be the empty string for everything except enums. HA ignores
	// an empty state for a numeric sensor and keeps the previous one, so a
	// value the car stopped reporting (or marked invalid) stayed on screen
	// indefinitely. For an enum the empty string is also not a declared
	// option, and HA logged "Ignoring invalid option ... got ''" on every
	// message (~86k lines a day with two parked cars).
	return fmt.Sprintf("{{ value_json.%s | default(none) }}", e.Key)
}

// boolTemplate renders a boolean state key for a binary_sensor: 'true' or
// 'false', or the literal None when the key is absent, which HA shows as
// unknown. It used to render an absent key as 'false', so a lock with no
// reading showed as unlocked and a missing door as closed.
//
// default(none) still keeps HA from logging a template-variable warning for
// every optional key. The tire-warning keys are only present in snapshots
// that carried TPMS data, and without a default they produced 1,066,320
// warnings / 235.6 MB of home-assistant.log by 2026-08-04.
func boolTemplate(key string) string {
	return fmt.Sprintf("{%% set v = value_json.%s | default(none) %%}"+
		"{{ none if v is none else ('true' if v else 'false') }}", key)
}
