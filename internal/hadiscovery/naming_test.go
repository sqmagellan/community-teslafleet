package hadiscovery

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/enroll"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

func TestFieldKeyAndName(t *testing.T) {
	for _, tc := range []struct{ field, key, name string }{
		{"ChargeEnableRequest", "charge_enable_request", "Charge enable request"},
		{"TpmsLastSeenPressureTimeFl", "tpms_last_seen_pressure_time_fl", "TPMS last seen pressure time FL"},
		{"HvacACEnabled", "hvac_ac_enabled", "HVAC AC enabled"},
		{"DiStatorTempF", "di_stator_temp_f", "DI stator temp F"},
		{"Setting24HourTime", "setting_24_hour_time", "Setting 24 hour time"},
		{"Experimental_5", "experimental_5", "Experimental 5"},
		{"BMSState", "bms_state", "BMS state"},
	} {
		if got := fieldKey(tc.field); got != tc.key {
			t.Errorf("fieldKey(%s) = %q, want %q", tc.field, got, tc.key)
		}
		if got := fieldName(tc.field); got != tc.name {
			t.Errorf("fieldName(%s) = %q, want %q", tc.field, got, tc.name)
		}
	}
}

func TestGenericConfigUsesTheCuratedScheme(t *testing.T) {
	p := newTestPublisher()
	v := config.Vehicle{VIN: "VINGEN", DisplayName: "Car"}
	comp, c := p.genericDiscoveryConfig(v, "ChargeEnableRequest", true, map[string]any{}, map[string]any{})
	if comp != "binary_sensor" {
		t.Fatalf("component = %q", comp)
	}
	for k, want := range map[string]any{
		"name":              "Charge enable request",
		"unique_id":         "car_charge_enable_request",
		"object_id":         "car_charge_enable_request",
		"default_entity_id": "binary_sensor.car_charge_enable_request",
	} {
		if c[k] != want {
			t.Errorf("%s = %v, want %v", k, c[k], want)
		}
	}
}

func TestGenericTopicHasNoRawPrefix(t *testing.T) {
	p := newTestPublisher()
	p.discovered = map[string]map[string]bool{}
	p.covered = coveredFields()
	p.log = testLogger()
	rc := &recordingClient{published: map[string][]byte{}}
	p.client = rc
	v := config.Vehicle{VIN: "VINGEN", DisplayName: "Car"}
	p.discoverNewFields(v, store.Snapshot{VIN: v.VIN, Fields: map[string]store.FieldValue{
		"ModuleTempMax": {Value: float64(21)},
	}})
	if _, ok := rc.published["homeassistant/sensor/car/module_temp_max/config"]; !ok {
		t.Errorf("topics: %v", keys(rc.published))
	}
}

func TestDerivedKeysNeverCollide(t *testing.T) {
	curated := map[string]bool{}
	for _, e := range catalog(config.Units{}) {
		curated[e.Key] = true
	}
	covered := coveredFields()
	seen := map[string]string{}
	for _, f := range enroll.Fields {
		if covered[f] {
			continue
		}
		k := fieldKey(f)
		if curated[k] {
			t.Errorf("field %s derives curated key %q", f, k)
		}
		if other, dup := seen[k]; dup {
			t.Errorf("fields %s and %s both derive %q", f, other, k)
		}
		seen[k] = f
	}
}

func TestBinarySensorNames(t *testing.T) {
	for key, want := range map[string]struct{ name, class string }{
		"online":       {"Online", "connectivity"},
		"lock":         {"Lock", "lock"},
		"sentry_mode":  {"Sentry mode", ""},
		"charge_cable": {"Charge cable", "plug"},
		"driver_seat":  {"Driver seat", "occupancy"},
		"doors":        {"Doors", "door"},
	} {
		e := findEntity(t, key)
		if e.Component != "binary_sensor" || e.Name != want.name || e.DeviceClass != want.class {
			t.Errorf("%s = %s %q class %q, want binary_sensor %q class %q",
				key, e.Component, e.Name, e.DeviceClass, want.name, want.class)
		}
	}
}

func TestOneEntityPerFactKeepsOnline(t *testing.T) {
	keysOf := map[string]bool{}
	for _, e := range catalog(config.Units{}) {
		keysOf[e.Component+"."+e.Key] = true
	}
	if !keysOf["binary_sensor.online"] {
		t.Error("binary_sensor.online was dropped, want kept")
	}
	for _, gone := range []string{
		"binary_sensor.locked", "binary_sensor.sentry", "binary_sensor.plugged_in",
		"binary_sensor.driver_present", "binary_sensor.charging",
		"binary_sensor.at_home", "sensor.sentry_mode",
	} {
		if keysOf[gone] {
			t.Errorf("%s is still published", gone)
		}
	}
	if !coveredFields()[store.FieldLocatedAtHome] {
		t.Error("LocatedAtHome would come back as a generic entity")
	}
	for _, key := range []string{"sentry_mode_state", "soc_raw", "charge_state_raw"} {
		e := findEntity(t, key)
		if e.Category != "diagnostic" || !e.Disabled {
			t.Errorf("%s: category %q disabled %v, want diagnostic and disabled by default", key, e.Category, e.Disabled)
		}
	}
	p := newTestPublisher()
	c := p.discoveryConfig(config.Vehicle{VIN: "V", DisplayName: "Car"}, findEntity(t, "soc_raw"), map[string]any{}, map[string]any{})
	if c["enabled_by_default"] != false {
		t.Errorf("soc_raw enabled_by_default = %v, want false", c["enabled_by_default"])
	}
}

func TestStateKeysFollowTheEntities(t *testing.T) {
	st := store.New("V")
	st.SetField("V", store.FieldLocked, true)
	st.SetField("V", store.FieldSentryMode, "SentryModeStateArmed")
	st.SetField("V", store.FieldDriverSeatOccupied, false)
	snap, _ := st.Snapshot("V")
	s := buildState(snap, store.Derived{State: "online"}, config.Units{})
	if s["lock"] != true || s["sentry_mode"] != true || s["sentry_mode_state"] == nil || s["driver_seat"] != false || s["online"] != true {
		t.Errorf("state = %v", s)
	}
	for _, gone := range []string{"locked", "sentry", "driver_present", "at_home"} {
		if _, ok := s[gone]; ok {
			t.Errorf("state still has %q", gone)
		}
	}
}

// Retired topics are cleared once per car per install (not on every announce),
// and binary_sensor.online is never retired.
func TestRetiredTopicsClearedOnce(t *testing.T) {
	p := newTestPublisher()
	p.cfg.Onboard.DataDir = t.TempDir()
	p.log = testLogger()
	rc := &recordingClient{published: map[string][]byte{}}
	p.client = rc
	v := config.Vehicle{VIN: "V", DisplayName: "Car"}
	if err := p.publishVehicleDiscovery(v); err != nil {
		t.Fatal(err)
	}
	for _, topic := range []string{
		"homeassistant/binary_sensor/car/locked/config",
		"homeassistant/binary_sensor/car/sentry/config",
		"homeassistant/sensor/car/sentry_mode/config",
		"homeassistant/binary_sensor/car/plugged_in/config",
		"homeassistant/binary_sensor/car/driver_present/config",
		"homeassistant/binary_sensor/car/charging/config",
		"homeassistant/binary_sensor/car/at_home/config",
		"homeassistant/sensor/car/raw_ModuleTempMax/config",
		"homeassistant/binary_sensor/car/raw_ServiceMode/config",
	} {
		b, ok := rc.published[topic]
		if !ok || len(b) != 0 {
			t.Errorf("%s: published %v, payload %q; want an empty payload", topic, ok, b)
		}
	}
	for _, e := range p.entities {
		topic := "homeassistant/" + e.Component + "/car/" + e.Key + "/config"
		var cfg map[string]any
		if err := json.Unmarshal(rc.published[topic], &cfg); err != nil {
			t.Errorf("%s: no config after retiring (%v)", topic, err)
		}
	}
	retired := retiredTopics("homeassistant", "car")
	for _, e := range p.entities {
		if slices.Contains(retired, "homeassistant/"+e.Component+"/car/"+e.Key+"/config") {
			t.Errorf("live entity %s.%s is retired", e.Component, e.Key)
		}
	}

	// Second announce (and a fresh Publisher pointing at the same DataDir) must
	// not republish retired clears.
	rc2 := &recordingClient{published: map[string][]byte{}}
	p2 := newTestPublisher()
	p2.cfg.Onboard.DataDir = p.cfg.Onboard.DataDir
	p2.log = testLogger()
	p2.client = rc2
	if err := p2.publishVehicleDiscovery(v); err != nil {
		t.Fatal(err)
	}
	if _, ok := rc2.published["homeassistant/binary_sensor/car/locked/config"]; ok {
		t.Error("retired topic cleared again after marker was written")
	}
}

func TestWindowInvalidAndUnknownAreNotOpen(t *testing.T) {
	st := store.New("V")
	st.SetField("V", store.FieldWindowFd, "WindowStateInvalid")
	st.SetField("V", store.FieldWindowFp, "WindowStateUnknown")
	snap, _ := st.Snapshot("V")
	s := buildState(snap, store.Derived{}, config.Units{})
	if _, ok := s["window_fd"]; ok {
		t.Errorf("window_fd = %v for WindowStateInvalid, want omitted", s["window_fd"])
	}
	if _, ok := s["windows"]; ok {
		t.Errorf("windows = %v when only invalid/unknown windows present, want omitted", s["windows"])
	}
}

func TestPublishStateDedupAndRefresh(t *testing.T) {
	st := store.New("V")
	now := time.Date(2026, 12, 7, 19, 0, 0, 0, time.UTC)
	st.SetClock(func() time.Time { return now })
	st.SetField("V", store.FieldSoc, 75.0)
	st.SetField("V", store.FieldDestinationLocation, map[string]any{"latitude": 37.3, "longitude": -121.9})

	cfg := &config.Config{
		HA:       config.HA{DiscoveryPrefix: "homeassistant", StateTopicBase: "tgw", IdentifierMode: "name"},
		Vehicles: []config.Vehicle{{VIN: "V", DisplayName: "Car"}},
	}
	p := NewPublisher(cfg, st, nil, testLogger())
	rc := &countingClient{published: map[string][]byte{}, counts: map[string]int{}}
	p.client = rc
	p.announced["V"] = true

	p.publishState()
	if rc.counts["tgw/car/state"] != 1 {
		t.Fatalf("first state publish count = %d, want 1", rc.counts["tgw/car/state"])
	}
	if rc.counts["tgw/car/destination"] != 1 {
		t.Fatalf("first destination publish count = %d, want 1", rc.counts["tgw/car/destination"])
	}

	// 2s later, unchanged: skipped.
	now = now.Add(2 * time.Second)
	p.publishState()
	if rc.counts["tgw/car/state"] != 1 {
		t.Errorf("unchanged state republished after 2s: count = %d", rc.counts["tgw/car/state"])
	}
	if rc.counts["tgw/car/destination"] != 1 {
		t.Errorf("unchanged tracker republished after 2s: count = %d", rc.counts["tgw/car/destination"])
	}

	// 60s later, unchanged: QoS-0 state refreshes once; QoS-1 tracker stays skipped.
	now = now.Add(stateRefreshInterval)
	p.publishState()
	if rc.counts["tgw/car/state"] != 2 {
		t.Errorf("state did not refresh after 60s: count = %d", rc.counts["tgw/car/state"])
	}
	if rc.counts["tgw/car/destination"] != 1 {
		t.Errorf("unchanged tracker republished after 60s: count = %d", rc.counts["tgw/car/destination"])
	}

	// Navigation ends (invalidated): retained destination cleared with empty payload.
	st.SetField("V", store.FieldDestinationLocation, nil)
	now = now.Add(2 * time.Second)
	p.publishState()
	if len(rc.published["tgw/car/destination"]) != 0 || rc.counts["tgw/car/destination"] != 2 {
		t.Errorf("destination tracker not cleared on nav end: count=%d payload=%q",
			rc.counts["tgw/car/destination"], rc.published["tgw/car/destination"])
	}

	// Explicit HvacPowerStateUnknown clears climate_on instead of carrying forward.
	st.SetField("V", store.FieldIsClimateOn, "HvacPowerStateOn")
	now = now.Add(2 * time.Second)
	p.publishState()
	if p.lastState["V"]["climate_on"] != true {
		t.Fatalf("climate_on = %v, want true", p.lastState["V"]["climate_on"])
	}
	st.SetField("V", store.FieldIsClimateOn, "HvacPowerStateUnknown")
	now = now.Add(2 * time.Second)
	p.publishState()
	if _, ok := p.lastState["V"]["climate_on"]; ok {
		t.Errorf("explicit unknown climate_on was resurrected by carryForward: %v", p.lastState["V"]["climate_on"])
	}

	// Valid open window followed by WindowStateInvalid must not carry forward windows=true.
	st.SetField("V", store.FieldWindowFd, "WindowStateOpened")
	now = now.Add(2 * time.Second)
	p.publishState()
	if p.lastState["V"]["windows"] != true {
		t.Fatalf("windows = %v, want true", p.lastState["V"]["windows"])
	}
	st.SetField("V", store.FieldWindowFd, "WindowStateInvalid")
	now = now.Add(2 * time.Second)
	p.publishState()
	if _, ok := p.lastState["V"]["windows"]; ok {
		t.Errorf("invalid window carried forward stale windows=%v", p.lastState["V"]["windows"])
	}

	// After reconnect (resetAnnounced), an absent destination still sends ONE clear
	// so navigation ending while offline does not strand a retained broker topic.
	prevDestCount := rc.counts["tgw/car/destination"]
	p.resetAnnounced()
	p.announced["V"] = true
	now = now.Add(2 * time.Second)
	p.publishState()
	if rc.counts["tgw/car/destination"] != prevDestCount+1 || len(rc.published["tgw/car/destination"]) != 0 {
		t.Errorf("destination not cleared once after reconnect: count=%d prev=%d payload=%q",
			rc.counts["tgw/car/destination"], prevDestCount, rc.published["tgw/car/destination"])
	}
	// Next tick stays deduped (does not re-send empty clears forever).
	now = now.Add(2 * time.Second)
	p.publishState()
	if rc.counts["tgw/car/destination"] != prevDestCount+1 {
		t.Errorf("destination clear repeated on idle tick: count=%d", rc.counts["tgw/car/destination"])
	}

	// Check command update template guards missing version.
	p.relay = nil
	if !validMQTTTopic("tgw/car/state") || validMQTTTopic("tgw/car/+/state") || validMQTTTopic("tgw/car/#") {
		t.Error("validMQTTTopic failed")
	}
	if !strings.Contains(boolTemplate("lock"), "default(none)") {
		t.Error("boolTemplate missing default(none)")
	}
}

type countingClient struct {
	recordingClient
	published map[string][]byte
	counts    map[string]int
}

func (c *countingClient) Publish(topic string, _ byte, _ bool, payload any) paho.Token {
	b, _ := payload.([]byte)
	c.published[topic] = b
	c.counts[topic]++
	return doneToken{}
}
