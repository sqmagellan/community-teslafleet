package hadiscovery

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"github.com/LasseLegarth/community-teslafleet/internal/commands"
	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/registry"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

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
// slug ("name", the default) or the VIN ("vin").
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

// setAvailability points one entity at the gateway's LWT topic. Every discovery
// config gets it, including the auto-generated ones: an entity with no
// availability_topic can only ever show its last value, and a frozen value is
// indistinguishable from a current one -- which is the whole failure this fixes.
func (p *Publisher) setAvailability(c map[string]any) {
	c["availability_topic"] = p.availabilityTopic()
	c["payload_available"] = payloadAvailable
	c["payload_not_available"] = payloadUnavailable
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
	model := registry.ModelName(v.VIN)
	name := v.DisplayName
	if name == "" || name == v.VIN {
		name = "Tesla " + model
	}
	dev := map[string]any{
		"identifiers":   []string{p.pubID(v)},
		"name":          name,
		"manufacturer":  "Tesla",
		"model":         model,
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

// discoverNewFields publishes generic diagnostic discovery for any fields not yet
// discovered for this VIN. Returns true when all pending publishes succeeded.
func (p *Publisher) discoverNewFields(v config.Vehicle, snap store.Snapshot) bool {
	if !p.connected() || p.isStopped() {
		return false
	}
	var dev, origin map[string]any
	gen := p.generation()
	names := make([]string, 0, len(snap.Fields))
	for name := range snap.Fields {
		names = append(names, name)
	}
	slices.Sort(names)
	type pendingField struct {
		name string
		tok  paho.Token
	}
	var pending []pendingField
	allOK := true
	for _, name := range names {
		if !p.connected() || p.isStopped() {
			return false
		}
		fv := snap.Fields[name]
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
		// Do not announce a generic sensor whose normalized string currently
		// exceeds HA's 255-char state cap, and do not mark it done so a shorter
		// later value can still register it.
		if str, ok := genericValue(fv.Value).(string); ok && len(str) > maxHAStateLen {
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
			allOK = false
			continue
		}
		// Retained QoS1 so HA keeps the entity definition across restarts.
		pending = append(pending, pendingField{
			name: name,
			tok:  p.client.Publish(topic, 1, true, payload),
		})
	}
	deadline := time.Now().Add(15 * time.Second)
	for _, pf := range pending {
		rem := time.Until(deadline)
		if rem <= 0 {
			rem = 0
		}
		if err := p.waitToken(pf.tok, rem); err != nil {
			p.log.Error("generic discovery publish failed", "vin", v.VIN, "field", pf.name, "err", err)
			allOK = false
			continue
		}
		p.markFieldDiscoveredIn(gen, v.VIN, pf.name)
		p.log.Debug("generic discovery published", "vin", v.VIN, "field", pf.name)
	}
	return allOK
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

// publishVehicleDiscovery publishes one vehicle's retained QoS1 discovery configs
// (curated entities + optional command entities) pipelined with a bounded total wait.
func (p *Publisher) publishVehicleDiscovery(v config.Vehicle) error {
	if !p.connected() || p.isStopped() {
		return fmt.Errorf("mqtt client not connected")
	}
	const batchTimeout = 15 * time.Second
	type pendingPub struct {
		topic string
		tok   paho.Token
	}
	waitAll := func(items []pendingPub) error {
		deadline := time.Now().Add(batchTimeout)
		var firstErr error
		for _, it := range items {
			rem := time.Until(deadline)
			if rem < 0 {
				rem = 0
			}
			if err := p.waitToken(it.tok, rem); err != nil && firstErr == nil {
				firstErr = fmt.Errorf("publish %s: %w", it.topic, err)
			}
		}
		return firstErr
	}

	// Clear retired v0.2 topics once per broker+prefix+car (not on every
	// reconnect). If a clear fails, log once and still publish the live configs.
	id := p.pubID(v)
	rkey := p.cfg.HA.Broker + "|" + p.cfg.HA.DiscoveryPrefix + "|" + id
	p.loadRetiredCleared()
	if !p.retiredCleared[rkey] {
		topics := retiredTopics(p.cfg.HA.DiscoveryPrefix, id)
		clears := make([]pendingPub, 0, len(topics))
		for _, topic := range topics {
			if !p.connected() || p.isStopped() {
				break
			}
			clears = append(clears, pendingPub{
				topic: topic,
				tok:   p.client.Publish(topic, 1, true, []byte{}),
			})
		}
		if clearErr := waitAll(clears); clearErr != nil {
			p.log.Warn("clearing retired HA discovery topics failed; will retry next announce", "id", id, "err", clearErr)
		} else if len(clears) == len(topics) {
			p.markRetiredCleared(rkey)
		}
	}

	var firstErr error
	recordErr := func(err error) {
		if err != nil && firstErr == nil {
			firstErr = err
		}
	}
	enqueue := func(topic string, cfg map[string]any, dst *[]pendingPub) {
		if !validMQTTTopic(topic) {
			recordErr(fmt.Errorf("invalid mqtt topic %q", topic))
			return
		}
		payload := []byte{} // nil clears retained discovery
		if cfg != nil {
			var err error
			payload, err = json.Marshal(cfg)
			if err != nil {
				p.log.Error("marshal discovery config failed", "topic", topic, "err", err)
				recordErr(err)
				return
			}
		}
		*dst = append(*dst, pendingPub{
			topic: topic,
			tok:   p.client.Publish(topic, 1, true, payload),
		})
	}

	dev := p.deviceInfo(v)
	origin := map[string]any{"name": "community-teslafleet"}
	var pending []pendingPub
	for _, e := range p.entities {
		if !p.connected() || p.isStopped() {
			recordErr(fmt.Errorf("mqtt disconnected during discovery"))
			break
		}
		cfg := p.discoveryConfig(v, e, dev, origin)
		topic := fmt.Sprintf("%s/%s/%s/%s/config", p.cfg.HA.DiscoveryPrefix, e.Component, id, e.Key)
		enqueue(topic, cfg, &pending)
	}
	if p.relay != nil {
		coolers := p.relay.SeatCoolers(v.VIN)
		for _, ce := range commands.Entities(p.cfg.Commands) {
			if !p.connected() || p.isStopped() {
				recordErr(fmt.Errorf("mqtt disconnected during discovery"))
				break
			}
			var cfg map[string]any
			if coolers.Allows(ce.Key) {
				cfg = p.commandDiscoveryConfig(v, ce, dev, origin)
			}
			topic := fmt.Sprintf("%s/%s/%s/cmd_%s/config", p.cfg.HA.DiscoveryPrefix, ce.Component, id, ce.Key)
			enqueue(topic, cfg, &pending)
		}
	}
	recordErr(waitAll(pending))
	return firstErr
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
		// payload_on when locked==true made a locked car show as unlocked in HA.
		// The inversion was applied twice.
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
