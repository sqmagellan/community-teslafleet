package commands

import "time"

// cmdTrace times the phases of one command, so the outcome log line says where
// the time went: waiting behind another command, at auth.tesla.com, in the
// first attempt, waking the car, or in the attempts after that. It belongs to
// the one goroutine that handles the command.
type cmdTrace struct {
	start time.Time

	queued    time.Duration // waiting for the car's worker (Dispatcher)
	token     time.Duration // getting an access token, over all attempts
	precheck  time.Duration // asking the Fleet API whether the car is awake
	firstSend time.Duration // first command request, without the token
	wake      time.Duration // wake_up until the car is online
	retry     time.Duration // every attempt after the first, pauses included
	attempts  int           // command requests sent; 0 if none was
}

func newTrace(queued time.Duration) *cmdTrace {
	return &cmdTrace{start: time.Now(), queued: queued}
}

// attrs are the slog attributes for the outcome line. total_ms counts from
// when the command was queued.
func (t *cmdTrace) attrs() []any {
	return []any{
		"queue_ms", t.queued.Milliseconds(),
		"token_ms", t.token.Milliseconds(),
		"precheck_ms", t.precheck.Milliseconds(),
		"first_send_ms", t.firstSend.Milliseconds(),
		"wake_ms", t.wake.Milliseconds(),
		"retry_ms", t.retry.Milliseconds(),
		"total_ms", (t.queued + time.Since(t.start)).Milliseconds(),
		"attempts", t.attempts,
	}
}
