package commands

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/teslaoauth"
)

// answering is a relay whose proxy gives every command the same 200 body, and
// a count of the commands it saw.
func answering(t *testing.T, body string) (*Relay, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return &Relay{
		tm:        teslaoauth.NewStaticTokenManagerForTest("tok", testLogger()),
		proxy:     srv.URL,
		client:    http.DefaultClient,
		apiClient: http.DefaultClient,
		fleetAPI:  srv.URL,
		log:       testLogger(),
	}, &calls
}

func no(reason string) string {
	return fmt.Sprintf(`{"response":{"result":false,"reason":%q},"error":"","error_description":""}`, reason)
}

// A 200 used to count as success whatever it said, so a car that answered "no"
// was reported as sent.
func TestCarVerdict(t *testing.T) {
	const proxied = "car could not execute command: "
	cases := []struct {
		name, body, key, payload string
		outcome, reason          string
	}{
		{"accepted", `{"response":{"result":true,"reason":""}}`, "charging", "ON", OutcomeSent, ""},
		{"refused", no(proxied + "disconnected"), "charging", "ON", OutcomeFailed, "car refused: disconnected"},
		{"refused, bare reason", no("cabin comfort remote settings not enabled"), "climate_mode", "heat_cool",
			OutcomeFailed, "car refused: cabin comfort remote settings not enabled"},
		{"refused by the security controller", no("vcsec could not execute command: genericError:GENERICERROR_CLOSURES_OPEN"),
			"lock", "LOCK", OutcomeFailed, "car refused: genericError:GENERICERROR_CLOSURES_OPEN"},
		{"refused without a reason", `{"response":{"result":false}}`, "lock", "LOCK", OutcomeFailed, "car refused: no reason given"},

		{"charge start while charging", no(proxied + "is_charging"), "charging", "ON", OutcomeSent, ""},
		{"charge start at the limit", no(proxied + "complete"), "charging", "ON", OutcomeSent, ""},
		{"charge start requested", no("requested"), "charging", "ON", OutcomeSent, ""},
		{"charge stop while not charging", no(proxied + "not_charging"), "charging", "OFF", OutcomeSent, ""},
		{"limit already set", no(proxied + "already_set"), "charge_limit", "80", OutcomeSent, ""},
		{"already locked", no("already_locked"), "lock", "LOCK", OutcomeSent, ""},
		{"already unlocked", no("already_unlocked"), "lock", "UNLOCK", OutcomeSent, ""},

		// The same words, where they mean the opposite.
		{"charge start, not charging", no(proxied + "not_charging"), "charging", "ON", OutcomeFailed, "car refused: not_charging"},
		{"charge stop, still charging", no(proxied + "is_charging"), "charging", "OFF", OutcomeFailed, "car refused: is_charging"},
		{"unlock, still locked", no("already_locked"), "lock", "UNLOCK", OutcomeFailed, "car refused: already_locked"},
		// Exact, not a substring.
		{"longer reason", no(proxied + "schedule not complete"), "charging", "ON", OutcomeFailed, "car refused: schedule not complete"},

		// No readable verdict: the 200 stands.
		{"empty body", "", "charging", "ON", OutcomeSent, ""},
		{"not JSON", "OK", "charging", "ON", OutcomeSent, ""},
		{"no response object", `{"response":null}`, "charging", "ON", OutcomeSent, ""},
		{"no result", `{"response":{"state":"online"}}`, "wake", "PRESS", OutcomeSent, ""},

		{"navigation accepted", `{"response":{"result":true,"queued":true}}`, "navigate", "1 Main St", OutcomeSent, ""},
		{"navigation refused", no("bad destination"), "navigate", "1 Main St", OutcomeFailed, "car refused: bad destination"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r, calls := answering(t, c.body)
			got := r.Handle("VIN1", c.key, c.payload)
			if got.Outcome != c.outcome || got.Reason != c.reason {
				t.Errorf("got %s %q, want %s %q", got.Outcome, got.Reason, c.outcome, c.reason)
			}
			if n := calls.Load(); n != 1 {
				t.Errorf("%d requests, want 1: a refusal is an answer, not something to retry", n)
			}
		})
	}
}

// A refusal must not wake the car, even one worded like the asleep error.
func TestRefusalIsNeverAsleep(t *testing.T) {
	if isAsleepErr(&refusedError{reason: "vehicle unavailable"}) {
		t.Error("a refusal was taken for a sleeping car")
	}
	if !isAsleepErr(errors.New("status 500: vehicle unavailable: vehicle is offline or asleep")) {
		t.Error("the proxy's asleep error is no longer recognized")
	}
}

// The duplicate window protects the car from a caller that repeats itself. A
// command the car refused did nothing, so the next press has to reach it.
func TestRefusalDoesNotStartTheDuplicateWindow(t *testing.T) {
	for _, c := range []struct {
		name, body string
		second     string
		calls      int32
	}{
		{"refused", no("disconnected"), OutcomeFailed, 2},
		{"already there", no("is_charging"), OutcomeRejected, 1},
		{"accepted", `{"response":{"result":true}}`, OutcomeRejected, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, calls := answering(t, c.body)
			d := NewRelayDispatcher(r, Limits{DuplicateWindow: time.Minute}, testLogger())
			run := func() Result {
				ch := make(chan Result, 1)
				d.Submit("VIN1", "charging", "ON", func(res Result) { ch <- res })
				return <-ch
			}
			first, second := run(), run()
			if second.Outcome != c.second {
				t.Errorf("first %+v, second %+v, want second %s", first, second, c.second)
			}
			if c.second == OutcomeRejected && !strings.Contains(second.Reason, "same command was sent") {
				t.Errorf("second rejected for another reason: %q", second.Reason)
			}
			if n := calls.Load(); n != c.calls {
				t.Errorf("car was asked %d times, want %d", n, c.calls)
			}
		})
	}
}

func TestReportedCoolerRefusalDoesNotWakeOrRetry(t *testing.T) {
	r, calls := answering(t, no("vehicle is offline or asleep"))
	st := cooledSeats()
	st.SetConnectivity("VIN1", "online")
	r.store = st
	got := r.Handle("VIN1", "seat_cooler_front_left", "high")
	if got.Outcome != OutcomeFailed || got.Reason != "car refused: vehicle is offline or asleep" || calls.Load() != 1 {
		t.Fatalf("got %+v after %d requests, want one refused command", got, calls.Load())
	}
}
