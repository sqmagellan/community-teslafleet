package store

import (
	"slices"
	"testing"
	"time"
)

func TestOnChange(t *testing.T) {
	s := New("A", "B")
	var got []string
	cancel := s.OnChange(func(vin string) {
		s.Snapshot(vin) // the change must be readable without a deadlock
		got = append(got, vin)
	})
	now := time.Now()

	s.SetFieldsAt("A", []FieldUpdate{{Field: FieldSoc, Value: 70.0}, {Field: FieldGear, Value: "P"}}, now)
	s.SetConnectivityWithID("B", "online", now, "c1")
	if want := []string{"A", "B"}; !slices.Equal(got, want) {
		t.Fatalf("changes = %v, want %v (one per record)", got, want)
	}

	s.SetFieldAt("A", FieldSoc, 69.0, now.Add(-time.Minute))                 // late: dropped
	s.SetConnectivityWithID("B", "offline", now.Add(-time.Second), "c1")     // late: dropped
	s.SetFieldAt("STRANGER", FieldSoc, 50.0, now)                            // not on the allow-list
	s.SetConnectivityWithID("STRANGER", "online", now.Add(time.Second), "c") // not on the allow-list
	if len(got) != 2 {
		t.Errorf("changes = %v, want none for data the store rejected", got)
	}

	cancel()
	s.SetField("A", FieldSoc, 60.0)
	if len(got) != 2 {
		t.Errorf("called after cancel: %v", got)
	}
}
