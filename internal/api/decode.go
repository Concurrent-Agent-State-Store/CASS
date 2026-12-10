package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strconv"
	"strings"
	"unicode/utf8"
)

const MaxBodyBytes = 1 << 20

// DecodeBody parses one JSON object into dst (a pointer to a struct) strictly,
// as docs/api.md requires: every key must exactly match one of dst's json
// field names, no key may appear twice, nothing may follow the object, and
// every name in required must be present and not null. An empty body is
// allowed only when emptyOK.
//
// encoding/json alone is not strict enough: it matches names
// case-insensitively and keeps the last of duplicate keys, so
// {"value":"1","Value":"9"} would silently store "9", and it zeroes missing
// fields, turning a forgotten expectedVersion into "key must not exist".
func DecodeBody(r io.Reader, dst any, emptyOK bool, required ...string) error {
	body, err := io.ReadAll(io.LimitReader(r, MaxBodyBytes+1))
	if err != nil {
		return err
	}
	if len(body) > MaxBodyBytes {
		return errors.New("body too large")
	}
	if len(bytes.TrimSpace(body)) == 0 {
		if emptyOK {
			return nil
		}
		return errors.New("empty body")
	}
	fields, err := objectFields(body)
	if err != nil {
		return err
	}
	// encoding/json replaces invalid UTF-8 and unpaired \u surrogate escapes
	// with U+FFFD, which would store a value the client never sent.
	if !utf8.Valid(body) {
		return errors.New("body is not valid UTF-8")
	}
	if err := checkSurrogates(body); err != nil {
		return err
	}
	allowed := jsonNames(dst)
	for k := range fields {
		if !allowed[k] {
			return fmt.Errorf("unknown field %q", k)
		}
	}
	for _, f := range required {
		if v, present := fields[f]; !present || string(v) == "null" {
			return fmt.Errorf("missing field %q", f)
		}
	}
	return json.Unmarshal(body, dst)
}

// objectFields returns the top-level keys of a single JSON object with their
// raw values, rejecting duplicate keys and any data after the object.
func objectFields(body []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok != json.Delim('{') {
		return nil, errors.New("body must be a JSON object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key := tok.(string) // inside an object the decoder only yields string keys here
		if _, dup := fields[key]; dup {
			return nil, fmt.Errorf("duplicate field %q", key)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		fields[key] = v
	}
	if _, err := dec.Token(); err != nil { // the closing brace
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("unexpected data after the JSON object")
	}
	return fields, nil
}

// jsonNames returns the json tag names of the struct dst points to.
func jsonNames(dst any) map[string]bool {
	t := reflect.TypeOf(dst).Elem()
	names := make(map[string]bool, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			names[name] = true
		}
	}
	return names
}

// checkSurrogates rejects \uD800-\uDFFF escapes that are not a high surrogate
// followed by a low one. body must already be valid JSON, where a backslash
// only appears inside a string as the start of an escape.
func checkSurrogates(body []byte) error {
	hex4 := func(i int) (rune, bool) {
		if i+6 > len(body) || body[i] != '\\' || body[i+1] != 'u' {
			return 0, false
		}
		v, err := strconv.ParseUint(string(body[i+2:i+6]), 16, 16)
		return rune(v), err == nil
	}
	for i := 0; i < len(body); i++ {
		if body[i] != '\\' {
			continue
		}
		r, isU := hex4(i)
		if !isU {
			i++ // skip the escaped character, so \\u is not read as an escape
			continue
		}
		switch {
		case r >= 0xDC00 && r <= 0xDFFF:
			return errors.New("unpaired surrogate escape in string")
		case r >= 0xD800 && r <= 0xDBFF:
			lo, ok := hex4(i + 6)
			if !ok || lo < 0xDC00 || lo > 0xDFFF {
				return errors.New("unpaired surrogate escape in string")
			}
			i += 11
		default:
			i += 5
		}
	}
	return nil
}

// DecodeLeaseBody decodes the optional body of a lease acquire or renew call
// and enforces docs/api.md section 1 item 8: a negative ttlMs is a 400.
func DecodeLeaseBody(r io.Reader) (LeaseRequest, error) {
	var req LeaseRequest
	if err := DecodeBody(r, &req, true); err != nil {
		return req, err
	}
	if req.TTLMs < 0 {
		return req, errors.New("ttlMs must not be negative")
	}
	return req, nil
}
