// Command gateway runs the LLM gateway as a standalone binary behind a reverse
// proxy. The Yaegi Traefik plugin is built from the same root package, so the
// root package must never import this directory.
//
// The binary exists because Yaegi's ResponseWriter does not pass Flush through,
// so the plugin delivers SSE in one burst (traefik/traefik#10269). Compiled,
// streams arrive chunk by chunk.
//
// THE yaml IMPORT MUST STAY IN THIS PACKAGE. The root package is interpreted by
// Yaegi and by the Plugin Catalog analyzer, so its only non-stdlib import is
// oss-telemetry. `make yaegi-check` does not catch a violation.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	yaml "go.yaml.in/yaml/v3"

	traefikllmgateway "github.com/lukaszraczylo/traefik-llmgateway"
)

// version is the binary's version (-ldflags "-X main.version=..."). The root
// pluginVersion is a const, which -X silently ignores; only workflow-prepare.sh
// stamps it. -version reports this string, the admin API and telemetry report
// pluginVersion.
var version = "dev"

// Flag defaults. LLMGW_* env overrides them and an explicit flag overrides env.
const (
	defaultConfigPath     = "/etc/llmgateway/config.yaml"
	defaultListenAddr     = ":8080"
	defaultInstanceName   = "gateway"
	defaultLogLevel       = "info"
	defaultShutdownWait   = 30 * time.Second
	defaultDrainDelay     = 5 * time.Second
	defaultHealthPath     = "/healthz"
	defaultReadyPath      = "/readyz"
	defaultReadHeaderWait = 10 * time.Second
	defaultIdleTimeout    = 120 * time.Second
	defaultMaxHeaderBytes = 1 << 20
	refusedBodyWait       = 5 * time.Second
	defaultReloadEvery    = 5 * time.Second
	defaultReloadDrain    = 10 * time.Minute
)

// telemetryOptOutVars are the variables oss-telemetry reads to suppress its
// startup ping. The binary only reports which one is set.
var telemetryOptOutVars = []string{
	"DO_NOT_TRACK",
	"OSS_TELEMETRY_DISABLED",
	"TRAEFIK_LLMGATEWAY_DISABLE_TELEMETRY",
}

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "llmgw-bin ERROR %v\n", err)
		os.Exit(1)
	}
}

// options carries every resolved command-line/environment setting.
type options struct {
	configPath   string
	listenAddr   string
	name         string
	logLevel     string
	healthPath   string
	readyPath    string
	shutdownWait time.Duration
	drainDelay   time.Duration
	reloadEvery  time.Duration
	reloadDrain  time.Duration
	showVersion  bool
	check        bool
}

// parseOptions parses the flags; precedence is flag > env > default.
func parseOptions(args []string, stderr *os.File) (*options, error) {
	fs := flag.NewFlagSet("gateway", flag.ContinueOnError)
	fs.SetOutput(stderr)
	o := &options{}
	fs.StringVar(&o.configPath, "config", envOr("LLMGW_CONFIG", defaultConfigPath),
		"path to the gateway config file (YAML, or JSON when the name ends .json) [LLMGW_CONFIG]")
	fs.StringVar(&o.listenAddr, "listen", envOr("LLMGW_LISTEN", defaultListenAddr),
		"address to serve HTTP on [LLMGW_LISTEN]")
	fs.StringVar(&o.name, "name", envOr("LLMGW_NAME", defaultInstanceName),
		"instance name, used as the llmgw[<name>] log prefix [LLMGW_NAME]")
	fs.StringVar(&o.logLevel, "log-level", envOr("LLMGW_LOG_LEVEL", defaultLogLevel),
		"debug|info|warn|error. SCOPE: this filters only THIS BINARY's own lifecycle lines. "+
			"The gateway's own INFO/WARN/ERROR output is written unconditionally to stderr by the root "+
			"package (logger.go) through unexported helpers this command cannot reach, and is never filtered "+
			"[LLMGW_LOG_LEVEL]")
	fs.StringVar(&o.healthPath, "health-path", envOr("LLMGW_HEALTH_PATH", defaultHealthPath),
		"liveness path served by this binary, ahead of the gateway's own routes [LLMGW_HEALTH_PATH]")
	fs.StringVar(&o.readyPath, "ready-path", envOr("LLMGW_READY_PATH", defaultReadyPath),
		"readiness path served by this binary, ahead of the gateway's own routes [LLMGW_READY_PATH]")
	fs.DurationVar(&o.shutdownWait, "shutdown-timeout", envDurationOr("LLMGW_SHUTDOWN_TIMEOUT", defaultShutdownWait),
		"how long to wait for in-flight requests to finish before abandoning them [LLMGW_SHUTDOWN_TIMEOUT]")
	fs.DurationVar(&o.drainDelay, "drain-delay", envDurationOr("LLMGW_DRAIN_DELAY", defaultDrainDelay),
		"how long to keep serving after readiness starts failing, so the load balancer can drop this "+
			"endpoint before the listener closes [LLMGW_DRAIN_DELAY]")
	fs.DurationVar(&o.reloadEvery, "reload-interval", envDurationOr("LLMGW_RELOAD_INTERVAL", defaultReloadEvery),
		"how often to check the config file for changes; 0 turns polling off (SIGHUP still reloads) [LLMGW_RELOAD_INTERVAL]")
	fs.DurationVar(&o.reloadDrain, "reload-drain-timeout", envDurationOr("LLMGW_RELOAD_DRAIN_TIMEOUT", defaultReloadDrain),
		"how long to wait before warning that a replaced gateway still has in-flight requests; it closes only when the last one ends [LLMGW_RELOAD_DRAIN_TIMEOUT]")
	fs.BoolVar(&o.showVersion, "version", false, "print this binary's version and exit")
	fs.BoolVar(&o.check, "check", false, "validate the config file, contact no upstream, serve nothing and exit 0 or 1")
	if err := fs.Parse(args); err != nil {
		return nil, err
	}
	if o.reloadEvery < 0 {
		return nil, fmt.Errorf("-reload-interval must not be negative, got %s", o.reloadEvery)
	}
	if o.reloadDrain <= 0 {
		return nil, fmt.Errorf("-reload-drain-timeout must be positive, got %s", o.reloadDrain)
	}
	if o.healthPath == o.readyPath {
		return nil, fmt.Errorf("-health-path and -ready-path must differ (both are %q)", o.healthPath)
	}
	for _, p := range []string{o.healthPath, o.readyPath} {
		if !strings.HasPrefix(p, "/") {
			return nil, fmt.Errorf("health/ready path %q must start with /", p)
		}
	}
	return o, nil
}

// envOr returns the env value, or def when unset or empty: an empty Kubernetes
// `value:` is usually an accident.
func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// envDurationOr is envOr for a Go duration; a bad value is reported and def is
// used.
func envDurationOr(key string, def time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		fmt.Fprintf(os.Stderr, "llmgw-bin WARN %s=%q is not a duration (%v); using %s\n", key, v, err, def)
		return def
	}
	return d
}

// metricsCIDRWarning warns when metrics.allowedCIDRs is set. The allowlist
// skips the admin key by source address, and behind Traefik that address is
// always Traefik's, so a matching CIDR opens /metrics to every client.
func metricsCIDRWarning(cfg *traefikllmgateway.Config) (msg string, warn bool) {
	if cfg.Metrics == nil || len(cfg.Metrics.AllowedCIDRs) == 0 {
		return "", false
	}
	return "metrics.allowedCIDRs is set, but this binary runs BEHIND Traefik: the source address it " +
		"sees on every request is Traefik's own address, never the original caller's. An allowlist entry " +
		"that matches Traefik's own pod/service CIDR bypasses the admin key for every client that reaches " +
		"Traefik. Confirm the allowlist is scoped to this binary's actual peer address before relying on it.", true
}

// run is main's body; every exit returns an error.
func run() error {
	opts, err := parseOptions(os.Args[1:], os.Stderr)
	if err != nil {
		return err
	}
	if opts.showVersion {
		fmt.Println(version)
		return nil
	}
	log := newLogger(opts.logLevel)
	if opts.check {
		return checkConfig(context.Background(), opts.configPath, opts.name, os.Stdout, log)
	}

	log.info("starting version=%s name=%s config=%s listen=%s", version, opts.name, opts.configPath, opts.listenAddr)
	logTelemetryOptOut(log)

	// New can block for minutes on the discovery warm-fill, and SIGTERM must
	// abort it.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Registered before the build: an unhandled SIGHUP ends the process.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	defer signal.Stop(hup)

	raw, err := readStable(ctx, func() ([]byte, error) { return os.ReadFile(opts.configPath) }, stablePause) // #nosec G703 -- operator-supplied config path
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}

	build := gatewayBuilder(ctx, opts.configPath, opts.name, log)
	handler, err := build(raw)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		log.info("signal received during startup; exiting before serving")
		closeGateway(handler, log)
		return nil
	}

	sw := &swapHandler{}
	sw.cur.Store(loggedGeneration(handler, log, opts.reloadDrain))

	var ready atomic.Bool
	var running atomic.Int64
	rl := newReloader(opts.configPath, raw, build, sw, opts.reloadDrain, log)
	// Separate from ctx: a shutdown signal must not cancel the requests it drains.
	reqCtx, cancelRequests := context.WithCancel(rl.context(context.Background()))
	defer cancelRequests()
	srv := &http.Server{
		Addr: opts.listenAddr,
		Handler: traefikllmgateway.BoundUnreadBody(
			withHealth(countRequests(sw, &running), &ready, opts.healthPath, opts.readyPath), refusedBodyWait),
		BaseContext: func(net.Listener) context.Context { return reqCtx },
		// Bounds a Slowloris header trickle (and satisfies gosec G112).
		ReadHeaderTimeout: defaultReadHeaderWait,
		// ReadTimeout and WriteTimeout stay zero: they are absolute deadlines
		// that would cut long streams and slow uploads. Config.RequestTimeout,
		// Config.BodyReadTimeout and BoundUnreadBody bound those instead.
		ReadTimeout:    0,
		WriteTimeout:   0,
		IdleTimeout:    defaultIdleTimeout,
		MaxHeaderBytes: defaultMaxHeaderBytes,
	}

	// An idle MCP event stream never ends by itself and would block Shutdown.
	srv.RegisterOnShutdown(sw.drainIdleStreams)

	ready.Store(true)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	log.info("listening on %s (health %s, ready %s)", opts.listenAddr, opts.healthPath, opts.readyPath)

	reloadDone := make(chan struct{})
	go func() {
		defer close(reloadDone)
		rl.run(ctx, opts.reloadEvery, hup)
	}()

	select {
	case err := <-errCh:
		// ErrServerClosed only ever arrives after a Shutdown this
		// function did not start, so reaching it here is a real failure.
		if !errors.Is(err, http.ErrServerClosed) {
			stop()
			<-reloadDone
			sw.closeCurrent()
			return fmt.Errorf("listen on %s: %w", opts.listenAddr, err)
		}
		return nil
	case <-ctx.Done():
	}

	// The order below must not change. stop() restores default signal handling,
	// so a second SIGTERM kills the process at once.
	stop()
	log.info("signal received; draining")

	// Fail readiness before closing the listener, else rollouts produce 503s
	// while the load balancer still routes here.
	ready.Store(false)
	time.Sleep(opts.drainDelay)

	// Shutdown waits for in-flight handlers, so shutdownWait is how long a long
	// generation may run. Raise terminationGracePeriodSeconds with it.
	shutdownServer(srv, &running, cancelRequests, opts.shutdownWait, cutGrace, log)

	// The reloader exits on ctx; waiting for it means no swap lands after the close below.
	<-reloadDone

	// Only after shutdownServer: Close drops the Redis pool that draining
	// requests still need for accounting, and failOpen would hide the loss.
	sw.closeCurrent()
	log.info("stopped")
	return nil
}

// logConfigWarnings logs the config settings that mean something else, or nothing, in a standalone binary.
func logConfigWarnings(cfg *traefikllmgateway.Config, log *logger) {
	// passthroughUnknown forwards unknown paths to `next`, which does not exist
	// in a standalone binary: they get a 404. Warn, do not block.
	if cfg.PassthroughUnknown {
		log.warn("passthroughUnknown is set, but a standalone binary has no downstream to pass through to: " +
			"unknown routes return 404. Route non-gateway paths in Traefik instead.")
	}

	if msg, warn := metricsCIDRWarning(cfg); warn {
		log.warn(msg)
	}
}

// closeGateway closes h when it has Close. Comma-ok on a local interface: New
// returns http.Handler, which may be a wrapper.
func closeGateway(h http.Handler, log *logger) {
	c, ok := h.(interface{ Close() error })
	if !ok {
		return
	}
	if err := c.Close(); err != nil {
		log.error("gateway close: %v", err)
	}
}

// terminalHandler is the `next` passed to New. It must not be nil
// (passthroughUnknown dereferences it) and Traefik is in front, so it answers
// 404.
//
// The body mirrors writeOAIError (errors.go): OpenAI SDKs cannot parse a
// text/plain 404. main_test.go pins the shape.
func terminalHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{
				"message": "unknown route",
				"type":    "invalid_request_error",
				"code":    "404",
			},
		})
	})
}

// withHealth serves the health and ready paths and passes everything else
// through unchanged. No http.ServeMux: it cleans and redirects paths, which
// would break passthrough's raw EscapedPath handling.
//
// Liveness is unconditional: a provider or Redis outage must not restart pods.
// Readiness means "constructed and not shutting down".
func withHealth(next http.Handler, ready *atomic.Bool, healthPath, readyPath string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			switch r.URL.Path {
			case healthPath:
				writePlain(w, http.StatusOK, "ok")
				return
			case readyPath:
				if ready.Load() {
					writePlain(w, http.StatusOK, "ready")
					return
				}
				writePlain(w, http.StatusServiceUnavailable, "draining")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// writePlain answers the unauthenticated health endpoints with one word only.
func writePlain(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body + "\n"))
}

// loadConfig reads path into a *Config. The YAML-to-JSON round trip is
// mandatory (yamlToJSON); a .json file skips it. Unknown fields are rejected,
// so a typo such as "allowedCidrs" fails startup. The plugin form stays on
// Traefik's lenient decoder.
func loadConfig(path string) (*traefikllmgateway.Config, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- the operator names the config file
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return decodeConfig(path, raw)
}

// decodeConfig decodes raw the way loadConfig does. path picks the format by its extension and names errors.
func decodeConfig(path string, raw []byte) (*traefikllmgateway.Config, error) {
	var err error
	doc := raw
	if !strings.EqualFold(filepath.Ext(path), ".json") {
		if doc, err = yamlToJSON(raw); err != nil {
			return nil, fmt.Errorf("config %s: %w", path, err)
		}
	}
	cfg := traefikllmgateway.CreateConfig()
	dec := json.NewDecoder(bytes.NewReader(doc))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("config %s: data after the JSON value", path)
	}
	return cfg, nil
}

// yamlToJSON converts YAML to JSON through a generic map. Required: Config has
// json tags only, so yaml.v3 decoding it directly lowercases field names and
// drops every camelCase key (apiKey, baseUrl) with a nil error. Empty base URLs
// then fall back to the defaults, such as api.openai.com. main_test.go pins
// this.
func yamlToJSON(raw []byte) ([]byte, error) {
	var doc map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	// io.EOF here is an empty file, which decodes to the zero Config.
	if err := dec.Decode(&doc); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("parse yaml: %w", err)
	}
	// A closing "---" line makes an empty document, which holds no setting to lose.
	for {
		var rest any
		err := dec.Decode(&rest)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || rest != nil {
			return nil, errors.New("parse yaml: the file holds more than one document")
		}
	}
	j, err := json.Marshal(doc)
	if err != nil {
		// Usually a non-string nested key, for example an unquoted model id
		// `4.1:` under modelMeta or pricing.
		return nil, fmt.Errorf("convert yaml to json: %w "+
			"(a mapping key that YAML reads as a number or boolean cannot become a JSON object key — "+
			"quote it, e.g. \"4.1\": under modelMeta or pricing)", err)
	}
	return j, nil
}

// logTelemetryOptOut confirms an opt-out only for a value the client honours,
// and warns for any other non-empty value.
func logTelemetryOptOut(log *logger) {
	for _, k := range telemetryOptOutVars {
		if v := os.Getenv(k); telemetryTruthy(v) {
			log.info("anonymous usage reporting opted out via %s=%s", k, v)
			return
		}
	}
	for _, k := range telemetryOptOutVars {
		if v := os.Getenv(k); v != "" {
			log.warn("%s=%s is not a recognised opt-out value (1, true, yes, on); reporting stays enabled", k, v)
		}
	}
	log.info("anonymous usage reporting not opted out (set DO_NOT_TRACK=1 to disable); " +
		"only version-stamped release builds ever send a ping")
}

// telemetryTruthy mirrors the opt-out values oss-telemetry accepts (its telemetry.go, truthy).
func telemetryTruthy(s string) bool {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// logger levels only this binary's lifecycle lines; the gateway writes to
// stderr itself. Prefix llmgw-bin tells the two apart.
type logger struct {
	level int
}

// Log levels in threshold order.
const (
	levelDebug = iota
	levelInfo
	levelWarn
	levelError
)

// newLogger resolves a level name; an unknown one falls back to info and says
// so.
func newLogger(name string) *logger {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "debug":
		return &logger{level: levelDebug}
	case "info":
		return &logger{level: levelInfo}
	case "warn", "warning":
		return &logger{level: levelWarn}
	case "error":
		return &logger{level: levelError}
	default:
		fmt.Fprintf(os.Stderr, "llmgw-bin WARN unknown -log-level %q; using info\n", name)
		return &logger{level: levelInfo}
	}
}

func (l *logger) write(at int, label, format string, args ...any) {
	if at < l.level {
		return
	}
	fmt.Fprintf(os.Stderr, "llmgw-bin %s %s\n", label, fmt.Sprintf(format, args...))
}

func (l *logger) info(format string, args ...any)  { l.write(levelInfo, "INFO", format, args...) }
func (l *logger) warn(format string, args ...any)  { l.write(levelWarn, "WARN", format, args...) }
func (l *logger) error(format string, args ...any) { l.write(levelError, "ERROR", format, args...) }
