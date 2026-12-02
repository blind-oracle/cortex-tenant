package main

import (
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/blind-oracle/go-common/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Returns the common name of the certificate served by the reloader.
func servedCN(t *testing.T, r *certReloader) string {
	t.Helper()

	cert, err := r.GetCertificate(nil)
	require.NoError(t, err)
	require.NotNil(t, cert)

	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	require.NoError(t, err)

	return leaf.Subject.CommonName
}

// Replaces a file atomically, like Kubernetes does when updating a Secret volume.
func replaceFile(t *testing.T, path string, content []byte) {
	t.Helper()

	tmp := path + ".tmp"
	require.NoError(t, os.WriteFile(tmp, content, 0o600))
	require.NoError(t, os.Rename(tmp, path))
}

func Test_certReloader(t *testing.T) {
	ca, caKey := generateParsedCA(t, "Test CA")

	dir := t.TempDir()
	certFile := filepath.Join(dir, "tls.crt")
	keyFile := filepath.Join(dir, "tls.key")

	certPEM, keyPEM := makeCertKeyPEM(t, "first", ca, caKey)
	require.NoError(t, os.WriteFile(certFile, certPEM, 0o600))
	require.NoError(t, os.WriteFile(keyFile, keyPEM, 0o600))

	r, err := newCertReloader(certFile, keyFile, 10*time.Millisecond, logger.NewSimpleLogger("test"))
	require.NoError(t, err)
	t.Cleanup(r.Stop)

	assert.Equal(t, "first", servedCN(t, r))

	// The files are replaced atomically more than once: each rotation is picked up
	for _, cn := range []string{"second", "third"} {
		certPEM, keyPEM := makeCertKeyPEM(t, cn, ca, caKey)
		replaceFile(t, keyFile, keyPEM)
		replaceFile(t, certFile, certPEM)

		require.Eventually(t, func() bool {
			return servedCN(t, r) == cn
		}, 5*time.Second, 10*time.Millisecond)
	}

	// An invalid certificate is ignored and the current one is kept
	replaceFile(t, certFile, []byte("garbage"))
	reloaded, err := r.reload()
	require.Error(t, err)
	assert.False(t, reloaded)
	assert.Equal(t, "third", servedCN(t, r))

	// Removed files too
	require.NoError(t, os.Remove(certFile))
	_, err = r.reload()
	require.Error(t, err)
	assert.Equal(t, "third", servedCN(t, r))

	// Stopping more than once is fine
	r.Stop()
	r.Stop()
}

// Tests that the reloader works as the certificate source of a TLS server
func Test_certReloader_tlsConfig(t *testing.T) {
	ca, caKey := generateParsedCA(t, "Test CA")
	certFile, keyFile := makeCertKeyPair(t, ca, caKey)

	r, err := newCertReloader(certFile, keyFile, time.Hour, logger.NewSimpleLogger("test"))
	require.NoError(t, err)
	t.Cleanup(r.Stop)

	cfg := &tls.Config{GetCertificate: r.GetCertificate}
	cert, err := cfg.GetCertificate(&tls.ClientHelloInfo{ServerName: "test"})
	require.NoError(t, err)
	require.NotNil(t, cert)
}

func Test_certReloader_errors(t *testing.T) {
	ca, caKey := generateParsedCA(t, "Test CA")
	certFile, keyFile := makeCertKeyPair(t, ca, caKey)
	_, otherKeyFile := makeCertKeyPair(t, ca, caKey)
	missing := filepath.Join(t.TempDir(), "missing")
	log := logger.NewSimpleLogger("test")

	_, err := newCertReloader(missing, keyFile, time.Hour, log)
	assert.ErrorContains(t, err, "certificate")

	_, err = newCertReloader(certFile, missing, time.Hour, log)
	assert.ErrorContains(t, err, "key")

	_, err = newCertReloader(certFile, otherKeyFile, time.Hour, log)
	assert.Error(t, err)

	_, err = newCertReloader(writeTempFile(t, "bad.crt", []byte("garbage")), keyFile, time.Hour, log)
	assert.Error(t, err)

	// Empty files must not result in a server without a certificate
	_, err = newCertReloader(writeTempFile(t, "empty.crt", nil), writeTempFile(t, "empty.key", nil), time.Hour, log)
	assert.Error(t, err)
}
