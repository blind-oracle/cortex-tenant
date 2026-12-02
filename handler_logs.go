package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/golang/snappy"
	"github.com/google/uuid"
	"github.com/grafana/loki/pkg/push"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	fh "github.com/valyala/fasthttp"
)

var (
	metricStreamsBatchesReceived = promauto.NewCounter(prometheus.CounterOpts{
		Namespace: "cortex_tenant",
		Name:      "streams_batches_received",
		Help:      "The total number of streams batches received.",
	})
	metricStreamsBatchesReceivedBytes = promauto.NewHistogram(prometheus.HistogramOpts{
		Namespace: "cortex_tenant",
		Name:      "streams_batches_received_bytes",
		Help:      "Size in bytes of streams batches received.",
		Buckets:   []float64{0.5, 1, 10, 25, 100, 250, 500, 1000, 5000, 10000, 30000, 300000, 600000, 1800000, 3600000},
	})
	metricStreamsReceived = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "cortex_tenant",
		Name:      "streams_received",
		Help:      "The total number of streams received.",
	}, []string{"tenant"})
	metricStreamsRequestDurationMilliseconds = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: "cortex_tenant",
		Name:      "streams_request_duration_milliseconds",
		Help:      "HTTP write request duration for tenant-specific streams in milliseconds, filtered by response code.",
		Buckets:   []float64{0.5, 1, 5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 10000, 30000, 60000, 1800000, 3600000},
	},
		[]string{"code", "tenant"},
	)
	metricStreamsRequestErrors = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "cortex_tenant",
		Name:      "streams_request_errors",
		Help:      "The total number of tenant-specific streams writes that yielded errors.",
	}, []string{"tenant"})
	metricStreamsRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Namespace: "cortex_tenant",
		Name:      "streams_requests",
		Help:      "The total number of tenant-specific streams writes.",
	}, []string{"tenant"})

	streamsRequestMetrics = requestMetrics{
		requests: metricStreamsRequests,
		errors:   metricStreamsRequestErrors,
		duration: metricStreamsRequestDurationMilliseconds,
	}
)

// tenantStream is a stream (or a part of its entries) that belongs to a tenant.
type tenantStream struct {
	tenant string
	stream push.Stream
}

func (p *processor) handleLogs(ctx *fh.RequestCtx) {
	metricStreamsBatchesReceivedBytes.Observe(float64(len(ctx.Request.Body())))
	metricStreamsBatchesReceived.Inc()

	pushReq, err := p.decodeLokiPush(ctx)
	if err != nil {
		ctx.Error(err.Error(), bodyErrorStatus(err))
		return
	}

	if countEntries(pushReq) == 0 {
		ctx.Error("error at least one valid stream is required for ingestion", fh.StatusUnprocessableEntity)
		return
	}

	m, err := p.createPushRequests(pushReq, p.tenantPrefix(ctx))
	if err != nil {
		ctx.Error(err.Error(), fh.StatusBadRequest)
		return
	}

	clientIP := ctx.RemoteAddr()
	reqID, _ := uuid.NewRandom()

	results := p.dispatch(p.cfg.TargetLoki, clientIP, reqID, m)
	p.respond(ctx, clientIP, reqID, results, streamsRequestMetrics)
}

func countEntries(req *push.PushRequest) (n int) {
	for _, s := range req.Streams {
		n += len(s.Entries)
	}

	return
}

// createPushRequests groups the streams by tenant. The returned map is keyed by
// the final tenant ID (with the prefix), which is validated. Streams without entries are skipped.
func (p *processor) createPushRequests(req *push.PushRequest, tenantPrefix string) (map[string]func() ([]byte, error), error) {
	m := map[string]*push.PushRequest{}

	for i := range req.Streams {
		if len(req.Streams[i].Entries) == 0 {
			continue
		}

		parts, err := p.processStream(&req.Streams[i])
		if err != nil {
			return nil, err
		}

		for _, part := range parts {
			tenantID := tenantPrefix + part.tenant

			out, ok := m[tenantID]
			if !ok {
				if err := validateTenantID(tenantID); err != nil {
					return nil, err
				}

				out = &push.PushRequest{}
				m[tenantID] = out
			}

			out.Streams = append(out.Streams, part.stream)
			metricStreamsReceived.WithLabelValues(p.metricTenant(part.tenant)).Inc()
		}
	}

	// Marshal lazily so that errors are collected per tenant in send/dispatch
	resM := make(map[string]func() ([]byte, error), len(m))
	for tenantID, out := range m {
		resM[tenantID] = func() ([]byte, error) {
			return p.marshalLokiPush(out)
		}
	}

	return resM, nil
}

// processStream finds the tenant(s) of a stream.
//
// The stream labels are checked first: if one of the configured labels is found there,
// the whole stream belongs to that tenant. Otherwise the structured metadata of each entry
// is checked, and the entries are split between tenants as needed. Entries without a tenant
// go to the default tenant, if one is configured.
func (p *processor) processStream(s *push.Stream) ([]tenantStream, error) {
	lbls, err := p.promParser.ParseMetric(s.Labels)
	if err != nil {
		return nil, fmt.Errorf("unable to parse stream labels: %w", err)
	}

	if tenant := findTenantLabelSet(p.cfg.Tenant.LabelList, lbls); tenant != "" {
		return []tenantStream{{tenant: tenant, stream: *s}}, nil
	}

	var parts []tenantStream
	partIdx := map[string]int{}

	for _, e := range s.Entries {
		tenant, idx := findTenantLokiLabels(p.cfg.Tenant.LabelList, e.StructuredMetadata)
		if idx < 0 {
			if p.cfg.Tenant.Default == "" {
				return nil, fmt.Errorf(
					"label(s): {'%s'} not found in stream labels %s or structured metadata",
					strings.Join(p.cfg.Tenant.LabelList, "','"), s.Labels,
				)
			}

			tenant = p.cfg.Tenant.Default
		}

		i, ok := partIdx[tenant]
		if !ok {
			i = len(parts)
			partIdx[tenant] = i
			parts = append(parts, tenantStream{
				tenant: tenant,
				stream: push.Stream{Labels: s.Labels, Hash: s.Hash},
			})
		}

		parts[i].stream.Entries = append(parts[i].stream.Entries, e)
	}

	return parts, nil
}

// decodeLokiPush decodes a Loki push request in protobuf or JSON format.
func (p *processor) decodeLokiPush(ctx *fh.RequestCtx) (*push.PushRequest, error) {
	body, contentType, err := p.decodeLokiBody(ctx)
	if err != nil {
		return nil, err
	}

	switch {
	case strings.HasPrefix(contentType, "application/x-protobuf"):
		return p.unmarshalLokiPush(body)
	case strings.HasPrefix(contentType, "application/json"):
		return p.unmarshalLokiPushJSON(body)
	default:
		return nil, fmt.Errorf("unsupported Content-Type %s, must be application/x-protobuf or application/json", contentType)
	}
}

// decodeLokiBody returns the decompressed request body and its content type.
// Protobuf is always Snappy-compressed. JSON is not compressed unless Content-Encoding says so.
// The size limit applies to the body after decompression, or as is if it isn't compressed.
func (p *processor) decodeLokiBody(ctx *fh.RequestCtx) (body []byte, contentType string, err error) {
	ct := ctx.Request.Header.Peek(fh.HeaderContentType)
	if len(ct) == 0 {
		return nil, "", errors.New("missing Content-Type header")
	}

	contentType = string(ct)

	switch encoding := string(ctx.Request.Header.Peek(fh.HeaderContentEncoding)); encoding {
	case "":
		if strings.HasPrefix(contentType, "application/x-protobuf") {
			body, err = p.decodeSnappy(ctx.Request.Body())
		} else if body = ctx.Request.Body(); len(body) > p.maxDecompressedSize {
			err = fmt.Errorf("%w: %d bytes, limit is %d", errBodyTooLarge, len(body), p.maxDecompressedSize)
		}

	case "snappy":
		body, err = p.decodeSnappy(ctx.Request.Body())

	case "gzip":
		body, err = p.decodeGzip(ctx)

	default:
		err = fmt.Errorf("unsupported Content-Encoding %s, must be snappy or gzip", encoding)
	}

	if err != nil {
		return nil, "", err
	}

	return body, contentType, nil
}

func (p *processor) marshalLokiPush(req *push.PushRequest) ([]byte, error) {
	b, err := req.Marshal()
	if err != nil {
		return nil, fmt.Errorf("unable to marshal protobuf: %w", err)
	}

	return snappy.Encode(nil, b), nil
}

func (p *processor) unmarshalLokiPush(b []byte) (*push.PushRequest, error) {
	req := &push.PushRequest{}
	if err := req.Unmarshal(b); err != nil {
		return nil, fmt.Errorf("unable to unmarshal protobuf: %w", err)
	}

	return req, nil
}

func (p *processor) unmarshalLokiPushJSON(b []byte) (*push.PushRequest, error) {
	req, err := decodeLokiPushJSON(b)
	if err != nil {
		return nil, fmt.Errorf("unable to unmarshal json: %w", err)
	}

	return req, nil
}
