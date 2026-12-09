package replay

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

// expect is a fixture's ground truth, written from the car's real gear
// changes and the drives TeslaMate recorded, never from the gateway's output.
type expect struct {
	Note       string `json:"note"`
	VIN        string `json:"vin"`
	Driving    []span `json:"driving"`     // when the car was really driving
	ToleranceS int    `json:"tolerance_s"` // allowed lag at each edge of a span
}

type span struct {
	From time.Time `json:"from"`
	To   time.Time `json:"to"`
}

// TestRecordedDrives replays every testdata/*.jsonl and checks, second by
// second, that the gateway calls the car driving exactly when it was.
func TestRecordedDrives(t *testing.T) {
	files, _ := filepath.Glob("testdata/*.jsonl")
	if len(files) == 0 {
		t.Fatal("no recordings in testdata")
	}
	for _, f := range files {
		t.Run(strings.TrimSuffix(filepath.Base(f), ".jsonl"), func(t *testing.T) {
			evs := readFile(t, f)
			var ex expect
			b, err := os.ReadFile(strings.TrimSuffix(f, ".jsonl") + ".expect.json")
			if err != nil {
				t.Fatalf("every recording needs a .expect.json: %v", err)
			}
			if err := json.Unmarshal(b, &ex); err != nil {
				t.Fatal(err)
			}
			tol := time.Duration(ex.ToleranceS) * time.Second
			cfg := config.State{OnlineGraceSeconds: 300, StaleAfterSeconds: 660}
			p := NewPlayer(evs, ex.VIN)
			first, last := evs[0].T.Truncate(time.Second), evs[len(evs)-1].T
			bad := 0
			for at := first; !at.After(last.Add(3 * time.Minute)); at = at.Add(time.Second) {
				p.AdvanceTo(at)
				snap, _ := p.Store.Snapshot(ex.VIN)
				got := store.Derive(snap, cfg, at).Driving
				want, edge := ex.driving(at, tol)
				if got != want && !edge {
					if bad < 5 {
						t.Errorf("%s: driving = %v, want %v", at.Format("15:04:05"), got, want)
					}
					bad++
				}
			}
			if !p.Done() {
				t.Error("events left unapplied: the recording is not in time order")
			}
			if bad > 5 {
				t.Errorf("... %d seconds wrong in all", bad)
			}
		})
	}
}

// driving reports whether at falls in a span, and whether it is within tol of
// a span edge (where either answer is accepted).
func (e expect) driving(at time.Time, tol time.Duration) (in, edge bool) {
	for _, s := range e.Driving {
		if !at.Before(s.From) && at.Before(s.To) {
			in = true
		}
		for _, x := range []time.Time{s.From, s.To} {
			if d := at.Sub(x); d >= -tol && d <= tol {
				edge = true
			}
		}
	}
	return in, edge
}

func readFile(t *testing.T, path string) []Event {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	evs, err := Read(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) == 0 {
		t.Fatal("empty recording")
	}
	return evs
}

func TestReadRejectsABadLine(t *testing.T) {
	_, err := Read(strings.NewReader("{\"t\":\"2026-12-08T22:58:21Z\",\"vin\":\"V\",\"field\":\"Gear\",\"value\":\"P\"}\nnot json\n"))
	if err == nil || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("err = %v, want a line 2 error", err)
	}
}
