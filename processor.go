package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blind-oracle/go-common/logger"
	"github.com/dyson/certman"
	"github.com/golang/snappy"
	"github.com/google/uuid"
	"github.com/prometheus/prometheus/promql/parser"
	fh "github.com/valyala/fasthttp"
)

// errBodyTooLarge is returned when a request body exceeds the configured limit after decompression.
var errBodyTooLarge = errors.New("request body is too large")

type result struct {
	code     int
	body     []byte
	duration float64
	tenant   string
	err      error
}

type processor struct {
	cfg config

	srv *fh.Server
	cli *fh.Client

	promParser parser.Parser

	maxDecompressedSize int

	shuttingDown uint32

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

		TLSConfig: &tls.Config{},
	}

	p.cli = &fh.Client{
		Name:               "cortex-tenant",
		ReadTimeout:        c.Timeout,
		WriteTimeout:       c.Timeout,
		MaxConnWaitTimeout: 1 * time.Second,
		MaxConnsPerHost:    c.MaxConnsPerHost,
		DialDualStack:      c.EnableIPv6,
		MaxConnDuration:    c.MaxConnDuration,
		TLSConfig:          &tls.Config{},
	}

	if caFile := c.Auth.Egress.TlsConfig.CaBundleFile; caFile != "" {
		caCert, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("unable to load CA bundle: %w", err)
		}

		caCertPool := x509.NewCertPool()
		caCertPool.AppendCertsFromPEM(caCert)
		p.cli.TLSConfig.RootCAs = caCertPool
	}

	if c.Auth.Egress.Username != "" {
		authString := []byte(fmt.Sprintf("%s:%s", c.Auth.Egress.Username, c.Auth.Egress.Password))
		p.auth.egressHeader = []byte("Basic " + base64.StdEncoding.EncodeToString(authString))
	}

	if c.Auth.Ingress.TlsConfig.CertFile != "" && c.Auth.Ingress.TlsConfig.KeyFile != "" {
		cm, err := certman.New(
			c.Auth.Ingress.TlsConfig.CertFile,
			c.Auth.Ingress.TlsConfig.KeyFile,
		)
		if err != nil {
			return nil, fmt.Errorf("unable to configure server TLS: %w", err)
		}
		err = cm.Watch()
		if err != nil {
			return nil, fmt.Errorf("unable to configure server TLS: %w", err)
		}

		p.srv.TLSConfig.GetCertificate = cm.GetCertificate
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

	if p.srv.TLSConfig.GetCertificate == nil {
		go p.srv.Serve(l)
	} else {
		// Just pass empty certFile and keyFile to serveTLS because we have
		// overriden the static behaviour with CertMan in the processor setup.
		go p.srv.ServeTLS(l, "", "")
	}
	return
}

func (p *processor) handle(ctx *fh.RequestCtx) {
	if bytes.Equal(ctx.Path(), []byte("/alive")) {
		if atomic.LoadUint32(&p.shuttingDown) == 1 {
			ctx.SetStatusCode(fh.StatusServiceUnavailable)
		}

		return
	}

	if !bytes.Equal(ctx.Request.Header.Method(), []byte("POST")) {
		ctx.Error("Expecting POST", fh.StatusBadRequest)
		return
	}

	if bytes.Equal(ctx.Path(), []byte("/push")) {
		p.handleMetrics(ctx)
		return
	}

	if bytes.Equal(ctx.Path(), []byte("/loki/push")) {
		p.handleLogs(ctx)
		return
	}

	ctx.SetStatusCode(fh.StatusNotFound)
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

func (p *processor) dispatch(target string, clientIP net.Addr, reqID uuid.UUID, tenantPrefix string, m map[string]func() ([]byte, error)) (res []result) {
	var wg sync.WaitGroup
	res = make([]result, len(m))

	i := 0
	for tenant, bodyFunc := range m {
		wg.Add(1)

		go func(idx int, tenant string, bodyFunc func() ([]byte, error)) {
			defer wg.Done()

			r := p.send(target, clientIP, reqID, tenant, bodyFunc)
			res[idx] = r
		}(i, tenantPrefix+tenant, bodyFunc)

		i++
	}

	wg.Wait()
	return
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
	r.duration = time.Since(start).Seconds() / 1000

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

func (p *processor) close() (err error) {
	// Signal that we're shutting down
	atomic.StoreUint32(&p.shuttingDown, 1)
	// Let healthcheck detect that we're offline
	time.Sleep(p.cfg.TimeoutShutdown)
	// Shutdown
	return p.srv.Shutdown()
}
