// Package registry shares vehicle enumeration, lookup, and VIN model naming
// across Fleet API, WSS, and Home Assistant discovery.
package registry

import (
	"strconv"

	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
	"github.com/LasseLegarth/community-teslafleet/internal/vin"
)

// EffectiveVehicles returns the configured vehicles plus an auto-discovered
// config.Vehicle for any VIN seen on the telemetry store that is not configured.
func EffectiveVehicles(cfg *config.Config, st *store.Store) []config.Vehicle {
	var configured []config.Vehicle
	if cfg != nil {
		configured = cfg.Vehicles
	}
	out := make([]config.Vehicle, 0, len(configured))
	inCfg := make(map[string]bool, len(configured))
	for _, v := range configured {
		out = append(out, v)
		inCfg[v.VIN] = true
	}
	if st == nil {
		return out
	}
	for _, v := range st.VINs() {
		if !inCfg[v] {
			out = append(out, config.AutoVehicle(v))
		}
	}
	return out
}

// Lookup resolves a vehicle identifier (VIN, id, or vehicle_id) against the
// precomputed configured map first, then falls back to auto-discovered VINs.
func Lookup(id string, byKey map[string]config.Vehicle, cfg *config.Config, st *store.Store) (config.Vehicle, bool) {
	if v, ok := byKey[id]; ok {
		return v, true
	}
	for _, v := range EffectiveVehicles(cfg, st) {
		if id == v.VIN || id == v.IDString() || id == strconv.FormatInt(v.VehicleID, 10) {
			return v, true
		}
	}
	return config.Vehicle{}, false
}

// ModelName returns the human-readable Tesla model name for a VIN, defaulting
// to "Tesla" when unrecognized.
func ModelName(rawVIN string) string {
	if info := vin.Decode(rawVIN); info.ModelName != "" {
		return info.ModelName
	}
	if len(rawVIN) >= 4 {
		switch rawVIN[3] {
		case 'S':
			return "Model S"
		case '3':
			return "Model 3"
		case 'X':
			return "Model X"
		case 'Y':
			return "Model Y"
		case 'C':
			return "Cybertruck"
		case 'R':
			return "Roadster"
		}
	}
	return "Tesla"
}
