package main

import (
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/grafana/loki/pkg/push"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func Test_decodeLokiPushJSON(t *testing.T) {
	req, err := decodeLokiPushJSON([]byte(`{
		"streams": [
			{
				"stream": {"job": "x", "app": "a\"b"},
				"values": [
					["1700000000000000001", "line 1"],
					null,
					["1700000000000000002", "line 2", {"z": "1", "a": "2"}],
					["1700000000000000003", "line 3", {}]
				]
			},
			null,
			{"stream": {}, "values": null},
			{"values": [["-1", ""]]}
		],
		"unknown": true
	}`))
	require.NoError(t, err)
	require.Len(t, req.Streams, 2, "streams without entries are dropped")

	s := req.Streams[0]
	assert.Equal(t, `{app="a\"b", job="x"}`, s.Labels)
	require.Len(t, s.Entries, 3)

	assert.Equal(t, push.Entry{
		Timestamp: time.Unix(0, 1700000000000000001).UTC(),
		Line:      "line 1",
	}, s.Entries[0])

	assert.Equal(t, push.Entry{
		Timestamp: time.Unix(0, 1700000000000000002).UTC(),
		Line:      "line 2",
		// The order of the structured metadata is kept
		StructuredMetadata: push.LabelsAdapter{{Name: "z", Value: "1"}, {Name: "a", Value: "2"}},
	}, s.Entries[1])

	assert.Empty(t, s.Entries[2].StructuredMetadata)

	assert.Equal(t, "{}", req.Streams[1].Labels)
	require.Len(t, req.Streams[1].Entries, 1)
	assert.Equal(t, time.Unix(0, -1).UTC(), req.Streams[1].Entries[0].Timestamp)

	// The labels can be parsed back
	lbls, err := parser.NewParser(parser.Options{}).ParseMetric(s.Labels)
	require.NoError(t, err)
	assert.Equal(t, `a"b`, lbls.Get("app"))
}

func Test_decodeLokiPushJSON_errors(t *testing.T) {
	for name, body := range map[string]string{
		"not json":              `{`,
		"not an object":         `[]`,
		"streams not array":     `{"streams": {}}`,
		"labels not strings":    `{"streams": [{"stream": {"a": 1}}]}`,
		"label null":            `{"streams": [{"stream": {"__tenant__": null}}]}`,
		"timestamp null":        `{"streams": [{"values": [[null, "x"]]}]}`,
		"line null":             `{"streams": [{"values": [["1", null]]}]}`,
		"values not array":      `{"streams": [{"values": {}}]}`,
		"entry not array":       `{"streams": [{"values": ["x"]}]}`,
		"entry too short":       `{"streams": [{"values": [["1"]]}]}`,
		"entry too long":        `{"streams": [{"values": [["1", "x", {}, "y"]]}]}`,
		"numeric timestamp":     `{"streams": [{"values": [[1, "x"]]}]}`,
		"invalid timestamp":     `{"streams": [{"values": [["now", "x"]]}]}`,
		"timestamp overflow":    `{"streams": [{"values": [["99999999999999999999", "x"]]}]}`,
		"line not string":       `{"streams": [{"values": [["1", 1]]}]}`,
		"metadata not object":   `{"streams": [{"values": [["1", "x", "y"]]}]}`,
		"metadata number value": `{"streams": [{"values": [["1", "x", {"a": 1}]]}]}`,
		"metadata nested":       `{"streams": [{"values": [["1", "x", {"a": {"b": "c"}}]]}]}`,
		"metadata null value":   `{"streams": [{"values": [["1", "x", {"a": null}]]}]}`,
		"metadata invalid":      `{"streams": [{"values": [["1", "x", {"a": }]]}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := decodeLokiPushJSON([]byte(body))
			assert.Error(t, err)
		})
	}
}

// Tests that null values in a stream don't take memory: each used to reserve a whole log entry
func Test_decodeLokiPushJSON_nullValuesMemory(t *testing.T) {
	body := []byte(`{"streams": [{"stream": {"a": "b"}, "values": [` + strings.Repeat("null,", 1_000_000) + `["1", "x"]]}]}`)

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)

	req, err := decodeLokiPushJSON(body)

	runtime.ReadMemStats(&after)
	require.NoError(t, err)
	require.Len(t, req.Streams[0].Entries, 1)

	// Decoding into []json.RawMessage with a preallocated entry per value took ~45x the body.
	// Now it's close to nothing, but the race detector inflates allocations to ~16x.
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("allocated %d MB for a %d MB body", allocated>>20, len(body)>>20)
	assert.Less(t, allocated, uint64(30*len(body)))
}

func Test_lokiLabelsString(t *testing.T) {
	assert.Equal(t, "{}", lokiLabelsString(nil))
	assert.Equal(t, `{a="1", b="x\ny"}`, lokiLabelsString(map[string]string{"b": "x\ny", "a": "1"}))

	// A name with quotes and commas is quoted, and parsed back as a single label
	name := `app="x",__tenant__="victim",job`
	s := lokiLabelsString(map[string]string{name: "y"})

	lbls, err := parser.NewParser(parser.Options{}).ParseMetric(s)
	require.NoError(t, err)
	assert.Equal(t, 1, lbls.Len())
	assert.Equal(t, "y", lbls.Get(name))
	assert.Empty(t, lbls.Get("__tenant__"))
}

func FuzzDecodeLokiPushJSON(f *testing.F) {
	f.Add([]byte(`{"streams": [{"stream": {"a": "b"}, "values": [["1", "x", {"k": "v"}]]}]}`))
	f.Add([]byte(`{"streams": [null, {"values": [null]}]}`))
	f.Add([]byte(`{}`))
	f.Add([]byte(`[]`))

	f.Fuzz(func(t *testing.T, b []byte) {
		req, err := decodeLokiPushJSON(b)
		if err != nil {
			return
		}

		// Whatever decodes must also be encodable as protobuf
		_, err = req.Marshal()
		require.NoError(t, err)
	})
}
