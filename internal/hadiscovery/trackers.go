package hadiscovery

import (
	"bytes"
	"slices"
	"sync"
	"time"
)

// trackerQueue holds the newest payload for each device_tracker topic and what
// the broker last acknowledged. Trackers are QoS 1, and waiting for each
// acknowledgement on the state loop let one slow broker reply hold up every
// car's state for up to 5 s, so sendTrackers waits on a goroutine of its own.
// The zero value is ready to use, but signals nobody.
type trackerQueue struct {
	mu   sync.Mutex
	want map[string][]byte // empty payload: clear the retained topic
	sent map[string][]byte
	gen  uint64        // counts resets; see confirm
	wake chan struct{} // capacity 1: signalled when something is unsent
}

// reset forgets what was sent, because a reconnect may have reached a broker
// that lost its retained messages.
func (q *trackerQueue) reset() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.want, q.sent = nil, nil
	q.gen++
}

// set replaces the payload wanted on a topic.
func (q *trackerQueue) set(topic string, payload []byte) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.want == nil {
		q.want = map[string][]byte{}
	}
	q.want[topic] = payload
}

// unsentLocked reports whether the broker has not acknowledged the wanted
// payload. A clear counts as unsent until it was sent once.
func (q *trackerQueue) unsentLocked(topic string) bool {
	sent, ok := q.sent[topic]
	return !ok || !bytes.Equal(sent, q.want[topic])
}

// unsent returns the topics to publish, in a fixed order.
func (q *trackerQueue) unsent() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var topics []string
	for topic := range q.want {
		if q.unsentLocked(topic) {
			topics = append(topics, topic)
		}
	}
	slices.Sort(topics)
	return topics
}

// next returns the newest payload for a topic if it still has to be sent.
func (q *trackerQueue) next(topic string) (payload []byte, gen uint64, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	payload, ok = q.want[topic]
	return payload, q.gen, ok && q.unsentLocked(topic)
}

// confirm records an acknowledged payload, unless a reset came after it was
// sent: the broker that acknowledged it may be gone.
func (q *trackerQueue) confirm(topic string, payload []byte, gen uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if gen != q.gen {
		return
	}
	if q.sent == nil {
		q.sent = map[string][]byte{}
	}
	q.sent[topic] = payload
}

// trackerLoop sends tracker payloads until the publisher stops.
func (p *Publisher) trackerLoop() {
	for {
		select {
		case <-p.stop:
			return
		case <-p.trackers.wake:
			p.sendTrackers()
		}
	}
}

// sendTrackers publishes every unsent tracker payload once, waiting for each.
// One that fails stays unsent, and the next publish pass signals again.
func (p *Publisher) sendTrackers() {
	for _, topic := range p.trackers.unsent() {
		if !p.connected() || p.isStopped() {
			return
		}
		payload, gen, ok := p.trackers.next(topic)
		if !ok {
			continue
		}
		tok := p.client.Publish(topic, 1, true, payload)
		if p.waitToken(tok, 5*time.Second) == nil {
			p.trackers.confirm(topic, payload, gen)
		}
	}
}
