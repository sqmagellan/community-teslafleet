package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/store"
	"github.com/LasseLegarth/community-teslafleet/internal/teslaoauth"
)

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestIsAsleepErr(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"observed proxy 500", fmt.Errorf(`status 500: {"response":null,"error":"vehicle unavailable: vehicle is offline or asleep","error_description":""}`), true},
		{"ambiguous failure", fmt.Errorf("status 503: vehicle unavailable"), false},
		{"bad request", fmt.Errorf("status 400: invalid_request"), false},
		{"success masquerade", fmt.Errorf("some other failure"), false},
	}
	for _, c := range cases {
		if got := isAsleepErr(c.err); got != c.want {
			t.Errorf("%s: isAsleepErr = %v, want %v", c.name, got, c.want)
		}
	}
}

// fakeCar is an httptest fixture emulating the vehicle-command proxy + Fleet API:
// commands fail with the "offline or asleep" error until wake_up flips it online.
type fakeCar struct {
	awake        atomic.Bool
	wakeCalls    atomic.Int32
	commandCalls atomic.Int32
	// lastCommand is the Tesla command name most recently requested. commandCalls
	// alone cannot distinguish auto_conditioning_start from _stop, so without it no
	// test can assert WHICH command a payload produced. Empty when nothing was sent.
	lastCommand atomic.Value // string
	// lastBody is the JSON body of that command, for asserting its arguments.
	lastBody atomic.Value // string
	proxy    *httptest.Server
	fleet    *httptest.Server
}

func newFakeCar() *fakeCar {
	f := &fakeCar{}

	proxyMux := http.NewServeMux()
	proxyMux.HandleFunc("POST /api/1/vehicles/{vin}/wake_up", func(w http.ResponseWriter, _ *http.Request) {
		f.wakeCalls.Add(1)
		f.awake.Store(true)
		fmt.Fprint(w, `{"response":{"state":"online"}}`)
	})
	proxyMux.HandleFunc("POST /api/1/vehicles/{vin}/command/{name}", func(w http.ResponseWriter, req *http.Request) {
		f.commandCalls.Add(1)
		f.lastCommand.Store(req.PathValue("name"))
		body, _ := io.ReadAll(req.Body)
		f.lastBody.Store(string(body))
		if !f.awake.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, `{"response":null,"error":"vehicle unavailable: vehicle is offline or asleep","error_description":""}`)
			return
		}
		fmt.Fprint(w, `{"response":{"result":true}}`)
	})
	f.proxy = httptest.NewServer(proxyMux)

	fleetMux := http.NewServeMux()
	fleetMux.HandleFunc("GET /api/1/vehicles/{vin}", func(w http.ResponseWriter, _ *http.Request) {
		state := "asleep"
		if f.awake.Load() {
			state = "online"
		}
		fmt.Fprintf(w, `{"response":{"state":%q,"display_name":"Serenity"}}`, state)
	})
	f.fleet = httptest.NewServer(fleetMux)
	return f
}

func (f *fakeCar) close() {
	f.proxy.Close()
	f.fleet.Close()
}

func (f *fakeCar) relay() *Relay {
	return &Relay{
		tm:        teslaoauth.NewStaticTokenManagerForTest("tok", testLogger()),
		proxy:     f.proxy.URL,
		client:    http.DefaultClient,
		apiClient: http.DefaultClient,
		fleetAPI:  f.fleet.URL,
		log:       testLogger(),
	}
}

// fastWake shrinks the poll timing for tests and restores it on cleanup.
func fastWake(t *testing.T) {
	t.Helper()
	si, pi, ri, to := wakeStoreInterval, wakePollInterval, wakeRetryInterval, wakeTimeout
	wakeStoreInterval, wakePollInterval, wakeRetryInterval, wakeTimeout =
		5*time.Millisecond, 20*time.Millisecond, 10*time.Millisecond, 2*time.Second
	t.Cleanup(func() { wakeStoreInterval, wakePollInterval, wakeRetryInterval, wakeTimeout = si, pi, ri, to })
}

func TestCommandWakesSleepingCarThenRetries(t *testing.T) {
	fastWake(t)
	f := newFakeCar()
	defer f.close()

	if err := f.relay().command("VIN1", "charge_start", nil); err != nil {
		t.Fatalf("command returned error: %v", err)
	}
	if got := f.wakeCalls.Load(); got != 1 {
		t.Errorf("wake_up called %d times, want 1", got)
	}
	if got := f.commandCalls.Load(); got != 2 {
		t.Errorf("command called %d times (want 2: initial asleep failure + retry)", got)
	}
}

func TestConcurrentCommandsCoalesceIntoOneWake(t *testing.T) {
	fastWake(t)
	f := newFakeCar()
	defer f.close()

	const n = 5
	r := f.relay()
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			errs[i] = r.command("VIN1", "charge_start", nil)
		}(i)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("command %d returned error: %v", i, err)
		}
	}
	if got := f.wakeCalls.Load(); got != 1 {
		t.Errorf("a burst of %d commands triggered %d wakes, want 1 (single-flight)", n, got)
	}
}

func TestCommandNonSleepErrorIsNotRetried(t *testing.T) {
	fastWake(t)
	f := newFakeCar()
	defer f.close()
	f.awake.Store(true) // car is awake

	// Swap in a proxy that always 400s — a non-sleep failure must not wake or retry.
	badMux := http.NewServeMux()
	badMux.HandleFunc("POST /api/1/vehicles/{vin}/command/{name}", func(w http.ResponseWriter, _ *http.Request) {
		f.commandCalls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		fmt.Fprint(w, `{"error":"invalid_command"}`)
	})
	bad := httptest.NewServer(badMux)
	defer bad.Close()

	r := f.relay()
	r.proxy = bad.URL

	if err := r.command("VIN1", "charge_start", nil); err == nil {
		t.Fatal("expected error for a 400 command, got nil")
	}
	if got := f.wakeCalls.Load(); got != 0 {
		t.Errorf("non-sleep error triggered %d wakes, want 0", got)
	}
	if got := f.commandCalls.Load(); got != 1 {
		t.Errorf("non-sleep error caused %d command attempts, want 1 (no retry)", got)
	}
}

// TestHandleRejectsWithoutSending pins the invariant behind the Result type: a
// refusal must report rejected AND send nothing. Before it existed, several paths
// returned without sending anything and without an error -- an unknown VIN, a window
// CLOSE with no known GPS, an unknown command key, a malformed number, a PIN-gated
// command with no PIN -- so the caller saw no failure and no effect.
//
// The assertion is the invariant rather than the enum on purpose. Returning
// "rejected" while still sending would satisfy a string comparison and still be the
// original defect.
func TestHandleRejectsWithoutSending(t *testing.T) {
	fastWake(t)
	f := newFakeCar()
	defer f.close()
	f.awake.Store(true) // online: isolate payload/config handling from the wake path

	r := f.relay()
	r.knownVINs = map[string]bool{"VIN1": true} // non-empty == explicit allow-list

	cases := []struct {
		name    string
		vin     string
		key     string
		payload string
	}{
		{"unknown VIN", "VIN2", "flash_lights", "PRESS"},
		{"unknown command key", "VIN1", "not_a_command", "PRESS"},
		{"malformed charge_limit", "VIN1", "charge_limit", "abc"},
		{"window CLOSE with no GPS known", "VIN1", "windows", "CLOSE"},
		{"homelink with no GPS known", "VIN1", "homelink", "PRESS"},
	}
	for _, c := range cases {
		f.lastCommand.Store("")
		got := r.Handle(c.vin, c.key, c.payload)

		if got.Outcome != OutcomeRejected {
			t.Errorf("%s: outcome = %q, want %q", c.name, got.Outcome, OutcomeRejected)
		}
		if got.Reason == "" {
			t.Errorf("%s: rejected with no reason", c.name)
		}
		if sent := f.lastCommand.Load(); sent != "" {
			t.Errorf("%s: reported rejected but SENT %v", c.name, sent)
		}
	}
}

// TestHandleReportsSentWhenTheProxyAccepts covers the other direction and pins what
// "sent" is allowed to mean: the proxy accepted the command, NOT that the car acted.
func TestHandleReportsSentWhenTheProxyAccepts(t *testing.T) {
	fastWake(t)
	f := newFakeCar()
	defer f.close()
	f.awake.Store(true)

	got := f.relay().Handle("VIN1", "flash_lights", "PRESS")
	if got.Outcome != OutcomeSent {
		t.Fatalf("outcome = %q, want %q (reason %q)", got.Outcome, OutcomeSent, got.Reason)
	}
	if got.Reason != "" {
		t.Errorf("a sent result must carry no reason, got %q", got.Reason)
	}
	if sent := f.lastCommand.Load(); sent != "flash_lights" {
		t.Errorf("proxy saw %v, want flash_lights", sent)
	}
}

// TestClimateModeAcceptsAdvertisedVocabulary is the regression test for e2be601.
//
// publisher.go advertises the climate mode vocabulary as
//
//	c["modes"]              = []string{"off", "heat_cool"}
//	c["mode_command_topic"] = base + "/climate_mode/set"
//
// so Home Assistant publishes the literal string "heat_cool". e2be601 hardened every
// actuator to validate its payload with onOff(), which only knows ON/OFF, so the
// handler refused it:
//
//	level=WARN msg="ignoring command with unrecognized payload"
//	           key=climate_mode payload=heat_cool expected=ON/OFF
//
// and returned without sending anything -- while HA went on displaying the mode as set.
// 13 such rejections were on record before this was found.
//
// The test asserts BOTH directions, because a fix that simply widened the accepted set
// would give back the property e2be601 was right to add.
func TestClimateModeAcceptsAdvertisedVocabulary(t *testing.T) {
	fastWake(t)
	f := newFakeCar()
	defer f.close()
	// Online, to isolate payload parsing from the wake path.
	f.awake.Store(true)

	r := f.relay()

	cases := []struct {
		payload string
		want    string
	}{
		{"heat_cool", "auto_conditioning_start"}, // what HA actually publishes
		{"HEAT_COOL", "auto_conditioning_start"}, // case-insensitive, as before
		{"on", "auto_conditioning_start"},        // ON/OFF still works: no regression
		{"off", "auto_conditioning_stop"},
	}
	for _, c := range cases {
		f.lastCommand.Store("")
		r.Handle("VIN1", "climate_mode", c.payload)
		if got := f.lastCommand.Load(); got != c.want {
			t.Errorf("climate_mode payload %q issued %v, want %q", c.payload, got, c.want)
		}
	}

	// A genuinely unknown payload must STILL be refused -- that is the property
	// e2be601 added and this fix must not remove.
	f.lastCommand.Store("")
	r.Handle("VIN1", "climate_mode", "banana")
	if got := f.lastCommand.Load(); got != "" {
		t.Errorf("unknown payload %q issued %v; it must issue nothing", "banana", got)
	}
}

// Cabin overheat protection has three modes in the app: Off, No A/C and On (A/C).
// The command writes on/off AND the mode, so a gateway that only ever sent
// fan_only=false reset No A/C to A/C every time it armed the feature.
func TestCabinOverheatFanOnly(t *testing.T) {
	fastWake(t)
	f := newFakeCar()
	defer f.close()
	f.awake.Store(true)

	r := f.relay()

	cases := []struct {
		payload string
		want    map[string]any
	}{
		{"FAN_ONLY", map[string]any{"on": true, "fan_only": true}},
		{" fan_only ", map[string]any{"on": true, "fan_only": true}},
		{"ON", map[string]any{"on": true, "fan_only": false}},
		{"OFF", map[string]any{"on": false, "fan_only": false}},
	}
	for _, c := range cases {
		f.lastBody.Store("")
		r.Handle("VIN1", "cabin_overheat", c.payload)
		var got map[string]any
		if err := json.Unmarshal([]byte(f.lastBody.Load().(string)), &got); err != nil {
			t.Fatalf("payload %q: body %q: %v", c.payload, f.lastBody.Load(), err)
		}
		for k, v := range c.want {
			if got[k] != v {
				t.Errorf("payload %q sent %s=%v, want %v", c.payload, k, got[k], v)
			}
		}
	}
}

func cooledSeats() *store.Store {
	st := store.New("VIN1")
	st.SetField("VIN1", "ClimateSeatCoolingFrontLeft", 0.0)
	st.SetField("VIN1", "ClimateSeatCoolingFrontRight", 2.0)
	return st
}

// The cooler command counts from 1 (0 is Unknown) for both seat and level, unlike
// the heater command. Heater numbering here would cool the wrong seat.
func TestSeatCoolerNumbering(t *testing.T) {
	fastWake(t)
	f := newFakeCar()
	defer f.close()
	f.awake.Store(true)
	r := f.relay()
	r.store = cooledSeats()
	for _, c := range []struct {
		key, payload string
		seat, level  float64
	}{
		{"seat_cooler_front_left", "off", 1, 1},
		{"seat_cooler_front_left", "low", 1, 2},
		{"seat_cooler_front_right", "medium", 2, 3},
		{"seat_cooler_front_right", "high", 2, 4},
	} {
		f.lastBody.Store("")
		r.Handle("VIN1", c.key, c.payload)
		var got map[string]any
		if err := json.Unmarshal([]byte(f.lastBody.Load().(string)), &got); err != nil {
			t.Fatalf("%s %s: body %q: %v", c.key, c.payload, f.lastBody.Load(), err)
		}
		if got["seat_position"] != c.seat || got["seat_cooler_level"] != c.level {
			t.Errorf("%s %s sent %v, want seat %v level %v", c.key, c.payload, got, c.seat, c.level)
		}
	}
}

func TestSeatCoolerRefusesUnreportedSeatBeforeWake(t *testing.T) {
	fastWake(t)
	f := newFakeCar()
	defer f.close()
	r := f.relay()
	st := store.New("VIN1", "VIN2")
	r.store = st
	st.SetField("VIN1", "ClimateSeatCoolingFrontRight", 1.0)
	st.SetField("VIN2", "ClimateSeatCoolingFrontLeft", 2.0)
	for _, value := range []any{nil, false, -1.0, 1.5, 4.0, "bad"} {
		st.SetField("VIN1", "ClimateSeatCoolingFrontLeft", value)
		res := r.Handle("VIN1", "seat_cooler_front_left", "high")
		if res.Outcome != OutcomeRejected || res.Reason == "" || f.commandCalls.Load() != 0 || f.wakeCalls.Load() != 0 {
			t.Fatalf("level %v: result %+v, commands=%d wakes=%d", value, res, f.commandCalls.Load(), f.wakeCalls.Load())
		}
	}
}
