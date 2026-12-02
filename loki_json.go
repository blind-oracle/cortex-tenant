package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/grafana/loki/pkg/push"
	"github.com/prometheus/prometheus/model/labels"
)

// lokiJSONPushRequest is the JSON body of a Loki push request:
//
//	{"streams": [{"stream": {"label": "value"}, "values": [["<unix ns>", "<line>", {"key": "value"}]]}]}
//
// See https://grafana.com/docs/loki/latest/reference/loki-http-api/#ingest-logs
type lokiJSONPushRequest struct {
	Streams lokiJSONStreams `json:"streams"`
}

type lokiJSONStream struct {
	// Pointers to tell null values apart, which json.Unmarshal decodes as empty strings
	Stream map[string]*string `json:"stream"`
	Values lokiJSONEntries    `json:"values"`
}

// lokiJSONStreams decodes the streams one at a time and only keeps those with entries,
// so null or empty streams take no memory.
type lokiJSONStreams []push.Stream

// UnmarshalJSON implements json.Unmarshaler.
func (ss *lokiJSONStreams) UnmarshalJSON(b []byte) error {
	// Reused for every stream, reset before decoding: decoding into it merges into its map
	var s lokiJSONStream

	return decodeJSONArray(b, "streams", func(dec *json.Decoder, i int) error {
		// A null stream is decoded as an empty one, and dropped
		s = lokiJSONStream{}
		if err := dec.Decode(&s); err != nil {
			return fmt.Errorf("stream %d: %w", i, err)
		}

		for name, value := range s.Stream {
			if value == nil {
				return fmt.Errorf("stream %d: value of label %q must be a string", i, name)
			}
		}

		if len(s.Values) == 0 {
			return nil
		}

		lbls := make(map[string]string, len(s.Stream))
		for name, value := range s.Stream {
			lbls[name] = *value
		}

		*ss = append(*ss, push.Stream{
			Labels:  lokiLabelsString(lbls),
			Entries: s.Values,
		})

		return nil
	})
}

// lokiJSONEntries decodes the values of a stream one at a time. Unlike decoding
// into a []json.RawMessage first, it doesn't keep a copy of every value, and
// null values take no memory.
type lokiJSONEntries []push.Entry

// UnmarshalJSON implements json.Unmarshaler.
func (es *lokiJSONEntries) UnmarshalJSON(b []byte) error {
	// Reused for every value: the decoded entries don't keep references to it
	var raw json.RawMessage

	return decodeJSONArray(b, "values", func(dec *json.Decoder, i int) error {
		if err := dec.Decode(&raw); err != nil {
			return err
		}

		if isJSONNull(raw) {
			return nil
		}

		e, err := decodeLokiJSONEntry(raw)
		if err != nil {
			return fmt.Errorf("entry %d: %w", i, err)
		}

		*es = append(*es, e)
		return nil
	})
}

// decodeJSONArray calls fn for each element of a JSON array, which must decode it from dec.
// The elements are decoded one at a time, as they come. A null array has no elements.
func decodeJSONArray(b []byte, name string, fn func(dec *json.Decoder, i int) error) error {
	if isJSONNull(b) {
		return nil
	}

	dec := json.NewDecoder(bytes.NewReader(b))

	tok, err := dec.Token()
	if err != nil {
		return err
	}

	if d, ok := tok.(json.Delim); !ok || d != '[' {
		return fmt.Errorf("%s must be an array", name)
	}

	for i := 0; dec.More(); i++ {
		if err := fn(dec, i); err != nil {
			return err
		}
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

	return &push.PushRequest{Streams: in.Streams}, nil
}

// decodeLokiJSONEntry decodes a ["<unix ns>", "<line>", {structured metadata}] entry.
// The elements are decoded into fixed slots, so an entry with too many elements
// is rejected at the 4th one, without decoding the others.
func decodeLokiJSONEntry(raw json.RawMessage) (e push.Entry, err error) {
	var parts [3]json.RawMessage
	n := 0

	err = decodeJSONArray(raw, "entry", func(dec *json.Decoder, i int) error {
		if i == len(parts) {
			return errors.New("entry must have 2 or 3 elements, got more")
		}

		n++
		return dec.Decode(&parts[i])
	})
	if err != nil {
		return e, err
	}

	if n < 2 {
		return e, fmt.Errorf("entry must have 2 or 3 elements, got %d", n)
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

	if n == 3 {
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

// lokiLabelsString formats stream labels like Loki does: {a="b", c="d"}, sorted by name.
// Names that aren't valid identifiers are quoted, so a name can't be read back as several labels.
func lokiLabelsString(m map[string]string) string {
	return labels.FromMap(m).String()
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
