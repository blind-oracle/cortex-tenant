package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
	fhu "github.com/valyala/fasthttp/fasthttputil"
	"go.yaml.in/yaml/v4"
)

const (
	defaultTargetLoki = "http://127.0.0.1:3100/loki/api/v1/push"

	// defaultMaxDecompressedSize matches the default max receive message size of Cortex/Mimir distributors.
	defaultMaxDecompressedSize = 100 * 1024 * 1024

	redactedValue = "[REDACTED]"
)

type config struct {
	Listen               string `env:"CT_LISTEN"`
	ListenPprof          string `yaml:"listen_pprof" env:"CT_LISTEN_PPROF"`
	ListenMetricsAddress string `yaml:"listen_metrics_address" env:"CT_LISTEN_METRICS_ADDRESS"`
	MetricsIncludeTenant bool   `yaml:"metrics_include_tenant" env:"CT_METRICS_INCLUDE_TENANT"`

	Target     string `env:"CT_TARGET"`
	TargetLoki string `yaml:"target_loki" env:"CT_TARGET_LOKI"`
	EnableIPv6 bool   `yaml:"enable_ipv6" env:"CT_ENABLE_IPV6"`

	LogLevel          string        `yaml:"log_level" env:"CT_LOG_LEVEL"`
	Timeout           time.Duration `env:"CT_TIMEOUT"`
	IdleTimeout       time.Duration `yaml:"idle_timeout" env:"CT_IDLE_TIMEOUT"`
	TimeoutShutdown   time.Duration `yaml:"timeout_shutdown" env:"CT_TIMEOUT_SHUTDOWN"`
	Concurrency       int           `env:"CT_CONCURRENCY"`
	Metadata          bool          `env:"CT_METADATA"`
	LogResponseErrors bool          `yaml:"log_response_errors" env:"CT_LOG_RESPONSE_ERRORS"`
	MaxConnDuration   time.Duration `yaml:"max_connection_duration" env:"CT_MAX_CONN_DURATION"`
	MaxConnsPerHost   int           `env:"CT_MAX_CONNS_PER_HOST" yaml:"max_conns_per_host"`

	// Maximum size of a request body after decompression, in bytes.
	// Protects against decompression bombs.
	MaxDecompressedSize int `yaml:"max_decompressed_size" env:"CT_MAX_DECOMPRESSED_SIZE"`

	Auth struct {
		Egress struct {
			Username  string `env:"CT_AUTH_EGRESS_USERNAME"`
			Password  string `env:"CT_AUTH_EGRESS_PASSWORD"`
			TlsConfig struct {
				CaBundleFile string `yaml:"ca_bundle_file" env:"CT_CA_BUNDLE_FILE"`
			} `yaml:"tls_config"`
		}
		Ingress struct {
			TlsConfig struct {
				CertFile string `yaml:"cert_file" env:"CT_TLS_CERT_FILE"`
				KeyFile  string `yaml:"key_file" env:"CT_TLS_KEY_FILE"`
			} `yaml:"tls_config"`
		}
	}

	Tenant struct {
		Label              string   `env:"CT_TENANT_LABEL"`
		LabelList          []string `yaml:"label_list" env:"CT_TENANT_LABEL_LIST" envSeparator:","`
		Prefix             string   `yaml:"prefix" env:"CT_TENANT_PREFIX"`
		PrefixPreferSource bool     `yaml:"prefix_prefer_source" env:"CT_TENANT_PREFIX_PREFER_SOURCE"`
		LabelRemove        bool     `yaml:"label_remove" env:"CT_TENANT_LABEL_REMOVE"`
		Header             string   `env:"CT_TENANT_HEADER"`
		Default            string   `env:"CT_TENANT_DEFAULT"`
		AcceptAll          bool     `yaml:"accept_all" env:"CT_TENANT_ACCEPT_ALL"`
	}

	pipeIn  *fhu.InmemoryListener
	pipeOut *fhu.InmemoryListener
}

func configLoad(file string) (*config, error) {
	cfg := &config{}

	if file != "" {
		y, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("unable to read config: %w", err)
		}

		if err := parseConfigYAML(y, cfg); err != nil {
			return nil, fmt.Errorf("unable to parse config: %w", err)
		}
	}

	if err := env.Parse(cfg); err != nil {
		return nil, fmt.Errorf("unable to parse env vars: %w", err)
	}

	cfg.applyDefaults()

	if err := cfg.validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

// parseConfigYAML loads the config from YAML, rejecting unknown fields.
// An empty document (e.g. a file with only comments) is valid and leaves the config unchanged.
func parseConfigYAML(y []byte, cfg *config) error {
	l, err := yaml.NewLoader(bytes.NewReader(y), yaml.WithKnownFields())
	if err != nil {
		return err
	}

	if err := l.Load(cfg); err != nil && !errors.Is(err, io.EOF) {
		return err
	}

	return nil
}

func (c *config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = "127.0.0.1:8081"
	}

	if c.ListenMetricsAddress == "" {
		c.ListenMetricsAddress = "0.0.0.0:9090"
	}

	if c.LogLevel == "" {
		c.LogLevel = "warn"
	}

	if c.TargetLoki == "" {
		c.TargetLoki = defaultTargetLoki
	}

	if c.Timeout == 0 {
		c.Timeout = 10 * time.Second
	}

	if c.IdleTimeout == 0 {
		c.IdleTimeout = 60 * time.Second
	}

	if c.Concurrency == 0 {
		c.Concurrency = 512
	}

	if c.MaxConnsPerHost == 0 {
		c.MaxConnsPerHost = 64
	}

	if c.MaxDecompressedSize == 0 {
		c.MaxDecompressedSize = defaultMaxDecompressedSize
	}

	if c.Tenant.Header == "" {
		c.Tenant.Header = "X-Scope-OrgID"
	}

	if c.Tenant.Label == "" {
		c.Tenant.Label = "__tenant__"
	}

	// Drop empty entries, e.g. from "a, b," in the env var
	labels := make([]string, 0, len(c.Tenant.LabelList))
	for _, l := range c.Tenant.LabelList {
		if l = strings.TrimSpace(l); l != "" {
			labels = append(labels, l)
		}
	}

	// Default to the Label if list is empty.
	// Otherwise the labels are tried in the configured order: the first one found wins.
	if len(labels) == 0 {
		labels = append(labels, c.Tenant.Label)
	}

	c.Tenant.LabelList = labels
}

func (c *config) validate() error {
	// There's no sensible default: any local address could be this proxy itself
	if c.Target == "" {
		return errors.New("target must be set")
	}

	if err := validateTargetURL("target", c.Target); err != nil {
		return err
	}

	if err := validateTargetURL("target_loki", c.TargetLoki); err != nil {
		return err
	}

	if c.Auth.Egress.Username != "" && c.Auth.Egress.Password == "" {
		return errors.New("egress auth user specified, but the password is not")
	}

	tlsCfg := c.Auth.Ingress.TlsConfig
	if (tlsCfg.CertFile == "") != (tlsCfg.KeyFile == "") {
		return errors.New("both auth.ingress.tls_config.cert_file and key_file must be set to enable TLS")
	}

	if c.MaxDecompressedSize < 0 {
		return fmt.Errorf("max_decompressed_size must not be negative, got %d", c.MaxDecompressedSize)
	}

	if err := validateTenantIDChars(c.Tenant.Prefix); err != nil {
		return fmt.Errorf("invalid tenant prefix: %w", err)
	}

	if c.Tenant.Default != "" {
		if err := validateTenantID(c.Tenant.Prefix + c.Tenant.Default); err != nil {
			return fmt.Errorf("invalid default tenant: %w", err)
		}
	}

	return nil
}

// validateTargetURL checks that the target is an absolute http(s) URL with a host.
// The HTTP client can't send requests to a target without a scheme and a host.
// The errors don't contain any part of the target, as it can have credentials and they're logged.
func validateTargetURL(name, target string) error {
	u, err := url.Parse(target)
	if err != nil {
		// Parse errors contain parts of the URL: "http://user:secret" is an invalid port ":secret"
		return fmt.Errorf("invalid %s: not a valid URL", name)
	}

	if u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Errorf("invalid %s: must be an http:// or https:// URL with a host", name)
	}

	return nil
}

// redacted returns a copy of the config that is safe to log.
func (c *config) redacted() config {
	r := *c

	if r.Auth.Egress.Password != "" {
		r.Auth.Egress.Password = redactedValue
	}

	r.Target = redactURL(r.Target)
	r.TargetLoki = redactURL(r.TargetLoki)

	return r
}

// redactURL hides the credentials of a URL to log it: the whole user info, as in
// https://user:pass@host (a token can be passed as the user name), and the query values,
// as in https://host/push?token=secret.
func redactURL(s string) string {
	u, err := url.Parse(s)
	if err != nil || u.Opaque != "" {
		return redactedValue
	}

	if u.User != nil {
		u.User = url.User("xxxxx")
	}

	if u.RawQuery != "" {
		q := u.Query()
		for k := range q {
			q[k] = []string{"xxxxx"}
		}

		u.RawQuery = q.Encode()
	}

	return u.String()
}
