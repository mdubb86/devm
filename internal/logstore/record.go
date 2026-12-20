package logstore

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"time"
)

// Record is one decoded line of the store.
type Record struct {
	Time    time.Time
	Level   string
	Source  string
	Project string
	Msg     string
	Stack   string
	// Attrs holds every key other than the six above.
	Attrs map[string]any
	// Raw is the line as stored, without its newline.
	Raw []byte
}

// ParseRecord decodes one line. time, level, msg and source are
// required; project and stack are optional. Numbers in Attrs are
// json.Number so they print exactly as written.
func ParseRecord(line []byte) (Record, error) {
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		return Record{}, fmt.Errorf("decode record: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return Record{}, fmt.Errorf("decode record: data after the JSON object")
	}
	if m == nil {
		return Record{}, fmt.Errorf("decode record: not a JSON object")
	}

	var r Record
	var err error
	str := func(key string, required bool) string {
		v, ok := m[key]
		delete(m, key)
		if err != nil {
			return ""
		}
		if !ok {
			if required {
				err = fmt.Errorf("decode record: missing %q", key)
			}
			return ""
		}
		s, isStr := v.(string)
		if !isStr {
			err = fmt.Errorf("decode record: %q is %T, not a string", key, v)
		}
		return s
	}
	ts := str("time", true)
	r.Level = str("level", true)
	r.Msg = str("msg", true)
	r.Source = str("source", true)
	r.Project = str("project", false)
	r.Stack = str("stack", false)
	if err != nil {
		return Record{}, err
	}
	if r.Time, err = time.Parse(time.RFC3339Nano, ts); err != nil {
		return Record{}, fmt.Errorf("decode record: time: %w", err)
	}
	r.Attrs = m
	r.Raw = bytes.Clone(line)
	return r, nil
}
