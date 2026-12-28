package commands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/enroll"
	"github.com/LasseLegarth/community-teslafleet/internal/teslaoauth"
)

// vehicleSummary is the subset of GET /api/1/vehicles/{vin} we consume.
type vehicleSummary struct {
	DisplayName string `json:"display_name"`
	State       string `json:"state"` // online | asleep | offline
}

// vehicleDataEndpoints is the endpoint set requested from the real Fleet API.
// location_data is deliberately NOT requested: GPS comes from telemetry for free,
// and asking for it would make the call depend on a scope this seed does not need.
const vehicleDataEndpoints = "charge_state;climate_state;vehicle_config;vehicle_state;gui_settings;drive_state"

// VehicleData fetches the REAL Fleet API vehicle_data document for one VIN.
//
// This is the only paid Fleet API call in the gateway (about $0.002 a call). It
// exists because telemetry is delta-only: a field the car has not changed since
// enrollment is never sent at all, so slow-moving values (charge_limit_soc and
// sentry_mode before their first change, trim_badging, a parked odometer) are
// missing from the emulated document rather than merely stale. One real document
// seeds them, after which the stream keeps them current for free.
//
// It deliberately does NOT wake the car. Tesla answers 408 for a sleeping vehicle
// and that is returned as an error here, because waking a car to read it spends
// range on something a seed can simply wait for -- callers fetch opportunistically
// while the car is already online.
func (r *Relay) VehicleData(vin string) (map[string]any, error) {
	if r.fleetAPI == "" {
		return nil, fmt.Errorf("fleet_api_url not set")
	}
	if !urlSafeVIN(vin) {
		return nil, fmt.Errorf("malformed VIN")
	}
	tok, err := r.tm.Token()
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	// The endpoint list MUST be percent-encoded. Sent with literal semicolons,
	// Tesla reads only the first entry and silently returns a document containing
	// charge_state alone -- measured: every other section came back absent, which
	// looks exactly like a car that reports nothing rather than a malformed request.
	reqURL := fmt.Sprintf("%s/api/1/vehicles/%s/vehicle_data?endpoints=%s",
		r.fleetAPI, vin, url.QueryEscape(vehicleDataEndpoints))
	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := r.apiClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// A full vehicle_data document is far larger than the command responses this
	// client otherwise reads, so the cap is raised rather than reused -- truncating
	// it would produce a decode error that looks like an API fault.
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out struct {
		Response map[string]any `json:"response"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode: %w", err)
	}
	if out.Response == nil {
		return nil, fmt.Errorf("vehicle_data had no response object")
	}
	r.limits.recordLimits(vin, out.Response)
	return out.Response, nil
}

// TelemetryConfig returns the vehicle's ACTIVE fleet_telemetry_config as Tesla
// holds it, including the `synced` flag.
//
// Two reasons this is worth having. Tesla's own setup guide (fleet-telemetry
// README, step 12) says to poll it until `synced` is true, because an accepted
// POST only means the config was queued. And it is the ONLY backup of the
// config a car is running: nothing on this side records what was last pushed,
// so without reading it first, a bad enroll is unrecoverable. A wrong `ca`
// stops the car validating the telemetry server and there is nothing to restore.
//
// A GET is free; it is not a vehicle_data request and does not wake the car.
func (r *Relay) TelemetryConfig(vin string) (map[string]any, error) {
	return r.TelemetryConfigContext(context.Background(), vin)
}

// TelemetryConfigContext is TelemetryConfig with a context that cancels the
// request (the periodic config check stops with the gateway).
func (r *Relay) TelemetryConfigContext(ctx context.Context, vin string) (map[string]any, error) {
	if r.fleetAPI == "" {
		return nil, fmt.Errorf("fleet_api_url not set")
	}
	if !urlSafeVIN(vin) || (len(r.knownVINs) > 0 && !r.knownVINs[vin]) {
		return nil, fmt.Errorf("unknown VIN")
	}
	tok, err := r.tm.Token()
	if err != nil {
		return nil, fmt.Errorf("token: %w", err)
	}
	urlStr := fmt.Sprintf("%s/api/1/vehicles/%s/fleet_telemetry_config", r.fleetAPI, url.PathEscape(vin))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, urlStr, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := r.apiClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out map[string]any
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *Relay) getVehicleContext(ctx context.Context, vin string) (vehicleSummary, error) {
	var vs vehicleSummary
	if r.fleetAPI == "" {
		return vs, fmt.Errorf("fleet_api_url not set")
	}
	if !urlSafeVIN(vin) {
		return vs, fmt.Errorf("malformed VIN")
	}
	tok, err := r.tm.Token()
	if err != nil {
		return vs, fmt.Errorf("token: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/1/vehicles/%s", r.fleetAPI, vin), nil)
	if err != nil {
		return vs, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := r.apiClient.Do(req)
	if err != nil {
		return vs, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 16384))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return vs, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out struct {
		Response vehicleSummary `json:"response"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return vs, err
	}
	out.Response.DisplayName = strings.TrimSpace(out.Response.DisplayName)
	out.Response.State = strings.TrimSpace(out.Response.State)
	return out.Response, nil
}

// VehicleDisplayName fetches the car's owner-given name from the Fleet API.
// Does not wake the car. Returns "" if unavailable.
func (r *Relay) VehicleDisplayName(vin string) (string, error) {
	return r.VehicleDisplayNameContext(context.Background(), vin)
}

// VehicleDisplayNameContext fetches the car's owner-given name with ctx.
func (r *Relay) VehicleDisplayNameContext(ctx context.Context, vin string) (string, error) {
	vs, err := r.getVehicleContext(ctx, vin)
	if err != nil {
		return "", err
	}
	return vs.DisplayName, nil
}

// vehicleState returns the vehicle's top-level connectivity state
// ("online"/"asleep"/"offline") from the Fleet API. Does not wake the car.
func (r *Relay) vehicleState(ctx context.Context, vin string) (string, error) {
	vs, err := r.getVehicleContext(ctx, vin)
	if err != nil {
		return "", err
	}
	return vs.State, nil
}

// navigate sends a destination (address or "lat,lon") to the car. navigation_request
// is NOT end-to-end-signed, so it cannot go through the vehicle-command proxy. It is
// POSTed directly to the regional Fleet API with the OAuth token.
func (r *Relay) navigate(tr *cmdTrace, vin, destination string) error {
	destination = strings.TrimSpace(destination)
	if destination == "" {
		return fmt.Errorf("empty destination")
	}
	if r.fleetAPI == "" {
		return fmt.Errorf("commands.fleet_api_url not set, navigation unavailable")
	}
	tok, err := r.tracedToken(tr)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	body := map[string]any{
		"type":         "share_ext_content_raw",
		"locale":       "en-US",
		"timestamp_ms": strconv.FormatInt(time.Now().UnixMilli(), 10),
		"value":        map[string]any{"android.intent.extra.TEXT": destination},
	}
	b, _ := json.Marshal(body)
	urlStr := fmt.Sprintf("%s/api/1/vehicles/%s/command/navigation_request", r.fleetAPI, vin)
	req, err := http.NewRequest(http.MethodPost, urlStr, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	tr.attempts++
	start := time.Now()
	defer func() { tr.firstSend = time.Since(start) }()
	resp, err := r.apiClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	if no := refusal(rb); no != nil {
		return no
	}
	return nil
}

// EnrollResult captures Tesla's response to fleet_telemetry_config.
type EnrollResult = teslaoauth.EnrollResult

// Enroll pushes a fleet_telemetry_config to the vehicle-command proxy using the
// relay's own OAuth token (no contention with the command relay's token). payload
// is the raw fleet_telemetry_config JSON. A non-2xx response or a response with
// updated_vehicles == 0 is returned as an error.
func (r *Relay) Enroll(payload []byte) error {
	res, err := r.EnrollDetail(payload)
	if err != nil {
		return err
	}
	if res.Updated == nil {
		return fmt.Errorf("unrecognized enroll response: %s", res.Raw)
	}
	if *res.Updated == 0 {
		if sk := res.SkippedSummary(); len(sk) > 0 {
			return fmt.Errorf("updated 0 vehicles; skipped: %s", strings.Join(sk, ", "))
		}
		return fmt.Errorf("updated 0 vehicles")
	}
	return nil
}

// EnrollDetail pushes a fleet_telemetry_config and returns Tesla's parsed response.
func (r *Relay) EnrollDetail(payload []byte) (EnrollResult, error) {
	body, err := enrollBody(payload, r.vinList())
	if err != nil {
		return EnrollResult{}, err
	}
	tok, err := r.tm.Token()
	if err != nil {
		return EnrollResult{}, fmt.Errorf("token: %w", err)
	}
	res, err := teslaoauth.PostEnrollWithClient(r.client, r.proxy, tok, body)
	var httpErr *teslaoauth.HTTPStatusError
	if errors.As(err, &httpErr) {
		r.proxyHealth.note(nil)
	} else {
		r.proxyHealth.note(err)
	}
	if err != nil {
		return EnrollResult{}, err
	}
	return res, nil
}

// vinList returns the configured VINs in a stable order.
func (r *Relay) vinList() []string {
	out := make([]string, 0, len(r.knownVINs))
	for vin := range r.knownVINs {
		out = append(out, vin)
	}
	sort.Strings(out)
	return out
}

// enrollBody is enroll.Wrap with a relay-specific message for the no-VIN case.
func enrollBody(payload []byte, vins []string) ([]byte, error) {
	b, err := enroll.Wrap(payload, vins)
	if errors.Is(err, enroll.ErrNoVINs) {
		return nil, fmt.Errorf("enroll needs an explicit VIN list: set vehicles/TGW_VINS")
	}
	return b, err
}

// tracedToken gets an access token and adds the wait to tr.
func (r *Relay) tracedToken(tr *cmdTrace) (string, error) {
	start := time.Now()
	defer func() { tr.token += time.Since(start) }()
	return r.tm.Token()
}

// post is postTraced without an outcome log line to time.
func (r *Relay) post(urlStr string, body map[string]any) error {
	return r.postTraced(newTrace(0), urlStr, body)
}

// postTraced sends one request to the command proxy. A 2xx answer in which the
// car says result:false is a *refusedError.
func (r *Relay) postTraced(tr *cmdTrace, urlStr string, body map[string]any) error {
	tok, err := r.tracedToken(tr)
	if err != nil {
		return fmt.Errorf("token: %w", err)
	}
	var b []byte
	if body != nil {
		if b, err = json.Marshal(body); err != nil {
			return fmt.Errorf("marshal body: %w", err)
		}
	}
	var authRetried, rateRetried bool
	for {
		var buf io.Reader
		if b != nil {
			buf = bytes.NewReader(b)
		}
		req, err := http.NewRequest(http.MethodPost, urlStr, buf)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := r.client.Do(req)
		r.proxyHealth.note(err)
		if err != nil {
			return err
		}
		rb, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		// A 401 means the cached access token was revoked early; invalidate it
		// and refresh once so commands recover immediately instead of failing
		// for up to 8 hours.
		if resp.StatusCode == http.StatusUnauthorized && !authRetried {
			authRetried = true
			r.tm.InvalidateAccess(tok)
			if refreshed, terr := r.tracedToken(tr); terr == nil {
				tok = refreshed
				continue
			}
		}
		// A 429 means Tesla did not run the request, so one retry after the
		// delay it names cannot double-fire anything.
		if resp.StatusCode == http.StatusTooManyRequests && !rateRetried {
			if d, ok := retryDelay(resp.Header, rb); ok {
				rateRetried = true
				r.log.Info("rate limited by Tesla, retrying once", "after", d)
				time.Sleep(d)
				continue
			}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
		}
		if no := refusal(rb); no != nil {
			return no
		}
		return nil
	}
}

// maxRetryDelay is the longest 429 delay worth waiting out inside one
// command. A variable so tests can shrink it.
var maxRetryDelay = 10 * time.Second

var retryInRe = regexp.MustCompile(`(?i)retry in (\d+) seconds?`)

// retryDelay reads the delay from Retry-After, or from the "Retry in N
// seconds" text Tesla puts in the body. ok is false when neither is present
// or the delay is longer than maxRetryDelay.
func retryDelay(h http.Header, body []byte) (time.Duration, bool) {
	secs := -1
	if v, err := strconv.Atoi(strings.TrimSpace(h.Get("Retry-After"))); err == nil {
		secs = v
	} else if m := retryInRe.FindSubmatch(body); m != nil {
		secs, _ = strconv.Atoi(string(m[1]))
	}
	d := time.Duration(secs) * time.Second
	if secs < 0 || d > maxRetryDelay {
		return 0, false
	}
	return d, true
}
