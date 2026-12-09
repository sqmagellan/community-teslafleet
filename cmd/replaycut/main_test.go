package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCutAnonymizesAndDraftsSpans(t *testing.T) {
	dir := t.TempDir()
	in := filepath.Join(dir, "rec.jsonl")
	rec := strings.Join([]string{
		`{"t":"2026-12-09T15:00:00Z","vin":"REALVIN0000000001","field":"Gear","value":"ShiftStateD","created_at":"2026-12-09T15:00:00Z"}`,
		`{"t":"2026-12-09T15:00:01Z","vin":"REALVIN0000000001","field":"Location","value":{"latitude":40.5,"longitude":-100.25}}`,
		`{"t":"2026-12-09T15:00:02Z","vin":"OTHERVIN000000002","field":"Gear","value":"ShiftStateD"}`,
		`{"t":"2026-12-09T15:00:03Z","vin":"REALVIN0000000001","field":"VehicleName","value":"MyCar"}`,
		`{"t":"2026-12-09T15:00:04Z","vin":"REALVIN0000000001","field":"Location","value":{"latitude":40.6,"longitude":-100.25}}`,
		`{"t":"2026-12-09T15:00:05Z","vin":"REALVIN0000000001","field":"GpsHeading","value":271.5}`,
		`{"t":"2026-12-09T15:00:06Z","vin":"REALVIN0000000001","field":"LifetimeEnergyUsed","value":34774.7}`,
		`{"t":"2026-12-09T15:00:07Z","vin":"REALVIN0000000001","field":"Odometer","value":87654.25}`,
		`{"t":"2026-12-09T15:00:08Z","vin":"REALVIN0000000001","field":"Odometer","value":87654.75}`,
		`{"t":"2026-12-09T15:00:09Z","vin":"REALVIN0000000001","field":"Odometer","value":"87654.80"}`,
		`{"t":"2026-12-09T15:10:00Z","vin":"REALVIN0000000001","field":"Gear","value":"ShiftStateP"}`,
		`{"t":"2026-12-09T16:00:00Z","vin":"REALVIN0000000001","field":"Gear","value":"ShiftStateD"}`,
	}, "\n")
	if err := os.WriteFile(in, []byte(rec), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "cut")
	if err := run(in, "REALVIN0000000001", "2026-12-09T14:59:00Z", "2026-12-09T15:30:00Z", out); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(out + ".jsonl")
	got := string(b)
	for _, bad := range []string{"REALVIN", "OTHERVIN", "MyCar", "40.5", "40.6", "-100.25", "2026-12-09", "GpsHeading", "271.5", "34774.7", "87654"} {
		if strings.Contains(got, bad) {
			t.Errorf("cut still contains %q:\n%s", bad, got)
		}
	}
	if n := strings.Count(got, "\n"); n != 6 {
		t.Errorf("cut has %d lines, want 6 (this car, inside the window, identifying fields and a non-numeric odometer dropped)", n)
	}
	// The two real points are 11.1 km apart: the second fake one is 0.1 degree north.
	if !strings.Contains(got, `"latitude":37,"longitude":-122`) || !strings.Contains(got, `"latitude":37.09`) {
		t.Errorf("route not replaced by a line north from 37, -122 with the same step:\n%s", got)
	}
	// The odometer keeps its steps from a fake start.
	if !strings.Contains(got, `"value":10000,`) && !strings.Contains(got, `"value":10000}`) || !strings.Contains(got, `"value":10000.5`) {
		t.Errorf("odometer not rebased to 10000:\n%s", got)
	}
	ex, _ := os.ReadFile(out + ".expect.json")
	if !strings.Contains(string(ex), `"from": "2026-01-01T00:00:00Z"`) || !strings.Contains(string(ex), `"to": "2026-01-01T00:10:00Z"`) {
		t.Errorf("draft spans wrong:\n%s", ex)
	}
}
