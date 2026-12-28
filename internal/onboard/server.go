package onboard

import (
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/enroll"
	"github.com/LasseLegarth/community-teslafleet/internal/fsutil"
	"github.com/LasseLegarth/community-teslafleet/internal/teslaoauth"
)

//go:embed templates/*.html
var templatesFS embed.FS

// Options configures the wizard server. The Tesla* fields come from the gateway config;
// the wizard fills in domain/client creds/token as the user progresses.
type Options struct {
	DataDir    string
	Password   string // optional basic-auth (standalone); HA ingress is pre-authenticated
	AuthHost   string
	AuthPath   string
	FleetAPI   string // regional Fleet API base (required for partner/vehicle/enroll calls)
	ClientID   string // optional default from config (wizard can override)
	ProxyURL   string // vehicle-command proxy (for enroll)
	EnrollFile string // ftc.json path to POST on enroll
	TokenCache string // where to persist the obtained refresh token (relay reads this)
	CAFile     string // certificate chain for the telemetry server, used when none is pasted
	// DefaultProfile preselects the enrollment profile until one is saved.
	DefaultProfile string
	// ClientSecret is the config's secret (TGW_TESLA_CLIENT_SECRET or its _FILE
	// form), used when none was saved in the wizard, so it never has to be typed in.
	ClientSecret string
	// RedirectURI is the redirect URI registered in the Tesla app. With it the
	// wizard offers Sign in with Tesla: Tesla sends the browser there after
	// login, and the operator pastes that address back. The page need not exist.
	RedirectURI string
	// Commands is true when the command relay runs, so a sign-in also asks for
	// the command scopes. Read-only, the token never holds them.
	Commands bool
	// VINs are the cars the gateway is configured for. Step 7 enrolls those of
	// them that are on the account; with none configured, every listed car.
	VINs []string
	// ProxyTLS verifies the vehicle-command proxy on enroll, the same way the
	// command relay does. Nil means the system roots, never "skip".
	ProxyTLS *tls.Config

	// Tokens, when non-nil, is the single owner of the OAuth credential -- the
	// command relay. Tesla rotates the refresh token on every use, so the wizard
	// must not run its own refresh alongside it: whichever call loses the race
	// spends a token the other still holds and the account is stranded. The
	// wizard falls back to refreshing for itself only when commands are off and
	// there is no relay to defer to.
	Tokens TokenOwner

	// Ingress is true in the Home Assistant add-on. The Supervisor's ingress
	// proxy (172.30.32.2) has already authenticated the user, so without a
	// password the wizard serves it as well as loopback.
	Ingress bool
}

// TokenOwner is the narrow slice of the command relay the wizard needs. Keeping
// it an interface here means onboard does not import commands, which would be a
// cycle.
type TokenOwner interface {
	AccessToken() (string, error)
	SetRefreshToken(string) error
}

// State is the persisted onboarding progress (no secrets in here; the private key and
// client secret live in separate 0600 files).
type State struct {
	Domain      string               `json:"domain"`
	ClientID    string               `json:"client_id"`
	FleetAPI    string               `json:"fleet_api,omitempty"`
	HasKeys     bool                 `json:"has_keys"`
	SecretSet   bool                 `json:"secret_set"`
	PartnerDone bool                 `json:"partner_done"`
	TokenSet    bool                 `json:"token_set"`
	Vehicles    []teslaoauth.Vehicle `json:"vehicles,omitempty"`
	LastProbe   *ProbeResult         `json:"last_probe,omitempty"`
	Profile     string               `json:"profile"`
	Port        int                  `json:"port"`
	Hostname    string               `json:"hostname,omitempty"`
	Notice      string               `json:"-"` // transient one-shot message
}

// telemetryHostname is the host the car is told to stream to: State.Hostname,
// set in step 6b, else the partner domain.
func (st State) telemetryHostname() string {
	if st.Hostname != "" {
		return st.Hostname
	}
	return st.Domain
}

type Store struct {
	dir string
	mu  sync.Mutex
	st  State
}

func newStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	s := &Store{dir: dir}
	if b, err := os.ReadFile(s.statePath()); err == nil {
		_ = json.Unmarshal(b, &s.st)
	}
	return s, nil
}

func (s *Store) statePath() string   { return filepath.Join(s.dir, "state.json") }
func (s *Store) privatePath() string { return filepath.Join(s.dir, "private-key.pem") }
func (s *Store) publicPath() string  { return filepath.Join(s.dir, "public-key.pem") }
func (s *Store) secretPath() string  { return filepath.Join(s.dir, "client-secret") }

func (s *Store) saveState() error {
	b, _ := json.MarshalIndent(s.st, "", "  ")
	return fsutil.AtomicWrite(s.statePath(), b, 0o600)
}

func (s *Store) generateKeys() error {
	kp, err := GenerateKey()
	if err != nil {
		return err
	}
	if err := fsutil.AtomicWrite(s.privatePath(), kp.PrivatePEM, 0o600); err != nil {
		return err
	}
	if err := fsutil.AtomicWrite(s.publicPath(), kp.PublicPEM, 0o644); err != nil {
		return err
	}
	s.st.HasKeys = true
	return s.saveState()
}

// keysPresent reports whether a keypair exists; the caller holds s.mu. The
// key files decide, not only state.json: with that file lost or corrupt,
// HasKeys reads false while the paired key is still on disk. The public key
// alone counts, because the private key may live only with the
// vehicle-command proxy.
func (s *Store) keysPresent() bool {
	if s.st.HasKeys {
		return true
	}
	for _, p := range []string{s.privatePath(), s.publicPath()} {
		if _, err := os.Stat(p); err == nil {
			return true
		}
	}
	return false
}

func (s *Store) publicPEM() ([]byte, error) { return os.ReadFile(s.publicPath()) }
func (s *Store) clientSecret() string       { b, _ := os.ReadFile(s.secretPath()); return string(b) }
func (s *Store) saveSecret(v string) error {
	return fsutil.AtomicWrite(s.secretPath(), []byte(v), 0o600)
}

// Server is the onboarding wizard.
type Server struct {
	store   *Store
	opts    Options
	log     *slog.Logger
	tmpl    *template.Template
	tokenMu sync.Mutex // serializes refresh-and-persist against itself

	signInMu  sync.Mutex
	signIn    *pendingSignIn // the sign-in started last, until finished
	signInGen uint64         // incremented on every sign-in start or token paste
	enrollMu  sync.Mutex     // serializes read-write-state commits across saveEnrollment/enroll
	now       func() time.Time
}

// pendingSignIn is a Sign in with Tesla in progress: the state sent to Tesla,
// which the pasted address must carry back, and when it was sent.
type pendingSignIn struct {
	state string
	at    time.Time
	gen   uint64
}

// signInTTL bounds how long a started sign-in can be finished. Tesla's
// authorization code expires within minutes anyway.
const signInTTL = 10 * time.Minute

func NewServer(opts Options, log *slog.Logger) (*Server, error) {
	store, err := newStore(opts.DataDir)
	if err != nil {
		return nil, err
	}
	if store.st.ClientID == "" {
		store.st.ClientID = opts.ClientID
	}
	tmpl, err := template.New("").Funcs(template.FuncMap{"hasPrefix": strings.HasPrefix}).ParseFS(templatesFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	return &Server{store: store, opts: opts, log: log, tmpl: tmpl, now: time.Now}, nil
}

// client builds a Tesla API client from config + the wizard's stored creds.
func (s *Server) client() *teslaoauth.Client {
	s.store.mu.Lock()
	fleetAPI, clientID := s.fleetAPILocked(), s.store.st.ClientID
	s.store.mu.Unlock()
	return teslaoauth.NewClient(s.opts.AuthHost, s.opts.AuthPath, fleetAPI,
		clientID, s.clientSecret())
}

// clientSecret is the secret saved in the wizard, falling back to the config's,
// the same precedence as fleetAPI.
func (s *Server) clientSecret() string {
	if sec := s.store.clientSecret(); sec != "" {
		return sec
	}
	return s.opts.ClientSecret
}

// fleetAPI is the regional Fleet API base entered in step 1, falling back to
// commands.fleet_api_url. The add-on had no way to set the latter, so step 4
// could never pass there (upstream issue #3).
func (s *Server) fleetAPI() string {
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	return s.fleetAPILocked()
}

// fleetAPILocked is fleetAPI for a caller that holds s.store.mu.
func (s *Server) fleetAPILocked() string {
	if s.store.st.FleetAPI != "" {
		return s.store.st.FleetAPI
	}
	return s.opts.FleetAPI
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.page)
	mux.HandleFunc("POST /domain", s.saveDomain)
	mux.HandleFunc("POST /generate", s.generate)
	mux.HandleFunc("GET /public-key.pem", s.downloadPublic)
	mux.HandleFunc("POST /probe", s.probe)
	mux.HandleFunc("POST /register-partner", s.registerPartner)
	mux.HandleFunc("POST /token", s.pasteToken)
	mux.HandleFunc("POST /signin", s.startSignIn)
	mux.HandleFunc("POST /signin/finish", s.finishSignIn)
	mux.HandleFunc("POST /vehicles", s.listVehicles)
	mux.HandleFunc("POST /enrollment", s.saveEnrollment)
	mux.HandleFunc("POST /enroll", s.enroll)
	return s.auth(mux)
}

// WellKnownHandler serves the partner public key, UNAUTHENTICATED, so the user can
// point their domain's /.well-known here instead of hosting the file by hand (Tesla
// fetches it over HTTPS with no credentials). 404 until the key is generated.
func (s *Server) WellKnownHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+WellKnownPath, func(w http.ResponseWriter, _ *http.Request) {
		pub, err := s.store.publicPEM()
		if err != nil {
			http.Error(w, "public key not generated yet", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/x-pem-file")
		if _, err := w.Write(pub); err != nil {
			// Tesla fetches this to verify domain ownership; a failed write means
			// enrollment will fail for a reason visible nowhere else.
			s.log.Warn("well-known public key write failed", "err", err)
		}
	})
	return mux
}

// auth guards the wizard. Every handler behind it can replace the signing
// keypair, the partner domain, or the stored refresh token, so "no password
// configured" must not mean "open to the network".
//
// With a password: Basic Auth. Without one: loopback only, plus, in the HA
// add-on, the Supervisor's ingress proxy. That proxy connects from
// 172.30.32.2 on the hassio network, not over loopback, and has already
// authenticated the Home Assistant user. Other add-ons and HA Core share that
// network, so only the proxy's address is trusted. A standalone listener on
// :8099 does not serve the LAN unless a password is set.
func (s *Server) auth(next http.Handler) http.Handler {
	return s.sameSite(s.login(next))
}

// sameSite refuses a state-changing request that a browser marks as coming
// from another site. Without it, any page the operator visits could post a
// form here: the browser attaches cached Basic Auth credentials, and the
// loopback rule does not help when the browser runs on the same host.
// Requests without the header (curl, older clients) are let through.
func (s *Server) sameSite(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// same-site is a sibling origin (another subdomain), which is just as
		// foreign to this wizard and gets the same cached credentials.
		site := r.Header.Get("Sec-Fetch-Site")
		if r.Method != http.MethodGet && r.Method != http.MethodHead &&
			(site == "cross-site" || site == "same-site") {
			s.log.Warn("rejected cross-site onboarding request", "path", r.URL.Path, "remote_addr", r.RemoteAddr)
			http.Error(w, "forbidden: cross-site request", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ingressProxy is the Supervisor's fixed address on the hassio network, the
// one Home Assistant documents for ingress add-ons to allow.
var ingressProxy = net.IPv4(172, 30, 32, 2)

// trustedPeer reports whether a passwordless request from ip may use the wizard.
func (s *Server) trustedPeer(ip net.IP) bool {
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || (s.opts.Ingress && ip.Equal(ingressProxy))
}

func (s *Server) login(next http.Handler) http.Handler {
	if s.opts.Password == "" {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, _, err := net.SplitHostPort(r.RemoteAddr)
			if err != nil || !s.trustedPeer(net.ParseIP(host)) {
				s.log.Warn("rejected non-loopback onboarding request (no password configured)",
					"remote_addr", r.RemoteAddr)
				http.Error(w, "forbidden: set a password to use the wizard over the network",
					http.StatusForbidden)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, pw, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(pw), []byte(s.opts.Password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="community-teslafleet"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type view struct {
	Base        string
	State       State
	PairingURL  string
	Profile     string // saved profile, else the default
	Profiles    []string
	Estimate    enroll.Estimate
	Enrolling   []teslaoauth.Vehicle // the cars step 7 enrolls
	RedirectURI string
	Scopes      string
	Commands    bool
}

// ingressBase returns the HA ingress path prefix ONLY when the wizard is
// running in add-on ingress mode and the immediate peer is the Supervisor's
// ingress proxy (172.30.32.2), and only if the header is a clean single-slash
// path. Trusting X-Ingress-Path unconditionally enables open redirects and
// form-action hijacking.
func (s *Server) ingressBase(r *http.Request) string {
	if !s.opts.Ingress {
		return ""
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.Equal(ingressProxy) {
		return ""
	}
	base := r.Header.Get("X-Ingress-Path")
	if base == "" || !strings.HasPrefix(base, "/") || strings.HasPrefix(base, "//") {
		return ""
	}
	for i := 0; i < len(base); i++ {
		if base[i] <= 0x20 || base[i] == 0x7f || base[i] == '\\' || base[i] == '?' || base[i] == '#' {
			return ""
		}
	}
	if strings.Contains(base, "..") {
		return ""
	}
	return strings.TrimRight(base, "/")
}

// validHost checks a bare hostname (no scheme, path, port, or whitespace).
func validHost(h string) bool {
	if h == "" || strings.Contains(h, "://") || strings.ContainsAny(h, "/?#\\@ \t\r\n") {
		return false
	}
	if _, _, err := net.SplitHostPort(h); err == nil {
		return false // port not allowed in telemetry hostname
	}
	return !strings.Contains(h, ":")
}

// validDomain checks a partner domain (bare hostname, no scheme/port/path/fragment).
func validDomain(d string) bool {
	return validHost(d)
}

// validFleetAPI checks an HTTPS Fleet API base URL (empty is allowed to clear).
func validFleetAPI(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	return strings.EqualFold(u.Scheme, "https")
}

func (s *Server) render(w http.ResponseWriter, r *http.Request, notice string) {
	s.store.mu.Lock()
	st := s.store.st
	st.Notice = notice
	st.HasKeys = s.store.keysPresent()
	s.store.mu.Unlock()
	st.SecretSet = st.SecretSet || s.opts.ClientSecret != ""
	v := view{
		Base:        s.ingressBase(r),
		State:       st,
		Profiles:    enroll.Profiles,
		RedirectURI: s.opts.RedirectURI,
		Scopes:      teslaoauth.UserScopes(s.opts.Commands),
		Commands:    s.opts.Commands,
	}
	if st.Domain != "" {
		v.PairingURL = teslaoauth.PairingURL(st.Domain)
	}
	prof := st.Profile
	if prof == "" {
		prof = s.opts.DefaultProfile
	}
	if prof == "" {
		prof = "balanced"
	}
	v.Profile = prof
	v.Estimate = enroll.EstimateCost(enroll.Generate(prof, st.telemetryHostname(), st.Port))
	v.Enrolling = s.enrolling(st.Vehicles)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "index.html", v); err != nil {
		s.log.Error("render", "err", err)
	}
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) { s.render(w, r, "") }

func (s *Server) home(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, s.ingressBase(r)+"/", http.StatusSeeOther)
}

func (s *Server) saveDomain(w http.ResponseWriter, r *http.Request) {
	domain := strings.TrimSpace(r.FormValue("domain"))
	if domain != "" && !validDomain(domain) {
		s.render(w, r, "✗ Domain must be a bare host name (for example telemetry.example.com), with no https://, port, or path.")
		return
	}
	fleetAPI := strings.TrimRight(strings.TrimSpace(r.FormValue("fleet_api")), "/")
	if !validFleetAPI(fleetAPI) {
		s.render(w, r, "✗ Fleet API URL must start with https://.")
		return
	}
	s.store.mu.Lock()
	s.store.st.Domain = domain
	s.store.st.ClientID = strings.TrimSpace(r.FormValue("client_id"))
	// The field is prefilled, so an empty value means the user cleared it and
	// wants the config fallback back.
	s.store.st.FleetAPI = fleetAPI
	if sec := strings.TrimSpace(r.FormValue("client_secret")); sec != "" {
		if err := s.store.saveSecret(sec); err != nil {
			s.store.mu.Unlock()
			s.render(w, r, "✗ Could not save client secret: "+err.Error())
			return
		}
		s.store.st.SecretSet = true
	}
	if err := s.store.saveState(); err != nil {
		s.store.mu.Unlock()
		s.render(w, r, "✗ Could not save state: "+err.Error())
		return
	}
	s.store.mu.Unlock()
	s.home(w, r)
}

func (s *Server) generate(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	if s.store.keysPresent() && r.FormValue("confirm") != "replace" {
		s.store.mu.Unlock()
		s.render(w, r, "✗ A keypair already exists, and every paired car trusts it. A new one means pairing every car again. Tick the box to confirm.")
		return
	}
	err := s.store.generateKeys()
	s.store.mu.Unlock()
	if err != nil {
		http.Error(w, "key generation failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.home(w, r)
}

func (s *Server) downloadPublic(w http.ResponseWriter, r *http.Request) {
	pub, err := s.store.publicPEM()
	if err != nil {
		http.Error(w, "no key yet; generate one first", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/x-pem-file")
	w.Header().Set("Content-Disposition", `attachment; filename="com.tesla.3p.public-key.pem"`)
	if _, err := w.Write(pub); err != nil {
		s.log.Warn("public key download write failed", "err", err)
	}
}

func (s *Server) probe(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	domain := s.store.st.Domain
	pub, _ := s.store.publicPEM()
	s.store.mu.Unlock()
	if domain == "" || pub == nil {
		http.Error(w, "set a domain and generate keys first", http.StatusBadRequest)
		return
	}
	res := ProbeWellKnown(domain, pub)
	s.store.mu.Lock()
	s.store.st.LastProbe = &res
	saveErr := s.store.saveState()
	s.store.mu.Unlock()
	if saveErr != nil {
		s.render(w, r, "✗ Could not save probe result: "+saveErr.Error())
		return
	}
	s.home(w, r)
}

func (s *Server) registerPartner(w http.ResponseWriter, r *http.Request) {
	s.store.mu.Lock()
	domain, clientID := s.store.st.Domain, s.store.st.ClientID
	s.store.mu.Unlock()
	if domain == "" || clientID == "" || s.clientSecret() == "" || s.fleetAPI() == "" {
		s.render(w, r, "✗ Need domain, client_id, client_secret and a Fleet API URL first.")
		return
	}
	if err := s.client().RegisterPartner(domain); err != nil {
		s.render(w, r, "✗ Partner registration failed: "+err.Error())
		return
	}
	s.store.mu.Lock()
	s.store.st.PartnerDone = true
	saveErr := s.store.saveState()
	s.store.mu.Unlock()
	if saveErr != nil {
		s.render(w, r, "⚠ Partner account registered for "+domain+", but could not save local state: "+saveErr.Error())
		return
	}
	s.render(w, r, "✓ Partner account registered for "+domain)
}

func (s *Server) pasteToken(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimSpace(r.FormValue("refresh_token"))
	if tok == "" {
		s.render(w, r, "✗ Paste a refresh token.")
		return
	}
	// Hold signInMu across both the generation bump and token commit so an
	// in-flight OAuth code exchange cannot race and overwrite this paste.
	s.signInMu.Lock()
	s.signInGen++
	s.signIn = nil
	err := s.saveRefreshToken(tok)
	s.signInMu.Unlock()
	if err != nil {
		s.render(w, r, "✗ Could not save the refresh token: "+err.Error())
		return
	}
	s.store.mu.Lock()
	s.store.st.TokenSet = true
	saveErr := s.store.saveState()
	s.store.mu.Unlock()
	if saveErr != nil {
		s.render(w, r, "⚠ Refresh token saved, but could not save local state: "+saveErr.Error())
		return
	}
	msg := "✓ Refresh token saved. Restart the gateway to use it for commands."
	if s.opts.Tokens != nil {
		msg = "✓ Refresh token saved and in use. No restart needed."
	}
	s.render(w, r, msg)
}

// startSignIn sends the browser to Tesla's login with a fresh state. Only the
// latest sign-in can be finished.
func (s *Server) startSignIn(w http.ResponseWriter, r *http.Request) {
	if s.opts.RedirectURI == "" {
		s.render(w, r, "✗ Sign in with Tesla needs onboard.redirect_uri, the redirect URI registered in the Tesla app.")
		return
	}
	s.store.mu.Lock()
	clientID := s.store.st.ClientID
	s.store.mu.Unlock()
	if clientID == "" || s.clientSecret() == "" || s.fleetAPI() == "" {
		s.render(w, r, "✗ Need client_id, client_secret and a Fleet API URL first.")
		return
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		s.render(w, r, "✗ Could not start the sign-in: "+err.Error())
		return
	}
	state := hex.EncodeToString(b)
	s.signInMu.Lock()
	s.signInGen++
	s.signIn = &pendingSignIn{state: state, at: s.now(), gen: s.signInGen}
	s.signInMu.Unlock()
	http.Redirect(w, r, s.client().AuthorizeURL(s.opts.RedirectURI, state, teslaoauth.UserScopes(s.opts.Commands)),
		http.StatusSeeOther)
}

// finishSignIn takes the address Tesla redirected the browser to, checks it
// carries the pending sign-in's state, and exchanges its code for a refresh
// token. A state mismatch or expiry spends the pending sign-in; pasting some
// other address does not.
func (s *Server) finishSignIn(w http.ResponseWriter, r *http.Request) {
	u, err := url.Parse(strings.TrimSpace(r.FormValue("redirected_url")))
	want, _ := url.Parse(s.opts.RedirectURI)
	if s.opts.RedirectURI == "" || err != nil || want == nil ||
		!strings.EqualFold(u.Scheme, want.Scheme) || !strings.EqualFold(u.Host, want.Host) || u.Path != want.Path {
		s.render(w, r, "✗ Paste the whole address Tesla sent you to; it starts with "+s.opts.RedirectURI)
		return
	}
	// Check storage before spending the single-use authorization code.
	if s.opts.Tokens == nil && s.opts.TokenCache == "" {
		s.render(w, r, "✗ Could not save the refresh token: no token_cache path is configured.")
		return
	}
	s.signInMu.Lock()
	p := s.signIn
	s.signIn = nil
	s.signInMu.Unlock()
	q := u.Query()
	switch {
	case p == nil:
		s.render(w, r, "✗ No sign-in is in progress. Press Sign in with Tesla first.")
		return
	case subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(p.state)) != 1:
		s.render(w, r, "✗ That address belongs to a different sign-in. Press Sign in with Tesla again.")
		return
	case s.now().Sub(p.at) > signInTTL:
		s.render(w, r, "✗ The sign-in expired. Press Sign in with Tesla again.")
		return
	case q.Get("error") != "":
		s.render(w, r, "✗ Tesla refused the sign-in: "+q.Get("error")+" "+q.Get("error_description"))
		return
	case q.Get("code") == "":
		s.render(w, r, "✗ The address has no authorization code. Press Sign in with Tesla again.")
		return
	}
	tok, err := s.client().ExchangeCode(q.Get("code"), s.opts.RedirectURI)
	if err != nil {
		s.render(w, r, "✗ Code exchange failed: "+err.Error())
		return
	}
	s.signInMu.Lock()
	if s.signInGen != p.gen {
		s.signInMu.Unlock()
		s.render(w, r, "✗ A newer sign-in or pasted token replaced this one; token not overwritten.")
		return
	}
	saveErr := s.saveRefreshToken(tok)
	s.signInMu.Unlock()
	if saveErr != nil {
		s.render(w, r, "✗ Could not save the refresh token: "+saveErr.Error())
		return
	}
	s.store.mu.Lock()
	s.store.st.TokenSet = true
	saveErr = s.store.saveState()
	s.store.mu.Unlock()
	if saveErr != nil {
		s.render(w, r, "⚠ Signed in with Tesla and saved refresh token, but could not save local state: "+saveErr.Error())
		return
	}
	msg := "✓ Signed in with Tesla; refresh token saved. Restart the gateway to use it for commands."
	if s.opts.Tokens != nil {
		msg = "✓ Signed in with Tesla; refresh token saved and in use. No restart needed."
	}
	s.render(w, r, msg)
}

func (s *Server) listVehicles(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimSpace(r.FormValue("access_token"))
	if tok == "" {
		// Try to mint an access token from the saved refresh token.
		if at, err := s.accessToken(); err == nil {
			tok = at
		}
	}
	if tok == "" {
		s.render(w, r, "✗ Provide an access token, or save a refresh token first.")
		return
	}
	vs, err := s.client().Vehicles(tok)
	if err != nil {
		s.render(w, r, "✗ List vehicles failed: "+err.Error())
		return
	}
	s.store.mu.Lock()
	s.store.st.Vehicles = vs
	saveErr := s.store.saveState()
	s.store.mu.Unlock()
	if saveErr != nil {
		s.render(w, r, "⚠ Found "+strconv.Itoa(len(vs))+" vehicle(s), but could not save local state: "+saveErr.Error())
		return
	}
	s.render(w, r, "✓ Found "+strconv.Itoa(len(vs))+" vehicle(s). Pair each one with the link below, then enroll.")
}

// saveEnrollment generates an ftc.json from the chosen profile + endpoint and writes it
// to the gateway's enroll file (used by step 7 / the relay). Validates the CA chain and
// writes ftc.json before committing UI state so a failed write never leaves UI and file out of sync.
func (s *Server) saveEnrollment(w http.ResponseWriter, r *http.Request) {
	s.enrollMu.Lock()
	defer s.enrollMu.Unlock()
	profile := strings.TrimSpace(r.FormValue("profile"))
	port, _ := strconv.Atoi(strings.TrimSpace(r.FormValue("port")))
	s.store.mu.Lock()
	newHostname := s.store.st.Hostname
	hasHostname := false
	if _, ok := r.PostForm["hostname"]; ok {
		raw := strings.TrimSpace(r.PostFormValue("hostname"))
		if raw != "" && !validHost(raw) {
			s.store.mu.Unlock()
			s.render(w, r, "✗ Telemetry hostname must be a bare host name, with no https://, port or path.")
			return
		}
		// Storing an empty override when equal to Domain keeps it following
		// later changes to step 1's Domain.
		if strings.EqualFold(raw, s.store.st.Domain) {
			raw = ""
		}
		newHostname = raw
		hasHostname = true
	}
	hostname := newHostname
	if hostname == "" {
		hostname = s.store.st.Domain
	}
	s.store.mu.Unlock()

	ftc := enroll.Generate(profile, hostname, port)
	ca, err := s.chain(r.FormValue("ca"))
	if err != nil {
		s.render(w, r, "✗ "+err.Error())
		return
	}
	if ca == "" {
		// The field always renders empty. Keep the chain already saved.
		if old, err := os.ReadFile(s.opts.EnrollFile); err == nil {
			ca = enroll.CA(old)
		}
	}
	ftc.CA = ca
	b, err := json.MarshalIndent(ftc, "", "  ")
	if err != nil {
		s.render(w, r, "✗ Could not build config: "+err.Error())
		return
	}
	if err := fsutil.AtomicWrite(s.opts.EnrollFile, b, 0o600); err != nil {
		s.render(w, r, "✗ Could not write "+s.opts.EnrollFile+": "+err.Error())
		return
	}

	s.store.mu.Lock()
	if hasHostname {
		s.store.st.Hostname = newHostname
	}
	s.store.st.Profile = profile
	s.store.st.Port = port
	saveErr := s.store.saveState()
	s.store.mu.Unlock()
	if saveErr != nil {
		s.render(w, r, "⚠ Saved "+s.opts.EnrollFile+", but could not save local state: "+saveErr.Error())
		return
	}
	est := enroll.EstimateCost(ftc)
	s.render(w, r, "✓ Saved enrollment ("+strconv.Itoa(est.EnrolledFields)+" signals, profile "+profile+"). Now enroll below.")
}

func (s *Server) enroll(w http.ResponseWriter, r *http.Request) {
	s.enrollMu.Lock()
	payload, err := os.ReadFile(s.opts.EnrollFile)
	s.enrollMu.Unlock()
	if err != nil {
		s.render(w, r, "✗ No enrollment config at "+s.opts.EnrollFile+". Save one in step 6b first.")
		return
	}
	if !enroll.HasCA(payload) {
		s.render(w, r, "✗ The saved config has no certificate chain (ca), and Tesla rejects it without one. Paste the chain in step 6b and save again.")
		return
	}
	s.store.mu.Lock()
	listed := len(s.store.st.Vehicles)
	cars := s.enrolling(s.store.st.Vehicles)
	s.store.mu.Unlock()
	vins := make([]string, 0, len(cars))
	for _, v := range cars {
		vins = append(vins, v.VIN)
	}
	body, err := enroll.Wrap(payload, vins)
	if errors.Is(err, enroll.ErrNoVINs) && listed > 0 {
		s.render(w, r, "✗ None of the configured cars ("+strings.Join(s.opts.VINs, ", ")+") is on this account.")
		return
	}
	if errors.Is(err, enroll.ErrNoVINs) {
		s.render(w, r, "✗ No cars to enroll. Run \"List vehicles\" in step 6 first.")
		return
	}
	if err != nil {
		s.render(w, r, "✗ "+err.Error())
		return
	}
	at, err := s.accessToken()
	if err != nil {
		s.render(w, r, "✗ Token refresh failed: "+err.Error())
		return
	}
	res, err := teslaoauth.PostEnroll(s.opts.ProxyURL, at, body, s.opts.ProxyTLS)
	if err != nil {
		s.render(w, r, "✗ Enroll failed: "+err.Error())
		return
	}
	s.render(w, r, enrollNotice(res))
}

// enrollNotice reports Tesla's answer: a skipped car needs action (the key
// paired, newer firmware, a free config slot), so it is never hidden behind
// "sent".
func enrollNotice(res teslaoauth.EnrollResult) string {
	if res.Updated == nil {
		raw := res.Raw
		if len(raw) > 300 {
			raw = raw[:300] + "..."
		}
		return "Telemetry config sent; Tesla answered: " + raw
	}
	sk := res.SkippedSummary()
	msg := "Telemetry config taken by " + strconv.Itoa(*res.Updated) + " car(s); a car adopts it once awake."
	switch {
	case *res.Updated > 0 && len(sk) == 0:
		msg = "✓ " + msg
	case *res.Updated > 0:
		msg = "⚠ " + msg
	default:
		msg = "✗ " + msg
	}
	if len(sk) > 0 {
		msg += " Tesla skipped " + strings.Join(sk, ", ") + "."
		if res.HasReason("missing_key") {
			msg += " missing_key: pair the key with the link in step 6, then enroll again."
		}
	}
	return msg
}

// enrolling is the listed cars step 7 enrolls: the configured ones, or all
// when none are configured.
func (s *Server) enrolling(listed []teslaoauth.Vehicle) []teslaoauth.Vehicle {
	if len(s.opts.VINs) == 0 {
		return listed
	}
	out := make([]teslaoauth.Vehicle, 0, len(listed))
	for _, v := range listed {
		if slices.Contains(s.opts.VINs, v.VIN) {
			out = append(out, v)
		}
	}
	return out
}

// chain returns the certificate chain for the enrollment config: the pasted
// PEM if there is one, else the file in Options.CAFile. Empty is allowed here
// so a config can still be saved; enroll refuses it later.
func (s *Server) chain(pasted string) (string, error) {
	pemText := strings.TrimSpace(pasted)
	if pemText == "" && s.opts.CAFile != "" {
		b, err := os.ReadFile(s.opts.CAFile)
		if err != nil {
			return "", fmt.Errorf("could not read the certificate chain at %s: %w", s.opts.CAFile, err)
		}
		pemText = strings.TrimSpace(string(b))
	}
	if pemText == "" {
		return "", nil
	}
	if b, _ := pem.Decode([]byte(pemText)); b == nil || b.Type != "CERTIFICATE" {
		return "", fmt.Errorf("the certificate chain is not PEM (expected -----BEGIN CERTIFICATE-----)")
	}
	return pemText + "\n", nil
}

// accessToken mints an access token from the saved refresh token.
//
// When the command relay is running it owns the credential and this delegates
// to it. Tesla rotates the refresh token on every use, so two independent
// refreshers is not a race that can be tuned away: whichever loses spends a
// token the other still holds.
//
// Standalone (commands disabled, no relay) the wizard refreshes for itself, and
// must persist the replacement Tesla hands back -- discarding it left the cache
// holding a spent credential, so the next enroll or restart failed to
// authenticate with nothing pointing at the cause.
func (s *Server) accessToken() (string, error) {
	if s.opts.Tokens != nil {
		return s.opts.Tokens.AccessToken()
	}
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	rt := s.readTokenCache()
	if rt == "" {
		return "", fmt.Errorf("no refresh token saved")
	}
	t, err := s.client().Refresh(rt)
	if err != nil {
		return "", err
	}
	if t.Refresh != "" && t.Refresh != rt && s.opts.TokenCache != "" {
		if err := fsutil.AtomicWrite(s.opts.TokenCache, []byte(t.Refresh), 0o600); err != nil {
			// The old token is already spent, so failing to record the new one
			// loses the credential entirely. Say so loudly.
			s.log.Error("could not persist rotated refresh token — re-paste one in the wizard",
				"path", s.opts.TokenCache, "err", err)
			return "", fmt.Errorf("persist rotated refresh token: %w", err)
		}
	}
	return t.Access, nil
}

// saveRefreshToken adopts an operator-pasted token through the owner, so the
// relay picks it up immediately instead of serving the one it read at startup.
func (s *Server) saveRefreshToken(tok string) error {
	if s.opts.Tokens != nil {
		return s.opts.Tokens.SetRefreshToken(tok)
	}
	s.tokenMu.Lock()
	defer s.tokenMu.Unlock()
	if s.opts.TokenCache == "" {
		// Returning nil here reported "saved" for a token stored nowhere.
		return fmt.Errorf("no token_cache path is configured, so the token cannot be stored")
	}
	return fsutil.AtomicWrite(s.opts.TokenCache, []byte(tok), 0o600)
}

func (s *Server) readTokenCache() string {
	if s.opts.TokenCache == "" {
		return ""
	}
	b, _ := os.ReadFile(s.opts.TokenCache)
	return strings.TrimSpace(string(b))
}
