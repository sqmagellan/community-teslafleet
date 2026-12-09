package store

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// persistedVehicle is the on-disk form of one vehicle's last-known state.
type persistedVehicle struct {
	Fields       map[string]FieldValue `json:"fields"`
	Connectivity string                `json:"connectivity,omitempty"`
	ConnAt       time.Time             `json:"conn_at,omitempty"`
	LastV        time.Time             `json:"last_v,omitempty"`
}

type persistedState struct {
	Vehicles map[string]persistedVehicle `json:"vehicles"`
}

// Save atomically writes the store's current field values to path. A no-op for
// an empty path. Field values round-trip through JSON as float64/string/bool/
// map — the same shapes the ingest produces — so restored fields behave
// identically to freshly-streamed ones.
func (s *Store) Save(path string) error {
	if path == "" {
		return nil
	}
	ps := persistedState{Vehicles: map[string]persistedVehicle{}}
	for _, vin := range s.VINs() {
		snap, ok := s.Snapshot(vin)
		if !ok || len(snap.Fields) == 0 {
			continue // nothing worth persisting yet
		}
		ps.Vehicles[vin] = persistedVehicle{
			Fields:       snap.Fields,
			Connectivity: snap.Connectivity,
			ConnAt:       snap.ConnAt,
			LastV:        snap.LastV,
		}
	}
	data, err := json.Marshal(ps)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	_ = os.Chmod(tmp, 0o600)
	return os.Rename(tmp, path) // atomic replace
}

// Load restores field values previously written by Save, merging them into the
// store. VINs excluded by the allow-list are skipped. A missing file is not an
// error (first run). Returns the number of vehicles restored.
func (s *Store) Load(path string) (int, error) {
	if path == "" {
		return 0, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	var ps persistedState
	if err := json.Unmarshal(data, &ps); err != nil {
		return 0, err
	}
	n := 0
	for vin, pv := range ps.Vehicles {
		v := s.getOrCreate(vin)
		if v == nil {
			continue // excluded by allow-list
		}
		v.mu.Lock()
		now := s.now()
		for name, fv := range pv.Fields {
			// A gear other than P is only true while the car is streaming. HA
			// and TeslaMate read the field directly, so a restored D would
			// show a parked car in gear until its next drive.
			if name == FieldGear && GearString(fv.Value) != "P" {
				continue
			}
			// Drop any future SourceAt persisted by an earlier build.
			if !fv.SourceAt.IsZero() && fv.SourceAt.After(now.Add(MaxSourceSkew)) {
				fv.SourceAt = time.Time{}
			}
			fv.restored = true
			if name == FieldGear {
				v.lastGear = GearString(fv.Value)
			}
			v.fields[name] = fv
		}
		v.restored = len(pv.Fields) > 0
		// Restore LastV/connectivity so Derive still reports the car as
		// asleep/offline after a restart (the timestamps are old on purpose).
		//
		// "online" is deliberately NOT restored: it describes the previous
		// process's live link, and Derive trusts it unconditionally. Restoring it
		// pins a car that went to sleep during the downtime permanently online,
		// with no event able to clear it, because a sleeping car sends nothing.
		if pv.Connectivity != "" && pv.Connectivity != "online" {
			v.connectivity = pv.Connectivity
			v.connAt = pv.ConnAt
		}
		if !pv.LastV.IsZero() {
			v.lastV = pv.LastV
		}
		v.mu.Unlock()
		n++
	}
	return n, nil
}

// Persist periodically saves the store to path until ctx is cancelled, then
// saves once more on the way out. Runs in its own goroutine. A no-op for an
// empty path or non-positive interval.
func (s *Store) Persist(ctx context.Context, path string, interval time.Duration, log *slog.Logger) {
	if path == "" || interval <= 0 {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	lastGen := s.Generation()
	savedOnce := false
	saveIfChanged := func(force bool) {
		g := s.Generation()
		if !force && savedOnce && g == lastGen {
			return
		}
		if err := s.Save(path); err != nil {
			if force {
				log.Warn("state snapshot save failed on shutdown", "path", path, "err", err)
			} else {
				log.Warn("state snapshot save failed", "path", path, "err", err)
			}
			return
		}
		lastGen = g
		savedOnce = true
	}
	for {
		select {
		case <-ctx.Done():
			saveIfChanged(true)
			return
		case <-t.C:
			saveIfChanged(false)
		}
	}
}
