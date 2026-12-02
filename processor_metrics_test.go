package main

import (
	"encoding/binary"
	"runtime"
	"strings"
	"testing"

	"github.com/golang/snappy"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/prometheus/prompb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fh "github.com/valyala/fasthttp"
)

const testConfigWithPrefix = `listen: 0.0.0.0:8080
listen_pprof: 0.0.0.0:7008

target: http://127.0.0.1:9091/receive
target_loki: http://127.0.0.1:3100/loki/api/v1/push
log_level: debug
timeout: 50ms
timeout_shutdown: 100ms

tenant:
  prefix: foobar-
  label_remove: false
  default: default
  label_list:
    - "__foo__"
    - "__bar__"
`

// Creates a processor from the base test config, changed by the optional setup function.
func createProcessor(t *testing.T, setup func(*config)) *processor {
	t.Helper()

	cfg := loadTestConfig(t, baseTestConfig)
	if setup != nil {
		setup(cfg)
	}

	p, err := newProcessor(*cfg)
	require.NoError(t, err)

	return p
}

// Returns the label names of a timeseries, in order.
func labelNames(ts prompb.TimeSeries) (names []string) {
	for _, l := range ts.Labels {
		names = append(names, l.Name)
	}

	return names
}

func Test_config(t *testing.T) {
	cfg, err := configLoad("config.yml")
	require.NoError(t, err)
	assert.Equal(t, 10, cfg.Concurrency)
}

// Check if Prefix empty by default
func Test_config_is_prefix_empty_by_default(t *testing.T) {
	cfg, err := configLoad("config.yml")
	require.NoError(t, err)
	assert.Equal(t, "", cfg.Tenant.Prefix)
}

// Check if Prefix empty if not set
func Test_config_is_prefix_empty_if_not_set(t *testing.T) {
	cfg := loadTestConfig(t, baseTestConfig)
	assert.Equal(t, "", cfg.Tenant.Prefix)
}

// Check if Prefix filled with value
func Test_config_is_prefix_filled(t *testing.T) {
	cfg := loadTestConfig(t, testConfigWithPrefix)
	assert.Equal(t, "foobar-", cfg.Tenant.Prefix)
}

func Test_request_headers(t *testing.T) {
	p := createProcessor(t, nil)

	req := fh.AcquireRequest()
	defer fh.ReleaseRequest(req)

	reqID := getUUID(t)
	p.fillRequestHeaders(getClientIP(), reqID, "my-tenant", req)

	assert.Equal(t, "snappy", string(req.Header.Peek("Content-Encoding")))
	assert.Equal(t, "application/x-protobuf", string(req.Header.Peek("Content-Type")))
	assert.Equal(t, "my-tenant", string(req.Header.Peek("X-Scope-OrgID")))
	assert.Equal(t, "10.10.10.1", string(req.Header.Peek("X-Cortex-Tenant-Client")))
	assert.Equal(t, reqID.String(), string(req.Header.Peek("X-Cortex-Tenant-ReqID")))
}

// Tests the request flow end to end, including upstream errors and bad requests
func Test_handle(t *testing.T) {
	e := newTestEnv(t, func(cfg *config) {
		cfg.Tenant.LabelRemove = true
	})

	body := promSeriesBody(t,
		series("__tenant__", "foobar", "job", "a"),
		series("__tenant__", "foobaz", "job", "b"),
	)

	// Upstream error is passed back
	e.up.setStatus("foobar", fh.StatusInternalServerError)
	r := e.request(t, fh.MethodPost, "/push", body)
	assert.Equal(t, fh.StatusInternalServerError, r.code)
	assert.Equal(t, "error for foobar", r.body)

	// Success
	e.up.setStatus("foobar", fh.StatusOK)
	r = e.request(t, fh.MethodPost, "/push", body)
	assert.Equal(t, fh.StatusOK, r.code)
	assert.Equal(t, "Ok", r.body)

	// No timeseries and no metadata
	r = e.request(t, fh.MethodPost, "/push", promWriteBody(t, &prompb.WriteRequest{}))
	assert.Equal(t, fh.StatusBadRequest, r.code)

	// Not Snappy
	r = e.request(t, fh.MethodPost, "/push", []byte("foobar"))
	assert.Equal(t, fh.StatusBadRequest, r.code)

	// Not protobuf
	r = e.request(t, fh.MethodPost, "/push", snappy.Encode(nil, []byte("foobar")))
	assert.Equal(t, fh.StatusBadRequest, r.code)
}

// Tests that timeseries are split by tenant, and each tenant gets its own request
func Test_handle_fanOut(t *testing.T) {
	e := newTestEnv(t, nil)

	r := e.request(t, fh.MethodPost, "/push", promSeriesBody(t,
		series("__tenant__", "a", "job", "1"),
		series("__tenant__", "b", "job", "2"),
		series("__tenant__", "a", "job", "3"),
		series("job", "4"),
	))
	require.Equal(t, fh.StatusOK, r.code, r.body)

	reqs := e.up.byTenant(t)
	require.Len(t, reqs, 3)

	jobs := func(tenant string) (out []string) {
		for _, ts := range decodePromWrite(t, reqs[tenant].body).Timeseries {
			for _, l := range ts.Labels {
				if l.Name == "job" {
					out = append(out, l.Value)
				}
			}
		}
		return out
	}

	assert.Equal(t, []string{"1", "3"}, jobs("a"))
	assert.Equal(t, []string{"2"}, jobs("b"))
	assert.Equal(t, []string{"4"}, jobs("default"))

	// The tenant label is kept by default
	assert.Equal(t, []string{"__tenant__", "job"}, labelNames(decodePromWrite(t, reqs["a"].body).Timeseries[0]))
}

// Tests that the tenant label is removed, and the order of other labels is kept
func Test_handle_labelRemove(t *testing.T) {
	e := newTestEnv(t, func(cfg *config) {
		cfg.Tenant.LabelRemove = true
	})

	r := e.request(t, fh.MethodPost, "/push", promSeriesBody(t,
		series("__name__", "up", "__tenant__", "a", "instance", "x", "job", "y"),
	))
	require.Equal(t, fh.StatusOK, r.code, r.body)

	wr := decodePromWrite(t, e.up.byTenant(t)["a"].body)
	require.Len(t, wr.Timeseries, 1)
	assert.Equal(t, []string{"__name__", "instance", "job"}, labelNames(wr.Timeseries[0]))
	assert.Equal(t, []prompb.Sample{{Value: 1, Timestamp: 1000}}, wr.Timeseries[0].Samples)
}

// Tests that the first label of the label list that is present wins,
// regardless of the order of the labels in the timeseries
func Test_processTimeseries_labelListPrecedence(t *testing.T) {
	p := createProcessor(t, func(cfg *config) {
		cfg.Tenant.LabelList = []string{"tenant", "other_tenant"}
		cfg.Tenant.LabelRemove = true
	})

	// Labels are sorted, so other_tenant comes before tenant
	ts := series("other_tenant", "b", "tenant", "a", "zzz", "1")
	tenant, err := p.processTimeseries(&ts)
	require.NoError(t, err)
	assert.Equal(t, "a", tenant)
	assert.Equal(t, []string{"other_tenant", "zzz"}, labelNames(ts))

	// Falls back to the next label
	ts = series("other_tenant", "b", "zzz", "1")
	tenant, err = p.processTimeseries(&ts)
	require.NoError(t, err)
	assert.Equal(t, "b", tenant)

	// Empty values are ignored
	ts = series("other_tenant", "b", "tenant", "")
	tenant, err = p.processTimeseries(&ts)
	require.NoError(t, err)
	assert.Equal(t, "b", tenant)
}

func Test_processTimeseries(t *testing.T) {
	p := createProcessor(t, func(cfg *config) {
		cfg.Tenant.LabelRemove = true
	})

	ts := series("__tenant__", "foobaz")
	ten, err := p.processTimeseries(&ts)
	require.NoError(t, err)
	assert.Equal(t, "foobaz", ten)
	assert.Empty(t, ts.Labels)

	ts = series("__tenantXXX", "foobaz")
	ten, err = p.processTimeseries(&ts)
	require.NoError(t, err)
	assert.Equal(t, "default", ten)
	assert.Len(t, ts.Labels, 1)

	p = createProcessor(t, func(cfg *config) {
		cfg.Tenant.Default = ""
	})

	_, err = p.processTimeseries(&ts)
	assert.ErrorContains(t, err, "not found")
}

// Tests the configured tenant prefix, and the prefix taken from the source tenant header
func Test_handle_tenantPrefix(t *testing.T) {
	body := promSeriesBody(t, series("__tenant__", "a"))

	e := newTestEnv(t, func(cfg *config) {
		cfg.Tenant.Prefix = "pfx-"
	})
	r := e.request(t, fh.MethodPost, "/push", body, "X-Scope-OrgID", "src")
	require.Equal(t, fh.StatusOK, r.code, r.body)
	assert.Contains(t, e.up.byTenant(t), "pfx-a")

	e = newTestEnv(t, func(cfg *config) {
		cfg.Tenant.Prefix = "pfx-"
		cfg.Tenant.PrefixPreferSource = true
	})

	r = e.request(t, fh.MethodPost, "/push", body, "X-Scope-OrgID", "src")
	require.Equal(t, fh.StatusOK, r.code, r.body)

	// Without the source header the configured prefix is used
	r = e.request(t, fh.MethodPost, "/push", body)
	require.Equal(t, fh.StatusOK, r.code, r.body)

	reqs := e.up.byTenant(t)
	assert.Contains(t, reqs, "src-a")
	assert.Contains(t, reqs, "pfx-a")
}

// Tests that invalid tenant IDs are rejected before anything is sent upstream
func Test_handle_invalidTenant(t *testing.T) {
	e := newTestEnv(t, func(cfg *config) {
		cfg.Tenant.PrefixPreferSource = true
	})

	for name, tc := range map[string]struct {
		lbls    []string
		headers []string
	}{
		"slash in label":   {lbls: []string{"__tenant__", "a/b"}},
		"pipe in label":    {lbls: []string{"__tenant__", "a|b"}},
		"newline in label": {lbls: []string{"__tenant__", "a\r\nX-Evil: 1"}},
		"dot dot":          {lbls: []string{"__tenant__", ".."}},
		"invalid source":   {lbls: []string{"__tenant__", "a"}, headers: []string{"X-Scope-OrgID", "x y"}},
		"too long":         {lbls: []string{"__tenant__", strings.Repeat("a", 151)}},
	} {
		t.Run(name, func(t *testing.T) {
			body := promSeriesBody(t,
				series("__tenant__", "valid"),
				series(tc.lbls...),
			)

			r := e.request(t, fh.MethodPost, "/push", body, tc.headers...)
			assert.Equal(t, fh.StatusBadRequest, r.code)
			assert.Contains(t, r.body, "tenant ID")
		})
	}

	assert.Empty(t, e.up.requests())
}

// Tests that the highest upstream status code is passed back with its body
func Test_handle_maxStatusCode(t *testing.T) {
	e := newTestEnv(t, nil)
	e.up.setStatus("a", fh.StatusTooManyRequests)
	e.up.setStatus("b", fh.StatusBadRequest)

	r := e.request(t, fh.MethodPost, "/push", promSeriesBody(t,
		series("__tenant__", "a"),
		series("__tenant__", "b"),
		series("__tenant__", "c"),
	))

	assert.Equal(t, fh.StatusTooManyRequests, r.code)
	assert.Equal(t, "error for a", r.body)
	assert.Len(t, e.up.requests(), 3)
}

// Tests that a failing upstream results in a 500, and that the error metrics are recorded
func Test_handle_upstreamUnreachable(t *testing.T) {
	e := newTestEnv(t, nil)
	e.stopUpstream()

	tenant := "unreachable-" + t.Name()
	before := testutil.ToFloat64(metricTimeseriesRequestErrors.WithLabelValues(tenant))

	r := e.request(t, fh.MethodPost, "/push", promSeriesBody(t, series("__tenant__", tenant)))
	assert.Equal(t, fh.StatusInternalServerError, r.code)
	assert.Contains(t, r.body, tenant)

	assert.Equal(t, before+1, testutil.ToFloat64(metricTimeseriesRequestErrors.WithLabelValues(tenant)))
}

// Tests that AcceptAll returns 204 even if the upstream fails, but still records the metrics
func Test_handle_acceptAll(t *testing.T) {
	e := newTestEnv(t, func(cfg *config) {
		cfg.Tenant.AcceptAll = true
	})
	e.stopUpstream()

	tenant := "acceptall"
	beforeReqs := testutil.ToFloat64(metricTimeseriesRequests.WithLabelValues(tenant))
	beforeErrs := testutil.ToFloat64(metricTimeseriesRequestErrors.WithLabelValues(tenant))

	r := e.request(t, fh.MethodPost, "/push", promSeriesBody(t, series("__tenant__", tenant)))
	assert.Equal(t, fh.StatusNoContent, r.code)
	assert.Empty(t, r.body)

	assert.Equal(t, beforeReqs+1, testutil.ToFloat64(metricTimeseriesRequests.WithLabelValues(tenant)))
	assert.Equal(t, beforeErrs+1, testutil.ToFloat64(metricTimeseriesRequestErrors.WithLabelValues(tenant)))
}

// Tests that metadata-only requests are sent to the default tenant, in a format the upstream can decode
func Test_handle_metadata(t *testing.T) {
	metadata := &prompb.WriteRequest{
		Metadata: []prompb.MetricMetadata{{
			Type:             prompb.MetricMetadata_COUNTER,
			MetricFamilyName: "foobar",
			Help:             "Some help",
		}},
	}

	// Dropped by default
	e := newTestEnv(t, nil)
	r := e.request(t, fh.MethodPost, "/push", promWriteBody(t, metadata))
	assert.Equal(t, fh.StatusOK, r.code)
	assert.Empty(t, e.up.requests())

	// Forwarded if enabled
	e = newTestEnv(t, func(cfg *config) {
		cfg.Metadata = true
		cfg.Tenant.Prefix = "pfx-"
	})

	r = e.request(t, fh.MethodPost, "/push", promWriteBody(t, metadata))
	require.Equal(t, fh.StatusOK, r.code, r.body)

	reqs := e.up.byTenant(t)
	require.Contains(t, reqs, "pfx-default")
	assert.Equal(t, metadata.Metadata, decodePromWrite(t, reqs["pfx-default"].body).Metadata)
}

// Tests that the egress basic auth header is sent upstream
func Test_handle_egressAuth(t *testing.T) {
	e := newTestEnv(t, func(cfg *config) {
		cfg.Auth.Egress.Username = "user"
		cfg.Auth.Egress.Password = "pass"
	})

	r := e.request(t, fh.MethodPost, "/push", promSeriesBody(t, series("__tenant__", "a")))
	require.Equal(t, fh.StatusOK, r.code, r.body)
	assert.Equal(t, "Basic dXNlcjpwYXNz", e.up.byTenant(t)["a"].authorization)
}

// Tests that a body claiming a huge decompressed size is rejected before decompressing it
func Test_handle_snappyBomb(t *testing.T) {
	e := newTestEnv(t, nil)

	// Snappy block header claiming ~4GiB of output, followed by garbage
	bomb := binary.AppendUvarint(nil, 0xFFFFFFF0)
	bomb = append(bomb, 0, 1, 2, 3)

	r := e.request(t, fh.MethodPost, "/push", bomb)
	assert.Equal(t, fh.StatusRequestEntityTooLarge, r.code)

	// A valid body that is over the configured limit is rejected too
	e = newTestEnv(t, func(cfg *config) {
		cfg.MaxDecompressedSize = 64
	})

	r = e.request(t, fh.MethodPost, "/push", snappy.Encode(nil, make([]byte, 65)))
	assert.Equal(t, fh.StatusRequestEntityTooLarge, r.code)
	assert.Empty(t, e.up.requests())
}

// Tests that a Snappy block claiming a decoded length that's impossible for its size
// is rejected without allocating it, even under the size limit
func Test_decodeSnappy_impossibleLength(t *testing.T) {
	p := createProcessor(t, nil)

	// 8 bytes claiming 99 MiB, under the default limit of 100 MiB
	bogus := append(binary.AppendUvarint(nil, 99<<20), 0, 1, 2, 3)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	_, err := p.decodeSnappy(bogus)

	runtime.ReadMemStats(&after)
	require.ErrorContains(t, err, "impossible")
	assert.NotErrorIs(t, err, errBodyTooLarge)
	assert.Less(t, after.TotalAlloc-before.TotalAlloc, uint64(10<<20))

	// The best compression Snappy achieves is ~21x, which must still be accepted
	zeros := make([]byte, 8<<20)
	decoded, err := p.decodeSnappy(snappy.Encode(nil, zeros))
	require.NoError(t, err)
	assert.Equal(t, zeros, decoded)
}

func Test_marshalPromWrite(t *testing.T) {
	p := createProcessor(t, nil)

	_, err := p.unmarshalPromWrite([]byte{0xFF})
	assert.Error(t, err)

	_, err = p.unmarshalPromWrite(snappy.Encode(nil, []byte{0xFF}))
	assert.Error(t, err)

	wrIn := &prompb.WriteRequest{
		Timeseries: []prompb.TimeSeries{
			series("__tenant__", "foobar"),
			series("__tenant__", "foobaz"),
		},
	}

	buf, err := p.marshalPromWrite(wrIn)
	require.NoError(t, err)

	wrq, err := p.unmarshalPromWrite(buf)
	require.NoError(t, err)
	assert.Equal(t, wrIn.Timeseries, wrq.Timeseries)
}

func Test_createWriteRequests(t *testing.T) {
	p := createProcessor(t, nil)

	ts1 := series("__tenant__", "foobar")
	ts2 := series("__tenant__", "foobaz")

	m, err := p.createWriteRequests(&prompb.WriteRequest{
		Timeseries: []prompb.TimeSeries{ts1, ts2},
	}, "pfx-")
	require.NoError(t, err)
	require.Len(t, m, 2)

	for tenant, ts := range map[string]prompb.TimeSeries{"pfx-foobar": ts1, "pfx-foobaz": ts2} {
		bodyFunc, ok := m[tenant]
		require.True(t, ok, tenant)

		got, err := bodyFunc()
		require.NoError(t, err)

		want, err := p.marshalPromWrite(&prompb.WriteRequest{Timeseries: []prompb.TimeSeries{ts}})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}

func Benchmark_marshal(b *testing.B) {
	p, err := newProcessor(config{})
	require.NoError(b, err)

	wr := &prompb.WriteRequest{
		Timeseries: []prompb.TimeSeries{
			series("__tenant__", "foobar"),
			series("__tenant__", "foobaz"),
		},
	}

	for b.Loop() {
		buf, _ := p.marshalPromWrite(wr)
		_, _ = p.unmarshalPromWrite(buf)
	}
}

func FuzzUnmarshalPromWrite(f *testing.F) {
	p, err := newProcessor(config{MaxDecompressedSize: 1 << 20})
	require.NoError(f, err)

	valid, err := p.marshalPromWrite(&prompb.WriteRequest{
		Timeseries: []prompb.TimeSeries{series("__tenant__", "a", "job", "b")},
		Metadata:   []prompb.MetricMetadata{{MetricFamilyName: "x"}},
	})
	require.NoError(f, err)

	f.Add(valid)
	f.Add([]byte{})
	f.Add([]byte{0xFF})
	f.Add(binary.AppendUvarint(nil, 0xFFFFFFF0))

	f.Fuzz(func(t *testing.T, b []byte) {
		wr, err := p.unmarshalPromWrite(b)
		if err != nil {
			return
		}

		// Whatever decodes must also be processable without panicking
		_, _ = p.createWriteRequests(wr, "")
	})
}
