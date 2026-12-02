package main

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"strings"
	"testing"
	"time"

	"github.com/golang/snappy"
	"github.com/grafana/loki/pkg/push"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	fh "github.com/valyala/fasthttp"
)

var lokiProtoHeaders = []string{"Content-Type", "application/x-protobuf", "Content-Encoding", "snappy"}

func gzipBytes(t *testing.T, b []byte) []byte {
	t.Helper()

	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	_, err := w.Write(b)
	require.NoError(t, err)
	require.NoError(t, w.Close())

	return buf.Bytes()
}

// Returns the lines of all entries of all streams of a push request.
func lokiLines(req *push.PushRequest) (lines []string) {
	for _, s := range req.Streams {
		for _, e := range s.Entries {
			lines = append(lines, e.Line)
		}
	}

	return lines
}

// Tests the request flow end to end, including upstream errors and bad requests
func Test_handle_logs(t *testing.T) {
	e := newTestEnv(t, func(cfg *config) {
		cfg.Tenant.LabelRemove = true
	})

	body := lokiPushBody(t,
		lokiStream(`{app="myapp",__tenant__="foobar"}`, lokiEntry("line 1")),
		lokiStream(`{app="myapp",__tenant__="foobaz"}`, lokiEntry("line 2")),
	)

	// Upstream error is passed back
	e.up.setStatus("foobar", fh.StatusInternalServerError)
	r := e.request(t, fh.MethodPost, "/loki/push", body, lokiProtoHeaders...)
	assert.Equal(t, fh.StatusInternalServerError, r.code)

	// Success
	e.up.setStatus("foobar", fh.StatusOK)
	r = e.request(t, fh.MethodPost, "/loki/push", body, lokiProtoHeaders...)
	assert.Equal(t, fh.StatusOK, r.code)
	assert.Equal(t, "Ok", r.body)

	// No streams
	r = e.request(t, fh.MethodPost, "/loki/push", lokiPushBody(t), lokiProtoHeaders...)
	assert.Equal(t, fh.StatusUnprocessableEntity, r.code)

	// Not Snappy
	r = e.request(t, fh.MethodPost, "/loki/push", []byte("foobar"), lokiProtoHeaders...)
	assert.Equal(t, fh.StatusBadRequest, r.code)

	// Not protobuf
	r = e.request(t, fh.MethodPost, "/loki/push", snappy.Encode(nil, []byte("foobar")), lokiProtoHeaders...)
	assert.Equal(t, fh.StatusBadRequest, r.code)
}

// Tests that streams are split by tenant, and the stream labels are kept as is
func Test_handle_logs_fanOut(t *testing.T) {
	e := newTestEnv(t, nil)

	r := e.request(t, fh.MethodPost, "/loki/push", lokiPushBody(t,
		lokiStream(`{app="x", __tenant__="a"}`, lokiEntry("1"), lokiEntry("2")),
		lokiStream(`{app="y", __tenant__="b"}`, lokiEntry("3")),
		lokiStream(`{app="z"}`, lokiEntry("4")),
	), lokiProtoHeaders...)
	require.Equal(t, fh.StatusOK, r.code, r.body)

	reqs := e.up.byTenant(t)
	require.Len(t, reqs, 3)

	a := decodeLokiPush(t, reqs["a"].body)
	require.Len(t, a.Streams, 1)
	assert.Equal(t, `{app="x", __tenant__="a"}`, a.Streams[0].Labels)
	assert.Equal(t, []string{"1", "2"}, lokiLines(a))

	assert.Equal(t, []string{"3"}, lokiLines(decodeLokiPush(t, reqs["b"].body)))
	assert.Equal(t, []string{"4"}, lokiLines(decodeLokiPush(t, reqs["default"].body)))
}

// Tests the supported body formats: protobuf and JSON, with the different encodings
func Test_handle_logs_formats(t *testing.T) {
	jsonBody := []byte(`{"streams": [{
		"stream": {"__tenant__": "a", "app": "x"},
		"values": [["1700000000000000000", "json line", {"trace_id": "123"}]]
	}]}`)

	protoBody := lokiPushBody(t, lokiStream(`{__tenant__="a", app="x"}`, lokiEntry("proto line")))
	protoRaw, err := snappy.Decode(nil, protoBody)
	require.NoError(t, err)

	for name, tc := range map[string]struct {
		body    []byte
		headers []string
		line    string
	}{
		"protobuf, snappy":         {protoBody, lokiProtoHeaders, "proto line"},
		"protobuf, implied snappy": {protoBody, []string{"Content-Type", "application/x-protobuf"}, "proto line"},
		"protobuf, gzip":           {gzipBytes(t, protoRaw), []string{"Content-Type", "application/x-protobuf", "Content-Encoding", "gzip"}, "proto line"},
		"json, no encoding":        {jsonBody, []string{"Content-Type", "application/json"}, "json line"},
		"json with charset":        {jsonBody, []string{"Content-Type", "application/json; charset=utf-8"}, "json line"},
		"json, gzip":               {gzipBytes(t, jsonBody), []string{"Content-Type", "application/json", "Content-Encoding", "gzip"}, "json line"},
		"json, snappy":             {snappy.Encode(nil, jsonBody), []string{"Content-Type", "application/json", "Content-Encoding", "snappy"}, "json line"},
	} {
		t.Run(name, func(t *testing.T) {
			e := newTestEnv(t, nil)

			r := e.request(t, fh.MethodPost, "/loki/push", tc.body, tc.headers...)
			require.Equal(t, fh.StatusOK, r.code, r.body)

			req := decodeLokiPush(t, e.up.byTenant(t)["a"].body)
			assert.Equal(t, []string{tc.line}, lokiLines(req))
			assert.Equal(t, time.Unix(0, 1700000000000000000).UTC(), req.Streams[0].Entries[0].Timestamp.UTC())
		})
	}
}

// Tests that JSON structured metadata is forwarded
func Test_handle_logs_jsonStructuredMetadata(t *testing.T) {
	e := newTestEnv(t, nil)

	r := e.request(t, fh.MethodPost, "/loki/push", []byte(`{"streams": [{
		"stream": {"__tenant__": "a"},
		"values": [["1", "line", {"trace_id": "123", "user": "bob"}]]
	}]}`), "Content-Type", "application/json")
	require.Equal(t, fh.StatusOK, r.code, r.body)

	req := decodeLokiPush(t, e.up.byTenant(t)["a"].body)
	assert.Equal(t, push.LabelsAdapter{{Name: "trace_id", Value: "123"}, {Name: "user", Value: "bob"}},
		req.Streams[0].Entries[0].StructuredMetadata)
}

// Tests that a JSON label name can't inject other labels, e.g. a tenant label
func Test_handle_logs_jsonLabelNameInjection(t *testing.T) {
	e := newTestEnv(t, nil)

	r := e.request(t, fh.MethodPost, "/loki/push", []byte(`{"streams": [{
		"stream": {"app=\"x\",__tenant__=\"victim\",job": "y"},
		"values": [["1", "line"]]
	}]}`), "Content-Type", "application/json")
	require.Equal(t, fh.StatusOK, r.code, r.body)

	reqs := e.up.byTenant(t)
	assert.NotContains(t, reqs, "victim")
	assert.Contains(t, reqs, "default")
}

// Tests the errors in the request format
func Test_handle_logs_badRequests(t *testing.T) {
	e := newTestEnv(t, nil)

	for name, tc := range map[string]struct {
		body    []byte
		headers []string
		code    int
	}{
		"missing content type":         {[]byte(`{}`), nil, fh.StatusBadRequest},
		"unsupported content type":     {[]byte(`{}`), []string{"Content-Type", "text/plain"}, fh.StatusBadRequest},
		"unsupported content encoding": {[]byte(`{}`), []string{"Content-Type", "application/json", "Content-Encoding", "br"}, fh.StatusBadRequest},
		"invalid gzip":                 {[]byte(`{}`), []string{"Content-Type", "application/json", "Content-Encoding", "gzip"}, fh.StatusBadRequest},
		"invalid json":                 {[]byte(`{`), []string{"Content-Type", "application/json"}, fh.StatusBadRequest},
		"numeric timestamp": {
			[]byte(`{"streams": [{"stream": {"__tenant__": "a"}, "values": [[1, "line"]]}]}`),
			[]string{"Content-Type", "application/json"}, fh.StatusBadRequest,
		},
		"invalid stream labels": {
			lokiPushBody(t, lokiStream(`{app=`, lokiEntry("x"))),
			lokiProtoHeaders, fh.StatusBadRequest,
		},
		"invalid tenant": {
			lokiPushBody(t, lokiStream(`{__tenant__="a/b"}`, lokiEntry("x"))),
			lokiProtoHeaders, fh.StatusBadRequest,
		},
		"no entries": {
			[]byte(`{"streams": [{"stream": {"__tenant__": "a"}, "values": []}]}`),
			[]string{"Content-Type", "application/json"}, fh.StatusUnprocessableEntity,
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := e.request(t, fh.MethodPost, "/loki/push", tc.body, tc.headers...)
			assert.Equal(t, tc.code, r.code, r.body)
		})
	}

	assert.Empty(t, e.up.requests())
}

// Tests that decompression bombs are rejected
func Test_handle_logs_bombs(t *testing.T) {
	e := newTestEnv(t, func(cfg *config) {
		cfg.MaxDecompressedSize = 1024 * 1024
	})

	gzipBomb := gzipBytes(t, make([]byte, 10*1024*1024))
	require.Less(t, len(gzipBomb), 64*1024)

	r := e.request(t, fh.MethodPost, "/loki/push", gzipBomb,
		"Content-Type", "application/json", "Content-Encoding", "gzip")
	assert.Equal(t, fh.StatusRequestEntityTooLarge, r.code, r.body)

	snappyBomb := append(binary.AppendUvarint(nil, 0xFFFFFFF0), 0, 1, 2, 3)
	r = e.request(t, fh.MethodPost, "/loki/push", snappyBomb, lokiProtoHeaders...)
	assert.Equal(t, fh.StatusRequestEntityTooLarge, r.code, r.body)

	// The limit applies to uncompressed bodies too, so the encoding can't be used to bypass it
	big := []byte(`{"streams": [], "padding": "` + strings.Repeat("a", 1024*1024) + `"}`)
	r = e.request(t, fh.MethodPost, "/loki/push", big, "Content-Type", "application/json")
	assert.Equal(t, fh.StatusRequestEntityTooLarge, r.code, r.body)

	assert.Empty(t, e.up.requests())
}

// Tests that streams without entries don't hide the entries of later streams
func Test_handle_logs_emptyFirstStream(t *testing.T) {
	e := newTestEnv(t, nil)

	r := e.request(t, fh.MethodPost, "/loki/push", lokiPushBody(t,
		lokiStream(`{__tenant__="a"}`),
		lokiStream(`{__tenant__="b"}`, lokiEntry("x")),
	), lokiProtoHeaders...)
	require.Equal(t, fh.StatusOK, r.code, r.body)

	reqs := e.up.byTenant(t)
	assert.Len(t, reqs, 1)
	assert.Contains(t, reqs, "b")
}

// Tests that the tenant is taken from the structured metadata when it isn't in the stream labels,
// splitting the stream if its entries belong to different tenants
func Test_processStream_structuredMetadata(t *testing.T) {
	p := createProcessor(t, nil)

	s := lokiStream(`{app="x"}`,
		lokiEntry("1", "__tenant__", "a"),
		lokiEntry("2", "__foo__", "b"),
		lokiEntry("3"),
		lokiEntry("4", "__tenant__", "a", "other", "y"),
	)
	s.Hash = 1234

	parts, err := p.processStream(&s)
	require.NoError(t, err)
	require.Len(t, parts, 3)

	lines := func(st push.Stream) (out []string) {
		for _, e := range st.Entries {
			out = append(out, e.Line)
		}
		return out
	}

	assert.Equal(t, "a", parts[0].tenant)
	assert.Equal(t, []string{"1", "4"}, lines(parts[0].stream))
	assert.Equal(t, "b", parts[1].tenant)
	assert.Equal(t, []string{"2"}, lines(parts[1].stream))
	assert.Equal(t, "default", parts[2].tenant)
	assert.Equal(t, []string{"3"}, lines(parts[2].stream))

	for _, part := range parts {
		assert.Equal(t, s.Labels, part.stream.Labels)
		assert.Equal(t, s.Hash, part.stream.Hash)
	}

	// Without a default tenant, an entry without a tenant is an error
	p = createProcessor(t, func(cfg *config) {
		cfg.Tenant.Default = ""
	})

	_, err = p.processStream(&s)
	assert.ErrorContains(t, err, "not found")
}

// Tests that the stream labels are preferred over the structured metadata
func Test_processStream_streamLabelsPreferred(t *testing.T) {
	p := createProcessor(t, nil)

	s := lokiStream(`{__tenant__="stream"}`, lokiEntry("1", "__tenant__", "sm"))

	parts, err := p.processStream(&s)
	require.NoError(t, err)
	require.Len(t, parts, 1)
	assert.Equal(t, "stream", parts[0].tenant)
	assert.Equal(t, s, parts[0].stream)
}

// Tests that the first label of the label list that is present wins
func Test_processStream_labelListPrecedence(t *testing.T) {
	p := createProcessor(t, func(cfg *config) {
		cfg.Tenant.LabelList = []string{"tenant", "other_tenant"}
	})

	s := lokiStream(`{other_tenant="b", tenant="a"}`, lokiEntry("1"))
	parts, err := p.processStream(&s)
	require.NoError(t, err)
	assert.Equal(t, "a", parts[0].tenant)

	s = lokiStream(`{app="x"}`, lokiEntry("1", "other_tenant", "b", "tenant", "a"))
	parts, err = p.processStream(&s)
	require.NoError(t, err)
	assert.Equal(t, "a", parts[0].tenant)
}

func Test_processStream(t *testing.T) {
	p := createProcessor(t, nil)

	s := lokiStream(`{app="myapp",__tenant__="foobaz"}`, lokiEntry("x"))
	parts, err := p.processStream(&s)
	require.NoError(t, err)
	assert.Equal(t, "foobaz", parts[0].tenant)

	s = lokiStream(`{app="myapp",__tenantXXX="foobaz"}`, lokiEntry("x", "__tenantXXX", "foobaz"))
	parts, err = p.processStream(&s)
	require.NoError(t, err)
	assert.Equal(t, "default", parts[0].tenant)

	p = createProcessor(t, func(cfg *config) {
		cfg.Tenant.Default = ""
	})

	_, err = p.processStream(&s)
	assert.Error(t, err)
}

func Test_marshalLokiPush(t *testing.T) {
	p := createProcessor(t, nil)

	_, err := p.unmarshalLokiPush([]byte{0xFF})
	assert.Error(t, err)

	_, err = p.unmarshalLokiPush(snappy.Encode(nil, []byte{0xFF}))
	assert.Error(t, err)

	in := &push.PushRequest{Streams: []push.Stream{
		lokiStream(`{app="myapp",__tenant__="foobar"}`, lokiEntry("1", "k", "v")),
		lokiStream(`{app="myapp",__tenant__="foobaz"}`, lokiEntry("2")),
	}}

	buf, err := p.marshalLokiPush(in)
	require.NoError(t, err)

	buf, err = snappy.Decode(nil, buf)
	require.NoError(t, err)

	out, err := p.unmarshalLokiPush(buf)
	require.NoError(t, err)

	require.Len(t, out.Streams, 2)
	assert.Equal(t, lokiLines(in), lokiLines(out))
	for i := range in.Streams {
		assert.Equal(t, in.Streams[i].Labels, out.Streams[i].Labels)
		assert.Equal(t, in.Streams[i].Entries[0].StructuredMetadata, out.Streams[i].Entries[0].StructuredMetadata)
	}
}

func Test_createPushRequests(t *testing.T) {
	p := createProcessor(t, nil)

	s1 := lokiStream(`{app="myapp",__tenant__="foobar"}`, lokiEntry("1"))
	s2 := lokiStream(`{app="myapp",__tenant__="foobaz"}`, lokiEntry("2"))

	m, err := p.createPushRequests(&push.PushRequest{Streams: []push.Stream{s1, s2}}, "pfx-")
	require.NoError(t, err)
	require.Len(t, m, 2)

	for tenant, s := range map[string]push.Stream{"pfx-foobar": s1, "pfx-foobaz": s2} {
		bodyFunc, ok := m[tenant]
		require.True(t, ok, tenant)

		got, err := bodyFunc()
		require.NoError(t, err)

		want, err := p.marshalLokiPush(&push.PushRequest{Streams: []push.Stream{s}})
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
}
