package commands

import (
	"encoding/json"
	"slices"
	"strings"
)

// refusedError is the car's own "no". The request got through (HTTP 200) and
// the car, or Tesla on its behalf, answered result:false. The command had no
// effect, so it is neither sent nor asleep, and it must not start the
// duplicate-suppression window: a press a moment later is a real retry.
type refusedError struct{ reason string }

func (e *refusedError) Error() string { return "car refused: " + e.reason }

// refusalPrefixes are what the vehicle-command proxy (0.4.1) puts in front of
// the car's own reason: pkg/vehicle/infotainment.go for most commands,
// pkg/protocol/error.go for the ones the security controller answers. Tesla's
// REST commands (navigation_request, unsigned cars) send the bare reason.
var refusalPrefixes = []string{
	"car could not execute command: ",
	"vcsec could not execute command: ",
}

// refusal reads the verdict out of a 2xx command response,
//
//	{"response":{"result":false,"reason":"car could not execute command: complete"}}
//
// and returns the car's reason when result is an explicit false. Anything else
// is not a refusal: result true, a body with no result (wake_up answers with
// the vehicle document), an empty body, or one that is not JSON. The HTTP
// status already said the request was accepted, and a verdict that cannot be
// read must not be reported as a no.
func refusal(body []byte) *refusedError {
	var out struct {
		Response struct {
			Result *bool  `json:"result"`
			Reason string `json:"reason"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &out); err != nil || out.Response.Result == nil || *out.Response.Result {
		return nil
	}
	reason := strings.TrimSpace(out.Response.Reason)
	for _, p := range refusalPrefixes {
		if rest, ok := strings.CutPrefix(reason, p); ok {
			reason = strings.TrimSpace(rest)
			break
		}
	}
	if reason == "" {
		reason = "no reason given"
	}
	return &refusedError{reason: reason}
}

// alreadyThere lists, per Tesla command, the refusals that mean the car is
// already in the state the command asks for. Those count as sent.
//
// The list is keyed by command because one word can mean opposite things:
// not_charging is the goal of charge_stop and a real failure of charge_start.
// Matching is exact, on the reason without the proxy's prefix. is_charging,
// not_charging, complete, requested and already_set are what other Fleet API
// clients (Home Assistant's tesla_fleet and teslemetry, evcc) see from cars and
// accept; the already_* pairs are the same statement for the other direction.
// Not listed on purpose: disconnected and no_power, where a charge was asked
// for and will not happen.
var alreadyThere = map[string][]string{
	"charge_start": {"is_charging", "already_started", "requested", "complete"},
	"charge_stop":  {"not_charging", "already_stopped"},
	"door_lock":    {"already_locked"},
	"door_unlock":  {"already_unlocked"},
}

// alreadySet is accepted for every command: the value asked for is the value
// the car holds (set_charge_limit at the current limit).
const alreadySet = "already_set"

// harmless reports whether a refusal of the named Tesla command leaves the car
// where the caller wanted it.
func (e *refusedError) harmless(command string) bool {
	return e.reason == alreadySet || slices.Contains(alreadyThere[command], e.reason)
}
