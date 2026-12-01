package main

import (
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/base64"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fh "github.com/valyala/fasthttp"
	fhu "github.com/valyala/fasthttp/fasthttputil"
)

// Runs a config test
//
// cfgSetup is an optional callback to allow calling tests to configure the
// config struct to their needs.
//
// handler is the mock callback handler for the upstream server. Most assertions
// are expected to happen in this.
func runConfigTest(t *testing.T, cfgSetup func(*config), handler fh.RequestHandler) result {
	cfg := config{}
	cfg.Tenant.Header = "X-Scope-OrgID"
	cfg.Timeout = 10 * time.Second
	cfg.pipeOut = fhu.NewInmemoryListener()

	if cfgSetup != nil {
		cfgSetup(&cfg)
	}

	p, err := newProcessor(cfg)
	require.NoError(t, err)

	s := &fh.Server{
		Handler: func(ctx *fh.RequestCtx) {
			handler(ctx)

			// Always return something to ensure p.send doesn't timeout
			ctx.WriteString("ok")
		},
	}

	go s.Serve(cfg.pipeOut)
	t.Cleanup(func() { _ = s.Shutdown() })

	result := p.send("http://test/push", getClientIP(), getUUID(t), "", emptyBodyFunc)
	require.NoError(t, result.err)

	return result
}

// Tests that when username is not set, no auth header is sent
func Test_NoAuthHeader(t *testing.T) {
	runConfigTest(
		t,
		func(cfg *config) {
			// Not strictly needed as this is the default, but be explict for this
			// test that the username needs to be blank.
			cfg.Auth.Egress.Username = ""
		},
		func(ctx *fh.RequestCtx) {
			auth := ctx.Request.Header.Peek("Authorization")
			assert.Nil(t, auth, "No Authorization Header should have been set")
		},
	)
}

// Tests that when a username and password are set, an auth header containing these
// is sent
func Test_AuthHeader(t *testing.T) {
	username := "foo"
	password := "bar:baz"

	runConfigTest(
		t,
		func(cfg *config) {
			cfg.Auth.Egress.Username = username
			cfg.Auth.Egress.Password = password
		},
		func(ctx *fh.RequestCtx) {
			auth := ctx.Request.Header.Peek("Authorization")
			if !assert.NotNil(t, auth, "Authorization Header was not set") {
				return
			}

			authContent, isBasic := strings.CutPrefix(string(auth), "Basic ")
			if !assert.True(t, isBasic, "Authorization Header was not of Basic type") {
				return
			}

			decodedContent, err := base64.StdEncoding.DecodeString(strings.Trim(authContent, " "))
			if !assert.NoError(t, err, "Authorization Header did not contain valid base64") {
				return
			}

			user, pass, isUserPassPair := strings.Cut(string(decodedContent), ":")
			if !assert.True(t, isUserPassPair, "Authorization Header did not container username:password pair") {
				return
			}

			assert.Equal(t, username, user, "Authorization Header Username is not correct")
			assert.Equal(t, password, pass, "Authorization Header Password is not correct")
		},
	)
}

// Tests that the request duration is reported in milliseconds
func Test_SendDurationMilliseconds(t *testing.T) {
	r := runConfigTest(t, nil, func(ctx *fh.RequestCtx) {
		time.Sleep(20 * time.Millisecond)
	})

	assert.GreaterOrEqual(t, r.duration, 20.0)
	assert.Less(t, r.duration, 10000.0)
}

// Tests that if you set a CA Bundle File which doesn't exist, newProcessor appropriately
// fails with an error
func Test_CABundleFileFail(t *testing.T) {
	cfg := config{}
	cfg.Auth.Egress.TlsConfig.CaBundleFile = filepath.Join(t.TempDir(), "file_does_not_exist.crt")

	_, err := newProcessor(cfg)
	require.Error(t, err)
}

// Tests that a CA Bundle File without any valid certificate is rejected
// instead of silently resulting in an empty trust store
func Test_CABundleFileInvalid(t *testing.T) {
	cfg := config{}
	cfg.Auth.Egress.TlsConfig.CaBundleFile = writeTempFile(t, "ca.crt", []byte("not a certificate"))

	_, err := newProcessor(cfg)
	require.ErrorContains(t, err, "no valid PEM certificates")
}

// Tests that when a CA Bundle file is given its certs are loaded into the client
// used by the processor
func Test_CABundleFile(t *testing.T) {
	caFile := filepath.Join(t.TempDir(), "test_ca.crt")

	cfg := config{}
	cfg.Auth.Egress.TlsConfig.CaBundleFile = caFile

	f, err := os.Create(caFile)
	require.NoError(t, err)

	generatedSubjects := []string{
		generateAndWriteCA(t, f, "Test 1"),
		generateAndWriteCA(t, f, "Test 2"),
	}
	require.NoError(t, f.Close())

	p, err := newProcessor(cfg)
	require.NoError(t, err)

	pool := p.cli.TLSConfig.RootCAs
	require.NotNil(t, pool)

	//nolint:staticcheck // Subjects is fine for a pool built from PEM
	foundSubjects := pool.Subjects()
	require.Len(t, foundSubjects, len(generatedSubjects))

	for i, foundSubject := range foundSubjects {
		// CertPool.Subjects() returns the encoded byte slice subjects.
		// We need to decode them to meaningfully compare they are correct.
		rdnSeq := pkix.RDNSequence{}
		_, err := asn1.Unmarshal(foundSubject, &rdnSeq)
		require.NoError(t, err)

		require.Equal(t, generatedSubjects[i], rdnSeq.String())
	}
}

// Tests that when no CA Bundle file is given in the config, no attempt to load it
// is made.
func Test_NoCABundleFile(t *testing.T) {
	cfg := config{}

	// Not strictly required as this is the default, but be explict this is what
	// we are testing
	cfg.Auth.Egress.TlsConfig.CaBundleFile = ""

	p, err := newProcessor(cfg)
	require.NoError(t, err)

	// Empty RootCAs means the TLSConfig will fall back to using system trust
	// certs, as desired.
	require.Nil(t, p.cli.TLSConfig.RootCAs)
}

// Tests that TLS 1.2 is the minimum version for both the server and the client
func Test_TLSMinVersion(t *testing.T) {
	p, err := newProcessor(config{})
	require.NoError(t, err)

	assert.Equal(t, uint16(tls.VersionTLS12), p.srv.TLSConfig.MinVersion)
	assert.Equal(t, uint16(tls.VersionTLS12), p.cli.TLSConfig.MinVersion)
}

// Runs the processor, requiring that it succeeds, and registering a cleanup
// function to shut it down again after the test.
func runProcessor(t *testing.T, p *processor) {
	require.NoError(t, p.run())
	t.Cleanup(func() {
		_ = p.close()
	})
}

// Tests that when no CertFile / KeyFile are specified, the server listens
// in plain HTTP
func Test_NoTls(t *testing.T) {
	cfg := config{}
	cfg.pipeIn = fhu.NewInmemoryListener()

	cfg.Auth.Ingress.TlsConfig.CertFile = ""
	cfg.Auth.Ingress.TlsConfig.KeyFile = ""

	p, err := newProcessor(cfg)
	require.NoError(t, err)

	c := &fh.Client{
		Dial: func(_ string) (net.Conn, error) {
			return cfg.pipeIn.Dial()
		},
	}

	runProcessor(t, p)

	req := fh.AcquireRequest()

	// Expect this to be accessible over HTTP (no TLS)
	req.SetRequestURI("http://test/alive")
	require.NoError(t, c.Do(req, nil))

	// Expect this to be inaccessible over HTTPS (no TLS)
	req.SetRequestURI("https://test/alive")
	require.Error(t, c.Do(req, nil))
}

// Tests that when CertFile / KeyFile are specified, the server listens
// using TLS
func Test_Tls(t *testing.T) {
	ca, privateKey := generateParsedCA(t, "Test CA")
	certFile, keyFile := makeCertKeyPair(t, ca, privateKey)

	cfg := config{}
	cfg.Auth.Ingress.TlsConfig.CertFile = certFile
	cfg.Auth.Ingress.TlsConfig.KeyFile = keyFile
	cfg.pipeIn = fhu.NewInmemoryListener()

	p, err := newProcessor(cfg)
	require.NoError(t, err)

	c := &fh.Client{
		Dial: func(_ string) (net.Conn, error) {
			return cfg.pipeIn.Dial()
		},
		TLSConfig: &tls.Config{
			RootCAs: x509.NewCertPool(),
		},
	}
	c.TLSConfig.RootCAs.AddCert(ca)

	runProcessor(t, p)

	req := fh.AcquireRequest()

	// Expect this to be inaccessible over HTTP (because it is TLS)
	req.SetRequestURI("http://test/alive")
	require.Error(t, c.Do(req, nil))

	// Expect this to be accessible over HTTPS (because it is TLS)
	req.SetRequestURI("https://test/alive")
	require.NoError(t, c.Do(req, nil))
}

func Test_TlsFail(t *testing.T) {
	dir := t.TempDir()

	cfg := config{}
	cfg.Auth.Ingress.TlsConfig.CertFile = filepath.Join(dir, "file_does_not_exist.crt")
	cfg.Auth.Ingress.TlsConfig.KeyFile = filepath.Join(dir, "file_does_not_exist.key")

	_, err := newProcessor(cfg)
	require.Error(t, err)
}

// Tests that a key that doesn't match the certificate fails at startup,
// instead of starting a server that fails every TLS handshake
func Test_TlsMismatchedKey(t *testing.T) {
	ca, privateKey := generateParsedCA(t, "Test CA")
	certFile, _ := makeCertKeyPair(t, ca, privateKey)
	_, otherKeyFile := makeCertKeyPair(t, ca, privateKey)

	cfg := config{}
	cfg.Auth.Ingress.TlsConfig.CertFile = certFile
	cfg.Auth.Ingress.TlsConfig.KeyFile = otherKeyFile

	_, err := newProcessor(cfg)
	require.Error(t, err)
}

// Tests that setting only one of CertFile / KeyFile fails instead of silently
// serving plain HTTP
func Test_TlsIncomplete(t *testing.T) {
	ca, privateKey := generateParsedCA(t, "Test CA")
	certFile, keyFile := makeCertKeyPair(t, ca, privateKey)

	cfg := config{}
	cfg.Auth.Ingress.TlsConfig.CertFile = certFile
	_, err := newProcessor(cfg)
	require.Error(t, err)

	cfg = config{}
	cfg.Auth.Ingress.TlsConfig.KeyFile = keyFile
	_, err = newProcessor(cfg)
	require.Error(t, err)
}

// Tests the routing of requests to the handlers
func Test_Routing(t *testing.T) {
	e := newTestEnv(t, nil)

	for _, method := range []string{fh.MethodGet, fh.MethodPost, fh.MethodHead} {
		r := e.request(t, method, "/alive", nil)
		assert.Equal(t, fh.StatusOK, r.code, method)
	}

	for _, path := range []string{"/push", "/loki/push"} {
		r := e.request(t, fh.MethodGet, path, nil)
		assert.Equal(t, fh.StatusMethodNotAllowed, r.code, path)
		assert.Equal(t, fh.MethodPost, r.allow, path)
	}

	for _, method := range []string{fh.MethodGet, fh.MethodPost} {
		r := e.request(t, method, "/nope", []byte("x"))
		assert.Equal(t, fh.StatusNotFound, r.code, method)
	}

	assert.Empty(t, e.up.requests())
}

// Tests that /alive reports 503 while shutting down
func Test_AliveShuttingDown(t *testing.T) {
	e := newTestEnv(t, func(cfg *config) {
		cfg.TimeoutShutdown = 500 * time.Millisecond
	})

	go func() { _ = e.p.close() }()

	require.Eventually(t, func() bool {
		return e.request(t, fh.MethodGet, "/alive", nil).code == fh.StatusServiceUnavailable
	}, 400*time.Millisecond, 10*time.Millisecond)
}
