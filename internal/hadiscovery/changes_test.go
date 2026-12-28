package hadiscovery

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	paho "github.com/eclipse/paho.mqtt.golang"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

// publishAll runs one publish pass over every car and sends the trackers, on
// the calling goroutine.
func (p *Publisher) publishAll() {
	p.publishState(func(string) bool { return true })
	p.sendTrackers()
}

type sentMessage struct {
	at      time.Time
	payload string
}

type heldToken struct {
	done chan struct{}
	err  error
}

func (t *heldToken) Wait() bool            { <-t.done; return true }
func (t *heldToken) Done() <-chan struct{} { return t.done }
func (t *heldToken) Error() error          { return t.err }
func (t *heldToken) WaitTimeout(d time.Duration) bool {
	select {
	case <-t.done:
		return true
	case <-time.After(d):
		return false
	}
}

// timedClient records when each message was published. While held, it does not
// acknowledge QoS 1 messages.
type timedClient struct {
	paho.Client
	mu   sync.Mutex
	msgs map[string][]sentMessage
	held []*heldToken
	hold bool
}

func (c *timedClient) IsConnectionOpen() bool { return true }
func (c *timedClient) Disconnect(uint)        {}
func (c *timedClient) Publish(topic string, qos byte, _ bool, payload any) paho.Token {
	c.mu.Lock()
	defer c.mu.Unlock()
	var body string
	switch b := payload.(type) {
	case []byte:
		body = string(b)
	case string:
		body = b
	}
	c.msgs[topic] = append(c.msgs[topic], sentMessage{time.Now(), body})
	tok := &heldToken{done: make(chan struct{})}
	if c.hold && qos == 1 {
		c.held = append(c.held, tok)
	} else {
		close(tok.done)
	}
	return tok
}

func (c *timedClient) setHold(hold bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.hold = hold
}

// answer completes every held message with err.
func (c *timedClient) answer(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, t := range c.held {
		t.err = err
		close(t.done)
	}
	c.held = nil
}

func (c *timedClient) sent(topic string) []sentMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]sentMessage(nil), c.msgs[topic]...)
}

func (m sentMessage) value(t *testing.T, key string) any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(m.payload), &doc); err != nil {
		t.Fatalf("payload %q: %v", m.payload, err)
	}
	return doc[key]
}

const stateA, stateB = "tgw/car_a/state", "tgw/car_b/state"

// startPublisher runs the publish goroutines for cars A and B, both with a
// known charge level, and lets the first messages go out. Call it in a synctest
// bubble: time is simulated.
func startPublisher(t *testing.T, intervalSeconds int) (*Publisher, *store.Store, *timedClient) {
	t.Helper()
	st := store.New("A", "B")
	st.SetField("A", store.FieldSoc, 50.0)
	st.SetField("B", store.FieldSoc, 50.0)
	p := NewPublisher(&config.Config{
		HA: config.HA{
			DiscoveryPrefix: "homeassistant", StateTopicBase: "tgw", IdentifierMode: "name",
			PublishIntervalSeconds: intervalSeconds,
		},
		Vehicles: []config.Vehicle{{VIN: "A", DisplayName: "Car A"}, {VIN: "B", DisplayName: "Car B"}},
	}, st, nil, testLogger())
	c := &timedClient{msgs: map[string][]sentMessage{}}
	p.client = c
	p.announced["A"], p.announced["B"] = true, true
	p.run()
	time.Sleep(time.Duration(intervalSeconds)*time.Second + 500*time.Millisecond)
	if a, b := len(c.sent(stateA)), len(c.sent(stateB)); a != 1 || b != 1 {
		t.Fatalf("the first tick published A %d and B %d times, want once each", a, b)
	}
	time.Sleep(2 * time.Second)
	return p, st, c
}

func TestStateIsPublishedSoonAfterAChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, st, c := startPublisher(t, 30) // the ticker is far too slow to help
		defer p.Stop()

		changed := time.Now()
		st.SetField("A", store.FieldSoc, 51.0)
		time.Sleep(100 * time.Millisecond)
		st.SetField("A", store.FieldLocked, true) // same burst, same message
		time.Sleep(time.Second)

		msgs := c.sent(stateA)
		if len(msgs) != 2 {
			t.Fatalf("%d messages, want one more than the first", len(msgs))
		}
		if d := msgs[1].at.Sub(changed); d != stateDebounce {
			t.Errorf("published %s after the change, want %s", d, stateDebounce)
		}
		if soc, locked := msgs[1].value(t, "soc_raw"), msgs[1].value(t, "lock"); soc != 51.0 || locked != true {
			t.Errorf("soc_raw = %v, lock = %v; want both changes", soc, locked)
		}
		if n := len(c.sent(stateB)); n != 1 {
			t.Errorf("car B published %d times without a change", n)
		}
	})
}

func TestRapidChangesAreCappedPerCar(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, st, c := startPublisher(t, 2)
		defer p.Stop()

		// Car A changes every 100 ms for 20 s, car B once in the middle of it.
		before := len(c.sent(stateA))
		var changedB time.Time
		for i := range 200 {
			st.SetField("A", store.FieldSoc, float64(i%100))
			if i == 105 {
				changedB = time.Now()
				st.SetField("B", store.FieldSoc, 60.0)
			}
			time.Sleep(100 * time.Millisecond)
		}
		last := time.Now().Add(-100 * time.Millisecond)
		time.Sleep(3 * time.Second)

		msgs := c.sent(stateA)[before:]
		if len(msgs) < 18 || len(msgs) > 22 {
			t.Errorf("%d messages in 20 s of changes, want about one a second", len(msgs))
		}
		for i := 1; i < len(msgs); i++ {
			if gap := msgs[i].at.Sub(msgs[i-1].at); gap < minStateGap {
				t.Errorf("messages %d and %d are %s apart, want at least %s", i-1, i, gap, minStateGap)
			}
		}
		final := msgs[len(msgs)-1]
		if v := final.value(t, "soc_raw"); v != 99.0 || final.at.Sub(last) > minStateGap {
			t.Errorf("last message has %v, %s after the last change; want 99 within %s", v, final.at.Sub(last), minStateGap)
		}
		b := c.sent(stateB)
		if len(b) != 2 || b[1].at.Sub(changedB) != stateDebounce {
			t.Errorf("car B: %d messages, want its change published after %s despite car A", len(b), stateDebounce)
		}
	})
}

// Without any telemetry the ticker still refreshes the state.
func TestTickerRefreshesAnIdleCar(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, _, c := startPublisher(t, 2)
		defer p.Stop()
		time.Sleep(2 * stateRefreshInterval)
		if n := len(c.sent(stateA)); n != 3 {
			t.Errorf("%d messages in two refresh intervals, want 3", n)
		}
	})
}

func position(lat float64) map[string]any { return map[string]any{"latitude": lat, "longitude": 9.0} }

// A broker slow to acknowledge a position must not hold up any car's state.
func TestSlowTrackerDoesNotDelayState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, st, c := startPublisher(t, 30)
		defer p.Stop()
		const topic = "tgw/car_a/location"

		c.setHold(true)
		st.SetField("A", store.FieldLocation, position(1))
		time.Sleep(300 * time.Millisecond)
		if n := len(c.sent(topic)); n != 1 {
			t.Fatalf("%d positions sent, want 1 waiting for its answer", n)
		}
		changed := time.Now()
		st.SetField("B", store.FieldSoc, 70.0)
		time.Sleep(300 * time.Millisecond)
		if b := c.sent(stateB); len(b) != 2 || b[1].at.Sub(changed) != stateDebounce {
			t.Errorf("car B's change was held up by car A's position: %d messages", len(b))
		}

		// Positions that pass while waiting are superseded, not queued up.
		for lat := 2.0; lat <= 4; lat++ {
			st.SetField("A", store.FieldLocation, position(lat))
			time.Sleep(1100 * time.Millisecond)
		}
		c.setHold(false)
		c.answer(nil)
		time.Sleep(time.Second)
		msgs := c.sent(topic)
		if len(msgs) != 2 || msgs[1].value(t, "latitude") != 4.0 {
			t.Errorf("positions sent = %v, want the first and then only the newest", msgs)
		}
	})
}

func TestFailedTrackerIsSentAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, st, c := startPublisher(t, 2)
		defer p.Stop()
		const topic = "tgw/car_a/location"

		c.setHold(true)
		st.SetField("A", store.FieldLocation, position(1))
		time.Sleep(300 * time.Millisecond)
		c.setHold(false)
		c.answer(errors.New("connection lost"))
		time.Sleep(5 * time.Second)
		if n := len(c.sent(topic)); n != 2 {
			t.Errorf("position sent %d times, want again once after the failure", n)
		}
	})
}

func TestStopEndsPublishing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p, st, c := startPublisher(t, 2)
		c.setHold(true)
		st.SetField("A", store.FieldLocation, position(1))
		time.Sleep(300 * time.Millisecond) // a position now waits for its answer
		st.SetField("A", store.FieldSoc, 80.0)
		st.SetField("B", store.FieldSoc, 80.0)
		time.Sleep(50 * time.Millisecond) // and both cars for their turn
		c.setHold(false)

		// Ingest goes on while the publisher stops.
		var ingest sync.WaitGroup
		ingest.Go(func() {
			for i := range 100 {
				st.SetField("B", store.FieldSoc, float64(i))
				time.Sleep(time.Millisecond)
			}
		})
		start := time.Now()
		p.Stop()
		if d := time.Since(start); d > 0 {
			t.Errorf("Stop took %s", d)
		}
		total := func() (n int) {
			c.mu.Lock()
			defer c.mu.Unlock()
			for _, m := range c.msgs {
				n += len(m)
			}
			return n
		}
		stopped := total()
		if m := c.sent("tgw/availability"); len(m) != 1 || m[0].payload != payloadUnavailable {
			t.Errorf("availability = %v, want offline", m)
		}
		ingest.Wait()
		time.Sleep(10 * time.Second)
		if n := total(); n != stopped {
			t.Errorf("%d messages after Stop", n-stopped)
		}
		p.changes.mu.Lock()
		defer p.changes.mu.Unlock()
		// Unsubscribed: the second half of the ingest above was not recorded.
		if since := p.changes.since["B"]; since.After(start) {
			t.Errorf("a change was recorded %s after Stop", since.Sub(start))
		}
	})
}

// An answer that arrives after a reconnect came from the old connection. The
// payload must be sent again.
func TestTrackerAnswerFromBeforeAReconnect(t *testing.T) {
	var q trackerQueue
	q.set("location", []byte("x"))
	payload, gen, ok := q.next("location")
	if !ok {
		t.Fatal("nothing to send")
	}
	q.reset()
	q.set("location", []byte("x"))
	q.confirm("location", payload, gen)
	if got := strings.Join(q.unsent(), ","); got != "location" {
		t.Errorf("unsent = %q, want location", got)
	}
}
