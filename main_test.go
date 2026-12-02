package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func get(t *testing.T, h http.Handler, path string) int {
	t.Helper()

	return serve(t, h, http.MethodGet, path)
}

func serve(t *testing.T, h http.Handler, method, path string) int {
	t.Helper()

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))

	return rec.Code
}

// Tests that the metrics listener doesn't expose pprof
func Test_newMetricsMux(t *testing.T) {
	mux := newMetricsMux()

	assert.Equal(t, http.StatusOK, get(t, mux, "/metrics"))
	assert.Equal(t, http.StatusNotFound, get(t, mux, "/debug/pprof/"))
	assert.Equal(t, http.StatusNotFound, get(t, mux, "/debug/pprof/cmdline"))
	assert.Equal(t, http.StatusNotFound, get(t, mux, "/"))
}

func Test_newPprofMux(t *testing.T) {
	mux := newPprofMux()

	assert.Equal(t, http.StatusOK, get(t, mux, "/debug/pprof/"))
	assert.Equal(t, http.StatusOK, get(t, mux, "/debug/pprof/cmdline"))
	assert.Equal(t, http.StatusOK, get(t, mux, "/debug/pprof/heap"))
	assert.Equal(t, http.StatusNotFound, get(t, mux, "/metrics"))

	// Only GET, like the standard library: POST /symbol reads a request body of any size
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/symbol", "/debug/pprof/cmdline"} {
		assert.Equal(t, http.StatusMethodNotAllowed, serve(t, mux, http.MethodPost, path), path)
	}
}

func Test_newAuxServer(t *testing.T) {
	srv := newAuxServer("127.0.0.1:0", http.NotFoundHandler())

	assert.Equal(t, "127.0.0.1:0", srv.Addr)
	assert.Equal(t, auxReadHeaderTimeout, srv.ReadHeaderTimeout)
	assert.Equal(t, auxReadTimeout, srv.ReadTimeout)
	assert.Zero(t, srv.WriteTimeout, "CPU profiles take 30s")
	assert.Equal(t, auxIdleTimeout, srv.IdleTimeout)
}

func Test_plaintextAuthTargets(t *testing.T) {
	cfg := loadTestConfig(t, "target: http://cortex\n")
	assert.Empty(t, plaintextAuthTargets(cfg), "no auth configured")

	const auth = "auth:\n  egress:\n    username: u\n    password: p\n"

	for targets, want := range map[string][]string{
		// The default Loki target is plain HTTP, but to the loopback interface
		"target: http://cortex\n":                                         {"http://cortex"},
		"target: HTTPS://cortex\ntarget_loki: http://loki:3100\n":         {"http://loki:3100"},
		"target: https://cortex\ntarget_loki: https://loki\n":             nil,
		"target: http://localhost:9091/push\n":                            nil,
		"target: http://127.0.0.2:9091/push\n":                            nil,
		"target: http://[::1]:9091/push\ntarget_loki: http://10.0.0.1/\n": {"http://10.0.0.1/"},
	} {
		cfg := loadTestConfig(t, targets+auth)
		assert.Equal(t, want, plaintextAuthTargets(cfg), targets)
	}
}
