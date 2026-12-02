package main

import (
	"encoding/json"
	"errors"
	"flag"
	"net"
	"net/http"
	"net/http/pprof"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	log "github.com/sirupsen/logrus"
)

var (
	Version string
)

const (
	auxReadHeaderTimeout = 10 * time.Second
	auxReadTimeout       = 10 * time.Second
	auxIdleTimeout       = 60 * time.Second
)

// newMetricsMux returns the handler of the metrics listener. It only serves /metrics.
func newMetricsMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	return mux
}

// newPprofMux returns the handler of the profiling listener.
// The handlers are registered explicitly so that they are never exposed through http.DefaultServeMux.
// Like in net/http/pprof, they only accept GET: POST /symbol reads a request body of any size.
func newPprofMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /debug/pprof/", pprof.Index)
	mux.HandleFunc("GET /debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("GET /debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("GET /debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("GET /debug/pprof/trace", pprof.Trace)
	return mux
}

// newAuxServer returns an HTTP server for the metrics and profiling listeners.
// ReadTimeout also bounds reading a request body, which ReadHeaderTimeout and IdleTimeout
// don't: a client could otherwise send a Content-Length and never send the body.
// No WriteTimeout is set because CPU profiles take 30s by default.
func newAuxServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: auxReadHeaderTimeout,
		ReadTimeout:       auxReadTimeout,
		IdleTimeout:       auxIdleTimeout,
	}
}

func serveAux(name string, srv *http.Server) {
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("Unable to serve %s on %s: %s", name, srv.Addr, err)
		}
	}()
}

// plaintextAuthTargets returns the targets that would receive the egress basic auth credentials
// in plain text over the network. Plain HTTP to a loopback address doesn't leave the host.
func plaintextAuthTargets(cfg *config) (targets []string) {
	if cfg.Auth.Egress.Username == "" {
		return nil
	}

	for _, t := range []string{cfg.Target, cfg.TargetLoki} {
		u, err := url.Parse(t)
		if err != nil || u.Scheme != "https" && !isLoopbackHost(u.Hostname()) {
			targets = append(targets, t)
		}
	}

	return targets
}

// isLoopbackHost reports whether the host is localhost or a loopback IP address.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}

	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func main() {
	cfgFile := flag.String("config", "", "Path to a config file")
	flag.Parse()

	cfg, err := configLoad(*cfgFile)
	if err != nil {
		log.Fatal(err)
	}

	lvl, err := log.ParseLevel(cfg.LogLevel)
	if err != nil {
		log.Fatalf("Unable to parse log level: %s", err)
	}

	log.SetLevel(lvl)

	serveAux("metrics", newAuxServer(cfg.ListenMetricsAddress, newMetricsMux()))

	if cfg.ListenPprof != "" {
		serveAux("pprof", newAuxServer(cfg.ListenPprof, newPprofMux()))
	}

	safeCfg := cfg.redacted()
	if cfgJSON, err := json.Marshal(safeCfg); err == nil {
		log.Warnf("Effective config: %s", cfgJSON)
	}

	for _, t := range plaintextAuthTargets(cfg) {
		log.Warnf("Egress basic auth is configured, but target %q doesn't use HTTPS: credentials will be sent in plain text", redactURL(t))
	}

	proc, err := newProcessor(*cfg)
	if err != nil {
		log.Fatalf("Unable to create processor: %s", err)
	}

	if err = proc.run(); err != nil {
		log.Fatalf("Unable to start: %s", err)
	}

	log.Warnf("Listening on %s, sending to %s and %s", cfg.Listen, safeCfg.Target, safeCfg.TargetLoki)
	log.Warnf("Started v%s", strings.TrimPrefix(Version, "v"))

	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGTERM, os.Interrupt)
	<-ch

	log.Warn("Shutting down, draining requests")
	if err = proc.close(); err != nil {
		log.Errorf("Error during shutdown: %s", err)
	}

	log.Warnf("Finished")
}
