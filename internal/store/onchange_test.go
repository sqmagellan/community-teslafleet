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

	s.SetFieldAt("A", FieldSoc, 70.0, now)
	s.SetConnectivityAt("B", "online", now)
	if want := []string{"A", "B"}; !slices.Equal(got, want) {
		t.Fatalf("changes = %v, want %v (one per accepted update)", got, want)
	}

	// Late events and vehicles outside the allow-list must not notify.
	s.SetFieldAt("A", FieldSoc, 69.0, now.Add(-time.Minute))
	s.SetConnectivityAt("B", "offline", now.Add(-time.Second))
	s.SetFieldAt("STRANGER", FieldSoc, 50.0, now)
	s.SetConnectivityAt("STRANGER", "online", now.Add(time.Second))
	if len(got) != 2 {
		t.Errorf("changes = %v, want none for data the store rejected", got)
	}

	cancel()
	s.SetField("A", FieldSoc, 60.0)
	if len(got) != 2 {
		t.Errorf("called after cancel: %v", got)
	}
}
