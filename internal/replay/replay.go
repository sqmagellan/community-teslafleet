// Package replay feeds a recorded telemetry stream (internal/recorder's JSONL)
// back through the store, so a real drive or park can be a regression test.
//
// Why: the unit tests feed sequences someone imagined. The car's real ones
// differ. On 2026-12-08 every park ended P, then Gear "invalid" a few seconds
// later as the car shut down, and that turned into a phantom drive after
// most parks for weeks while every test passed.
package replay

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

// Event is one recorded line.
type Event struct {
	T            time.Time // when the gateway received it (the record, not each field)
	VIN          string
	Field        string // empty for a connectivity event
	Value        any
	CreatedAt    time.Time // the car's timestamp; zero if none was recorded
	Resend       bool
	Dropped      bool
	Connectivity string
	ConnectionID string
}

type line struct {
	T            string `json:"t"`
	VIN          string `json:"vin"`
	Field        string `json:"field"`
	Value        any    `json:"value"`
	CreatedAt    string `json:"created_at"`
	Resend       bool   `json:"resend"`
	Dropped      bool   `json:"dropped"`
	Connectivity string `json:"connectivity"`
	ConnectionID string `json:"connection_id"`
}

// Read parses a recording. Blank lines are skipped; any other line that does
// not parse is an error naming its line number.
func Read(r io.Reader) ([]Event, error) {
	var out []Event
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	n := 0
	for sc.Scan() {
		n++
		b := sc.Bytes()
		if len(b) == 0 {
			continue
		}
		var l line
		if err := json.Unmarshal(b, &l); err != nil {
			return nil, fmt.Errorf("line %d: %w", n, err)
		}
		t, err := time.Parse(time.RFC3339Nano, l.T)
		if err != nil {
			return nil, fmt.Errorf("line %d: t: %w", n, err)
		}
		ev := Event{T: t, VIN: l.VIN, Field: l.Field, Value: l.Value, Resend: l.Resend, Dropped: l.Dropped, Connectivity: l.Connectivity, ConnectionID: l.ConnectionID}
		if l.CreatedAt != "" {
			if ev.CreatedAt, err = time.Parse(time.RFC3339Nano, l.CreatedAt); err != nil {
				return nil, fmt.Errorf("line %d: created_at: %w", n, err)
			}
		}
		out = append(out, ev)
	}
	return out, sc.Err()
}

// Player applies events, in file order (the order live ingest applied them),
// to a store whose clock it controls.
type Player struct {
	Store *store.Store
	// ApplyDropped also applies readings the live store dropped as older than
	// the value it held. Off by default: a cut starts without the live store's
	// history, so a fresh store could accept a reading live ingest refused.
	ApplyDropped bool
	now          time.Time
	evs          []Event
	next         int
}

// NewPlayer returns a player over a fresh store for vins, its clock at the
// first event.
func NewPlayer(evs []Event, vins ...string) *Player {
	p := &Player{Store: store.New(vins...), evs: evs}
	if len(evs) > 0 {
		p.now = evs[0].T
	}
	p.Store.SetClock(func() time.Time { return p.now })
	return p
}

// AdvanceTo applies events in file order while the next one was received at
// or before t, each with the clock at its arrival time (never moving the clock
// back), then leaves the clock at t.
func (p *Player) AdvanceTo(t time.Time) {
	for p.next < len(p.evs) && !p.evs[p.next].T.After(t) {
		ev := p.evs[p.next]
		if ev.T.After(p.now) {
			p.now = ev.T
		}
		switch {
		case ev.Dropped && !p.ApplyDropped:
		case ev.Field == "":
			if ev.Connectivity != "" {
				p.Store.SetConnectivityWithID(ev.VIN, ev.Connectivity, ev.CreatedAt, ev.ConnectionID)
			}
		default:
			p.Store.SetFieldAt(ev.VIN, ev.Field, ev.Value, ev.CreatedAt)
		}
		p.next++
	}
	if t.After(p.now) {
		p.now = t
	}
}

// Done reports whether every event has been applied.
func (p *Player) Done() bool { return p.next >= len(p.evs) }
