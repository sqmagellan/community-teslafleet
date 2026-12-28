package commands

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/store"
	"github.com/LasseLegarth/community-teslafleet/internal/teslaoauth"
)

const asleepBody = `{"response":null,"error":"vehicle unavailable: vehicle is offline or asleep","error_description":""}`

// sleepyCar is a car whose parts can be set separately, because in a real wake
// they do not agree: the Fleet API can say online before the car takes
// commands, and the telemetry connection can come before either.
type sleepyCar struct {
	refuse   atomic.Int32 // commands still to answer "asleep"; < 0 = always
	commands atomic.Int32
	wakes    atomic.Int32
	polls    atomic.Int32
	state    atomic.Value // string: the Fleet API's state; "" answers 500
	onWake   func()
	st       *store.Store
	log      *syncBuffer
	relay    *Relay
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func newSleepyCar(t *testing.T) *sleepyCar {
	t.Helper()
	c := &sleepyCar{st: store.New("VIN1"), log: &syncBuffer{}}
	c.state.Store("asleep")
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/1/vehicles/{vin}/wake_up", func(w http.ResponseWriter, _ *http.Request) {
		c.wakes.Add(1)
		if c.onWake != nil {
			c.onWake()
		}
		fmt.Fprint(w, `{"response":{"state":"asleep"}}`)
	})
	mux.HandleFunc("POST /api/1/vehicles/{vin}/command/{name}", func(w http.ResponseWriter, _ *http.Request) {
		c.commands.Add(1)
		if n := c.refuse.Load(); n != 0 {
			if n > 0 {
				c.refuse.Add(-1)
			}
			w.WriteHeader(http.StatusInternalServerError)
			fmt.Fprint(w, asleepBody)
			return
		}
		fmt.Fprint(w, `{"response":{"result":true}}`)
	})
	mux.HandleFunc("GET /api/1/vehicles/{vin}", func(w http.ResponseWriter, _ *http.Request) {
		c.polls.Add(1)
		s := c.state.Load().(string)
		if s == "" {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"response":{"state":%q}}`, s)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	log := slog.New(slog.NewTextHandler(c.log, nil))
	c.relay = &Relay{
		tm:        teslaoauth.NewStaticTokenManagerForTest("tok", log),
		proxy:     srv.URL,
		client:    http.DefaultClient,
		apiClient: http.DefaultClient,
		fleetAPI:  srv.URL,
		log:       log,
		store:     c.st,
	}
	return c
}

func (c *sleepyCar) want(t *testing.T, commands, wakes int32) {
	t.Helper()
	if got := c.commands.Load(); got != commands {
		t.Errorf("%d command requests, want %d", got, commands)
	}
	if got := c.wakes.Load(); got != wakes {
		t.Errorf("%d wakes, want %d", got, wakes)
	}
}

// field reads one number from the outcome log line.
func (c *sleepyCar) field(t *testing.T, name string) int {
	t.Helper()
	m := regexp.MustCompile(`msg="command (?:sent|failed)".* ` + name + `=(\d+)`).FindStringSubmatch(c.log.String())
	if m == nil {
		t.Fatalf("no %s in the outcome line:\n%s", name, c.log.String())
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// An online car often answers "asleep" for a few more seconds. The command used
// to be retried once and then given up on.
func TestCommandRetriesUntilTheWokenCarTakesIt(t *testing.T) {
	fastWake(t)
	c := newSleepyCar(t)
	c.st.SetConnectivity("VIN1", "online") // telemetry missed the car falling asleep
	c.refuse.Store(4)
	c.onWake = func() { c.state.Store("online") }

	if res := c.relay.Handle("VIN1", "charging", "ON"); res.Outcome != OutcomeSent {
		t.Fatalf("got %+v", res)
	}
	c.want(t, 5, 1) // 4 asleep answers, one of them before the wake, then ok
	if n := c.field(t, "attempts"); n != 5 {
		t.Errorf("attempts=%d in the log, want 5", n)
	}
	if n := c.field(t, "retry_ms"); n < 30 {
		t.Errorf("retry_ms=%d, want at least the three 10 ms pauses", n)
	}
}

// The car's own connection is seen long before the next Fleet API poll.
func TestWakeEndsOnTheTelemetryConnection(t *testing.T) {
	fastWake(t)
	wakePollInterval = time.Minute // the poll cannot be what ends the wait
	c := newSleepyCar(t)
	c.onWake = func() {
		time.AfterFunc(30*time.Millisecond, func() { c.st.SetConnectivity("VIN1", "online") })
	}
	start := time.Now()
	if err := c.relay.command("VIN1", "charge_start", nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("took %s", d)
	}
	c.want(t, 1, 1)
	if !strings.Contains(c.log.String(), "via=telemetry") {
		t.Errorf("not woken by telemetry:\n%s", c.log.String())
	}
}

// fleet-telemetry can miss a connect event, so the API poll still has to work.
func TestWakeFallsBackToThePoll(t *testing.T) {
	fastWake(t)
	c := newSleepyCar(t)
	c.onWake = func() { time.AfterFunc(30*time.Millisecond, func() { c.state.Store("online") }) }
	if err := c.relay.command("VIN1", "charge_start", nil); err != nil {
		t.Fatal(err)
	}
	c.want(t, 1, 1)
	if !strings.Contains(c.log.String(), "via=fleet_api") {
		t.Errorf("not woken by the poll:\n%s", c.log.String())
	}
}

// "online" from before the wake is the claim that just proved wrong.
func TestStaleConnectionDoesNotEndTheWake(t *testing.T) {
	c := newSleepyCar(t)
	c.st.SetConnectivity("VIN1", "online")
	if c.relay.connectedSince("VIN1", time.Now()) {
		t.Error("a connection older than the wake counted as awake")
	}
	before := time.Now()
	time.Sleep(time.Millisecond)
	c.st.SetConnectivity("VIN1", "online")
	if !c.relay.connectedSince("VIN1", before) {
		t.Error("a new connection did not count")
	}
	c.st.SetConnectivity("VIN1", "offline")
	if c.relay.connectedSince("VIN1", before) {
		t.Error("a new offline event counted as a connection")
	}
}

func TestWakeAndRetryGiveUpAtTheDeadline(t *testing.T) {
	t.Run("never online", func(t *testing.T) {
		fastWake(t)
		wakeTimeout = 150 * time.Millisecond
		c := newSleepyCar(t)
		res := c.relay.Handle("VIN1", "charging", "ON")
		if res.Outcome != OutcomeFailed || !strings.Contains(res.Reason, `did not come online within 150ms (last state "asleep")`) {
			t.Errorf("got %+v", res)
		}
		c.want(t, 0, 1)
	})
	t.Run("online but takes no command", func(t *testing.T) {
		fastWake(t)
		wakeTimeout = 150 * time.Millisecond
		c := newSleepyCar(t)
		c.refuse.Store(-1)
		c.onWake = func() { c.state.Store("online") }
		start := time.Now()
		res := c.relay.Handle("VIN1", "charging", "ON")
		if res.Outcome != OutcomeFailed || !strings.Contains(res.Reason, "still took no command within 150ms") {
			t.Errorf("got %+v", res)
		}
		if d := time.Since(start); d > time.Second {
			t.Errorf("gave up after %s, want about 150 ms", d)
		}
		if n := c.commands.Load(); n < 2 {
			t.Errorf("%d attempts, want several", n)
		}
		if n := c.wakes.Load(); n != 1 {
			t.Errorf("%d wakes, want 1: each one is billed", n)
		}
	})
}

// When telemetry says the car is gone, one free question to the Fleet API
// decides whether the first attempt is worth sending.
func TestPrecheckOfAnOfflineCar(t *testing.T) {
	cases := []struct {
		name, telemetry, api string
		asleepAnswers        int32
		commands, wakes      int32
		polls                bool
	}{
		{"API agrees it is asleep: wake first", "offline", "asleep", 0, 1, 1, true},
		{"API says offline: wake first", "offline", "offline", 0, 1, 1, true},
		{"never heard from: ask", "", "asleep", 0, 1, 1, true},
		{"API says online: just send", "offline", "online", 0, 1, 0, true},
		{"unrecognized API state: just send", "offline", "unknown", 0, 1, 0, true},
		{"API fails: just send", "offline", "", 0, 1, 0, true},
		{"API fails and it is asleep: wake after the attempt", "offline", "", 1, 2, 1, true},
		{"telemetry says online: do not ask", "online", "asleep", 0, 1, 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fastWake(t)
			c := newSleepyCar(t)
			if tc.telemetry != "" {
				c.st.SetConnectivity("VIN1", tc.telemetry)
			}
			c.state.Store(tc.api)
			c.refuse.Store(tc.asleepAnswers)
			c.onWake = func() { c.state.Store("online") }
			if err := c.relay.command("VIN1", "charge_start", nil); err != nil {
				t.Fatal(err)
			}
			c.want(t, tc.commands, tc.wakes)
			if got := c.polls.Load() > 0; got != tc.polls {
				t.Errorf("Fleet API asked: %v, want %v", got, tc.polls)
			}
		})
	}
}

// A Fleet API that hangs must not hold a command to an awake car.
func TestPrecheckIsBounded(t *testing.T) {
	old := precheckTimeout
	precheckTimeout = 30 * time.Millisecond
	t.Cleanup(func() { precheckTimeout = old })
	c := newSleepyCar(t)
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-hang }))
	t.Cleanup(func() { close(hang); srv.Close() })
	c.relay.fleetAPI = srv.URL
	start := time.Now()
	if err := c.relay.command("VIN1", "charge_start", nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("command waited %s for the check", d)
	}
	c.want(t, 1, 0)
}

func TestOutcomeLineCarriesTimings(t *testing.T) {
	fastWake(t)
	c := newSleepyCar(t)
	c.onWake = func() { time.AfterFunc(20*time.Millisecond, func() { c.st.SetConnectivity("VIN1", "online") }) }
	c.relay.HandleQueued("VIN1", "charging", "ON", 1500*time.Millisecond)
	if n := c.field(t, "queue_ms"); n != 1500 {
		t.Errorf("queue_ms=%d", n)
	}
	if n := c.field(t, "wake_ms"); n < 20 {
		t.Errorf("wake_ms=%d, want at least the 20 ms the car took", n)
	}
	if n := c.field(t, "total_ms"); n < 1520 {
		t.Errorf("total_ms=%d, want queue and wake included", n)
	}
	if n := c.field(t, "attempts"); n != 1 {
		t.Errorf("attempts=%d", n)
	}
	for _, f := range []string{"token_ms", "precheck_ms", "first_send_ms", "retry_ms"} {
		c.field(t, f)
	}
}

// The queue wait is measured from the payload that is sent, not from one it
// replaced.
func TestDispatcherReportsQueueTime(t *testing.T) {
	var mu sync.Mutex
	now := time.Now()
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	release, started := make(chan struct{}), make(chan struct{})
	waits := map[string]time.Duration{}
	d := newDispatcher(func(vin, key, payload string, queued time.Duration) Result {
		if key == "lock" {
			close(started)
			<-release
		}
		mu.Lock()
		waits[key+"="+payload] = queued
		mu.Unlock()
		return sentOK(vin, key, payload)
	}, Limits{}, testLogger())
	d.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }

	c := newCollect()
	c.submit(d, "lock", "LOCK")
	<-started
	c.submit(d, "charge_limit", "70")
	advance(3 * time.Second)
	c.submit(d, "charge_limit", "80")
	advance(2 * time.Second)
	close(release)
	c.wait(t)
	mu.Lock()
	defer mu.Unlock()
	if got := waits["charge_limit=80"]; got != 2*time.Second {
		t.Errorf("queued %s, want 2s", got)
	}
}
