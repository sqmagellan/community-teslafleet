// Package ingest consumes Tesla fleet-telemetry's brokerless ZMQ stream.
// fleet-telemetry's zmq dispatcher PUB-binds an address; we SUB-connect. With
// transmit_decoded_records=true the payload is protojson of the Payload proto:
//
//	{"vin":"...","data":[{"key":"Soc","value":{"intValue":61}},
//	                     {"key":"Location","value":{"locationValue":{"latitude":..,"longitude":..}}}],...}
//
// Each value object has exactly one variant key; we take it generically.
package ingest

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-zeromq/zmq4"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/recorder"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

type Consumer struct {
	addr     string
	store    *store.Store
	rec      *recorder.Recorder // optional JSONL recorder (may be nil)
	log      *slog.Logger
	ctx      context.Context
	cancel   context.CancelFunc
	seenVINs map[string]bool // first-record breadcrumb (loop goroutine only)

	// connected tracks whether the SUB socket is currently dialled, so a health
	// check can see a dead link. Atomic: written by the ingest goroutine, read
	// by HTTP handlers.
	connected atomic.Bool

	// mu guards sub. The socket is REPLACED on every reconnect, by the ingest
	// goroutine, while Stop() closes it from whichever goroutine is shutting the
	// process down -- so the pointer itself is shared state. Unguarded it is a
	// data race that the detector reports the moment a stop lands during a
	// reconnect, and in the worst case a double close or a close of the socket
	// the loop is about to Recv() on.
	mu  sync.Mutex
	sub zmq4.Socket

	// wg tracks the single consuming goroutine so Stop() can JOIN it. Cancelling
	// the context only asks it to finish; without the join, a message already
	// being applied to the store can land after the shutdown snapshot was written.
	wg sync.WaitGroup
}

// Connected reports whether the SUB socket is currently dialled. It is false
// before the first successful dial, and from the moment a recv error is seen
// until reconnect() succeeds.
//
// Expose this, because a faulted ingest link is otherwise undetectable from
// outside: the publisher keeps republishing the last-known store at full rate,
// so a wedged socket looks exactly like a parked fleet.
func (c *Consumer) Connected() bool { return c.connected.Load() }

type zmqEnvelope struct {
	Vin          string          `json:"vin"`
	CreatedAt    string          `json:"createdAt"`
	IsResend     bool            `json:"isResend"`
	Status       string          `json:"status"`
	ConnectionID string          `json:"connectionId"`
	Data         json.RawMessage `json:"data"`
}

type vDatum struct {
	Key   string                     `json:"key"`
	Value map[string]json.RawMessage `json:"value"`
}

type vPayload struct {
	Vin       string   `json:"vin"`
	CreatedAt string   `json:"createdAt"`
	IsResend  bool     `json:"isResend"`
	Data      []vDatum `json:"data"`
}

type connPayload struct {
	Vin          string `json:"vin"`
	Status       string `json:"status"`
	CreatedAt    string `json:"createdAt"`
	ConnectionID string `json:"connectionId"`
}

func NewConsumer(cfg config.Ingest, st *store.Store, rec *recorder.Recorder, log *slog.Logger) *Consumer {
	ctx, cancel := context.WithCancel(context.Background())
	return &Consumer{addr: cfg.ZMQAddr, store: st, rec: rec, log: log, ctx: ctx, cancel: cancel, seenVINs: map[string]bool{}}
}

// Start dials the fleet-telemetry PUB socket asynchronously in the background
// so an unreachable or dropping stream never stalls startup.
func (c *Consumer) Start() error {
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		if err := c.dial(); err != nil {
			if c.ctx.Err() != nil {
				return
			}
			c.log.Warn("zmq ingest not reachable yet, retrying in background", "addr", c.addr, "err", err)
			if !c.reconnect() {
				return
			}
		}
		c.loop()
	}()
	return nil
}

// dial creates a fresh SUB socket, dials with retries and subscribes to all
// topics. It is used both at startup and on reconnect.
func (c *Consumer) dial() error {
	sub := zmq4.NewSub(c.ctx)
	var err error
	for attempt := 0; attempt < 5; attempt++ {
		if c.ctx.Err() != nil {
			_ = sub.Close()
			return c.ctx.Err()
		}
		if err = sub.Dial(c.addr); err == nil {
			break
		}
		c.log.Warn("zmq dial retry", "addr", c.addr, "err", err)
		select {
		case <-c.ctx.Done():
			_ = sub.Close()
			return c.ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	if err != nil {
		_ = sub.Close()
		return err
	}
	if err := sub.SetOption(zmq4.OptionSubscribe, ""); err != nil {
		_ = sub.Close()
		return err
	}
	if !c.setSocket(sub) {
		return c.ctx.Err()
	}
	c.log.Info("zmq ingest connected", "addr", c.addr)
	return nil
}

// reconnect tears down the faulted socket and re-dials with backoff. Returns
// false if the context was cancelled while reconnecting.
func (c *Consumer) reconnect() bool {
	c.connected.Store(false)
	c.closeSocket()
	c.store.ResetConnectivityOnReconnect()
	backoff := time.Second
	for {
		if c.ctx.Err() != nil {
			return false
		}
		if err := c.dial(); err == nil {
			c.log.Info("zmq ingest reconnected", "addr", c.addr)
			return true
		} else {
			c.log.Warn("zmq reconnect failed", "addr", c.addr, "err", err, "retry_in", backoff)
		}
		select {
		case <-c.ctx.Done():
			return false
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

// setSocket publishes a freshly dialled socket, closing any predecessor. The
// close happens OUTSIDE the lock: closing a zmq socket can block, and a blocked
// close while holding mu would stall Stop().
//
// Returns false if Stop() already ran. Installing then would resurrect a socket
// the shutdown path had already cleared, and set connected=true after Stop
// returned — the reconnect loop can be mid-dial when the signal arrives.
func (c *Consumer) setSocket(s zmq4.Socket) bool {
	c.mu.Lock()
	if c.ctx.Err() != nil {
		c.mu.Unlock()
		_ = s.Close()
		return false
	}
	old := c.sub
	c.sub = s
	c.connected.Store(true)
	c.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return true
}

// closeSocket closes the current socket and clears it, so a subsequent close is
// a no-op rather than a double close.
func (c *Consumer) closeSocket() {
	c.mu.Lock()
	old := c.sub
	c.sub = nil
	c.connected.Store(false)
	c.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
}

// socket returns the current socket, or nil once it has been closed. Callers do
// their blocking Recv() on the returned value, never on the field.
func (c *Consumer) socket() zmq4.Socket {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sub
}

// Stop cancels the consumer, closes the socket, and waits for the consuming
// goroutine to finish, so no store write can land after Stop() returns. The
// wait is bounded: a zmq Recv() that never unblocks must not hang shutdown.
func (c *Consumer) Stop() {
	c.cancel()
	c.closeSocket()
	done := make(chan struct{})
	go func() {
		defer close(done)
		c.wg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		c.log.Warn("zmq consumer did not stop within 3s")
	}
}

func (c *Consumer) loop() {
	for {
		sock := c.socket()
		if sock == nil {
			// Stop() closed and cleared the socket while we were in flight.
			return
		}
		msg, err := sock.Recv()
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}
			// A recv error means the PUB peer's connection faulted (e.g.
			// fleet-telemetry restarted). go-zeromq surfaces the fault exactly
			// once and then blocks forever on the next Recv(), so we must
			// re-dial on the FIRST error — waiting for repeated errors would
			// wedge ingest permanently on a dead socket. reconnect() has its
			// own backoff, so an unnecessary reconnect on a transient error is
			// cheap.
			c.log.Warn("zmq recv error — reconnecting", "err", err)
			if !c.reconnect() {
				return // context cancelled
			}
			continue
		}
		c.handle(msg)
	}
}

func (c *Consumer) handle(msg zmq4.Msg) {
	defer func() {
		if r := recover(); r != nil {
			c.log.Error("panic handling zmq message", "recover", r)
		}
	}()
	if len(msg.Frames) == 0 {
		return
	}
	payload := msg.Frames[len(msg.Frames)-1]

	var env zmqEnvelope
	if err := json.Unmarshal(payload, &env); err != nil {
		c.log.Warn("zmq top-level json unmarshal failed", "err", err)
		return
	}
	if len(env.Data) > 0 {
		var data []vDatum
		if err := json.Unmarshal(env.Data, &data); err != nil {
			c.log.Warn("zmq v-payload data unmarshal failed", "err", err)
			return
		}
		c.applyV(vPayload{Vin: env.Vin, CreatedAt: env.CreatedAt, IsResend: env.IsResend, Data: data})
		return
	}
	if env.Status != "" {
		c.applyConnectivity(connPayload{Vin: env.Vin, Status: env.Status, CreatedAt: env.CreatedAt, ConnectionID: env.ConnectionID})
		return
	}
	c.log.Debug("zmq message matched no known shape")
}

func (c *Consumer) handleV(payload []byte) {
	var p vPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		c.log.Warn("zmq v-payload unmarshal failed", "err", err)
		return
	}
	c.applyV(p)
}

func (c *Consumer) applyV(p vPayload) {
	if p.Vin == "" {
		return
	}
	if !c.seenVINs[p.Vin] {
		c.seenVINs[p.Vin] = true
		c.log.Info("telemetry ingested", "vin", p.Vin)
	}
	// An unparsable or missing createdAt leaves created zero: arrival order.
	created, _ := time.Parse(time.RFC3339Nano, p.CreatedAt)
	if !created.IsZero() && created.After(c.store.Now().Add(store.MaxSourceSkew)) {
		c.log.Warn("telemetry timestamp ahead of clock; applying in arrival order",
			"vin", p.Vin, "created_at", p.CreatedAt, "skew", created.Sub(c.store.Now()).Round(time.Second))
	}
	updates := make([]store.FieldUpdate, 0, len(p.Data))
	for _, d := range p.Data {
		if d.Key == "" {
			continue
		}
		if val, ok := extractValue(d.Value); ok {
			updates = append(updates, store.FieldUpdate{Field: d.Key, Value: val})
		}
	}
	if len(updates) == 0 {
		return
	}
	var stale []string
	arrived := c.store.Now() // one receive time for the whole record, as the store saw it
	kept := c.store.SetFieldsAt(p.Vin, updates, created)
	for i, u := range updates {
		c.rec.RecordReading(recorder.Reading{VIN: p.Vin, Field: u.Field, Value: u.Value, At: arrived,
			CreatedAt: created, Resend: p.IsResend, Dropped: !kept[i]})
		location := u.Field == store.FieldLocation || u.Field == store.FieldOriginLocation || u.Field == store.FieldDestinationLocation
		if !kept[i] {
			if location {
				stale = append(stale, u.Field)
			} else {
				stale = append(stale, fmt.Sprintf("%s=%v", u.Field, u.Value))
			}
			continue
		}
		// Keep coordinates in vehicle state and out of logs.
		if location {
			c.log.Debug("telemetry", "vin", p.Vin, "field", u.Field, "value", "<redacted>")
		} else {
			c.log.Debug("telemetry", "vin", p.Vin, "field", u.Field, "value", u.Value)
		}
	}
	if len(stale) > 0 {
		c.log.Info("telemetry older than held values dropped", "vin", p.Vin,
			"fields", stale, "created_at", p.CreatedAt, "resend", p.IsResend)
	}
}

func (c *Consumer) handleConnectivity(payload []byte) {
	var p connPayload
	// Distinguish the two reasons for dropping this message. A malformed payload
	// means the upstream shape changed and every connectivity update is being
	// discarded -- which silently breaks online/asleep/offline detection, so it
	// must not share a bare `return` with the benign VIN-less case.
	if err := json.Unmarshal(payload, &p); err != nil {
		c.log.Warn("zmq connectivity unmarshal failed", "err", err)
		return
	}
	c.applyConnectivity(p)
}

func (c *Consumer) applyConnectivity(p connPayload) {
	if p.Vin == "" {
		return
	}
	var status string
	switch strings.ToUpper(p.Status) {
	case "DISCONNECTED":
		status = "offline"
	case "CONNECTED":
		status = "online"
	default:
		status = strings.ToLower(p.Status)
	}
	created, _ := time.Parse(time.RFC3339Nano, p.CreatedAt)
	c.store.SetConnectivityWithID(p.Vin, status, created, p.ConnectionID)
	c.rec.RecordConnectivityWithID(p.Vin, status, created, p.ConnectionID)
	c.log.Info("connectivity", "vin", p.Vin, "status", status, "connection_id", p.ConnectionID)
}

// extractValue pulls the single variant out of a protojson Value object.
// Scalars come back as float64/string/bool; Location comes back as a
// map[string]any{latitude,longitude}; enum variants come back as their name string.
//
// An "invalid" variant returns (nil, true). The car sends it when a value
// stops existing (a route after navigation ends, a sensor that drops out), so
// the field has to be cleared. Skipping it kept the last good value forever.
func extractValue(m map[string]json.RawMessage) (any, bool) {
	for k, raw := range m {
		if k == "invalid" {
			return nil, true
		}
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, false
		}
		return v, true
	}
	return nil, false
}
