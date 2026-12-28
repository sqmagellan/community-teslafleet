// Command gateway is the community-teslafleet service: it ingests Tesla Fleet
// Telemetry (via fleet-telemetry's MQTT output) and exposes it as a local Fleet
// API (for TeslaMate to poll, free) and as Home Assistant MQTT auto-discovery.
package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/LasseLegarth/community-teslafleet/internal/commands"
	"github.com/LasseLegarth/community-teslafleet/internal/config"
	"github.com/LasseLegarth/community-teslafleet/internal/fleetapi"
	"github.com/LasseLegarth/community-teslafleet/internal/fsutil"
	"github.com/LasseLegarth/community-teslafleet/internal/hadiscovery"
	"github.com/LasseLegarth/community-teslafleet/internal/ingest"
	"github.com/LasseLegarth/community-teslafleet/internal/onboard"
	"github.com/LasseLegarth/community-teslafleet/internal/recorder"
	"github.com/LasseLegarth/community-teslafleet/internal/store"
	"github.com/LasseLegarth/community-teslafleet/internal/streamcfg"
	"github.com/LasseLegarth/community-teslafleet/internal/supervisor"
	"github.com/LasseLegarth/community-teslafleet/internal/telemetrywatch"
	"github.com/LasseLegarth/community-teslafleet/internal/vehicledata"
	"github.com/LasseLegarth/community-teslafleet/internal/wss"
)

func main() {
	cfgPath := flag.String("config", envOr("TGW_CONFIG", "/config/config.yaml"), "path to config.yaml")
	flag.Parse()

	// HA add-on: auto-configure the MQTT broker from the Supervisor (no-op standalone).
	config.DetectSupervisorMQTT()

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		slog.Error("config load failed", "err", err)
		os.Exit(1)
	}
	log := newLogger(cfg.LogLevel)
	log.Info("starting community-teslafleet",
		"vehicles", len(cfg.Vehicles), "fleetapi", cfg.FleetAPI.Enabled, "ha", cfg.HA.Enabled)
	if len(cfg.Vehicles) == 0 {
		log.Info("no vehicles configured — auto-discovering every car seen on the stream")
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Goroutines whose LAST action happens at shutdown. Registered here, before any
	// other defer, so the wait runs last — after the deferred Stop()/Close() calls.
	var bg sync.WaitGroup
	defer waitBackground(&bg, log)

	// The state snapshotter runs on its OWN context, cancelled only after ingest
	// has been stopped. Sharing the signal context raced: SIGTERM triggered the
	// final Save at the same instant the consumer was still applying its last
	// message, so an accepted update could be missing from disk after a clean
	// shutdown. Deferred here, so it runs immediately before waitBackground.
	persistCtx, cancelPersist := context.WithCancel(context.Background())
	defer cancelPersist()

	// All-in-one mode (HA add-on): run fleet-telemetry — and the vehicle-command
	// proxy when commands are enabled — as supervised child processes, and ingest
	// from the dispatcher they bind locally. Standalone leaves this off and runs
	// those as separate docker-compose services.
	var sup *supervisor.Supervisor
	if cfg.Stream.Embedded {
		sup = supervisor.New(log)
		// fleet-telemetry terminates the car's mutual TLS itself and won't start
		// without a server cert. Without a configured one, generate a self-signed
		// cert so it can start. That cert names only localhost, so the car will
		// not accept it for the public domain; say so on every boot.
		cert, key := cfg.Stream.TLSCert, cfg.Stream.TLSKey
		if cert == "" || key == "" {
			dir := filepath.Dir(cfg.Stream.FleetTelemetryConfig)
			cert = filepath.Join(dir, "certs", "self-signed-cert.pem")
			key = filepath.Join(dir, "certs", "self-signed-key.pem")
			if gen, err := streamcfg.EnsureSelfSigned(cert, key, ""); err != nil {
				log.Error("could not generate self-signed TLS cert", "err", err)
			} else if gen {
				log.Info("generated self-signed TLS cert for fleet-telemetry", "cert", cert)
			}
			log.Warn("no TLS certificate configured: fleet-telemetry is using a self-signed certificate that does not cover your domain, so the car will not accept it. Set tls_cert and tls_key (add-on, files in /ssl) or stream.tls_cert and stream.tls_key",
				"cert", cert)
		}
		// Generate the fleet-telemetry server config from our config every boot, so
		// port/namespace/TLS changes take effect and the binary always has a valid file.
		srvCfg := streamcfg.Build(cfg.Ingest.Namespace, cfg.Stream.ZMQBind,
			cert, key, cfg.Stream.TelemetryPort)
		if err := streamcfg.Write(cfg.Stream.FleetTelemetryConfig, srvCfg); err != nil {
			log.Error("could not write fleet-telemetry config", "path", cfg.Stream.FleetTelemetryConfig, "err", err)
		} else {
			certMode := "self-signed"
			if cfg.Stream.TLSCert != "" && cfg.Stream.TLSKey != "" {
				certMode = "provided"
			}
			log.Info("generated fleet-telemetry config",
				"path", cfg.Stream.FleetTelemetryConfig, "port", cfg.Stream.TelemetryPort, "tls", certMode)
		}
		sup.Add(supervisor.Process{
			Name: "fleet-telemetry",
			Path: cfg.Stream.FleetTelemetryBin,
			Args: []string{"-config", cfg.Stream.FleetTelemetryConfig},
		})
		// The vehicle-command proxy, when commands are on. Without this the
		// add-on shipped the binary, configured its path, and never ran it, so
		// the default proxy_url named a Compose service that does not resolve
		// here and every command failed at send time.
		//
		// Loopback only: this endpoint signs commands with the car's private key
		// and must not be reachable from the network. It gets a self-signed cert
		// of its own (not the telemetry key, which may be a real one), and the
		// relay trusts exactly that cert, checked for the name "localhost".
		if cfg.Commands.Enabled {
			dir := filepath.Dir(cfg.Stream.FleetTelemetryConfig)
			pCert := filepath.Join(dir, "certs", "proxy-cert.pem")
			pKey := filepath.Join(dir, "certs", "proxy-key.pem")
			if _, err := streamcfg.EnsureSelfSigned(pCert, pKey, "localhost"); err != nil {
				log.Error("could not generate the command proxy's TLS cert", "err", err)
			}
			port := strconv.Itoa(cfg.Stream.ProxyPort)
			cfg.Commands.ProxyURL = "https://127.0.0.1:" + port
			// The URL is an IP, but the generated cert names only localhost.
			if cfg.Commands.ProxyServerName == "" {
				cfg.Commands.ProxyServerName = "localhost"
			}
			if cfg.Commands.ProxyCAFile == "" && !cfg.Commands.ProxyInsecureSkipVerify {
				cfg.Commands.ProxyCAFile = pCert
			}
			sup.Add(supervisor.Process{
				Name: "vehicle-command-proxy",
				Path: cfg.Stream.ProxyBin,
				Env: []string{
					"TESLA_HTTP_PROXY_HOST=127.0.0.1",
					"TESLA_HTTP_PROXY_PORT=" + port,
					"TESLA_HTTP_PROXY_TIMEOUT=30s",
					"TESLA_HTTP_PROXY_TLS_CERT=" + pCert,
					"TESLA_HTTP_PROXY_TLS_KEY=" + pKey,
					"TESLA_KEY_FILE=" + filepath.Join(cfg.Onboard.DataDir, "private-key.pem"),
				},
			})
			log.Info("embedded command proxy", "url", cfg.Commands.ProxyURL)
		}
		// Ingest from the local dispatcher the embedded fleet-telemetry binds.
		cfg.Ingest.ZMQAddr = localZMQ(cfg.Stream.ZMQBind)
		sup.Start(ctx)
		log.Info("embedded stream mode: supervising upstream Tesla processes",
			"count", sup.Len(), "ingest", cfg.Ingest.ZMQAddr)
	}

	vins := make([]string, 0, len(cfg.Vehicles))
	for _, v := range cfg.Vehicles {
		vins = append(vins, v.VIN)
	}
	st := store.New(vins...)

	// Restore last-known field values from disk so an asleep/away car's sensors
	// (battery, charge-limit, plugged_in, …) survive a restart instead of reading
	// "unknown" until the car next wakes. Then keep the snapshot fresh in the
	// background.
	if p := cfg.State.SnapshotPath; p != "" {
		if n, err := st.Load(p); err != nil {
			log.Warn("state snapshot load failed", "path", p, "err", err)
		} else if n > 0 {
			log.Info("state snapshot restored", "path", p, "vehicles", n)
		}
		bg.Add(1)
		go func() {
			defer bg.Done()
			st.Persist(persistCtx, p, 30*time.Second, log)
		}()
	}

	// Load per-VIN templates (captured vehicle_data). Missing template → skeleton.
	tmpls := map[string]*vehicledata.Template{}
	for _, v := range cfg.Vehicles {
		t, err := vehicledata.LoadTemplate(v.Template)
		if err != nil {
			log.Warn("template", "vin", v.VIN, "err", err)
		}
		tmpls[v.VIN] = t
	}

	// Optional JSONL recorder (debug value changes over time, e.g. a whole drive).
	var rec *recorder.Recorder
	if cfg.Recording.Enabled {
		r, err := recorder.New(cfg.Recording.Path, cfg.Recording.MaxMB, log)
		if err != nil {
			log.Error("recorder init failed", "err", err)
		} else {
			rec = r
			defer rec.Close()
		}
	}

	// Telemetry consumer (brokerless ZMQ from fleet-telemetry).
	consumer := ingest.NewConsumer(cfg.Ingest, st, rec, log)
	if err := consumer.Start(); err != nil {
		log.Error("zmq ingest start failed", "err", err)
		os.Exit(1)
	}
	defer consumer.Stop()

	// Command relay (optional): HA buttons/switches → signed Tesla commands.
	// Track which vehicles had no configured display name (DisplayName == VIN)
	// BEFORE applying the disk cache, then load cached names synchronously before
	// HA/WSS/FleetAPI start so topic slugs are stable from tick 0.
	var autoNamedVINs []string
	for _, v := range cfg.Vehicles {
		if v.DisplayName == v.VIN {
			autoNamedVINs = append(autoNamedVINs, v.VIN)
		}
	}
	nameCachePath := displayNameCachePath(cfg)
	applyCachedDisplayNames(&cfg, nameCachePath, log)

	var relay *commands.Relay
	if cfg.Commands.Enabled {
		relay = commands.NewRelay(cfg.Commands, vins, st, log)
		log.Info("command relay enabled", "proxy", cfg.Commands.ProxyURL)
		go func(r *commands.Relay) {
			r.WarmToken()
			r.KeepTokenFresh(ctx)
		}(relay)
		// Prove the TLS hop now rather than at the first button press. The
		// embedded proxy may still be starting, so try for about 30 s.
		go func(r *commands.Relay) {
			var err error
			for i := 0; i < 6; i++ {
				if ctx.Err() != nil {
					return
				}
				if err = r.ProbeProxy(); err == nil {
					log.Info("command proxy reachable over TLS", "proxy", cfg.Commands.ProxyURL,
						"verified", !cfg.Commands.ProxyInsecureSkipVerify)
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
			log.Error("command proxy NOT reachable; commands will fail", "proxy", cfg.Commands.ProxyURL, "err", err)
		}(relay)
		if nameCachePath != "" && len(autoNamedVINs) > 0 {
			refreshDisplayNamesSync(ctx, relay, &cfg, nameCachePath, autoNamedVINs, log)
			go refreshDisplayNames(ctx, relay, nameCachePath, autoNamedVINs, log)
		} else if len(autoNamedVINs) > 0 {
			refreshDisplayNamesSync(ctx, relay, &cfg, "", autoNamedVINs, log)
		}
	}

	// Onboarding wizard (optional) — its own listener, off the auth-less Fleet API port.
	var osrv, wksrv *http.Server
	if cfg.Onboard.Enabled {
		obOpts := onboard.Options{
			DataDir:        cfg.Onboard.DataDir,
			Password:       cfg.Onboard.Password,
			Ingress:        os.Getenv("SUPERVISOR_TOKEN") != "", // HA add-on: served through ingress
			AuthHost:       cfg.Commands.AuthHost,
			AuthPath:       cfg.Commands.AuthPath,
			FleetAPI:       cfg.Commands.FleetAPIURL,
			ClientID:       cfg.Commands.ClientID,
			ClientSecret:   cfg.Commands.ClientSecret,
			RedirectURI:    cfg.Onboard.RedirectURI,
			Commands:       cfg.Commands.Enabled,
			ProxyURL:       cfg.Commands.ProxyURL,
			EnrollFile:     cfg.Commands.EnrollFile,
			TokenCache:     cfg.Commands.TokenCache,
			CAFile:         cfg.Onboard.CAFile,
			ProxyTLS:       onboardProxyTLS(cfg.Commands, log),
			VINs:           vins,
			DefaultProfile: cfg.Onboard.DefaultProfile,
		}
		if obOpts.CAFile == "" {
			obOpts.CAFile = cfg.Stream.TLSCert
		}
		// One owner for the rotating credential. With the relay up, the wizard
		// refreshes through it instead of alongside it, and a pasted token takes
		// effect without a restart.
		if relay != nil {
			obOpts.Tokens = relay
		}
		if ob, err := onboard.NewServer(obOpts, log); err != nil {
			log.Error("onboard init failed", "err", err)
		} else {
			osrv = &http.Server{Addr: cfg.Onboard.Listen, Handler: ob.Handler(), ReadHeaderTimeout: 10 * time.Second}
			go func() {
				log.Info("onboarding wizard listening", "addr", cfg.Onboard.Listen)
				if err := osrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
					log.Error("onboard server error", "err", err)
				}
			}()
			// Unauthenticated public endpoint serving the partner public key, so the
			// user can route their domain's /.well-known here (Tesla fetches it).
			if cfg.Onboard.WellKnownListen != "" {
				wksrv = &http.Server{Addr: cfg.Onboard.WellKnownListen, Handler: ob.WellKnownHandler(), ReadHeaderTimeout: 10 * time.Second}
				go func() {
					log.Info("well-known public-key endpoint listening", "addr", cfg.Onboard.WellKnownListen, "path", onboard.WellKnownPath)
					if err := wksrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
						log.Error("well-known server error", "err", err)
					}
				}()
			}
		}
	}

	// Home Assistant publisher (optional).
	var publisher *hadiscovery.Publisher
	if cfg.HA.Enabled {
		publisher = hadiscovery.NewPublisher(&cfg, st, relay, log)
		if err := publisher.Start(); err != nil {
			log.Error("ha publisher start failed", "err", err)
		} else {
			defer publisher.Stop()
		}
	}

	// Daily telemetry-config check runs whenever relay + FleetAPIURL are set,
	// even in the default HA-only profile where FleetAPI.Enabled is false.
	var tcfgWatch *telemetrywatch.Watcher
	if relay != nil && cfg.Commands.FleetAPIURL != "" && cfg.Commands.TelemetryConfigCheckHours > 0 && len(vins) > 0 {
		tcfgWatch = telemetrywatch.New(relay.TelemetryConfigContext, vins, log)
		go tcfgWatch.Run(ctx, 2*time.Minute, time.Duration(cfg.Commands.TelemetryConfigCheckHours)*time.Hour)
	}

	// Fleet API emulator + legacy WSS streaming (both TeslaMate-facing, same port).
	var srv *http.Server
	var wssSrv *wss.Server
	if cfg.FleetAPI.Enabled {
		api := fleetapi.NewServer(st, &cfg, tmpls, relay, cfg.Commands.EnrollFile, log)
		api.SetIngestHealth(consumer) // /healthz reports the real ingest link
		if tcfgWatch != nil {
			api.SetTelemetryConfigStatus(tcfgWatch)
		}
		router := api.Routes()
		wssSrv = wss.NewServer(st, &cfg, log)
		registerStreaming(router, wssSrv.Handler())
		srv = &http.Server{
			Addr:    cfg.HTTP.Listen,
			Handler: router,
			// WriteTimeout is intentionally left unset: the WSS handler serves
			// long-lived streaming connections.
			ReadHeaderTimeout: 10 * time.Second,
			ReadTimeout:       30 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
		go func() {
			log.Info("fleet api + wss listening", "addr", cfg.HTTP.Listen)
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Error("fleet api server error", "err", err)
			}
		}()
	}

	<-ctx.Done()
	log.Info("shutting down")
	// Ordered shutdown: stop ZMQ ingest first, flush state.json immediately so
	// no accepted record is lost, then tear down HTTP/WSS/MQTT/children in parallel.
	consumer.Stop()
	cancelPersist()
	waitBackground(&bg, log)

	sctx, scancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer scancel()
	var shutWG sync.WaitGroup
	for _, s := range []*http.Server{srv, osrv, wksrv} {
		if s != nil {
			shutWG.Add(1)
			go func(s *http.Server) {
				defer shutWG.Done()
				_ = s.Shutdown(sctx)
			}(s)
		}
	}
	if wssSrv != nil {
		shutWG.Add(1)
		go func() {
			defer shutWG.Done()
			wssSrv.Shutdown(sctx)
		}()
	}
	if publisher != nil {
		shutWG.Add(1)
		go func() {
			defer shutWG.Done()
			publisher.Stop()
		}()
	}
	if rec != nil {
		shutWG.Add(1)
		go func() {
			defer shutWG.Done()
			rec.Close()
		}()
	}
	if sup != nil {
		shutWG.Add(1)
		go func() {
			defer shutWG.Done()
			log.Info("waiting for supervised processes to stop")
			sup.Wait()
		}()
	}
	if relay != nil {
		shutWG.Add(1)
		go func() {
			defer shutWG.Done()
			if err := relay.Shutdown(sctx); err != nil {
				log.Warn("command relay token shutdown timed out", "err", err)
			}
		}()
	}
	shutWG.Wait()
}

// waitBackground waits for goroutines that flush something on the way out —
// today just the state snapshot that store.Persist writes when ctx is cancelled.
// It was started with a bare `go` and never waited on, so main returned and the
// process exited while that save was still in flight: the "saved on shutdown"
// guarantee was a race, and losing it silently costs up to one persist interval
// of field values, which is what makes an asleep car's sensors read unknown after
// a restart.
//
// Bounded, because a wedged goroutine must not be able to stop the process from
// exiting — a container runtime would just SIGKILL it, which is strictly worse.
func waitBackground(bg *sync.WaitGroup, log *slog.Logger) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		bg.Wait()
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		log.Warn("background tasks did not finish within 5s — state snapshot may be stale")
	}
}

// localZMQ turns a dispatcher bind address (e.g. tcp://0.0.0.0:5284) into the
// loopback address the gateway connects to for an embedded fleet-telemetry.
// onboardProxyTLS gives the wizard's enroll call the same proxy verification
// as the relay. A config error fails closed.
func onboardProxyTLS(c config.Commands, log *slog.Logger) *tls.Config {
	tc, err := commands.ProxyTLSConfig(c)
	if err != nil {
		log.Error("command proxy TLS config is unusable for the wizard's enroll", "err", err)
		return commands.FailClosedTLS()
	}
	return tc
}

func localZMQ(bind string) string {
	if i := strings.LastIndex(bind, ":"); i >= 0 {
		return "tcp://127.0.0.1" + bind[i:]
	}
	return "tcp://127.0.0.1:5284"
}

func newLogger(level string) *slog.Logger {
	lvl := slog.LevelInfo
	switch level {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func displayNameCachePath(cfg config.Config) string {
	switch {
	case cfg.Onboard.DataDir != "":
		return filepath.Join(cfg.Onboard.DataDir, "display-names.json")
	case cfg.State.SnapshotPath != "":
		return filepath.Join(filepath.Dir(cfg.State.SnapshotPath), "display-names.json")
	case cfg.Commands.TokenCache != "":
		return filepath.Join(filepath.Dir(cfg.Commands.TokenCache), "display-names.json")
	default:
		return ""
	}
}

func applyCachedDisplayNames(cfg *config.Config, path string, log *slog.Logger) {
	if path == "" {
		return
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var names map[string]string
	if err := json.Unmarshal(b, &names); err != nil {
		log.Warn("display name cache unreadable", "path", path, "err", err)
		return
	}
	for i := range cfg.Vehicles {
		if cfg.Vehicles[i].DisplayName != cfg.Vehicles[i].VIN {
			continue
		}
		if dn := strings.TrimSpace(names[cfg.Vehicles[i].VIN]); dn != "" {
			cfg.Vehicles[i].DisplayName = "Tesla - " + dn
			log.Info("loaded cached vehicle name", "name", cfg.Vehicles[i].DisplayName)
		}
	}
}

// refreshDisplayNamesSync resolves uncached auto-named vehicles with a short
// bounded timeout BEFORE HA discovery starts so first-run / add-on installs use
// the real vehicle name from tick 0 without stalling boot if Tesla is down.
func refreshDisplayNamesSync(ctx context.Context, relay *commands.Relay, cfg *config.Config, path string, autoNamedVINs []string, log *slog.Logger) {
	isAuto := make(map[string]bool, len(autoNamedVINs))
	for _, vin := range autoNamedVINs {
		isAuto[vin] = true
	}
	names := map[string]string{}
	if path != "" {
		if b, err := os.ReadFile(path); err == nil {
			_ = json.Unmarshal(b, &names)
			if names == nil {
				names = map[string]string{}
			}
		}
	}
	changed := false
	for i := range cfg.Vehicles {
		v := &cfg.Vehicles[i]
		if !isAuto[v.VIN] || v.DisplayName != v.VIN {
			continue
		}
		fctx, cancel := context.WithTimeout(ctx, 4*time.Second)
		dn, err := relay.VehicleDisplayNameContext(fctx, v.VIN)
		cancel()
		if err != nil {
			log.Warn("could not fetch vehicle display name at startup; keeping default", "vin", v.VIN, "err", err)
			continue
		}
		dn = strings.TrimSpace(dn)
		if dn != "" {
			v.DisplayName = "Tesla - " + dn
			log.Info("resolved vehicle name", "name", v.DisplayName)
			if names[v.VIN] != dn {
				names[v.VIN] = dn
				changed = true
			}
		}
	}
	if changed && path != "" {
		if b, err := json.MarshalIndent(names, "", "  "); err == nil {
			if err := fsutil.AtomicWrite(path, b, 0o600); err != nil {
				log.Warn("display name cache write failed", "path", path, "err", err)
			}
		}
	}
}

func refreshDisplayNames(ctx context.Context, relay *commands.Relay, path string, vins []string, log *slog.Logger) {
	names := map[string]string{}
	if b, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(b, &names)
		if names == nil {
			names = map[string]string{}
		}
	}
	changed := false
	for _, vin := range vins {
		if ctx.Err() != nil {
			return
		}
		dn, err := relay.VehicleDisplayName(vin)
		if err != nil {
			log.Warn("could not fetch vehicle display name; keeping default", "vin", vin, "err", err)
			continue
		}
		dn = strings.TrimSpace(dn)
		if dn != "" && names[vin] != dn {
			names[vin] = dn
			changed = true
			log.Info("cached vehicle display name for next start", "vin", vin, "name", dn)
		}
	}
	if !changed {
		return
	}
	b, err := json.MarshalIndent(names, "", "  ")
	if err != nil {
		return
	}
	if err := fsutil.AtomicWrite(path, b, 0o600); err != nil {
		log.Warn("display name cache write failed", "path", path, "err", err)
	}
}

func registerStreaming(router interface{ Handle(string, http.Handler) }, handler http.Handler) {
	router.Handle("/streaming/*", handler)
	router.Handle("/streaming", handler)
}
