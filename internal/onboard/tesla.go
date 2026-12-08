package onboard

import (
	"bytes"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

func itoa(n int) string { return strconv.Itoa(n) }

// postEnroll sends a fleet_telemetry_config to the vehicle-command proxy (which signs
// it with the partner key). tc verifies the proxy as the command relay does; it
// used to skip verification while sending the OAuth token.
func postEnroll(proxyURL, accessToken string, payload []byte, tc *tls.Config) (enrollResult, error) {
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
	u := strings.TrimRight(proxyURL, "/") + "/api/1/vehicles/fleet_telemetry_config"
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" {
		return enrollResult{}, fmt.Errorf("invalid proxy URL %q", proxyURL)
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		host := parsed.Hostname()
		if host != "127.0.0.1" && host != "::1" && !strings.EqualFold(host, "localhost") {
			return enrollResult{}, fmt.Errorf("refusing to send OAuth token to non-HTTPS proxy %q", proxyURL)
		}
	}
	req, err := http.NewRequest(http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return enrollResult{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return enrollResult{}, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return enrollResult{}, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out struct {
		Response *enrollResult `json:"response"`
	}
	if err := json.Unmarshal(rb, &out); err != nil || out.Response == nil || out.Response.Updated == nil {
		return enrollResult{Raw: strings.TrimSpace(string(rb))}, nil
	}
	return *out.Response, nil
}

// enrollResult is Tesla's answer to a fleet_telemetry_config: how many cars
// took it, and the skipped ones by reason (missing_key, unsupported_hardware,
// unsupported_firmware, max_configs).
type enrollResult struct {
	Updated *int                `json:"updated_vehicles"`
	Skipped map[string][]string `json:"skipped_vehicles"`
	Raw     string              `json:"-"` // the answer, when it has neither
}

// skipped lists the skipped cars as "VIN (reason)", in a stable order.
func (e enrollResult) skipped() []string {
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

func (e enrollResult) hasReason(reason string) bool {
	return len(e.Skipped[reason]) > 0
}

// Tesla OAuth scopes. readScopes is what streaming needs: live data, and
// location for the location signals the profiles enroll. commandScopes is
// added only when the command relay uses the token too. partnerScopes is the
// minimal scope for client_credentials partner registration so read-only apps
// without command scopes do not fail with invalid_scope.
const (
	partnerScopes = "openid vehicle_device_data"
	readScopes    = "openid offline_access vehicle_device_data vehicle_location"
	commandScopes = "vehicle_cmds vehicle_charging_cmds"
	oauthScopes   = readScopes + " " + commandScopes
)

// userScopes is the scope a user signs in with.
func userScopes(commands bool) string {
	if commands {
		return oauthScopes
	}
	return readScopes
}

// teslaClient performs the onboarding API calls against Tesla's auth server and the
// regional Fleet API. NOTE: end-to-end behaviour is only verifiable with live
// credentials + a registered partner domain; treat as ready-to-test.
type teslaClient struct {
	authHost     string // https://auth.tesla.com
	authPath     string // /oauth2/v3
	fleetAPI     string // https://fleet-api.prd.<region>.vn.cloud.tesla.com
	clientID     string
	clientSecret string
	http         *http.Client
}

func newTeslaClient(authHost, authPath, fleetAPI, clientID, clientSecret string) *teslaClient {
	if authHost == "" {
		authHost = "https://auth.tesla.com"
	}
	if authPath == "" {
		authPath = "/oauth2/v3"
	}
	return &teslaClient{
		authHost: strings.TrimRight(authHost, "/"), authPath: authPath,
		fleetAPI: strings.TrimRight(fleetAPI, "/"), clientID: clientID, clientSecret: clientSecret,
		http: &http.Client{Timeout: 30 * time.Second},
	}
}

func (c *teslaClient) tokenURL() string { return c.authHost + c.authPath + "/token" }

// partnerToken gets a client-credentials token, required before registering the partner
// account. audience is the regional Fleet API base.
func (c *teslaClient) partnerToken() (string, error) {
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {c.clientID},
		"client_secret": {c.clientSecret},
		"scope":         {partnerScopes},
		"audience":      {c.fleetAPI},
	}
	return c.postToken(form)
}

// registerPartner registers the partner domain (Tesla then fetches the .well-known key).
func (c *teslaClient) registerPartner(domain string) error {
	tok, err := c.partnerToken()
	if err != nil {
		return fmt.Errorf("partner token: %w", err)
	}
	body, _ := json.Marshal(map[string]string{"domain": domain})
	req, _ := http.NewRequest(http.MethodPost, c.fleetAPI+"/api/1/partner_accounts", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	return c.do2xx(req)
}

// authorizeURL builds the user-facing OAuth authorize URL (auth-code flow).
// The wizard's Sign in with Tesla sends the browser here; exchangeCode is the
// other half.
func (c *teslaClient) authorizeURL(redirectURI, state, scope string) string {
	q := url.Values{
		"response_type": {"code"},
		"client_id":     {c.clientID},
		"redirect_uri":  {redirectURI},
		"scope":         {scope},
		"state":         {state},
	}
	return c.authHost + c.authPath + "/authorize?" + q.Encode()
}

// exchangeCode swaps an auth code for tokens; returns the (rotating) refresh token.
func (c *teslaClient) exchangeCode(code, redirectURI string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {c.clientID},
		"client_secret": {c.clientSecret},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"audience":      {c.fleetAPI},
	}
	access, err := c.postTokenFull(form)
	if err != nil {
		return "", err
	}
	if access.Refresh == "" {
		return "", fmt.Errorf("no refresh_token in response (need offline_access scope)")
	}
	return access.Refresh, nil
}

// refresh exchanges a refresh token for a new token pair (for enroll calls).
//
// Returns the WHOLE response: Tesla rotates the refresh token on every use, so
// a caller that keeps only the access token silently strands the account on a
// spent credential.
func (c *teslaClient) refresh(refreshToken string) (tokenResponse, error) {
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {c.clientID},
		"refresh_token": {refreshToken},
	}
	if c.clientSecret != "" {
		form.Set("client_secret", c.clientSecret)
	}
	return c.postTokenFull(form)
}

type teslaVehicle struct {
	VIN         string `json:"vin"`
	DisplayName string `json:"display_name"`
}

// vehicles lists the account's vehicles (VIN + name) using a user access token.
func (c *teslaClient) vehicles(accessToken string) ([]teslaVehicle, error) {
	req, _ := http.NewRequest(http.MethodGet, c.fleetAPI+"/api/1/vehicles", nil)
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rb, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("status %d: %s", resp.StatusCode, strings.TrimSpace(string(rb)))
	}
	var out struct {
		Response []teslaVehicle `json:"response"`
	}
	if err := json.Unmarshal(rb, &out); err != nil {
		return nil, err
	}
	return out.Response, nil
}

// pairingURL is the per-account virtual-key pairing link; the owner opens it on a phone
// with the Tesla app installed to add the gateway's key to each vehicle.
func pairingURL(domain string) string {
	return "https://tesla.com/_ak/" + strings.TrimSuffix(domain, "/")
}

type tokenResponse struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

func (c *teslaClient) postToken(form url.Values) (string, error) {
	t, err := c.postTokenFull(form)
	if err != nil {
		return "", err
	}
	return t.Access, nil
}

func (c *teslaClient) postTokenFull(form url.Values) (tokenResponse, error) {
	var out tokenResponse
	resp, err := c.http.PostForm(c.tokenURL(), form)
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

func (c *teslaClient) do2xx(req *http.Request) error {
	resp, err := c.http.Do(req)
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
