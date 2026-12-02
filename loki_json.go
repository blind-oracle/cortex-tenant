package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/loki/pkg/push"
)

// lokiJSONPushRequest is the JSON body of a Loki push request:
//
//	{"streams": [{"stream": {"label": "value"}, "values": [["<unix ns>", "<line>", {"key": "value"}]]}]}
//
// See https://grafana.com/docs/loki/latest/reference/loki-http-api/#ingest-logs
type lokiJSONPushRequest struct {
	Streams []*lokiJSONStream `json:"streams"`
}

type lokiJSONStream struct {
	// Pointers to tell null values apart, which json.Unmarshal decodes as empty strings
	Stream map[string]*string `json:"stream"`
	Values lokiJSONEntries    `json:"values"`
}

// lokiJSONEntries decodes the values of a stream one at a time. Unlike decoding
// into a []json.RawMessage first, it doesn't keep a copy of every value, and
// null values take no memory.
type lokiJSONEntries []push.Entry

// UnmarshalJSON implements json.Unmarshaler.
func (es *lokiJSONEntries) UnmarshalJSON(b []byte) error {
	if isJSONNull(b) {
		return nil
	}

	dec := json.NewDecoder(bytes.NewReader(b))

	tok, err := dec.Token()
	if err != nil {
		return err
	}

	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return errors.New("values must be an array")
	}

	// Reused for every value: the decoded entries don't keep references to it
	var raw json.RawMessage

	for i := 0; dec.More(); i++ {
		if err := dec.Decode(&raw); err != nil {
			return err
		}

		if isJSONNull(raw) {
			continue
		}

		e, err := decodeLokiJSONEntry(raw)
		if err != nil {
			return fmt.Errorf("entry %d: %w", i, err)
		}

		*es = append(*es, e)
	}

	// Consume the closing ']'
	_, err = dec.Token()
	return err
}

// decodeLokiPushJSON decodes a JSON Loki push request into its protobuf representation.
// It follows the rules of Loki's own decoder: the timestamp and the line must be strings,
// and the optional structured metadata must be an object with string values.
// Streams without entries are dropped, as there's nothing to forward.
func decodeLokiPushJSON(b []byte) (*push.PushRequest, error) {
	var in lokiJSONPushRequest
	if err := json.Unmarshal(b, &in); err != nil {
		return nil, err
	}

	// Not preallocated: the number of streams in the body says little about the useful ones
	out := &push.PushRequest{}

	for i, s := range in.Streams {
		if s == nil {
			continue
		}

		lbls := make(map[string]string, len(s.Stream))
		for name, value := range s.Stream {
			if value == nil {
				return nil, fmt.Errorf("stream %d: value of label %q must be a string", i, name)
			}

			lbls[name] = *value
		}

		if len(s.Values) == 0 {
			continue
		}

		out.Streams = append(out.Streams, push.Stream{
			Labels:  lokiLabelsString(lbls),
			Entries: s.Values,
		})
	}

	return out, nil
}

// decodeLokiJSONEntry decodes a ["<unix ns>", "<line>", {structured metadata}] entry.
func decodeLokiJSONEntry(raw json.RawMessage) (e push.Entry, err error) {
	var parts []json.RawMessage
	if err = json.Unmarshal(raw, &parts); err != nil {
		return e, fmt.Errorf("entry must be an array: %w", err)
	}

	if len(parts) < 2 || len(parts) > 3 {
		return e, fmt.Errorf("entry must have 2 or 3 elements, got %d", len(parts))
	}

	var ts string
	if err = unmarshalString(parts[0], &ts); err != nil {
		return e, fmt.Errorf("timestamp must be a string: %w", err)
	}

	nsec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return e, fmt.Errorf("invalid timestamp %q: %w", ts, err)
	}

	e.Timestamp = time.Unix(0, nsec).UTC()

	if err = unmarshalString(parts[1], &e.Line); err != nil {
		return e, fmt.Errorf("log line must be a string: %w", err)
	}

	if len(parts) == 3 {
		if e.StructuredMetadata, err = decodeStringObject(parts[2]); err != nil {
			return e, fmt.Errorf("invalid structured metadata: %w", err)
		}
	}

	return e, nil
}

// decodeStringObject decodes a JSON object with string values, keeping the key order.
func decodeStringObject(raw json.RawMessage) (push.LabelsAdapter, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))

	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}

	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, errors.New("must be an object")
	}

	var out push.LabelsAdapter
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}

		// Object keys are always strings
		key, _ := keyTok.(string)

		valTok, err := dec.Token()
		if err != nil {
			return nil, err
		}

		val, ok := valTok.(string)
		if !ok {
			return nil, fmt.Errorf("value of %q must be a string", key)
		}

		out = append(out, push.LabelAdapter{Name: key, Value: val})
	}

	// Consume the closing '}'
	if _, err := dec.Token(); err != nil {
		return nil, err
	}

	return out, nil
}

// lokiLabelsString formats stream labels the same way Loki does: {a="b", c="d"}, sorted by name.
func lokiLabelsString(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)

	var b strings.Builder
	b.WriteByte('{')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.Quote(m[k]))
	}
	b.WriteByte('}')

	return b.String()
}

// unmarshalString decodes a JSON string. Unlike json.Unmarshal, it rejects null.
func unmarshalString(raw json.RawMessage, s *string) error {
	if isJSONNull(raw) {
		return errors.New("got null")
	}

	return json.Unmarshal(raw, s)
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}
