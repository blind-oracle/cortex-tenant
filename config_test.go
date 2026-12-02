package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fullTestConfig = `
listen: 0.0.0.0:8080
listen_pprof: 127.0.0.1:7008
listen_metrics_address: 127.0.0.1:9091
metrics_include_tenant: true
target: https://cortex/api/v1/push
target_loki: https://loki/loki/api/v1/push
enable_ipv6: true
log_level: debug
timeout: 5s
idle_timeout: 30s
timeout_shutdown: 2s
concurrency: 7
metadata: true
log_response_errors: true
max_connection_duration: 1m
max_conns_per_host: 8
max_decompressed_size: 1048576

auth:
  egress:
    username: user
    password: secret
    tls_config:
      ca_bundle_file: /ca.crt
  ingress:
    tls_config:
      cert_file: /tls.crt
      key_file: /tls.key

tenant:
  label: tenant
  label_list:
    - first
    - second
  prefix: pfx-
  prefix_prefer_source: true
  label_remove: true
  header: X-Tenant
  default: dflt
  accept_all: true
`

// Tests that every option is read from the config file
func Test_configLoad_full(t *testing.T) {
	cfg := loadTestConfig(t, fullTestConfig)

	assert.Equal(t, "0.0.0.0:8080", cfg.Listen)
	assert.Equal(t, "127.0.0.1:7008", cfg.ListenPprof)
	assert.Equal(t, "127.0.0.1:9091", cfg.ListenMetricsAddress)
	assert.True(t, cfg.MetricsIncludeTenant)
	assert.Equal(t, "https://cortex/api/v1/push", cfg.Target)
	assert.Equal(t, "https://loki/loki/api/v1/push", cfg.TargetLoki)
	assert.True(t, cfg.EnableIPv6)
	assert.Equal(t, "debug", cfg.LogLevel)
	assert.Equal(t, 5*time.Second, cfg.Timeout)
	assert.Equal(t, 30*time.Second, cfg.IdleTimeout)
	assert.Equal(t, 2*time.Second, cfg.TimeoutShutdown)
	assert.Equal(t, 7, cfg.Concurrency)
	assert.True(t, cfg.Metadata)
	assert.True(t, cfg.LogResponseErrors)
	assert.Equal(t, time.Minute, cfg.MaxConnDuration)
	assert.Equal(t, 8, cfg.MaxConnsPerHost)
	assert.Equal(t, 1048576, cfg.MaxDecompressedSize)

	assert.Equal(t, "user", cfg.Auth.Egress.Username)
	assert.Equal(t, "secret", cfg.Auth.Egress.Password)
	assert.Equal(t, "/ca.crt", cfg.Auth.Egress.TlsConfig.CaBundleFile)
	assert.Equal(t, "/tls.crt", cfg.Auth.Ingress.TlsConfig.CertFile)
	assert.Equal(t, "/tls.key", cfg.Auth.Ingress.TlsConfig.KeyFile)

	assert.Equal(t, "tenant", cfg.Tenant.Label)
	assert.Equal(t, []string{"first", "second"}, cfg.Tenant.LabelList, "the order must be kept")
	assert.Equal(t, "pfx-", cfg.Tenant.Prefix)
	assert.True(t, cfg.Tenant.PrefixPreferSource)
	assert.True(t, cfg.Tenant.LabelRemove)
	assert.Equal(t, "X-Tenant", cfg.Tenant.Header)
	assert.Equal(t, "dflt", cfg.Tenant.Default)
	assert.True(t, cfg.Tenant.AcceptAll)
}

// Tests the defaults, with no config file and with an empty one
func Test_configLoad_defaults(t *testing.T) {
	check := func(t *testing.T, cfg *config) {
		assert.Equal(t, "127.0.0.1:8081", cfg.Listen)
		assert.Empty(t, cfg.ListenPprof)
		assert.Equal(t, "0.0.0.0:9090", cfg.ListenMetricsAddress)
		assert.Equal(t, "http://cortex/push", cfg.Target)
		assert.Equal(t, defaultTargetLoki, cfg.TargetLoki)
		assert.Equal(t, "warn", cfg.LogLevel)
		assert.Equal(t, 10*time.Second, cfg.Timeout)
		assert.Equal(t, 60*time.Second, cfg.IdleTimeout)
		assert.Equal(t, 512, cfg.Concurrency)
		assert.Equal(t, 64, cfg.MaxConnsPerHost)
		assert.Equal(t, defaultMaxDecompressedSize, cfg.MaxDecompressedSize)
		assert.Equal(t, "X-Scope-OrgID", cfg.Tenant.Header)
		assert.Equal(t, "__tenant__", cfg.Tenant.Label)
		assert.Equal(t, []string{"__tenant__"}, cfg.Tenant.LabelList)
	}

	t.Run("only the target", func(t *testing.T) {
		check(t, loadTestConfig(t, "target: http://cortex/push\n"))
	})

	t.Run("no file, target from env", func(t *testing.T) {
		t.Setenv("CT_TARGET", "http://cortex/push")

		cfg, err := configLoad("")
		require.NoError(t, err)
		check(t, cfg)
	})

	t.Run("empty file, target from env", func(t *testing.T) {
		t.Setenv("CT_TARGET", "http://cortex/push")
		check(t, loadTestConfig(t, ""))
	})

	t.Run("only comments, target from env", func(t *testing.T) {
		t.Setenv("CT_TARGET", "http://cortex/push")
		check(t, loadTestConfig(t, "# nothing here\n"))
	})

	t.Run("label is used for the list", func(t *testing.T) {
		cfg := loadTestConfig(t, "target: http://cortex/push\ntenant:\n  label: foo\n")
		assert.Equal(t, []string{"foo"}, cfg.Tenant.LabelList)
	})
}

// Tests that the env vars override the config file
func Test_configLoad_env(t *testing.T) {
	t.Setenv("CT_LISTEN", "1.2.3.4:1")
	t.Setenv("CT_TARGET", "https://other")
	t.Setenv("CT_TIMEOUT", "3s")
	t.Setenv("CT_CONCURRENCY", "3")
	t.Setenv("CT_MAX_DECOMPRESSED_SIZE", "2048")
	t.Setenv("CT_AUTH_EGRESS_USERNAME", "envuser")
	t.Setenv("CT_AUTH_EGRESS_PASSWORD", "envpass")
	t.Setenv("CT_TLS_CERT_FILE", "/env.crt")
	t.Setenv("CT_TLS_KEY_FILE", "/env.key")
	t.Setenv("CT_TENANT_LABEL_LIST", "a, b,,c")
	t.Setenv("CT_TENANT_ACCEPT_ALL", "false")
	t.Setenv("CT_TENANT_DEFAULT", "envdefault")

	cfg := loadTestConfig(t, fullTestConfig)

	assert.Equal(t, "1.2.3.4:1", cfg.Listen)
	assert.Equal(t, "https://other", cfg.Target)
	assert.Equal(t, 3*time.Second, cfg.Timeout)
	assert.Equal(t, 3, cfg.Concurrency)
	assert.Equal(t, 2048, cfg.MaxDecompressedSize)
	assert.Equal(t, "envuser", cfg.Auth.Egress.Username)
	assert.Equal(t, "envpass", cfg.Auth.Egress.Password)
	assert.Equal(t, "/env.crt", cfg.Auth.Ingress.TlsConfig.CertFile)
	assert.Equal(t, "/env.key", cfg.Auth.Ingress.TlsConfig.KeyFile)
	assert.Equal(t, []string{"a", "b", "c"}, cfg.Tenant.LabelList)
	assert.False(t, cfg.Tenant.AcceptAll)
	assert.Equal(t, "envdefault", cfg.Tenant.Default)

	// Not overridden
	assert.Equal(t, "https://loki/loki/api/v1/push", cfg.TargetLoki)
}

func Test_configLoad_errors(t *testing.T) {
	for name, tc := range map[string]struct {
		yaml string
		err  string
	}{
		"no target":               {"log_level: info\n", "target must be set"},
		"target without scheme":   {"target: 127.0.0.1:9090\n", "invalid target"},
		"target with bad scheme":  {"target: ftp://cortex\n", "invalid target"},
		"loki target no host":     {"target_loki: http://\n", "invalid target_loki"},
		"unknown field":           {"foo: bar\n", "unable to parse config"},
		"unknown nested field":    {"tenant:\n  foo: bar\n", "unable to parse config"},
		"invalid duration":        {"timeout: soon\n", "unable to parse config"},
		"user without password":   {"auth:\n  egress:\n    username: foo\n", "password"},
		"cert without key":        {"auth:\n  ingress:\n    tls_config:\n      cert_file: /a\n", "key_file"},
		"key without cert":        {"auth:\n  ingress:\n    tls_config:\n      key_file: /a\n", "cert_file"},
		"negative max size":       {"max_decompressed_size: -1\n", "max_decompressed_size"},
		"invalid prefix":          {"tenant:\n  prefix: a/b\n", "invalid tenant prefix"},
		"invalid default":         {"tenant:\n  default: a|b\n", "invalid default tenant"},
		"default is dot dot":      {"tenant:\n  default: ..\n", "invalid default tenant"},
		"default too long w/ pfx": {"tenant:\n  prefix: pfx-\n  default: " + strings.Repeat("a", 148) + "\n", "too long"},
	} {
		t.Run(name, func(t *testing.T) {
			// Add the required target, unless that's what is tested
			if name != "no target" && !strings.Contains(tc.yaml, "target:") {
				tc.yaml = "target: http://cortex/push\n" + tc.yaml
			}

			_, err := configLoad(writeTempFile(t, "config.yml", []byte(tc.yaml)))
			require.ErrorContains(t, err, tc.err)
		})
	}

	_, err := configLoad("does_not_exist.yml")
	require.ErrorContains(t, err, "unable to read config")

	t.Setenv("CT_TIMEOUT", "soon")
	_, err = configLoad("")
	require.ErrorContains(t, err, "unable to parse env vars")
}

// Tests that the credentials of an invalid target aren't in the error, which is logged
func Test_configLoad_targetErrorRedacted(t *testing.T) {
	for _, target := range []string{
		"ftp://user:secret@cortex/push",     // valid URL, wrong scheme
		"http://user:secret@[::1/push",      // parse error
		"http://user:secret@cortex:port/x",  // parse error
		"https://user:secret@:443/api/push", // no host
		"user:secret@cortex/push",           // no scheme, parsed as an opaque URL
		"http://user:secret",                // parse error: "secret" is read as the port
	} {
		t.Setenv("CT_TARGET", target)

		_, err := configLoad("")
		require.ErrorContains(t, err, "invalid target", target)
		assert.NotContains(t, err.Error(), "secret", target)
	}
}

// Tests that the password is hidden in the config to be logged, without changing the config itself
func Test_config_redacted(t *testing.T) {
	cfg := loadTestConfig(t, fullTestConfig)

	r := cfg.redacted()
	assert.Equal(t, redactedValue, r.Auth.Egress.Password)
	assert.Equal(t, "user", r.Auth.Egress.Username)
	assert.Equal(t, "secret", cfg.Auth.Egress.Password)

	b, err := json.Marshal(r)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "secret")

	// Credentials in the target URLs are hidden too
	cfg.Target = "https://user:urlsecret@cortex/push"
	r = cfg.redacted()
	assert.NotContains(t, r.Target, "urlsecret")
	assert.NotContains(t, r.Target, "user")
	assert.Equal(t, "https://user:urlsecret@cortex/push", cfg.Target)

	// The whole user info: a token can be passed as the user name
	cfg.Target = "https://api-token@cortex/push"
	assert.Equal(t, "https://xxxxx@cortex/push", cfg.redacted().Target)
	assert.Equal(t, "https://loki/loki/api/v1/push", r.TargetLoki)

	// And so are query values, e.g. tokens
	cfg.Target = "https://cortex/push?token=urlsecret&x=1"
	r = cfg.redacted()
	assert.NotContains(t, r.Target, "urlsecret")
	assert.Contains(t, r.Target, "token=")

	// An empty password stays empty
	cfg = loadTestConfig(t, baseTestConfig)
	assert.Empty(t, cfg.redacted().Auth.Egress.Password)
}
