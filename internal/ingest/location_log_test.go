package ingest

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/store"
)

func TestCoordinatesStayOutOfLogs(t *testing.T) {
	var logs bytes.Buffer
	st := store.New("VIN1")
	st.SetClock(func() time.Time { return time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC) })
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	c := &Consumer{store: st, log: log, seenVINs: map[string]bool{}}
	for _, field := range []string{store.FieldLocation, store.FieldOriginLocation, store.FieldDestinationLocation} {
		for _, second := range []int{2, 1} {
			logs.Reset()
			c.handleV([]byte(fmt.Sprintf(`{"vin":"VIN1","createdAt":"2026-01-01T00:59:0%dZ","data":[{"key":"%s","value":{"locationValue":{"latitude":12.34567,"longitude":45.67891}}}]}`, second, field)))
			s := logs.String()
			if !strings.Contains(s, field) || strings.Contains(s, "12.34567") || strings.Contains(s, "45.67891") {
				t.Errorf("%s at second %d: expected field name without coordinates, got %s", field, second, s)
			}
			if second == 1 && !strings.Contains(s, "older than held values dropped") {
				t.Errorf("%s did not exercise stale reading log", field)
			}
		}
		snap, _ := st.Snapshot("VIN1")
		if lat, lon, ok := snap.LocationField(field); !ok || lat != 12.34567 || lon != 45.67891 {
			t.Errorf("%s missing from vehicle state", field)
		}
	}
}
