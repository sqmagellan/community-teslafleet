// Command replaycut cuts one car's time window out of a gateway recording
// (recording.path, JSONL) into a replay fixture for internal/replay, with
// what could identify the car, a person or a place taken out: the VIN becomes
// a synthetic one, times move so the cut starts at 2026-01-01T00:00:00Z, the
// route becomes a straight line north from 37.0, -122.0 with the same step
// distances (an unchanged position stays unchanged), the odometer starts at
// 10000 and keeps its steps, and navigation, name, heading and lifetime energy
// fields are dropped. It prints the gear timeline to stderr and writes a draft
// .expect.json whose driving spans run from each D, R or N to the next P. Check the spans against the drives
// TeslaMate recorded before committing: the draft is a starting point, not
// ground truth.
//
//	go run ./cmd/replaycut -in /data/telemetry.jsonl -vin <VIN> \
//	    -from 2026-12-09T15:00:00Z -to 2026-12-09T15:40:00Z \
//	    -out internal/replay/testdata/<name>
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

const (
	fakeVIN      = "5YJ3TESTVIN000001"
	fakeOdometer = 10000.0 // miles at the first Odometer reading of a cut
)

// epoch is where every cut starts.
var epoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// identifying reports fields that name the car or reveal places: navigation
// (destination, origin, route, arrival), names, the heading (with the step
// distances it would redraw the route) and the lifetime energy counter.
func identifying(field string) bool {
	switch field {
	case "Version", "GpsHeading", "LifetimeEnergyUsed":
		return true
	}
	for _, s := range []string{"Destination", "Origin", "Route", "Arrival", "LocatedAt", "Name"} {
		if strings.Contains(field, s) {
			return true
		}
	}
	return false
}

// meters is the great-circle distance between two points.
func meters(lat1, lng1, lat2, lng2 float64) float64 {
	const r = 6371000.0
	p1, p2 := lat1*math.Pi/180, lat2*math.Pi/180
	dp, dl := (lat2-lat1)*math.Pi/180, (lng2-lng1)*math.Pi/180
	a := math.Sin(dp/2)*math.Sin(dp/2) + math.Cos(p1)*math.Cos(p2)*math.Sin(dl/2)*math.Sin(dl/2)
	return 2 * r * math.Asin(math.Sqrt(a))
}

func main() {
	in := flag.String("in", "", "recording (JSONL)")
	vin := flag.String("vin", "", "VIN to cut")
	from := flag.String("from", "", "start, RFC 3339")
	to := flag.String("to", "", "end, RFC 3339")
	out := flag.String("out", "", "output path without extension")
	flag.Parse()
	if err := run(*in, *vin, *from, *to, *out); err != nil {
		fmt.Fprintln(os.Stderr, "replaycut:", err)
		os.Exit(1)
	}
}

func run(in, vin, fromS, toS, out string) error {
	if in == "" || vin == "" || fromS == "" || toS == "" || out == "" {
		return fmt.Errorf("-in, -vin, -from, -to and -out are required")
	}
	from, err := time.Parse(time.RFC3339, fromS)
	if err != nil {
		return err
	}
	to, err := time.Parse(time.RFC3339, toS)
	if err != nil {
		return err
	}
	f, err := os.Open(in)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	var lines []map[string]any
	var shift time.Duration
	var realLat, realLng, fakeLat, odoShift float64
	started, located, metered := false, false, false
	malformed, leaked := 0, 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	for sc.Scan() {
		var l map[string]any
		if json.Unmarshal(sc.Bytes(), &l) != nil {
			malformed++
			continue
		}
		if l["vin"] != vin {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, fmt.Sprint(l["t"]))
		if err != nil {
			malformed++
			continue
		}
		if t.Before(from) || t.After(to) {
			continue
		}
		field, _ := l["field"].(string)
		if identifying(field) {
			continue
		}
		if !started {
			shift, started = epoch.Sub(t), true
		}
		l["t"] = t.Add(shift).Format(time.RFC3339Nano)
		if c, ok := l["created_at"].(string); ok && c != "" {
			if ct, err := time.Parse(time.RFC3339Nano, c); err == nil {
				l["created_at"] = ct.Add(shift).Format(time.RFC3339Nano)
			} else {
				delete(l, "created_at")
			}
		}
		if m, ok := l["value"].(map[string]any); ok {
			lat, okA := m["latitude"].(float64)
			lng, okB := m["longitude"].(float64)
			if okA && okB {
				if located {
					fakeLat += meters(realLat, realLng, lat, lng) / 111320.0
				} else {
					fakeLat, located = 37.0, true
				}
				realLat, realLng = lat, lng
				m["latitude"], m["longitude"] = math.Round(fakeLat*1e6)/1e6, -122.0
			}
		}
		if field == "Odometer" {
			v, ok := l["value"].(float64)
			if !ok {
				continue // cannot be rebased, so it would keep the real mileage
			}
			if !metered {
				odoShift, metered = fakeOdometer-v, true
			}
			l["value"] = math.Round((v+odoShift)*1e4) / 1e4
		}
		l["vin"] = fakeVIN
		if j, _ := json.Marshal(l); strings.Contains(string(j), vin) {
			leaked++
			continue
		}
		lines = append(lines, l)
	}
	if err := sc.Err(); err != nil {
		return err
	}
	if len(lines) == 0 {
		return fmt.Errorf("no lines for that VIN in that window")
	}

	var b strings.Builder
	type span struct {
		From string `json:"from"`
		To   string `json:"to"`
	}
	var spans []span
	open := ""
	for _, l := range lines {
		j, _ := json.Marshal(l)
		b.Write(j)
		b.WriteByte('\n')
		if l["field"] != store.FieldGear || l["dropped"] == true {
			continue
		}
		g := store.GearString(l["value"])
		t := fmt.Sprint(l["t"])
		fmt.Fprintf(os.Stderr, "%s Gear %v -> %q\n", t, l["value"], g)
		switch {
		case (g == "D" || g == "R" || g == "N") && open == "":
			open = t
		case g == "P" && open != "":
			spans = append(spans, span{open, t})
			open = ""
		}
	}
	if open != "" {
		spans = append(spans, span{open, fmt.Sprint(lines[len(lines)-1]["t"])})
	}
	if err := os.WriteFile(out+".jsonl", []byte(b.String()), 0o644); err != nil {
		return err
	}
	ex, _ := json.MarshalIndent(map[string]any{
		"note":        "DRAFT from the gear timeline (a span still open at the end closes at the last line): check every span against the drives TeslaMate recorded, then replace this note with where the recording came from.",
		"vin":         fakeVIN,
		"driving":     spans,
		"tolerance_s": 2,
	}, "", "  ")
	if err := os.WriteFile(out+".expect.json", append(ex, '\n'), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "wrote %d lines, %d driving span(s); skipped %d malformed and %d that still named the VIN\n", len(lines), len(spans), malformed, leaked)
	return nil
}
