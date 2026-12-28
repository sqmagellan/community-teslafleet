package hadiscovery

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"github.com/LasseLegarth/community-teslafleet/internal/commands"
	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/fsutil"
	"github.com/LasseLegarth/community-teslafleet/internal/registry"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

// Publisher connects to Home Assistant's MQTT broker, publishes retained
// auto-discovery configs once, then publishes per-VIN state shortly after it
// changes and on a ticker.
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
	// lastStateBytes/lastStateAt skip redundant publishes while idle, and
	// lastSent (wall clock) spaces the messages of one car by minStateGap.
	// Only touched from the single publishState goroutine, so no lock is needed.
	lastState      map[string]map[string]any
	lastStateBytes map[string][]byte
	lastStateAt    map[string]time.Time
	lastStateGen   map[string]uint64
	lastDerived    map[string]store.Derived
	lastSent       map[string]time.Time
	lastPubGen     uint64
	discPending    map[string]bool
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
		lastStateGen:   map[string]uint64{},
		lastDerived:    map[string]store.Derived{},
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
	return registry.EffectiveVehicles(p.cfg, p.store)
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
	if !p.connected() || p.isStopped() {
		return
	}
	p.discMu.Lock()
	defer p.discMu.Unlock()
	if !p.connected() || p.isStopped() {
		return
	}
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

// publishState publishes the state of the cars that include accepts, where it
// changed or is due for a refresh.
func (p *Publisher) publishState(include func(vin string) bool) {
	if !p.connected() || p.isStopped() {
		return
	}
	if gen := p.generation(); gen != p.lastPubGen {
		p.lastStateBytes = map[string][]byte{}
		p.lastStateAt = map[string]time.Time{}
		p.lastStateGen = map[string]uint64{}
		p.lastDerived = map[string]store.Derived{}
		p.trackers.reset()
		p.lastPubGen = gen
	}
	defer func() {
		if len(p.trackers.unsent()) > 0 {
			signal(p.trackers.wake)
		}
	}()
	now := p.store.Now()
	storeGen := p.store.Generation()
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
		// Fast path: if neither store state nor Derived flags nor reconnect generation
		// changed and the 60s state refresh is not due, reuse the cached payload.
		refreshDue := now.Sub(p.lastStateAt[v.VIN]) >= stateRefreshInterval
		if p.lastStateGen == nil {
			p.lastStateGen = map[string]uint64{}
		}
		if p.lastDerived == nil {
			p.lastDerived = map[string]store.Derived{}
		}
		if p.discPending == nil {
			p.discPending = map[string]bool{}
		}
		pubID := p.pubID(v)
		stateTopic := p.stateTopic(pubID)
		if p.discPending[v.VIN] {
			p.discPending[v.VIN] = !p.discoverNewFields(v, snap)
		}
		if len(p.lastStateBytes[v.VIN]) > 0 && p.lastStateGen[v.VIN] == storeGen && p.lastDerived[v.VIN] == d && !refreshDue {
			continue
		}
		// Announce generic discovery for any newly-seen, uncovered field before
		// publishing state, so HA has the entity by the time the value lands.
		p.discPending[v.VIN] = !p.discoverNewFields(v, snap)
		st, explicitUnknown := buildStateWith(snap, d, p.cfg.Units, p.covered)
		carryForwardSkip(st, p.lastState[v.VIN], p.sticky, explicitUnknown)
		p.lastState[v.VIN] = st
		payload, err := json.Marshal(st)
		if err != nil {
			p.log.Error("marshal state failed", "vin", v.VIN, "err", err)
			continue
		}
		if validMQTTTopic(stateTopic) {
			unchanged := bytes.Equal(p.lastStateBytes[v.VIN], payload)
			if !unchanged || refreshDue {
				p.client.Publish(stateTopic, 0, true, payload)
				p.lastStateBytes[v.VIN] = payload
				p.lastStateAt[v.VIN] = now
				p.lastSent[v.VIN] = time.Now()
			}
		}
		p.lastStateGen[v.VIN] = storeGen
		p.lastDerived[v.VIN] = d
		// Dedicated retained GPS topics for the device_trackers.
		p.queueTrackers(pubID, st)
	}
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
	slices.Sort(lines)
	_ = fsutil.AtomicWrite(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600)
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
