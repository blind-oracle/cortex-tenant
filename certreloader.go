package main

import (
	"bytes"
	"crypto/tls"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/blind-oracle/go-common/logger"
)

// defaultCertReloadInterval is how often the TLS certificate and key files are checked for changes.
const defaultCertReloadInterval = 10 * time.Second

// certReloader serves a TLS certificate loaded from a certificate and key file,
// and reloads them when their contents change.
//
// It polls the file contents rather than relying on inotify. This keeps it working
// when the files are replaced atomically, which is how Kubernetes Secret volumes
// and cert-manager rotate certificates (an inotify watch is lost after the first swap).
type certReloader struct {
	certFile string
	keyFile  string
	log      logger.Logger

	mu      sync.RWMutex
	cert    *tls.Certificate
	certPEM []byte
	keyPEM  []byte

	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
}

// newCertReloader loads the certificate and key, and starts checking them for changes
// every interval. It fails if the initial certificate can't be loaded.
func newCertReloader(certFile, keyFile string, interval time.Duration, log logger.Logger) (*certReloader, error) {
	r := &certReloader{
		certFile: certFile,
		keyFile:  keyFile,
		log:      log,
		stop:     make(chan struct{}),
		done:     make(chan struct{}),
	}

	if _, err := r.reload(); err != nil {
		return nil, err
	}

	go r.run(interval)
	return r, nil
}

// reload loads the certificate and key if they changed since the last successful load.
// It reports whether a new certificate was loaded. On error the current certificate is kept.
func (r *certReloader) reload() (bool, error) {
	certPEM, err := os.ReadFile(r.certFile)
	if err != nil {
		return false, fmt.Errorf("unable to read TLS certificate: %w", err)
	}

	keyPEM, err := os.ReadFile(r.keyFile)
	if err != nil {
		return false, fmt.Errorf("unable to read TLS key: %w", err)
	}

	// Before the first successful load the cached contents are nil, which equals empty files
	r.mu.RLock()
	unchanged := r.cert != nil && bytes.Equal(certPEM, r.certPEM) && bytes.Equal(keyPEM, r.keyPEM)
	r.mu.RUnlock()

	if unchanged {
		return false, nil
	}

	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return false, fmt.Errorf("unable to load TLS certificate and key: %w", err)
	}

	r.mu.Lock()
	r.cert, r.certPEM, r.keyPEM = &cert, certPEM, keyPEM
	r.mu.Unlock()

	return true, nil
}

func (r *certReloader) run(interval time.Duration) {
	defer close(r.done)

	t := time.NewTicker(interval)
	defer t.Stop()

	for {
		select {
		case <-r.stop:
			return

		case <-t.C:
			reloaded, err := r.reload()
			if err != nil {
				r.log.Errorf("%s (keeping the current certificate)", err)
			} else if reloaded {
				r.log.Warnf("TLS certificate reloaded from %s", r.certFile)
			}
		}
	}
}

// GetCertificate returns the current certificate. It's meant for tls.Config.GetCertificate.
func (r *certReloader) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return r.cert, nil
}

// Stop stops checking for changes. It's safe to call more than once.
func (r *certReloader) Stop() {
	r.stopOnce.Do(func() { close(r.stop) })
	<-r.done
}
