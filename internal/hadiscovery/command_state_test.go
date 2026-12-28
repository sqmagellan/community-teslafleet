package hadiscovery

import (
	"regexp"
	"testing"

	"github.com/LasseLegarth/community-teslafleet/internal/commands"
	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

var stateKeyRe = regexp.MustCompile(`value_json\.(\w+)`)

// Controls whose real value the car streams must follow telemetry. As optimistic
// entities they kept showing the last commanded value after a change in the car.
func TestCommandEntitiesFollowTelemetry(t *testing.T) {
	want := map[string]string{
		"seat_heater_front_left":  "SeatHeaterLeft",
		"seat_heater_front_right": "SeatHeaterRight",
		"seat_heater_rear_left":   "SeatHeaterRearLeft",
		"seat_heater_rear_center": "SeatHeaterRearCenter",
		"seat_heater_rear_right":  "SeatHeaterRearRight",
		"seat_cooler_front_left":  "ClimateSeatCoolingFrontLeft",
		"seat_cooler_front_right": "ClimateSeatCoolingFrontRight",
		"climate_keeper":          "ClimateKeeperMode",
		"steering_wheel_heater":   "HvacSteeringWheelHeatLevel",
		"cabin_overheat":          "CabinOverheatProtectionMode",
		"guest_mode":              "GuestModeEnabled",
		"charging_amps":           "ChargeCurrentRequest",
	}
	p := newTestPublisher()
	for _, ce := range commands.Entities(config.Commands{}) {
		field, ok := want[ce.Key]
		if !ok {
			continue
		}
		delete(want, ce.Key)
		c := p.commandDiscoveryConfig(config.Vehicle{VIN: "VIN1"}, ce, nil, nil)
		if _, opt := c["optimistic"]; opt || c["state_topic"] == nil {
			t.Errorf("%s is optimistic; it has telemetry state", ce.Key)
		}
		// The template must read a key the state payload really carries for this field.
		tmpl, _ := c["value_template"].(string)
		snap := store.Snapshot{Fields: map[string]store.FieldValue{field: {Value: float64(2)}}}
		st := buildState(snap, store.Derived{}, config.Units{})
		m := stateKeyRe.FindStringSubmatch(tmpl)
		if m == nil {
			t.Errorf("%s template %q reads no state key", ce.Key, tmpl)
		} else if _, ok := st[m[1]]; !ok {
			t.Errorf("%s reads %q, which the payload lacks for field %s", ce.Key, m[1], field)
		}
	}
	for k := range want {
		t.Errorf("command entity %s missing from catalog", k)
	}
}

func TestSeatCoolerDiscoveryPerSeatAndVehicle(t *testing.T) {
	p := newTestPublisher()
	p.cfg.Onboard.DataDir = t.TempDir()
	p.log = testLogger()
	p.store = store.New("VIN1", "VIN2")
	p.relay = commands.NewRelayForTest(p.store)
	rc := &recordingClient{published: map[string][]byte{}}
	p.client = rc
	p.resetAnnounced()
	a := config.Vehicle{VIN: "VIN1", DisplayName: "First"}
	b := config.Vehicle{VIN: "VIN2", DisplayName: "Second"}
	check := func(v config.Vehicle, left, right bool) {
		t.Helper()
		p.ensureAnnounced(v)
		for side, want := range map[string]bool{"left": left, "right": right} {
			topic := "homeassistant/select/" + v.Slug() + "/cmd_seat_cooler_front_" + side + "/config"
			raw, published := rc.published[topic]
			if !published {
				t.Errorf("no retained config or removal for %s", topic)
			}
			if got := len(raw) > 0; got != want {
				t.Errorf("%s discovered=%v, want %v", topic, got, want)
			}
		}
	}
	check(a, false, false)
	p.store.SetField(a.VIN, "ClimateSeatCoolingFrontLeft", nil)
	p.store.SetField(a.VIN, "ClimateSeatCoolingFrontRight", 4.0)
	check(a, false, false)
	// Off is a real reading. It can arrive long after initial discovery.
	p.store.SetField(a.VIN, "ClimateSeatCoolingFrontLeft", 0.0)
	check(a, true, false)
	check(b, false, false)
	p.store.SetField(b.VIN, "ClimateSeatCoolingFrontRight", 2.0)
	check(b, false, true)
	p.store.SetField(a.VIN, "ClimateSeatCoolingFrontRight", 3.0)
	check(a, true, true)
	clear(rc.published)
	p.store.SetField(a.VIN, "ClimateSeatCoolingFrontRight", 1.0)
	p.ensureAnnounced(a)
	if len(rc.published) != 0 {
		t.Fatal("changing an existing level republished discovery")
	}
	// A later invalid reading means unknown state, not missing hardware.
	p.store.SetField(a.VIN, "ClimateSeatCoolingFrontLeft", nil)
	rc.published = map[string][]byte{}
	p.resetAnnounced()
	check(a, true, true)
	check(b, false, true)
}
