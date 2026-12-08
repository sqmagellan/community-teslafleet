package hadiscovery

import (
	"strings"
	"testing"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

func TestFieldNameAcronyms(t *testing.T) {
	for field, want := range map[string]string{
		"BmsFullchargecomplete":      "BMS fullchargecomplete",
		"BMSState":                   "BMS state",
		"HvacACEnabled":              "HVAC AC enabled",
		"GpsState":                   "GPS state",
		"TpmsLastSeenPressureTimeFl": "TPMS last seen pressure time FL",
		"DiAxleSpeedF":               "DI axle speed F",
		"DCDCEnable":                 "DCDC enable",
		"Hvil":                       "HVIL",
		"TpmsLastSeenPressureTimeRr": "TPMS last seen pressure time RR",
		"DiHeatsinkTF":               "DI heatsink TF",
	} {
		if got := fieldName(field); got != want {
			t.Errorf("fieldName(%s) = %q, want %q", field, got, want)
		}
	}
	if got := fieldKey("BmsFullchargecomplete"); got != "bms_fullchargecomplete" {
		t.Errorf("fieldKey = %q", got)
	}
}

func TestUnitWordDecidesAndSkipsIndexFields(t *testing.T) {
	p := newTestPublisher()
	v := config.Vehicle{VIN: "V", DisplayName: "Car"}
	for field, want := range map[string][2]string{
		"CurrentLimitMph":            {"speed", "mph"},
		"MilesSinceReset":            {"distance", "mi"},
		"SelfDrivingMilesSinceReset": {"distance", "mi"},
	} {
		_, c := p.genericDiscoveryConfig(v, field, float64(10), map[string]any{}, map[string]any{})
		if c["device_class"] != want[0] || c["unit_of_measurement"] != want[1] {
			t.Errorf("%s: class %v unit %v, want %s %s", field, c["device_class"], c["unit_of_measurement"], want[0], want[1])
		}
	}
	for _, idxField := range []string{"NumBrickVoltageMax", "NumBrickVoltageMin", "NumModuleTempMax", "NumModuleTempMin"} {
		_, c := p.genericDiscoveryConfig(v, idxField, float64(42), map[string]any{}, map[string]any{})
		if c["device_class"] != nil || c["unit_of_measurement"] != nil {
			t.Errorf("%s is an index, got class=%v unit=%v", idxField, c["device_class"], c["unit_of_measurement"])
		}
	}
}

func TestTimeFieldWithEpochAndZeroFirstDefer(t *testing.T) {
	p := newTestPublisher()
	v := config.Vehicle{VIN: "V", DisplayName: "Car"}
	_, c := p.genericDiscoveryConfig(v, "TpmsLastSeenPressureTimeFl", float64(1795226905), map[string]any{}, map[string]any{})
	if c["device_class"] != "timestamp" {
		t.Errorf("device_class = %v, want timestamp", c["device_class"])
	}
	if _, ok := c["unit_of_measurement"]; ok {
		t.Errorf("a timestamp has no unit, got %v", c["unit_of_measurement"])
	}
	if _, ok := c["state_class"]; ok {
		t.Errorf("a timestamp has no state_class, got %v", c["state_class"])
	}
	tpl, _ := c["value_template"].(string)
	if tpl == "" || !strings.Contains(tpl, "TpmsLastSeenPressureTimeFl") || !strings.Contains(tpl, "timestamp_custom") {
		t.Errorf("value_template = %q", tpl)
	}
	_, c = p.genericDiscoveryConfig(v, "TpmsLastSeenPressureTimeFl", "1795226905", map[string]any{}, map[string]any{})
	if c["device_class"] != "timestamp" {
		t.Errorf("string epoch: device_class = %v, want timestamp", c["device_class"])
	}
	_, c = p.genericDiscoveryConfig(v, "TpmsLastSeenPressureTimeFl", float64(120), map[string]any{}, map[string]any{})
	if c["device_class"] != nil || c["unit_of_measurement"] != nil {
		t.Errorf("non-epoch Time field: class %v unit %v, want none", c["device_class"], c["unit_of_measurement"])
	}

	// Zero-first epoch trap: discovering a Time field whose first value is 0
	// defers until a real epoch arrives so it gets device_class: timestamp.
	p.discovered = map[string]map[string]bool{}
	p.covered = coveredFields()
	p.log = testLogger()
	rc := &recordingClient{published: map[string][]byte{}}
	p.client = rc
	p.discoverNewFields(v, store.Snapshot{VIN: v.VIN, Fields: map[string]store.FieldValue{
		"TpmsLastSeenPressureTimeFl": {Value: float64(0)},
	}})
	if len(rc.published) != 0 {
		t.Fatalf("zero Time field was discovered prematurely: %v", keys(rc.published))
	}
	p.discoverNewFields(v, store.Snapshot{VIN: v.VIN, Fields: map[string]store.FieldValue{
		"TpmsLastSeenPressureTimeFl": {Value: float64(1795226905)},
	}})
	if _, ok := rc.published["homeassistant/sensor/car/tpms_last_seen_pressure_time_fl/config"]; !ok {
		t.Fatalf("Time field not discovered once epoch arrived: %v", keys(rc.published))
	}
}
