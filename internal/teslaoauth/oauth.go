// Package teslaoauth owns Tesla OAuth token refresh/rotation, partner/account
// calls, and vehicle-command proxy telemetry enrollment shared by commands and
// onboard.
package teslaoauth

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/fsutil"
)

// Scopes used by Tesla OAuth flows.
const (
	PartnerScopes = "openid vehicle_device_data"
	ReadScopes    = "openid offline_access vehicle_device_data vehicle_location"
	CommandScopes = "vehicle_cmds vehicle_charging_cmds"
	OAuthScopes   = ReadScopes + " " + CommandScopes
)

// UserScopes returns the user authorization scope string.
func UserScopes(commands bool) string {
	if commands {
		return OAuthScopes
	}
	return ReadScopes
}

// PairingURL is the per-account virtual-key pairing link for a domain.
func PairingURL(domain string) string {
	return "https://tesla.com/_ak/" + strings.TrimSuffix(domain, "/")
}

// Vehicle is one account vehicle returned by GET /api/1/vehicles.
type Vehicle struct {
	VIN         string `json:"vin"`
	DisplayName string `json:"display_name"`
}

// TokenResponse is a raw /token endpoint response.
type TokenResponse struct {
	Access    string `json:"access_token"`
	Refresh   string `json:"refresh_token"`
	ExpiresIn int    `json:"expires_in"`
}

// EnrollResult captures Tesla's response to fleet_telemetry_config.
type EnrollResult struct {
	Updated *int                `json:"updated_vehicles,omitempty"`
	Skipped map[string][]string `json:"skipped_vehicles,omitempty"`
	Raw     string              `json:"raw,omitempty"`
}

// SkippedSummary formats skipped VINs and reasons in deterministic order.
func (e EnrollResult) SkippedSummary() []string {
	reasons := make([]string, 0, len(e.Skipped))
	for r := range e.Skipped {
		reasons = append(reasons, r)
	}
	sort.Strings(reasons)
	var out []string
	for _, r := range reasons {
		for _, vin := range e.Skipped[r] {
			out = append(out, vin+" ("+r+")")
		}
	}
	return out
}

// HasReason reports whether any vehicle was skipped for reason.
func (e EnrollResult) HasReason(reason string) bool {
	return len(e.Skipped[reason]) > 0
}

// Client performs OAuth and Fleet API calls against Tesla's auth and regional servers.
type Client struct {
	AuthHost     string
	AuthPath     string
	FleetAPI     string
	ClientID     string
	ClientSecret string
	HTTP         *http.Client
}

// NewClient constructs a Tesla OAuth/Fleet API client with sensible defaults.
func NewClient(authHost, authPath, fleetAPI, clientID, clientSecret string) *Client {
	if authHost == "" {
		authHost = "https://auth.tesla.com"
	}
	if authPath == "" {
		authPath = "/oauth2/v3"
	}
	return &Client{
		AuthHost:     strings.TrimRight(authHost, "/"),
		AuthPath:     authPath,
		FleetAPI:     strings.TrimRight(fleetAPI, "/"),
		ClientID:     clientID,
		ClientSecret: clientSecret,
		HTTP:         &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *Client) tokenURL() string { return c.AuthHost + c.AuthPath + "/token" }

// PartnerToken gets a client-credentials token for partner account registration.
func (c *Client) PartnerToken() (string, error) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {c.ClientID},
		"client_secret": {c.ClientSecret},
		"scope":         {PartnerScopes},
		"audience":      {c.FleetAPI},
	}
	t, err := c.postTokenFull(form)
	if err != nil {
		return "", err
	}
	return t.Access, nil
}

// RegisterPartner registers the partner domain with Tesla Fleet API.
func (c *Client) RegisterPartner(domain string) error {
	tok, err := c.PartnerToken()
	if err != nil {
		return fmt.Errorf("partner token: %w", err)
	}
	body, _ := json.Marshal(map[string]string{"domain": domain})
	req, _ := http.NewRequest(http.MethodPost, c.FleetAPI+"/api/1/partner_accounts", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	return c.do2xx(req)
}

// AuthorizeURL builds the user-facing OAuth authorize URL.
func (c *Client) AuthorizeURL(redirectURI, state, scope string) string {
	q := url.Values{
		"response_type": {"code"},
		"client_id":     {c.ClientID},
		"redirect_uri":  {redirectURI},
		"scope":         {scope},
		"state":         {state},
	}
	return c.AuthHost + c.AuthPath + "/authorize?" + q.Encode()
}

// ExchangeCode swaps an authorization code for a rotating refresh token.
func (c *Client) ExchangeCode(code, redirectURI string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {c.ClientID},
		"client_secret": {c.ClientSecret},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"audience":      {c.FleetAPI},
	}
	tok, err := c.postTokenFull(form)
	if err != nil {
		return "", err
	}
	if tok.Refresh == "" {
		return "", fmt.Errorf("no refresh_token in response (need offline_access scope)")
	}
	return tok.Refresh, nil
}

// Refresh exchanges a refresh token for a new access+refresh token pair.
func (c *Client) Refresh(refreshToken string) (TokenResponse, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {c.ClientID},
		"refresh_token": {refreshToken},
	}
	if c.ClientSecret != "" {
		form.Set("client_secret", c.ClientSecret)
	}
	return c.postTokenFull(form)
}

// Vehicles lists the account's vehicles using a user access token.
func (c *Client) Vehicles(accessToken string) ([]Vehicle, error) {
	req, _ := http.NewRequest(http.MethodGet, c.FleetAPI+"/api/1/vehicles", nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out struct {
		Response []Vehicle `json:"response"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, err
	}
	return out.Response, nil
}

func (c *Client) postTokenFull(form url.Values) (TokenResponse, error) {
	var out TokenResponse
	resp, err := c.HTTP.PostForm(c.tokenURL(), form)
	if err != nil {
		return out, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return out, fmt.Errorf("token status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return out, err
	}
	if out.Access == "" {
		return out, fmt.Errorf("no access_token in response")
	}
	return out, nil
}

func (c *Client) do2xx(req *http.Request) error {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	return nil
}

// HTTPStatusError indicates the remote server answered with a non-2xx HTTP status.
type HTTPStatusError struct {
	StatusCode int
	Body       string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("status %d: %s", e.StatusCode, e.Body)
}

// PostEnrollWithClient sends an enveloped fleet_telemetry_config to proxyURL
// using the caller's HTTP client (for example, the relay's TLS-configured client).
func PostEnrollWithClient(client *http.Client, proxyURL, accessToken string, payload []byte) (EnrollResult, error) {
	u := strings.TrimRight(proxyURL, "/") + "/api/1/vehicles/fleet_telemetry_config"
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" {
		return EnrollResult{}, fmt.Errorf("invalid proxy URL %q", proxyURL)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		host := parsed.Hostname()
		if host != "127.0.0.1" && host != "::1" && !strings.EqualFold(host, "localhost") {
			return EnrollResult{}, fmt.Errorf("refusing to send OAuth token to non-HTTPS proxy %q", proxyURL)
		}
	}
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return EnrollResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return EnrollResult{}, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return EnrollResult{}, &HTTPStatusError{StatusCode: resp.StatusCode, Body: strings.TrimSpace(string(rb))}
	}
	var out struct {
		Response *EnrollResult `json:"response"`
	}
	if err := json.Unmarshal(rb, &out); err != nil || out.Response == nil || out.Response.Updated == nil {
		return EnrollResult{Raw: strings.TrimSpace(string(rb))}, nil
	}
	return *out.Response, nil
}

// PostEnroll sends an enveloped fleet_telemetry_config to the vehicle-command proxy.
func PostEnroll(proxyURL, accessToken string, payload []byte, tc *tls.Config) (EnrollResult, error) {
	if tc == nil {
		tc = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tc
	defer tr.CloseIdleConnections()
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("the command proxy answered with a redirect; not following it")
		},
	}
	return PostEnrollWithClient(client, proxyURL, accessToken, payload)
}

const (
	// minValidity is how much life a cached access token must have left to be
	// handed out.
	minValidity = 60 * time.Second
	// refreshLead is how long before expiry KeepFresh replaces the access token,
	// refreshCheck how often it looks, and maxRefreshBackoff the longest pause
	// between attempts that keep failing.
	refreshLead       = 10 * time.Minute
	refreshCheck      = 30 * time.Second
	maxRefreshBackoff = 30 * time.Minute
)

var errClosing = errors.New("token manager shutting down")

// TokenManager serializes rotating Tesla OAuth refresh-token grants and caches
// the resulting access token + persisted refresh token.
//
// Tesla retires a refresh token when it is redeemed, so two redemptions of the
// same one strand the account. refreshMu is held across every redemption, by
// whoever starts it, and the need for one is checked again once it is held. mu
// guards the fields and is never held during a request, so a caller with a
// valid access token does not wait for a refresh that is under way. Lock order:
// refreshMu, then mu.
type TokenManager struct {
	client    *Client
	cachePath string
	log       *slog.Logger

	refreshMu sync.Mutex

	mu        sync.Mutex
	access    string
	refresh   string
	expiry    time.Time
	refreshAt time.Time // when KeepFresh should replace access

	stMu       sync.Mutex
	persistErr error
	refreshErr error

	closeMu  sync.Mutex
	closing  bool
	inflight sync.WaitGroup
}

// NewTokenManager constructs a single-flight credential owner backed by cachePath.
func NewTokenManager(authHost, authPath, clientID, clientSecret, refreshToken, cachePath string, log *slog.Logger) *TokenManager {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	c := NewClient(authHost, authPath, "", clientID, clientSecret)
	c.HTTP = &http.Client{Timeout: 20 * time.Second}
	t := &TokenManager{
		client:    c,
		cachePath: cachePath,
		log:       log,
		refresh:   refreshToken,
	}
	if t.cachePath != "" {
		if b, err := os.ReadFile(t.cachePath); err == nil {
			if cached := strings.TrimSpace(string(b)); cached != "" {
				t.refresh = cached
				log.Info("loaded refresh token from cache", "path", t.cachePath)
			}
		}
	}
	return t
}

// NewStaticTokenManagerForTest returns a TokenManager seeded with a long-lived
// static access token for unit tests.
func NewStaticTokenManagerForTest(access string, log *slog.Logger) *TokenManager {
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &TokenManager{
		client: &Client{HTTP: http.DefaultClient},
		log:    log,
		access: access,
		expiry: time.Now().Add(time.Hour),
	}
}

// SetTokenURL overrides the auth host/path (used by tests).
func (t *TokenManager) SetTokenURL(authHost, authPath string) {
	t.refreshMu.Lock() // the client is read during a redemption
	defer t.refreshMu.Unlock()
	t.client.AuthHost = strings.TrimRight(authHost, "/")
	t.client.AuthPath = authPath
}

// SetCachePathForTest overrides the refresh-token cache path (used by tests).
func (t *TokenManager) SetCachePathForTest(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.cachePath = path
}

// RefreshToken returns the currently held refresh token (used by tests).
func (t *TokenManager) RefreshToken() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.refresh
}

// Status returns "ok", or describes the last persistence or refresh error.
func (t *TokenManager) Status() string {
	t.stMu.Lock()
	defer t.stMu.Unlock()
	switch {
	case t.persistErr != nil:
		return "rotated refresh token not saved: " + t.persistErr.Error()
	case t.refreshErr != nil:
		return "refresh failing: " + t.refreshErr.Error()
	}
	return "ok"
}

func (t *TokenManager) setErrs(persist, refresh *error) {
	t.stMu.Lock()
	defer t.stMu.Unlock()
	if persist != nil {
		t.persistErr = *persist
	}
	if refresh != nil {
		t.refreshErr = *refresh
	}
}

// Adopt replaces the refresh token and drops any cached access token. It waits
// for a redemption in progress, whose result would otherwise overwrite tok.
func (t *TokenManager) Adopt(tok string) error {
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.refresh = tok
	t.access = ""
	t.expiry = time.Time{}
	err := t.persist()
	t.setErrs(&err, nil)
	return err
}

// InvalidateAccess drops a cached access token if it matches stale.
func (t *TokenManager) InvalidateAccess(stale string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.access == stale {
		t.access = ""
		t.expiry = time.Time{}
	}
}

func (t *TokenManager) persist() error {
	if t.cachePath == "" {
		return nil
	}
	if err := fsutil.AtomicWrite(t.cachePath, []byte(t.refresh), 0o600); err != nil {
		t.log.Warn("persist refresh token failed", "path", t.cachePath, "err", err)
		return err
	}
	t.log.Info("persisted rotated refresh token", "path", t.cachePath)
	return nil
}

// Shutdown rejects new refreshes and waits for any in-flight refresh (including
// persisting a rotated refresh token) to finish, bounded by ctx.
func (t *TokenManager) Shutdown(ctx context.Context) error {
	t.closeMu.Lock()
	t.closing = true
	t.closeMu.Unlock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		t.inflight.Wait()
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// enter registers a caller that may redeem the refresh token, so Shutdown can
// wait for it. It reports false once shutdown has begun; otherwise the caller
// must call t.inflight.Done.
func (t *TokenManager) enter() bool {
	t.closeMu.Lock()
	defer t.closeMu.Unlock()
	if t.closing {
		return false
	}
	t.inflight.Add(1)
	return true
}

func (t *TokenManager) isClosing() bool {
	t.closeMu.Lock()
	defer t.closeMu.Unlock()
	return t.closing
}

// cached returns the access token if it is good for at least minValidity.
func (t *TokenManager) cached() (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.access == "" || time.Until(t.expiry) <= minValidity {
		return "", false
	}
	return t.access, true
}

// retryPersist saves the refresh token again if the last save failed.
func (t *TokenManager) retryPersist() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.stMu.Lock()
	unsaved := t.persistErr != nil
	t.stMu.Unlock()
	if unsaved {
		err := t.persist()
		t.setErrs(&err, nil)
	}
}

// Token returns a valid access token, redeeming the refresh token if needed.
// The refresh HTTP call intentionally does not take a shutdown context so a
// rotated refresh token returned by Tesla is never discarded mid-flight.
func (t *TokenManager) Token() (string, error) {
	if !t.enter() {
		return "", errClosing
	}
	defer t.inflight.Done()

	t.retryPersist()
	if tok, ok := t.cached(); ok {
		return tok, nil
	}
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	// Whoever held the lock may have just refreshed.
	if tok, ok := t.cached(); ok {
		return tok, nil
	}
	if t.isClosing() {
		return "", errClosing
	}
	tok, err := t.redeem()
	t.setErrs(nil, &err)
	return tok, err
}

// KeepFresh replaces the access token shortly before it expires, until ctx
// ends, so a command does not have to wait for auth.tesla.com. It only renews a
// token that Token has already obtained. A failure is tried again with growing
// pauses, and Token still refreshes on demand.
//
// It returns as soon as ctx ends unless a redemption is in progress; Shutdown
// waits for that one.
func (t *TokenManager) KeepFresh(ctx context.Context) { t.keepFresh(ctx, refreshCheck) }

func (t *TokenManager) keepFresh(ctx context.Context, every time.Duration) {
	wait := every
	for {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return // both were ready; do not start a redemption during shutdown
		}
		if t.refreshAhead() != nil {
			wait = min(2*wait, max(every, maxRefreshBackoff))
		} else {
			wait = every
		}
	}
}

// dueForRefresh reports whether the access token is close enough to expiry to
// be replaced ahead of time.
func (t *TokenManager) dueForRefresh() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.access != "" && !t.refreshAt.IsZero() && !time.Now().Before(t.refreshAt)
}

// refreshAhead redeems the refresh token if the access token is due for it.
func (t *TokenManager) refreshAhead() error {
	if !t.dueForRefresh() || !t.enter() {
		return nil
	}
	defer t.inflight.Done()
	t.refreshMu.Lock()
	defer t.refreshMu.Unlock()
	// A command may have refreshed while this waited for the lock.
	if t.isClosing() || !t.dueForRefresh() {
		return nil
	}
	_, err := t.redeem()
	if _, stillGood := t.cached(); err != nil && stillGood {
		// Commands work and there is time for another attempt, so /healthz
		// should not call the credential broken yet.
		t.log.Warn("early access token refresh failed; will try again", "err", err)
		return err
	}
	t.setErrs(nil, &err)
	if err != nil {
		t.log.Error("access token refresh failed", "err", err)
	}
	return err
}

// redeem exchanges the refresh token for a new pair and returns the new access
// token. The caller holds refreshMu.
func (t *TokenManager) redeem() (string, error) {
	t.mu.Lock()
	spend := t.refresh
	t.mu.Unlock()
	if spend == "" {
		return "", fmt.Errorf("no refresh token saved")
	}
	out, err := t.client.Refresh(spend)
	if err != nil {
		return "", err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if out.Refresh != "" && out.Refresh != t.refresh {
		t.refresh = out.Refresh
		err := t.persist()
		t.setErrs(&err, nil)
		if err != nil {
			t.log.Error("rotated refresh token is only in memory; a restart now would lose the credential",
				"path", t.cachePath, "err", err)
		}
	}
	t.access = out.Access
	ttl := time.Duration(out.ExpiresIn) * time.Second
	if ttl <= 0 {
		ttl = 8 * time.Hour // Tesla's default
	}
	t.expiry = time.Now().Add(ttl)
	// A token that lives only minutes would be due again at once.
	t.refreshAt = t.expiry.Add(-min(refreshLead, ttl/4))
	t.log.Info("access token refreshed", "expires_in_s", int(ttl.Seconds()))
	return out.Access, nil
}
