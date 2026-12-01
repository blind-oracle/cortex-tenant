package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/caarlos0/env/v11"
	fhu "github.com/valyala/fasthttp/fasthttputil"
	"go.yaml.in/yaml/v4"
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

	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:8081"
	}

	if cfg.ListenMetricsAddress == "" {
		cfg.ListenMetricsAddress = "0.0.0.0:9090"
	}

	if cfg.LogLevel == "" {
		cfg.LogLevel = "warn"
	}

	if cfg.Target == "" {
		cfg.Target = "127.0.0.1:9090"
	}

	if cfg.TargetLoki == "" {
		cfg.TargetLoki = "127.0.0.1:3100"
	}

	if cfg.Timeout == 0 {
		cfg.Timeout = 10 * time.Second
	}

	if cfg.IdleTimeout == 0 {
		cfg.IdleTimeout = 60 * time.Second
	}

	if cfg.Concurrency == 0 {
		cfg.Concurrency = 512
	}

	if cfg.Tenant.Header == "" {
		cfg.Tenant.Header = "X-Scope-OrgID"
	}

	if cfg.Tenant.Label == "" {
		cfg.Tenant.Label = "__tenant__"
	}

	// Default to the Label if list is empty
	if len(cfg.Tenant.LabelList) == 0 {
		cfg.Tenant.LabelList = append(cfg.Tenant.LabelList, cfg.Tenant.Label)
	} else {
		// Reverse entries to always prefer last label in list when found
		slices.Reverse(cfg.Tenant.LabelList)
	}

	if cfg.Auth.Egress.Username != "" {
		if cfg.Auth.Egress.Password == "" {
			return nil, errors.New("egress auth user specified, but the password is not")
		}
	}

	if cfg.MaxConnsPerHost == 0 {
		cfg.MaxConnsPerHost = 64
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
