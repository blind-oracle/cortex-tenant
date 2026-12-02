package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blind-oracle/go-common/logger"
	"github.com/golang/snappy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/prometheus/promql/parser"
	fh "github.com/valyala/fasthttp"
)

// errBodyTooLarge is returned when a request body exceeds the configured limit after decompression.
var errBodyTooLarge = errors.New("request body is too large")

// maxSnappyRatio bounds the compression ratio of Snappy. Its best case is a 3-byte copy
// element that produces 64 bytes, i.e. ~21x, so a larger decoded length is impossible.
const maxSnappyRatio = 32

type result struct {
	code     int
	body     []byte
	duration float64 // milliseconds
	tenant   string
	err      error
}

// requestMetrics are the metrics recorded for the upstream requests of a handler.
type requestMetrics struct {
	requests *prometheus.CounterVec
	errors   *prometheus.CounterVec
	duration *prometheus.HistogramVec
}

type processor struct {
	cfg config

	srv *fh.Server
	cli *fh.Client

	certs      *certReloader
	promParser parser.Parser

	maxDecompressedSize int

	shuttingDown atomic.Bool

	logger.Logger

	auth struct {
		egressHeader []byte
	}
}

func newProcessor(c config) (*processor, error) {
	p := &processor{
		cfg:                 c,
		Logger:              logger.NewSimpleLogger("proc"),
		promParser:          parser.NewParser(parser.Options{}),
		maxDecompressedSize: c.MaxDecompressedSize,
	}

	if p.maxDecompressedSize <= 0 {
		p.maxDecompressedSize = defaultMaxDecompressedSize
	}

	p.srv = &fh.Server{
		Name:    "cortex-tenant",
		Handler: p.handle,

		MaxRequestBodySize: 8 * 1024 * 1024,

		ReadTimeout:  c.Timeout,
		WriteTimeout: c.Timeout,
		IdleTimeout:  c.IdleTimeout,

		Concurrency: c.Concurrency,

		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12},
	}

	p.cli = &fh.Client{
		Name:               "cortex-tenant",
		ReadTimeout:        c.Timeout,
		WriteTimeout:       c.Timeout,
		MaxConnWaitTimeout: 1 * time.Second,
		MaxConnsPerHost:    c.MaxConnsPerHost,
		DialDualStack:      c.EnableIPv6,
		MaxConnDuration:    c.MaxConnDuration,
		TLSConfig:          &tls.Config{MinVersion: tls.VersionTLS12},
	}

	if caFile := c.Auth.Egress.TlsConfig.CaBundleFile; caFile != "" {
		caCert, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("unable to load CA bundle: %w", err)
		}

		caCertPool := x509.NewCertPool()
		if !caCertPool.AppendCertsFromPEM(caCert) {
			return nil, fmt.Errorf("no valid PEM certificates found in CA bundle %s", caFile)
		}

		p.cli.TLSConfig.RootCAs = caCertPool
	}

	if c.Auth.Egress.Username != "" {
		authString := []byte(c.Auth.Egress.Username + ":" + c.Auth.Egress.Password)
		p.auth.egressHeader = []byte("Basic " + base64.StdEncoding.EncodeToString(authString))
	}

	certFile, keyFile := c.Auth.Ingress.TlsConfig.CertFile, c.Auth.Ingress.TlsConfig.KeyFile
	if (certFile == "") != (keyFile == "") {
		return nil, errors.New("both TLS cert_file and key_file must be set to enable TLS")
	}

	if certFile != "" {
		certs, err := newCertReloader(certFile, keyFile, defaultCertReloadInterval, p.Logger)
		if err != nil {
			return nil, fmt.Errorf("unable to configure server TLS: %w", err)
		}

		p.certs = certs
		p.srv.TLSConfig.GetCertificate = certs.GetCertificate
	}

	// For testing
	if c.pipeOut != nil {
		p.cli.Dial = func(a string) (net.Conn, error) {
			return c.pipeOut.Dial()
		}
	}

	return p, nil
}

func (p *processor) run() (err error) {
	var l net.Listener

	// For testing
	if p.cfg.pipeIn == nil {
		if l, err = net.Listen("tcp", p.cfg.Listen); err != nil {
			return
		}
	} else {
		l = p.cfg.pipeIn
	}

	if p.certs == nil {
		go p.srv.Serve(l)
	} else {
		// Pass empty certFile and keyFile to ServeTLS because
		// the certificate comes from TLSConfig.GetCertificate.
		go p.srv.ServeTLS(l, "", "")
	}

	return
}

func (p *processor) handle(ctx *fh.RequestCtx) {
	switch string(ctx.Path()) {
	case "/alive":
		if p.shuttingDown.Load() {
			ctx.SetStatusCode(fh.StatusServiceUnavailable)
		}

	case "/push":
		if requirePost(ctx) {
			p.handleMetrics(ctx)
		}

	case "/loki/push":
		if requirePost(ctx) {
			p.handleLogs(ctx)
		}

	default:
		ctx.Error("Not found", fh.StatusNotFound)
	}
}

// requirePost responds with 405 and returns false if the request method isn't POST.
func requirePost(ctx *fh.RequestCtx) bool {
	if ctx.IsPost() {
		return true
	}

	// Error resets the response headers, so it must come first
	ctx.Error("Expecting POST", fh.StatusMethodNotAllowed)
	ctx.Response.Header.Set("Allow", fh.MethodPost)
	return false
}

// tenantPrefix returns the prefix to add to tenant IDs for this request.
func (p *processor) tenantPrefix(ctx *fh.RequestCtx) string {
	if p.cfg.Tenant.PrefixPreferSource {
		if src := ctx.Request.Header.Peek(p.cfg.Tenant.Header); len(src) > 0 {
			return string(src) + "-"
		}
	}

	return p.cfg.Tenant.Prefix
}

// metricTenant returns the tenant to use as a metric label value.
func (p *processor) metricTenant(tenant string) string {
	if p.cfg.MetricsIncludeTenant {
		return tenant
	}

	return ""
}

// decodeSnappy decompresses a Snappy block, enforcing the decompressed size limit
// before allocating the output buffer.
func (p *processor) decodeSnappy(b []byte) ([]byte, error) {
	n, err := snappy.DecodedLen(b)
	if err != nil {
		return nil, fmt.Errorf("unable to unpack Snappy: %w", err)
	}

	if n > p.maxDecompressedSize {
		return nil, fmt.Errorf("%w: %d bytes after decompression, limit is %d", errBodyTooLarge, n, p.maxDecompressedSize)
	}

	// snappy.Decode allocates the claimed length before finding out that the input is corrupt
	if n > maxSnappyRatio*len(b) {
		return nil, fmt.Errorf("unable to unpack Snappy: a decoded length of %d bytes is impossible for %d bytes", n, len(b))
	}

	decoded, err := snappy.Decode(nil, b)
	if err != nil {
		return nil, fmt.Errorf("unable to unpack Snappy: %w", err)
	}

	return decoded, nil
}

// decodeGzip decompresses a gzipped request body, enforcing the decompressed size limit.
func (p *processor) decodeGzip(ctx *fh.RequestCtx) ([]byte, error) {
	b, err := ctx.Request.BodyGunzipWithLimit(p.maxDecompressedSize)
	if errors.Is(err, fh.ErrBodyTooLarge) {
		return nil, fmt.Errorf("%w: limit is %d bytes after decompression", errBodyTooLarge, p.maxDecompressedSize)
	}

	if err != nil {
		return nil, fmt.Errorf("unable to unpack gzip: %w", err)
	}

	return b, nil
}

// bodyErrorStatus returns the HTTP status code for an error while decoding a request body.
func bodyErrorStatus(err error) int {
	if errors.Is(err, errBodyTooLarge) {
		return fh.StatusRequestEntityTooLarge
	}

	return fh.StatusBadRequest
}

// dispatch sends a request to the target for every tenant in parallel.
// The map keys are the final tenant IDs.
func (p *processor) dispatch(target string, clientIP net.Addr, reqID uuid.UUID, m map[string]func() ([]byte, error)) []result {
	var wg sync.WaitGroup
	res := make([]result, len(m))

	i := 0
	for tenant, bodyFunc := range m {
		wg.Add(1)

		go func(idx int) {
			defer wg.Done()
			res[idx] = p.send(target, clientIP, reqID, tenant, bodyFunc)
		}(i)

		i++
	}

	wg.Wait()
	return res
}

func (p *processor) send(target string, clientIP net.Addr, reqID uuid.UUID, tenant string, bodyFunc func() ([]byte, error)) (r result) {
	start := time.Now()
	r.tenant = tenant

	req := fh.AcquireRequest()
	resp := fh.AcquireResponse()

	defer func() {
		fh.ReleaseRequest(req)
		fh.ReleaseResponse(resp)
	}()

	buf, err := bodyFunc()
	if err != nil {
		r.err = err
		return
	}

	p.fillRequestHeaders(clientIP, reqID, tenant, req)

	if p.auth.egressHeader != nil {
		req.Header.SetBytesV("Authorization", p.auth.egressHeader)
	}

	req.Header.SetMethod(fh.MethodPost)
	req.SetRequestURI(target)
	req.SetBody(buf)

	if err = p.cli.DoTimeout(req, resp, p.cfg.Timeout); err != nil {
		r.err = err
		return
	}

	r.code = resp.Header.StatusCode()
	r.body = make([]byte, len(resp.Body()))
	copy(r.body, resp.Body())
	r.duration = float64(time.Since(start)) / float64(time.Millisecond)

	return
}

func (p *processor) fillRequestHeaders(
	clientIP net.Addr, reqID uuid.UUID, tenant string, req *fh.Request) {
	req.Header.Set("Content-Encoding", "snappy")
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("X-Prometheus-Remote-Write-Version", "0.1.0")
	req.Header.Set("X-Cortex-Tenant-Client", clientIP.String())
	req.Header.Set("X-Cortex-Tenant-ReqID", reqID.String())
	req.Header.Set(p.cfg.Tenant.Header, tenant)
}

// respond records the metrics for the upstream results and writes the response:
// the highest upstream status code with its body, 500 if any upstream request failed,
// or 204 regardless of the results if AcceptAll is enabled.
func (p *processor) respond(ctx *fh.RequestCtx, clientIP net.Addr, reqID uuid.UUID, results []result, rm requestMetrics) {
	var errs []error
	code, body := 0, []byte("Ok")

	for _, r := range results {
		metricTenant := p.metricTenant(r.tenant)
		rm.requests.WithLabelValues(metricTenant).Inc()

		if r.err != nil {
			rm.errors.WithLabelValues(metricTenant).Inc()
			errs = append(errs, fmt.Errorf("tenant %s: %w", r.tenant, r.err))
			p.Errorf("src=%s req_id=%s tenant=%s: %s", clientIP, reqID, r.tenant, r.err)
			continue
		}

		if (r.code < 200 || r.code >= 300) && p.cfg.LogResponseErrors {
			p.Errorf("src=%s req_id=%s tenant=%s: HTTP code %d (%s)", clientIP, reqID, r.tenant, r.code, string(r.body))
		}

		if r.code > code {
			code, body = r.code, r.body
		}

		rm.duration.WithLabelValues(strconv.Itoa(r.code), metricTenant).Observe(r.duration)
	}

	if p.cfg.Tenant.AcceptAll {
		ctx.SetStatusCode(fh.StatusNoContent)
		return
	}

	if len(errs) > 0 {
		ctx.Error(errors.Join(errs...).Error(), fh.StatusInternalServerError)
		return
	}

	// Pass back max status code from upstream response
	ctx.SetBody(body)
	ctx.SetStatusCode(code)
}

func (p *processor) close() (err error) {
	// Signal that we're shutting down
	p.shuttingDown.Store(true)
	// Let healthcheck detect that we're offline
	time.Sleep(p.cfg.TimeoutShutdown)
	// Shutdown
	err = p.srv.Shutdown()

	if p.certs != nil {
		p.certs.Stop()
	}

	return err
}
