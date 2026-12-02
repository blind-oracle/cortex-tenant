package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/golang/snappy"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/prometheus/prompb"
	fh "github.com/valyala/fasthttp"
)

var (
	metricTimeseriesBatchesReceived = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "cortex_tenant",
		Name:      "timeseries_batches_received",
		Help:      "The total number of timeseries batches received.",
	})
	metricTimeseriesBatchesReceivedBytes = promauto.NewHistogram(prometheus.HistogramOpts{
		Namespace: "cortex_tenant",
		Name:      "timeseries_batches_received_bytes",
		Help:      "Size in bytes of timeseries batches received.",
		Buckets:   []float64{0.5, 1, 10, 25, 100, 250, 500, 1000, 5000, 10000, 30000, 300000, 600000, 1800000, 3600000},
	})
	metricTimeseriesReceived = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "cortex_tenant",
		Name:      "timeseries_received",
		Help:      "The total number of timeseries received.",
	}, []string{"tenant"})
	metricTimeseriesRequestDurationMilliseconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "cortex_tenant",
		Name:      "timeseries_request_duration_milliseconds",
		Help:      "HTTP write request duration for tenant-specific timeseries in milliseconds, filtered by response code.",
		Buckets:   []float64{0.5, 1, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000, 1800000, 3600000},
	},
		[]string{"code", "tenant"},
	)
	metricTimeseriesRequestErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "cortex_tenant",
		Name:      "timeseries_request_errors",
		Help:      "The total number of tenant-specific timeseries writes that yielded errors.",
	}, []string{"tenant"})
	metricTimeseriesRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "cortex_tenant",
		Name:      "timeseries_requests",
		Help:      "The total number of tenant-specific timeseries writes.",
	}, []string{"tenant"})

	timeseriesRequestMetrics = requestMetrics{
		requests: metricTimeseriesRequests,
		errors:   metricTimeseriesRequestErrors,
		duration: metricTimeseriesRequestDurationMilliseconds,
	}
)

func (p *processor) handleMetrics(ctx *fh.RequestCtx) {
	metricTimeseriesBatchesReceivedBytes.Observe(float64(len(ctx.Request.Body())))
	metricTimeseriesBatchesReceived.Inc()

	wrReqIn, err := p.unmarshalPromWrite(ctx.Request.Body())
	if err != nil {
		ctx.Error(err.Error(), bodyErrorStatus(err))
		return
	}

	tenantPrefix := p.tenantPrefix(ctx)
	clientIP := ctx.RemoteAddr()
	reqID, _ := uuid.NewRandom()

	if len(wrReqIn.Timeseries) == 0 {
		if len(wrReqIn.Metadata) == 0 {
			ctx.Error("No timeseries found in the request", fh.StatusBadRequest)
			return
		}

		// Metadata can't be divided into tenants: send it to the default tenant, if any, or drop it
		if !p.cfg.Metadata || p.cfg.Tenant.Default == "" {
			return
		}

		tenant := tenantPrefix + p.cfg.Tenant.Default
		if err := validateTenantID(tenant); err != nil {
			ctx.Error(err.Error(), fh.StatusBadRequest)
			return
		}

		r := p.send(p.cfg.Target, clientIP, reqID, tenant, func() ([]byte, error) {
			return p.marshalPromWrite(wrReqIn)
		})

		p.respond(ctx, clientIP, reqID, []result{r}, timeseriesRequestMetrics)
		return
	}

	m, err := p.createWriteRequests(wrReqIn, tenantPrefix)
	if err != nil {
		ctx.Error(err.Error(), fh.StatusBadRequest)
		return
	}

	results := p.dispatch(p.cfg.Target, clientIP, reqID, m)
	p.respond(ctx, clientIP, reqID, results, timeseriesRequestMetrics)
}

// createWriteRequests groups the timeseries by tenant. The returned map is keyed by
// the final tenant ID (with the prefix), which is validated.
func (p *processor) createWriteRequests(wrReqIn *prompb.WriteRequest, tenantPrefix string) (map[string]func() ([]byte, error), error) {
	m := map[string]*prompb.WriteRequest{}

	for i := range wrReqIn.Timeseries {
		ts := wrReqIn.Timeseries[i]

		tenant, err := p.processTimeseries(&ts)
		if err != nil {
			return nil, err
		}

		tenantID := tenantPrefix + tenant

		wrReqOut, ok := m[tenantID]
		if !ok {
			if err := validateTenantID(tenantID); err != nil {
				return nil, err
			}

			wrReqOut = &prompb.WriteRequest{}
			m[tenantID] = wrReqOut
		}

		wrReqOut.Timeseries = append(wrReqOut.Timeseries, ts)
		metricTimeseriesReceived.WithLabelValues(p.metricTenant(tenant)).Inc()
	}

	// Marshal lazily so that errors are collected per tenant in send/dispatch
	resM := make(map[string]func() ([]byte, error), len(m))
	for tenantID, wrReqOut := range m {
		resM[tenantID] = func() ([]byte, error) {
			return p.marshalPromWrite(wrReqOut)
		}
	}

	return resM, nil
}

func (p *processor) unmarshalPromWrite(b []byte) (*prompb.WriteRequest, error) {
	decoded, err := p.decodeSnappy(b)
	if err != nil {
		return nil, err
	}

	req := &prompb.WriteRequest{}
	if err = req.Unmarshal(decoded); err != nil {
		return nil, fmt.Errorf("unable to unmarshal protobuf: %w", err)
	}

	return req, nil
}

func (p *processor) marshalPromWrite(wr *prompb.WriteRequest) ([]byte, error) {
	b, err := wr.Marshal()
	if err != nil {
		return nil, fmt.Errorf("unable to marshal protobuf: %w", err)
	}

	return snappy.Encode(nil, b), nil
}

// processTimeseries returns the tenant of the timeseries and removes the tenant label if configured.
// The first label from the configured label list that is present wins.
//
// When removing the label, the labels slice is modified in place, so it must not be shared
// with anything that is used afterwards.
func (p *processor) processTimeseries(ts *prompb.TimeSeries) (string, error) {
	tenant, idx := findTenantPromLabels(p.cfg.Tenant.LabelList, ts.Labels)

	if idx < 0 {
		if p.cfg.Tenant.Default == "" {
			return "", fmt.Errorf("label(s): {'%s'} not found", strings.Join(p.cfg.Tenant.LabelList, "','"))
		}

		return p.cfg.Tenant.Default, nil
	}

	if p.cfg.Tenant.LabelRemove {
		// Order is important. See:
		// https://github.com/thanos-io/thanos/issues/6452
		// https://github.com/prometheus/prometheus/issues/11505
		ts.Labels = slices.Delete(ts.Labels, idx, idx+1)
	}

	return tenant, nil
}
