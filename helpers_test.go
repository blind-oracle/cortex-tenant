package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/google/uuid"
	"github.com/grafana/loki/pkg/push"
	"github.com/prometheus/prometheus/prompb"
	"github.com/stretchr/testify/require"

	fh "github.com/valyala/fasthttp"
	fhu "github.com/valyala/fasthttp/fasthttputil"
)

// baseTestConfig is the config used by newTestEnv before applying the test's own changes.
const baseTestConfig = `
target: http://cortex/api/v1/push
timeout: 1s
metrics_include_tenant: true
log_response_errors: true
tenant:
  default: default
  label_list:
    - __tenant__
    - __foo__
    - __bar__
`

// Gets a random UUID for testing.
//
// Fails the test immediately if the UUID fails to generate.
func getUUID(t *testing.T) uuid.UUID {
	id, err := uuid.NewRandom()
	require.NoError(t, err)

	return id
}

// Gets a net.Addr for testing.
func getClientIP() net.Addr {
	return &net.IPAddr{
		IP: net.IPv4(10, 10, 10, 1),
	}
}

// An empty body callback function
//
// Used to allow us to call send() even though we do not care about the body
// contents at all.
func emptyBodyFunc() ([]byte, error) {
	return nil, nil
}

// Writes content to a file in a temporary directory and returns its path.
func writeTempFile(t *testing.T, name string, content []byte) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), name)
	require.NoError(t, os.WriteFile(path, content, 0o600))

	return path
}

// Loads a config from YAML, with the defaults applied.
func loadTestConfig(t *testing.T, yamlCfg string) *config {
	t.Helper()

	cfg, err := configLoad(writeTempFile(t, "config.yml", []byte(yamlCfg)))
	require.NoError(t, err)

	return cfg
}

// Signs the given certificate after adding some sensible required
// values
func signCert(t *testing.T, cert, parent *x509.Certificate, pubKey, caPriv any) []byte {
	cert.NotBefore = time.Now().Add(-time.Minute).UTC()
	cert.NotAfter = time.Now().Add(5 * time.Minute).UTC()
	cert.BasicConstraintsValid = true

	signed, err := x509.CreateCertificate(rand.Reader, cert, parent, pubKey, caPriv)
	require.NoError(t, err)

	return signed
}

// Generates a private key pair for testing
func makePrivateKey(t *testing.T) (any, any) {
	pubKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)

	return pubKey, privateKey
}

// Generates a self signed CA for testing
func generateCA(t *testing.T, cn string) ([]byte, any) {
	cert := x509.Certificate{
		Subject: pkix.Name{
			CommonName: cn,
		},
		IsCA: true,
	}
	pubKey, privateKey := makePrivateKey(t)

	return signCert(t, &cert, &cert, pubKey, privateKey), privateKey
}

// Generates a self signed CA and writes it to the given writer
//
// It returns the string representation of the subject
func generateAndWriteCA(t *testing.T, w io.Writer, cn string) string {
	signed, _ := generateCA(t, cn)

	require.NoError(t, pem.Encode(w, &pem.Block{
		Type:  "CERTIFICATE",
		Bytes: signed,
	}))

	return "CN=" + cn
}

// Generates a CA and returns the parsed certificate and its private key
func generateParsedCA(t *testing.T, cn string) (*x509.Certificate, any) {
	signed, privateKey := generateCA(t, cn)

	ca, err := x509.ParseCertificate(signed)
	require.NoError(t, err)

	return ca, privateKey
}

// Creates a PEM-encoded cert and key for the "test" host with the given
// common name, signed by the given CA
func makeCertKeyPEM(t *testing.T, cn string, ca *x509.Certificate, caPriv any) (certPEM, keyPEM []byte) {
	cert := x509.Certificate{
		Subject: pkix.Name{
			CommonName: cn,
		},
		DNSNames: []string{"test"},
	}
	pubKey, privateKey := makePrivateKey(t)

	certPEM = pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: signCert(t, &cert, ca, pubKey, caPriv),
	})

	marshalledKey, err := x509.MarshalPKCS8PrivateKey(privateKey)
	require.NoError(t, err)

	keyPEM = pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: marshalledKey,
	})

	return certPEM, keyPEM
}

// Creates a cert and key for the "test" host signed by the given CA, writes them
// to a temporary directory and returns their paths
func makeCertKeyPair(t *testing.T, ca *x509.Certificate, caPriv any) (certFile, keyFile string) {
	certPEM, keyPEM := makeCertKeyPEM(t, "test", ca, caPriv)

	dir := t.TempDir()
	certFile = filepath.Join(dir, "tls.crt")
	keyFile = filepath.Join(dir, "tls.key")

	require.NoError(t, os.WriteFile(certFile, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyFile, keyPEM, 0o600))

	return certFile, keyFile
}

// upstreamRequest is a request received by the fake upstream.
type upstreamRequest struct {
	tenant        string
	authorization string
	body          []byte // Snappy-decoded body
}

// upstream is a fake Cortex/Loki that records the requests it receives.
type upstream struct {
	mu     sync.Mutex
	reqs   []upstreamRequest
	status map[string]int // response code per tenant, 200 if not set
	delay  time.Duration
}

func (u *upstream) handler(ctx *fh.RequestCtx) {
	u.mu.Lock()
	delay := u.delay
	u.mu.Unlock()

	time.Sleep(delay)

	body, err := snappy.Decode(nil, ctx.Request.Body())
	if err != nil {
		ctx.Error(err.Error(), fh.StatusBadRequest)
		return
	}

	tenant := string(ctx.Request.Header.Peek("X-Scope-OrgID"))

	u.mu.Lock()
	u.reqs = append(u.reqs, upstreamRequest{
		tenant:        tenant,
		authorization: string(ctx.Request.Header.Peek("Authorization")),
		body:          body,
	})
	code := u.status[tenant]
	u.mu.Unlock()

	if code == 0 || code == fh.StatusOK {
		ctx.SetBodyString("Ok")
		return
	}

	ctx.Error("error for "+tenant, code)
}

func (u *upstream) setStatus(tenant string, code int) {
	u.mu.Lock()
	defer u.mu.Unlock()

	u.status[tenant] = code
}

func (u *upstream) requests() []upstreamRequest {
	u.mu.Lock()
	defer u.mu.Unlock()

	return append([]upstreamRequest(nil), u.reqs...)
}

// byTenant returns the received requests by tenant, failing if a tenant got more than one.
func (u *upstream) byTenant(t *testing.T) map[string]upstreamRequest {
	t.Helper()

	m := map[string]upstreamRequest{}
	for _, r := range u.requests() {
		_, dup := m[r.tenant]
		require.False(t, dup, "tenant %s received more than one request", r.tenant)
		m[r.tenant] = r
	}

	return m
}

// testEnv is a running processor connected to a fake upstream through in-memory pipes.
type testEnv struct {
	cfg *config
	p   *processor
	up  *upstream
	cli *fh.Client

	upSrv      *fh.Server
	upStopOnce sync.Once
}

// newTestEnv starts a processor with baseTestConfig, changed by the optional setup function.
func newTestEnv(t *testing.T, setup func(*config)) *testEnv {
	t.Helper()

	cfg := loadTestConfig(t, baseTestConfig)
	if setup != nil {
		setup(cfg)
	}

	cfg.pipeIn = fhu.NewInmemoryListener()
	cfg.pipeOut = fhu.NewInmemoryListener()

	p, err := newProcessor(*cfg)
	require.NoError(t, err)
	require.NoError(t, p.run())

	e := &testEnv{
		cfg: cfg,
		p:   p,
		up:  &upstream{status: map[string]int{}},
		cli: &fh.Client{
			Dial: func(string) (net.Conn, error) {
				return cfg.pipeIn.Dial()
			},
		},
	}

	e.upSrv = &fh.Server{Handler: e.up.handler}
	go e.upSrv.Serve(cfg.pipeOut)

	t.Cleanup(func() {
		_ = p.close()
		e.stopUpstream()
	})

	return e
}

// stopUpstream makes the upstream unreachable.
func (e *testEnv) stopUpstream() {
	e.upStopOnce.Do(func() {
		// Close the listener directly: Shutdown does nothing if Serve hasn't started yet
		_ = e.cfg.pipeOut.Close()
		_ = e.upSrv.Shutdown()
	})
}

type testResponse struct {
	code  int
	body  string
	allow string
}

// request sends a request to the processor. Headers are given as key, value pairs.
func (e *testEnv) request(t *testing.T, method, path string, body []byte, headers ...string) testResponse {
	t.Helper()

	req := fh.AcquireRequest()
	resp := fh.AcquireResponse()
	defer func() {
		fh.ReleaseRequest(req)
		fh.ReleaseResponse(resp)
	}()

	req.Header.SetMethod(method)
	req.Header.SetNoDefaultContentType(true)
	req.SetRequestURI("http://test" + path)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	req.SetBody(body)

	require.NoError(t, e.cli.Do(req, resp))

	return testResponse{
		code:  resp.StatusCode(),
		body:  string(resp.Body()),
		allow: string(resp.Header.Peek("Allow")),
	}
}

// Creates a timeseries with one sample and the given label name, value pairs.
func series(lbls ...string) prompb.TimeSeries {
	ts := prompb.TimeSeries{
		Samples: []prompb.Sample{{Value: 1, Timestamp: 1000}},
	}

	for i := 0; i+1 < len(lbls); i += 2 {
		ts.Labels = append(ts.Labels, prompb.Label{Name: lbls[i], Value: lbls[i+1]})
	}

	return ts
}

// Encodes a remote write request: Snappy-compressed protobuf.
func promWriteBody(t *testing.T, wr *prompb.WriteRequest) []byte {
	t.Helper()

	b, err := wr.Marshal()
	require.NoError(t, err)

	return snappy.Encode(nil, b)
}

func promSeriesBody(t *testing.T, ts ...prompb.TimeSeries) []byte {
	return promWriteBody(t, &prompb.WriteRequest{Timeseries: ts})
}

// Decodes a remote write request body received by the upstream (already Snappy-decoded).
func decodePromWrite(t *testing.T, b []byte) *prompb.WriteRequest {
	t.Helper()

	wr := &prompb.WriteRequest{}
	require.NoError(t, wr.Unmarshal(b))

	return wr
}

// Creates a log entry with the given structured metadata name, value pairs.
func lokiEntry(line string, sm ...string) push.Entry {
	e := push.Entry{
		Timestamp: time.Unix(0, 1700000000000000000).UTC(),
		Line:      line,
	}

	for i := 0; i+1 < len(sm); i += 2 {
		e.StructuredMetadata = append(e.StructuredMetadata, push.LabelAdapter{Name: sm[i], Value: sm[i+1]})
	}

	return e
}

func lokiStream(labels string, entries ...push.Entry) push.Stream {
	return push.Stream{Labels: labels, Entries: entries}
}

// Encodes a Loki push request: Snappy-compressed protobuf.
func lokiPushBody(t *testing.T, streams ...push.Stream) []byte {
	t.Helper()

	b, err := (&push.PushRequest{Streams: streams}).Marshal()
	require.NoError(t, err)

	return snappy.Encode(nil, b)
}

// Decodes a Loki push request body received by the upstream (already Snappy-decoded).
func decodeLokiPush(t *testing.T, b []byte) *push.PushRequest {
	t.Helper()

	req := &push.PushRequest{}
	require.NoError(t, req.Unmarshal(b))

	return req
}
