// Package fleetapi emulates the subset of Tesla's Fleet API that TeslaMate polls,
// served from live telemetry state. TeslaMate points TESLA_API_HOST here, so all
// polling is local and free and never wakes the car.
package fleetapi

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/commands"
	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/registry"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
	"github.com/LasseLegarth/community-teslafleet/internal/vehicledata"
)

type Server struct {
	store      *store.Store
	cfg        *config.Config
	tmpls      map[string]*vehicledata.Template // by VIN
	byKey      map[string]config.Vehicle        // id-string and VIN -> vehicle
	relay      *commands.Relay                  // optional: for self-enroll (may be nil)
	enrollFile string                           // path to fleet_telemetry_config JSON
	ingest     IngestHealth                     // optional: telemetry link state (may be nil)

	// optional: per-car fleet_telemetry_config check (may be nil)
	telemetryCfg TelemetryConfigStatus

	log *slog.Logger
}

// IngestHealth is the slice of the telemetry consumer that readiness needs.
// An interface rather than a concrete type so fleetapi does not import ingest
// (and so tests can fake a dead link).
type IngestHealth interface {
	Connected() bool
}

// SetIngestHealth attaches the telemetry consumer so /healthz can report the
// ingest link. Optional: with no source attached, /healthz still reports store
// freshness but cannot distinguish "link down" from "fleet asleep", so it does
// not claim to.
func (s *Server) SetIngestHealth(h IngestHealth) { s.ingest = h }

// TelemetryConfigStatus reports the per-car fleet_telemetry_config check.
type TelemetryConfigStatus interface {
	Status() string
}

// SetTelemetryConfigStatus attaches the config check so /healthz reports it.
func (s *Server) SetTelemetryConfigStatus(t TelemetryConfigStatus) { s.telemetryCfg = t }

func NewServer(st *store.Store, cfg *config.Config, tmpls map[string]*vehicledata.Template, relay *commands.Relay, enrollFile string, log *slog.Logger) *Server {
	return &Server{
		store:      st,
		cfg:        cfg,
		tmpls:      tmpls,
		byKey:      config.VehiclesByKey(cfg),
		relay:      relay,
		enrollFile: enrollFile,
		log:        log,
	}
}

// Router wraps stdlib http.ServeMux with request logging while allowing
// additional routes (such as WSS) to be mounted before serving.
type Router struct {
	mux *http.ServeMux
	h   http.Handler
}

// Handle registers handler for pattern on the underlying ServeMux.
func (r *Router) Handle(pattern string, handler http.Handler) { r.mux.Handle(pattern, handler) }

// ServeHTTP dispatches through the logged router handler.
func (r *Router) ServeHTTP(w http.ResponseWriter, req *http.Request) { r.h.ServeHTTP(w, req) }

func (s *Server) Routes() *Router {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/1/products", s.handleProducts)
	mux.HandleFunc("GET /api/1/vehicles", s.handleProducts)
	mux.HandleFunc("GET /api/1/vehicles/{id}", s.handleVehicle)
	mux.HandleFunc("GET /api/1/vehicles/{id}/vehicle_data", s.handleVehicleData)
	mux.HandleFunc("POST /api/1/vehicles/{id}/wake_up", s.handleWake)
	// /admin/enroll makes a signed, billable Tesla call and rewrites the vehicle's
	// telemetry configuration, so it does not belong on the auth-less TeslaMate
	// router. Same gate and same token as /debug.
	mux.HandleFunc("POST /admin/enroll", func(w http.ResponseWriter, r *http.Request) {
		if !s.tokenRequired(w, r) {
			return
		}
		s.handleEnroll(w, r)
	})
	mux.HandleFunc("GET /debug/state", s.handleDebug)
	mux.HandleFunc("HEAD /debug/upstream/{vin}", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	})
	mux.HandleFunc("GET /debug/upstream/{vin}", s.handleUpstreamVehicleData)
	mux.HandleFunc("GET /debug/telemetry-config/{vin}", s.handleTelemetryConfig)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	return &Router{mux: mux, h: logRequests(s.log)(mux)}
}

func (s *Server) handleProducts(w http.ResponseWriter, _ *http.Request) {
	vehicles := s.effectiveVehicles()
	out := make([]map[string]any, 0, len(vehicles))
	for _, v := range vehicles {
		out = append(out, s.summary(v))
	}
	s.writeResponse(w, out)
}

func (s *Server) effectiveVehicles() []config.Vehicle {
	return registry.EffectiveVehicles(s.cfg, s.store)
}

func (s *Server) handleVehicle(w http.ResponseWriter, r *http.Request) {
	v, ok := s.lookup(r)
	if !ok {
		s.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	s.writeResponse(w, s.summary(v))
}

func (s *Server) handleWake(w http.ResponseWriter, r *http.Request) {
	v, ok := s.lookup(r)
	if !ok {
		s.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	sum := s.summary(v)
	sum["state"] = "online" // wake_up always reports the car coming online
	s.writeResponse(w, sum)
}

func (s *Server) handleVehicleData(w http.ResponseWriter, r *http.Request) {
	v, ok := s.lookup(r)
	if !ok {
		s.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	snap, _ := s.store.Snapshot(v.VIN)
	now := s.store.Now()
	d := store.Derive(snap, s.cfg.State, now)
	tmpl := s.tmpls[v.VIN]
	resp := vehicledata.Build(snap, d, v, tmpl, s.cfg.Units, now)
	s.writeResponse(w, resp)
}

// handleEnroll reads the configured fleet_telemetry_config JSON file and pushes it
// to the vehicle-command proxy via the command relay's own OAuth token.
func (s *Server) handleEnroll(w http.ResponseWriter, _ *http.Request) {
	if s.relay == nil {
		s.log.Warn("enroll requested but command relay is disabled")
		s.writeError(w, http.StatusServiceUnavailable, "command_relay_disabled")
		return
	}
	payload, err := os.ReadFile(s.enrollFile)
	if err != nil {
		s.log.Error("enroll read file failed", "path", s.enrollFile, "err", err)
		s.writeError(w, http.StatusInternalServerError, "enroll_file_unreadable")
		return
	}
	res, err := s.relay.EnrollDetail(payload)
	if err != nil {
		s.log.Error("enroll failed", "path", s.enrollFile, "err", err)
		s.writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	if res.Updated == nil {
		s.log.Warn("enroll returned unrecognized response", "path", s.enrollFile, "raw", res.Raw)
		s.writeError(w, http.StatusBadGateway, "unrecognized enroll response: "+res.Raw)
		return
	}
	if *res.Updated == 0 {
		msg := "updated 0 vehicles"
		if sk := res.SkippedSummary(); len(sk) > 0 {
			msg += "; skipped: " + strings.Join(sk, ", ")
		}
		s.log.Error("enroll skipped all vehicles", "path", s.enrollFile, "detail", msg)
		s.writeError(w, http.StatusBadGateway, msg)
		return
	}
	s.log.Info("enroll succeeded", "path", s.enrollFile, "updated", *res.Updated, "skipped", res.SkippedSummary())
	out := map[string]any{
		"enrolled":         true,
		"updated_vehicles": *res.Updated,
	}
	if len(res.Skipped) > 0 {
		out["skipped_vehicles"] = res.Skipped
	}
	s.writeResponse(w, out)
}

// Health is the readiness verdict served by /healthz.
type Health struct {
	Status string `json:"status"` // ok | degraded
	// IngestConnected is nil when no ingest source is attached: unknown is a
	// distinct answer from "down" and must not be reported as either.
	IngestConnected *bool `json:"ingest_connected"`
	// LastIngestUnix is 0 and LastIngestAgeS is -1 when nothing has ever been
	// ingested, so a caller can tell "never" from "just now".
	LastIngestUnix int64  `json:"last_ingest_unix"`
	LastIngestAgeS int64  `json:"last_ingest_age_s"`
	VehiclesOnline int    `json:"vehicles_online"`
	VehiclesKnown  int    `json:"vehicles_known"`
	VehiclesStale  int    `json:"vehicles_stale"`
	StaleAfterS    int    `json:"stale_after_s"`
	Reason         string `json:"reason,omitempty"`
	// CommandsCredential is "ok" or what is wrong with the command relay's
	// OAuth credential. Empty when commands are off. It does not change
	// Status: this probe answers "is telemetry flowing", and a bad credential
	// does not stop that.
	CommandsCredential string `json:"commands_credential,omitempty"`
	// CommandsProxy is "ok" once the vehicle-command proxy has answered over
	// TLS, or the last error reaching it. Empty when commands are off.
	CommandsProxy string `json:"commands_proxy,omitempty"`
	// TelemetryConfig is "ok" when every car still holds its
	// fleet_telemetry_config, else "<VIN tail>: <verdict>" per car (missing,
	// limit_reached, expired, ...). Empty before the first check or when the
	// check is off. Like the command fields it does not change Status: a car
	// without a config streams nothing, which this probe cannot tell from sleep.
	TelemetryConfig string `json:"telemetry_config,omitempty"`
}

// health computes readiness.
//
// The rule is: the ingest link must be up, AND if any vehicle is online it must
// have streamed something within stale_after_seconds. The second half has to be
// conditional, because a sleeping fleet streams nothing for hours and that is
// correct behaviour, not a fault — an unconditional freshness check would fail
// every night, and a check that ignores freshness misses the failure that
// actually happens (a faulted socket while the publisher keeps republishing
// stale values).
//
// A fleet with nothing online is therefore READY: there is no evidence of a
// problem, and the alternative -- staying unready until the first message --
// would leave the gateway permanently unready whenever it restarts while every
// car is asleep.
func (s *Server) health() Health {
	now := s.store.Now()
	h := Health{
		Status:         "ok",
		LastIngestAgeS: -1,
		StaleAfterS:    s.cfg.State.StaleAfterSeconds,
	}
	if s.relay != nil {
		h.CommandsCredential = s.relay.CredentialStatus()
		h.CommandsProxy = s.relay.ProxyStatus()
	}
	if s.telemetryCfg != nil {
		h.TelemetryConfig = s.telemetryCfg.Status()
	}
	if s.ingest != nil {
		connected := s.ingest.Connected()
		h.IngestConnected = &connected
	}
	if last := s.store.LastIngest(); !last.IsZero() {
		h.LastIngestUnix = last.Unix()
		h.LastIngestAgeS = int64(now.Sub(last).Seconds())
	}
	stale := int64(s.cfg.State.StaleAfterSeconds)
	// Freshness is per vehicle. LastIngest() is fleet-wide, so with two cars a
	// second one still streaming keeps it fresh and hides the first one's stall —
	// which is the exact failure this probe exists to catch.
	var staleVIN string
	for _, v := range s.effectiveVehicles() {
		h.VehiclesKnown++
		snap, _ := s.store.Snapshot(v.VIN)
		// Follow derived state rather than raw Connectivity alone: when
		// report_asleep_when_idle is on (e.g. Sentry keeping the modem up), an
		// idle car is intentionally asleep and should not trip a 503 stall.
		if store.Derive(snap, s.cfg.State, now).State != "online" {
			continue
		}
		h.VehiclesOnline++
		if stale <= 0 {
			continue
		}
		if snap.LastV.IsZero() || int64(now.Sub(snap.LastV).Seconds()) > stale {
			h.VehiclesStale++
			if staleVIN == "" {
				staleVIN = v.VIN
			}
		}
	}

	switch {
	case h.IngestConnected != nil && !*h.IngestConnected:
		h.Status = "degraded"
		h.Reason = "telemetry ingest link is not connected"
	case h.VehiclesOnline == 0:
		// Nothing is expected to be streaming.
	case stale <= 0:
		// Freshness threshold disabled by config; the link check is all we have.
	case h.VehiclesStale > 0:
		h.Status = "degraded"
		h.Reason = fmt.Sprintf("%d of %d online vehicle(s) have no telemetry within %ds (first: ...%s)",
			h.VehiclesStale, h.VehiclesOnline, stale, vinTail(staleVIN))
	}
	return h
}

func vinTail(vin string) string {
	if len(vin) <= 4 {
		return vin
	}
	return vin[len(vin)-4:]
}

// handleHealthz serves real readiness: 200 when ingest is demonstrably working
// (or legitimately quiet), 503 with a reason when it is not. It used to return a
// hard-coded "ok", which stayed green through a wedged ingest socket and so was
// worse than no probe at all -- anything built on it, including a container
// healthcheck, was guaranteed to miss the one failure that happens.
func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	h := s.health()
	code := http.StatusOK
	if h.Status != "ok" {
		code = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(h); err != nil {
		s.log.Warn("healthz encode failed", "err", err)
	}
}

// handleUpstreamVehicleData returns the REAL Fleet API vehicle_data document for
// one configured VIN, behind the same gate and the same token as /debug/state.
//
// Manual on purpose: every call costs about $0.002, so nothing in the gateway
// triggers it on a timer. It is here to seed the slow-moving values telemetry
// never resends, and to check the emulated document against ground truth -- the
// only way to confirm a mapping that was inferred from telemetry alone.
//
// The VIN must be one the gateway already knows: accepting an arbitrary VIN would
// turn a debug endpoint into a way to spend money against someone else's car.
// handleTelemetryConfig returns the vehicle's ACTIVE fleet_telemetry_config as
// Tesla holds it. Read this before /admin/enroll: it is the only record of what
// a car is currently running, and it carries the `synced` flag that says whether
// the last push has actually been adopted.
func (s *Server) handleTelemetryConfig(w http.ResponseWriter, r *http.Request) {
	if !s.debugAllowed(w, r) {
		return
	}
	if s.relay == nil {
		http.Error(w, "command relay is disabled", http.StatusServiceUnavailable)
		return
	}
	vin := r.PathValue("vin")
	known := false
	for _, v := range s.effectiveVehicles() {
		if v.VIN == vin {
			known = true
			break
		}
	}
	if !known {
		s.writeError(w, http.StatusNotFound, "not_found")
		return
	}
	cfg, err := s.relay.TelemetryConfig(vin)
	if err != nil {
		s.log.Error("telemetry config read failed", "vin", vin, "err", err)
		s.writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(cfg); err != nil {
		s.log.Warn("telemetry config encode failed", "err", err)
	}
}

func (s *Server) handleUpstreamVehicleData(w http.ResponseWriter, r *http.Request) {
	if !s.tokenRequired(w, r) {
		return
	}
	if s.relay == nil {
		http.Error(w, "command relay is disabled", http.StatusServiceUnavailable)
		return
	}
	vin := r.PathValue("vin")
	known := false
	for _, v := range s.effectiveVehicles() {
		if v.VIN == vin {
			known = true
			break
		}
	}
	if !known {
		http.Error(w, "unknown vehicle", http.StatusNotFound)
		return
	}
	// Warn level: a paid call deserves a log line that says so.
	s.log.Warn("making a PAID upstream vehicle_data call", "vin", vin, "remote_addr", r.RemoteAddr)
	doc, err := s.relay.VehicleData(vin)
	if err != nil {
		s.log.Warn("upstream vehicle_data failed", "vin", vin, "err", err)
		http.Error(w, "upstream vehicle_data failed", http.StatusBadGateway)
		return
	}
	// Written directly rather than through the shared response helpers: those are a
	// method on Server on one branch and a package function on another, and this
	// handler should not depend on which of them lands upstream first.
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"response": doc}); err != nil {
		s.log.Warn("upstream vehicle_data encode failed", "vin", vin, "err", err)
	}
}

// debugAllowed enforces the /debug/state gate, and reports whether the handler
// should continue. It has already written the response when it returns false.
//
// A disabled endpoint answers 404, not 403: a 403 confirms the endpoint exists
// and is worth attacking, and "not found" is also simply true of a route that is
// switched off.
//
// The token is accepted from a header only, never a query parameter. A query
// parameter would be written into this server's own request log — the line that
// exists to be safe to read — and into the logs of anything proxying it.
func (s *Server) debugAllowed(w http.ResponseWriter, r *http.Request) bool {
	if !s.cfg.Debug.StateEnabled {
		http.NotFound(w, r)
		return false
	}
	want := s.cfg.Debug.Token
	if want == "" {
		return true
	}
	got := r.Header.Get("X-Debug-Token")
	if got == "" {
		got = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	// Constant time: the comparison is against a shared secret, and a length or
	// prefix oracle is exactly what makes one guessable.
	if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
		s.log.Warn("rejected /debug/state request", "remote_addr", r.RemoteAddr, "had_token", got != "")
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	return true
}

// tokenRequired is debugAllowed for the two endpoints that spend money or
// change a car: /admin/enroll and /debug/upstream. An empty token opens
// /debug/state on purpose (fine behind a loopback bind), but it must not open
// these: anything that can reach the port could run them in a loop.
func (s *Server) tokenRequired(w http.ResponseWriter, r *http.Request) bool {
	if s.cfg.Debug.StateEnabled && s.cfg.Debug.Token == "" {
		s.log.Warn("refused a billable endpoint: debug.token is not set", "path", r.URL.Path, "remote_addr", r.RemoteAddr)
		http.Error(w, "set debug.token (TGW_DEBUG_TOKEN) to use this endpoint", http.StatusForbidden)
		return false
	}
	return s.debugAllowed(w, r)
}

func (s *Server) handleDebug(w http.ResponseWriter, r *http.Request) {
	if !s.debugAllowed(w, r) {
		return
	}
	now := s.store.Now()
	out := map[string]any{}
	for _, v := range s.effectiveVehicles() {
		snap, seen := s.store.Snapshot(v.VIN)
		d := store.Derive(snap, s.cfg.State, now)
		fields := map[string]any{}
		for name, fv := range snap.Fields {
			fields[name] = map[string]any{"value": fv.Value, "age_s": int(now.Sub(fv.UpdatedAt).Seconds()),
				"changed_age_s": int(now.Sub(fv.Since()).Seconds()), "count": fv.Count}
		}
		// Explicit last-ingest timestamp per vehicle. Without it, the only way to
		// tell whether this vehicle's state is still moving is to diff successive
		// /debug/state responses -- and that does not work, because every field
		// carries an age_s that ticks on its own, so a naive whole-object
		// comparison always reports a change even for a car that has been silent
		// for hours.
		var lastUnix, lastAge int64 = 0, -1
		if !snap.LastV.IsZero() {
			lastUnix = snap.LastV.Unix()
			lastAge = int64(now.Sub(snap.LastV).Seconds())
		}
		out[v.VIN] = map[string]any{
			"seen":              seen,
			"state":             d.State,
			"driving":           d.Driving,
			"charging":          d.Charging,
			"connectivity":      snap.Connectivity,
			"last_ingest_unix":  lastUnix,
			"last_ingest_age_s": lastAge,
			"field_count":       len(snap.Fields),
			"fields":            fields,
		}
	}
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		s.log.Warn("debug state encode failed", "err", err)
	}
}

func (s *Server) summary(v config.Vehicle) map[string]any {
	snap, _ := s.store.Snapshot(v.VIN)
	d := store.Derive(snap, s.cfg.State, s.store.Now())
	name := v.DisplayName
	if name == "" || name == v.VIN {
		name = "Tesla" // auto-discovered: TeslaMate shows a placeholder until renamed
	}
	return map[string]any{
		"id":               v.ID,
		"id_s":             v.IDString(),
		"user_id":          v.ID,
		"vehicle_id":       v.VehicleID,
		"vin":              v.VIN,
		"display_name":     name,
		"state":            d.State,
		"in_service":       false,
		"calendar_enabled": true,
		"api_version":      96,
		"option_codes":     "",
		"access_type":      "OWNER",
	}
}

func (s *Server) lookup(r *http.Request) (config.Vehicle, bool) {
	return registry.Lookup(r.PathValue("id"), s.byKey, s.cfg, s.store)
}

// writeResponse and writeError are methods rather than free functions purely so
// they can log. An encode failure cannot be reported to the client -- the status
// line is already on the wire -- so the only options are to log it or to lose
// it, and losing it means a client that received a truncated body while the
// gateway reported nothing at all. Two causes are real here: a client that
// disconnected mid-response (routine, and why this is Debug for the happy-path
// case) and a value in the store that will not marshal (a bug, and one that only
// shows up as TeslaMate quietly recording nothing).
func (s *Server) writeResponse(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]any{"response": payload}); err != nil {
		s.log.Warn("fleetapi response encode failed", "err", err)
	}
}

func (s *Server) writeError(w http.ResponseWriter, code int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(map[string]any{"response": nil, "error": msg, "error_description": ""}); err != nil {
		s.log.Warn("fleetapi error encode failed", "err", err, "for_error", msg)
	}
}

// sensitiveQueryParams are redacted before a request line is logged.
//
// This is not hypothetical: TeslaMate's legacy streaming client passes its
// access token as a query parameter, and Tesla's OAuth flow puts an
// authorization code in one. At debug level the raw query string therefore puts
// a live credential into a log file that outlives it and gets copied into bug
// reports. Redacting at the logging site — rather than telling operators not to
// enable debug — is what makes debug logging safe to ask for.
var sensitiveQueryParams = map[string]bool{
	"token":         true,
	"access_token":  true,
	"refresh_token": true,
	"id_token":      true,
	"code":          true,
	"client_secret": true,
	"password":      true,
	"secret":        true,
}

// redactQuery preserves the shape of a query string — which parameters were sent
// is the useful part when debugging — while replacing credential values.
//
// A query that will not parse is dropped entirely rather than logged raw: if it
// cannot be parsed it cannot be redacted, and the failure mode has to be losing
// debug detail, not leaking a token.
func redactQuery(raw string) string {
	if raw == "" {
		return ""
	}
	vals, err := url.ParseQuery(raw)
	if err != nil {
		return "<unparseable, redacted>"
	}
	for k, vs := range vals {
		if sensitiveQueryParams[strings.ToLower(k)] {
			for i := range vs {
				vs[i] = "<redacted>"
			}
		}
	}
	return vals.Encode()
}

func logRequests(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			next.ServeHTTP(w, r)
			log.Debug("fleetapi", "method", r.Method, "path", r.URL.Path, "query", redactQuery(r.URL.RawQuery), "dur_ms", time.Since(start).Milliseconds())
		})
	}
}
