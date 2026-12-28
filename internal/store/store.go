// Package store keeps the latest known telemetry state per vehicle (keyed by VIN),
// updated from the fleet-telemetry MQTT stream and read by the Fleet API emulator
// and the Home Assistant publisher.
package store

import (
	"reflect"
	"sync"
	"sync/atomic"
	"time"
)

// Telemetry field names as emitted by fleet-telemetry (topic .../v/<Field>).
const (
	FieldLocation        = "Location"
	FieldVehicleSpeed    = "VehicleSpeed"
	FieldGpsHeading      = "GpsHeading"
	FieldGear            = "Gear"
	FieldSoc             = "Soc"
	FieldOdometer        = "Odometer"
	FieldRatedRange      = "RatedRange"
	FieldEstBatteryRange = "EstBatteryRange"
	FieldACChargingPower = "ACChargingPower"
	FieldDCChargingPower = "DCChargingPower"
	// Optional/enriched fields (Phase 6) — handled if present.
	FieldBatteryLevel         = "BatteryLevel"
	FieldEnergyRemaining      = "EnergyRemaining"
	FieldLifetimeEnergyUsed   = "LifetimeEnergyUsed"
	FieldIdealBatteryRange    = "IdealBatteryRange"
	FieldChargeRate           = "ChargeRateMilePerHour"
	FieldInsideTemp           = "InsideTemp"
	FieldOutsideTemp          = "OutsideTemp"
	FieldIsClimateOn          = "HvacPower"
	FieldLocked               = "Locked"
	FieldSentryMode           = "SentryMode"
	FieldDoorState            = "DoorState"
	FieldWindowFd             = "FdWindow"
	FieldWindowFp             = "FpWindow"
	FieldWindowRd             = "RdWindow"
	FieldWindowRp             = "RpWindow"
	FieldChargeState          = "DetailedChargeState"
	FieldChargeStateRaw       = "ChargeState"
	FieldChargeLimitSoc       = "ChargeLimitSoc"
	FieldChargePortDoorOpen   = "ChargePortDoorOpen"
	FieldChargePortLatch      = "ChargePortLatch"
	FieldChargingCableType    = "ChargingCableType"
	FieldChargeEnergyIn       = "ACChargingEnergyIn"
	FieldDCChargingEnergyIn   = "DCChargingEnergyIn"
	FieldTimeToFullCharge     = "TimeToFullCharge"
	FieldChargerVoltage       = "ChargerVoltage"
	FieldChargeAmps           = "ChargeAmps"
	FieldChargeCurrentRequest = "ChargeCurrentRequest"
	FieldChargeCurrentReqMax  = "ChargeCurrentRequestMax"
	FieldChargerPhases        = "ChargerPhases"
	FieldCenterDisplay        = "CenterDisplay"
	FieldVersion              = "Version"
	FieldDriverSeatOccupied   = "DriverSeatOccupied"
	FieldLocatedAtHome        = "LocatedAtHome"
	FieldDestinationLocation  = "DestinationLocation"
	FieldOriginLocation       = "OriginLocation"
	FieldTpmsFL               = "TpmsPressureFl"
	FieldTpmsFR               = "TpmsPressureFr"
	FieldTpmsRL               = "TpmsPressureRl"
	FieldTpmsRR               = "TpmsPressureRr"
	FieldTpmsHardWarnings     = "TpmsHardWarnings"
	FieldTpmsSoftWarnings     = "TpmsSoftWarnings"
	FieldPackVoltage          = "PackVoltage"
	FieldPackCurrent          = "PackCurrent"
	FieldHvacLeftTempReq      = "HvacLeftTemperatureRequest"
	// Active-route fields (stream only while navigating).
	FieldMilesToArrival    = "MilesToArrival"
	FieldMinutesToArrival  = "MinutesToArrival"
	FieldEnergyAtArrival   = "ExpectedEnergyPercentAtTripArrival"
	FieldDestinationName   = "DestinationName"
	FieldRouteTrafficDelay = "RouteTrafficMinutesDelay"
)

// FieldValue is a decoded telemetry value plus when it arrived and how many
// times the field has been received since startup (drive-verification counter).
// SourceAt is when the car stamped the record (its createdAt); zero if the
// record carried none. ChangedAt is when the value last differed from the one
// held: a field the car re-sends unchanged (resend_interval_seconds) refreshes
// UpdatedAt but not ChangedAt. Zero in state persisted by an older build.
type FieldValue struct {
	Value           any
	UpdatedAt       time.Time
	SourceAt        time.Time
	ChangedAt       time.Time
	ChangedSourceAt time.Time `json:"changed_source_at,omitempty"`
	Count           int

	// restored marks a value loaded from the state file that the car has not
	// sent since. Not persisted. See Derive.
	restored bool
}

// Since returns when the held value took effect: ChangedAt, or UpdatedAt for a
// value persisted before ChangedAt existed.
func (f FieldValue) Since() time.Time {
	if f.ChangedAt.IsZero() {
		return f.UpdatedAt
	}
	return f.ChangedAt
}

// Ordering by the car's own timestamp has two guards against a car clock that
// steps or wakes up ahead (teslamotors/fleet-telemetry#386: initial wake
// bursts can carry createdAt 30 s to 5 min in the future before NTP syncs).
// MaxSourceSkew: a timestamp further ahead of the gateway's clock than this is
// not trusted or stored, so a wake spike cannot poison SourceAt and drop real
// updates. maxReorder: a reading more than this much older than the held one is
// taken in arrival order (a clock that stepped back).
const (
	MaxSourceSkew = 30 * time.Second
	maxReorder    = 10 * time.Minute
)

// Snapshot is an immutable copy of a vehicle's state at a point in time.
type Snapshot struct {
	VIN          string
	Fields       map[string]FieldValue
	Connectivity string
	ConnAt       time.Time
	LastV        time.Time
	// LastActivity is when any telemetry record last arrived for this vehicle,
	// including stale/dropped ones. Used for ingest liveness (/healthz) without
	// advancing the accepted observation timestamp (LastV).
	LastActivity time.Time
	// MovingAt is when VehicleSpeed last arrived at or above movingSpeed; zero
	// if it has not since this process started. See isDriving.
	MovingAt time.Time
	// MovingSourceAt is the car's own trusted timestamp for the qualifying
	// MovingAt reading (zero if missing or untrusted).
	MovingSourceAt time.Time
	// LastMove is when an accepted reading last changed Location or Odometer.
	// A value the car re-sends unchanged (resend_interval_seconds) refreshes
	// LastV but not LastMove, and neither does a change to any other field, so
	// a parked car's Gear heartbeat or cabin temperature cannot pass for a car
	// still on the move (isDriving). Zero until one of them changes after start.
	LastMove time.Time
	// Restored is true while every field came from the state file and the car
	// has sent nothing since this process started.
	Restored bool
}

// liveField returns a non-restored field's value (ignoring fields loaded from
// state.json that the car has not sent again since startup).
func (s Snapshot) liveField(name string) (FieldValue, bool) {
	fv, ok := s.Fields[name]
	return fv, ok && !fv.restored && fv.Value != nil
}

// liveNum returns a non-restored numeric field value as float64.
func (s Snapshot) liveNum(name string) (float64, bool) {
	fv, ok := s.Fields[name]
	if !ok || fv.restored {
		return 0, false
	}
	return ToFloat(fv.Value)
}

// Field returns a field's value. A field the car last reported as invalid
// (stored as a nil Value) counts as absent.
func (s Snapshot) Field(name string) (FieldValue, bool) {
	fv, ok := s.Fields[name]
	return fv, ok && fv.Value != nil
}

// Num returns a numeric field value as float64.
func (s Snapshot) Num(name string) (float64, bool) {
	if fv, ok := s.Fields[name]; ok {
		return ToFloat(fv.Value)
	}
	return 0, false
}

// Bool returns a boolean field value.
func (s Snapshot) Bool(name string) (bool, bool) {
	if fv, ok := s.Fields[name]; ok {
		return ToBool(fv.Value)
	}
	return false, false
}

// Str returns a field value as its string form ("" if absent or non-string-ish).
func (s Snapshot) Str(name string) string {
	if fv, ok := s.Fields[name]; ok {
		return asString(fv.Value)
	}
	return ""
}

// Location extracts lat/lng from the Location field. Returns 0,0,false on failure.
func (s Snapshot) Location() (lat, lng float64, ok bool) {
	return s.LocationField(FieldLocation)
}

// LocationField extracts lat/lng from any {latitude,longitude} dict field
// (Location, DestinationLocation, OriginLocation). Returns 0,0,false on failure.
func (s Snapshot) LocationField(name string) (lat, lng float64, ok bool) {
	fv, has := s.Fields[name]
	if !has {
		return 0, 0, false
	}
	m, isMap := fv.Value.(map[string]any)
	if !isMap {
		return 0, 0, false
	}
	la, laOk := ToFloat(m["latitude"])
	lo, loOk := ToFloat(m["longitude"])
	if !laOk || !loOk {
		return 0, 0, false
	}
	return la, lo, true
}

// BoolMap returns a dict field's bool sub-values (DoorState, TpmsHardWarnings,
// TpmsSoftWarnings). Returns nil if the field is absent or not a dict.
func (s Snapshot) BoolMap(name string) map[string]bool {
	fv, has := s.Fields[name]
	if !has {
		return nil
	}
	m, isMap := fv.Value.(map[string]any)
	if !isMap {
		return nil
	}
	out := make(map[string]bool, len(m))
	for k, v := range m {
		if b, ok := ToBool(v); ok {
			out[k] = b
		}
	}
	return out
}

// ChargerPower returns max(ACChargingPower, DCChargingPower) in kW, and whether
// either field was present.
func (s Snapshot) ChargerPower() (float64, bool) {
	var max float64
	var found bool
	for _, f := range []string{FieldACChargingPower, FieldDCChargingPower} {
		if v, ok := s.Num(f); ok {
			found = true
			if v > max {
				max = v
			}
		}
	}
	return max, found
}

// dcPowerFloor is the kW below which DCChargingPower is treated as not charging.
// A parked car reports a small non-zero trickle (0.099 kW observed) rather than a
// clean zero, so a plain > 0 test would misread idle as DC charging.
const dcPowerFloor = 1.0

func (s Snapshot) explicitNotCharging() bool {
	if v, ok := s.liveField(FieldChargeState); ok {
		switch ChargeStateString(v.Value) {
		case "Disconnected", "Complete", "NoPower", "Stopped":
			return true
		}
	}
	return false
}

// ChargeEnergyAdded returns the session energy counter in kWh for whichever cable
// is actually delivering power, and whether a counter was found.
//
// FieldChargeEnergyIn is the AC-only counter ("ACChargingEnergyIn"); reading it
// alone reported 0.00 kWh for every DC fast-charging session. The two counters do
// NOT both reset -- DCChargingEnergyIn was observed holding 14.34 kWh while the
// car sat DetailedChargeStateDisconnected -- so max(AC, DC) would let a stale DC
// value win during a later AC charge. Pick by active cable instead, and fall back
// to the AC counter when nothing is charging so idle behaviour is unchanged.
func (s Snapshot) ChargeEnergyAdded() (float64, bool) {
	if !s.explicitNotCharging() {
		if p, ok := s.Num(FieldDCChargingPower); ok && p >= dcPowerFloor {
			if v, ok := s.Num(FieldDCChargingEnergyIn); ok {
				return v, true
			}
		}
	}
	return s.Num(FieldChargeEnergyIn)
}

// FastChargerPresent reports whether DC fast charging is active. Telemetry has no
// FastChargerPresent field, so it is derived from DC power and DetailedChargeState.
func (s Snapshot) FastChargerPresent() (bool, bool) {
	p, ok := s.Num(FieldDCChargingPower)
	if !ok {
		return false, false
	}
	if s.explicitNotCharging() {
		return false, true
	}
	return p >= dcPowerFloor, true
}

type connState struct {
	online bool
	at     time.Time
}

type vehicle struct {
	mu             sync.RWMutex
	fields         map[string]FieldValue
	connectivity   string
	connAt         time.Time
	connSourceAt   time.Time
	conns          map[string]connState
	maxSourceAt    time.Time
	lastV          time.Time
	lastActivity   time.Time
	movingAt       time.Time
	movingSourceAt time.Time
	lastMove       time.Time
	lastGear       string // the last valid Gear ("P", "D", "R", "N"); see SetFieldAt
	restored       bool
}

// Store is the concurrency-safe in-memory state of all known vehicles.
type Store struct {
	mu       sync.RWMutex
	vehicles map[string]*vehicle
	now      func() time.Time
	gen      atomic.Uint64

	onChangeMu sync.RWMutex
	onChange   map[*func(vin string)]struct{}

	// allow restricts which VINs are accepted. When non-nil, only listed VINs are
	// stored (an explicit allow-list from config). When nil (no VINs configured),
	// every VIN seen on the stream is auto-registered — telemetry IS the source of
	// truth for which cars exist.
	allow map[string]bool
}

// Generation increments whenever accepted state changes, so periodic
// persistence can skip unchanged snapshots.
func (s *Store) Generation() uint64 { return s.gen.Load() }

// OnChange calls fn with the VIN after every accepted change, until cancel. fn
// runs on the ingest path, so it must return at once, and it must not call
// OnChange or cancel. It is not called again once cancel has returned.
func (s *Store) OnChange(fn func(vin string)) (cancel func()) {
	s.onChangeMu.Lock()
	defer s.onChangeMu.Unlock()
	if s.onChange == nil {
		s.onChange = map[*func(vin string)]struct{}{}
	}
	s.onChange[&fn] = struct{}{}
	return func() {
		s.onChangeMu.Lock()
		defer s.onChangeMu.Unlock()
		delete(s.onChange, &fn)
	}
}

// changed records an accepted change. No vehicle lock may be held.
func (s *Store) changed(vin string) {
	s.gen.Add(1)
	s.onChangeMu.RLock()
	defer s.onChangeMu.RUnlock()
	for fn := range s.onChange {
		(*fn)(vin)
	}
}

// New creates a Store pre-populated with the given VINs. Only pre-populated VINs
// are tracked: telemetry for unknown VINs is dropped (get() is then a pure RLock
// read on the hot path). Passing no VINs yields an empty store (used by tests).
func New(vins ...string) *Store {
	s := &Store{vehicles: map[string]*vehicle{}, now: time.Now}
	for _, vin := range vins {
		if vin != "" {
			if s.allow == nil {
				s.allow = map[string]bool{}
			}
			s.allow[vin] = true
			s.vehicles[vin] = &vehicle{fields: map[string]FieldValue{}}
		}
	}
	return s
}

// getOrCreate returns the vehicle for vin, creating it on first sight when no
// allow-list is configured (auto-discovery). Returns nil for an empty vin or a
// vin excluded by the allow-list.
func (s *Store) getOrCreate(vin string) *vehicle {
	if vin == "" {
		return nil
	}
	s.mu.RLock()
	v := s.vehicles[vin]
	s.mu.RUnlock()
	if v != nil {
		return v
	}
	if s.allow != nil && !s.allow[vin] {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if v = s.vehicles[vin]; v != nil { // re-check after upgrading the lock
		return v
	}
	v = &vehicle{fields: map[string]FieldValue{}}
	s.vehicles[vin] = v
	return v
}

// FieldUpdate is one field key/value pair inside a telemetry payload.
type FieldUpdate struct {
	Field string
	Value any
}

// SetField records the latest value of a telemetry field for a vehicle. The
// vehicle is auto-registered on first sight unless excluded by the allow-list.
func (s *Store) SetField(vin, field string, value any) {
	s.SetFieldAt(vin, field, value, time.Time{})
}

// SetFieldAt is SetField for a reading the car stamped at sourceAt (the
// telemetry record's createdAt). A reading older than the one already held for
// the field is dropped and SetFieldAt returns false.
func (s *Store) SetFieldAt(vin, field string, value any, sourceAt time.Time) bool {
	return s.SetFieldsAt(vin, []FieldUpdate{{Field: field, Value: value}}, sourceAt)[0]
}

// SetFieldsAt atomically records all field updates from one telemetry payload
// under a single vehicle lock and a single gateway receipt timestamp so fields
// in the same record never receive different wall-clock times. Returns a slice
// aligned with updates indicating which fields were kept (true) vs dropped as
// stale (false).
func (s *Store) SetFieldsAt(vin string, updates []FieldUpdate, sourceAt time.Time) []bool {
	kept := make([]bool, len(updates))
	v := s.getOrCreate(vin)
	if v == nil {
		for i := range kept {
			kept[i] = true // excluded by the allow-list: nothing held, nothing dropped
		}
		return kept
	}
	v.mu.Lock()
	now := s.now()
	v.lastActivity = now
	if !sourceAt.IsZero() && sourceAt.After(now.Add(MaxSourceSkew)) {
		sourceAt = time.Time{}
	}
	anyKept := false
	for i, u := range updates {
		prev := v.fields[u.Field]
		if !prev.SourceAt.IsZero() && prev.SourceAt.After(now.Add(MaxSourceSkew)) {
			prev.SourceAt = time.Time{}
		}
		if isStale(sourceAt, prev.SourceAt, now) {
			prev.Count++
			v.fields[u.Field] = prev
			continue
		}
		kept[i] = true
		anyKept = true
		effSourceAt := sourceAt
		if effSourceAt.IsZero() {
			effSourceAt = prev.SourceAt
		}
		if !effSourceAt.IsZero() && (v.maxSourceAt.IsZero() || effSourceAt.After(v.maxSourceAt)) {
			v.maxSourceAt = effSourceAt
		}
		changedAt := now
		changedSourceAt := sourceAt
		if !prev.UpdatedAt.IsZero() && sameValue(u.Field, prev.Value, u.Value) {
			changedAt = prev.Since()
			changedSourceAt = prev.ChangedSourceAt
		} else if u.Field == FieldGear && !prev.UpdatedAt.IsZero() && (GearString(u.Value) == "" || GearString(u.Value) == v.lastGear) {
			// An invalid Gear (the car shutting down after a park, or a gear it
			// cannot read) is not a shift, and neither is the same gear coming
			// back after one: keep when the last valid gear took effect. isDriving
			// then still sees a P taken after the last moving speed, and a stuck P
			// that goes invalid and is re-sent mid-drive does not end the drive.
			changedAt = prev.Since()
			changedSourceAt = prev.ChangedSourceAt
		} else if u.Field == FieldLocation || u.Field == FieldOdometer {
			v.lastMove = now
		}
		v.fields[u.Field] = FieldValue{
			Value:           u.Value,
			UpdatedAt:       now,
			SourceAt:        effSourceAt,
			ChangedAt:       changedAt,
			ChangedSourceAt: changedSourceAt,
			Count:           prev.Count + 1,
		}
		if u.Field == FieldGear {
			if gs := GearString(u.Value); gs != "" {
				v.lastGear = gs
			}
		}
		if u.Field == FieldVehicleSpeed {
			if sp, ok := ToFloat(u.Value); ok && sp >= movingSpeed {
				v.movingAt = now
				v.movingSourceAt = sourceAt
			}
		}
	}
	if anyKept {
		v.lastV = now
		v.restored = false
	}
	v.mu.Unlock()
	if anyKept {
		s.changed(vin)
	}
	return kept
}

// sameValue reports whether a reading repeats the held value. Gear compares
// by meaning ("P", "ShiftStateP" and the proto enum 2 are all P), so a change
// of representation is not taken for a shift.
func sameValue(field string, a, b any) bool {
	if field == FieldGear {
		if ga, gb := GearString(a), GearString(b); ga != "" || gb != "" {
			return ga == gb
		}
	}
	return reflect.DeepEqual(a, b)
}

// isStale reports whether a reading the car stamped at src is older than the
// held one (stamped at held) and should be dropped. See SetFieldAt.
func isStale(src, held, now time.Time) bool {
	if src.IsZero() || held.IsZero() || !src.Before(held) {
		return false
	}
	return !held.After(now.Add(MaxSourceSkew)) && held.Sub(src) <= maxReorder
}

// SetConnectivity records the latest connectivity status (online/offline/reconnect).
// The vehicle is auto-registered on first sight unless excluded by the allow-list.
func (s *Store) SetConnectivity(vin, status string) {
	s.SetConnectivityAt(vin, status, time.Time{})
}

// SetConnectivityAt records connectivity with the event timestamp when available.
func (s *Store) SetConnectivityAt(vin, status string, sourceAt time.Time) {
	s.SetConnectivityWithID(vin, status, sourceAt, "")
}

// SetConnectivityWithID records connectivity keyed by fleet-telemetry's
// connectionId. A car switching networks can hold two sockets at once; an
// offline event for one socket does not mark the car offline while another
// live connectionId remains active.
func (s *Store) SetConnectivityWithID(vin, status string, sourceAt time.Time, connID string) {
	v := s.getOrCreate(vin)
	if v == nil {
		return
	}
	now := s.now()
	v.mu.Lock()
	if !sourceAt.IsZero() && sourceAt.After(now.Add(MaxSourceSkew)) {
		sourceAt = time.Time{}
	}
	if connID != "" {
		cs := v.conns[connID]
		if !sourceAt.IsZero() && !cs.at.IsZero() && sourceAt.Before(cs.at) {
			v.mu.Unlock()
			return
		}
		if v.conns == nil {
			v.conns = map[string]connState{}
		}
		ts := cs.at
		if !sourceAt.IsZero() && (ts.IsZero() || sourceAt.After(ts)) {
			ts = sourceAt
		}
		v.conns[connID] = connState{online: status == "online", at: ts}
		if len(v.conns) > 32 {
			for k, c := range v.conns {
				if !c.online && k != connID {
					delete(v.conns, k)
				}
			}
		}
		anyOnline := false
		for _, c := range v.conns {
			if c.online {
				anyOnline = true
				break
			}
		}
		if status == "offline" && anyOnline {
			v.mu.Unlock()
			return
		}
		if status == "offline" && !sourceAt.IsZero() && !v.maxSourceAt.IsZero() &&
			sourceAt.Before(v.maxSourceAt) && v.maxSourceAt.Sub(sourceAt) <= maxReorder {
			v.mu.Unlock()
			return
		}
	} else if status == "offline" && !sourceAt.IsZero() {
		if (!v.maxSourceAt.IsZero() && sourceAt.Before(v.maxSourceAt) && v.maxSourceAt.Sub(sourceAt) <= maxReorder) ||
			(!v.connSourceAt.IsZero() && sourceAt.Before(v.connSourceAt) && v.connSourceAt.Sub(sourceAt) <= maxReorder) {
			v.mu.Unlock()
			return
		}
	}
	v.connectivity = status
	v.connAt = now
	if !sourceAt.IsZero() && (v.connSourceAt.IsZero() || sourceAt.After(v.connSourceAt)) {
		v.connSourceAt = sourceAt
	}
	v.mu.Unlock()
	s.changed(vin)
}

// ResetConnectivityOnReconnect clears tracked connection IDs across all vehicles
// after a ZMQ reconnect so a missed DISCONNECTED event cannot pin a car online.
func (s *Store) ResetConnectivityOnReconnect() {
	s.mu.RLock()
	vehicles := make([]*vehicle, 0, len(s.vehicles))
	for _, v := range s.vehicles {
		vehicles = append(vehicles, v)
	}
	s.mu.RUnlock()
	for _, v := range vehicles {
		v.mu.Lock()
		clear(v.conns)
		v.mu.Unlock()
	}
}

// Snapshot returns a deep-ish copy of a vehicle's current state.
func (s *Store) Snapshot(vin string) (Snapshot, bool) {
	s.mu.RLock()
	v := s.vehicles[vin]
	s.mu.RUnlock()
	if v == nil {
		return Snapshot{VIN: vin, Fields: map[string]FieldValue{}}, false
	}
	v.mu.RLock()
	defer v.mu.RUnlock()
	fields := make(map[string]FieldValue, len(v.fields))
	for k, val := range v.fields {
		fields[k] = val
	}
	return Snapshot{
		VIN:            vin,
		Fields:         fields,
		Connectivity:   v.connectivity,
		ConnAt:         v.connAt,
		LastV:          v.lastV,
		LastActivity:   v.lastActivity,
		MovingAt:       v.movingAt,
		MovingSourceAt: v.movingSourceAt,
		LastMove:       v.lastMove,
		Restored:       v.restored,
	}, true
}

// VINs returns all VINs seen so far.
func (s *Store) VINs() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.vehicles))
	for vin := range s.vehicles {
		out = append(out, vin)
	}
	return out
}

// Now returns the store's clock (overridable in tests).
func (s *Store) Now() time.Time { return s.now() }

// SetClock replaces the store's clock. It is a test seam, not runtime
// reconfiguration: staleness, sleep detection and readiness are all pure
// functions of elapsed time, and asserting them against the wall clock means
// either sleeping in tests or accepting flakes. Call it before the store is
// shared with other goroutines.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// LastIngest returns the most recent moment ANY vehicle received a telemetry
// field, or the zero time if nothing has ever been ingested.
//
// This is the number a health check needs. Per-vehicle silence is normal and
// expected — a sleeping car streams nothing for hours — but silence across the
// whole fleet while a car is awake means ingest has stopped, which is otherwise
// invisible: the MQTT publisher runs off a ticker and keeps republishing the
// in-memory store at full rate, so message flow proves nothing about ingest.
func (s *Store) LastIngest() time.Time {
	// Copy the vehicle pointers under the store lock, then read each vehicle
	// under its own lock, so the two locks are never held at the same time.
	s.mu.RLock()
	vehicles := make([]*vehicle, 0, len(s.vehicles))
	for _, v := range s.vehicles {
		vehicles = append(vehicles, v)
	}
	s.mu.RUnlock()

	var last time.Time
	for _, v := range vehicles {
		v.mu.RLock()
		t := v.lastActivity
		if t.IsZero() {
			t = v.lastV
		}
		if t.After(last) {
			last = t
		}
		v.mu.RUnlock()
	}
	return last
}
