package api

import (
	"strings"
	"testing"
)

func TestDecodeBodyAcceptsExactFields(t *testing.T) {
	var req CommitOCCRequest
	err := DecodeBody(strings.NewReader(`{"expectedVersion":3,"value":"x","requestId":"r"}`), &req, false,
		"expectedVersion", "value", "requestId")
	if err != nil {
		t.Fatal(err)
	}
	if req != (CommitOCCRequest{ExpectedVersion: 3, Value: "x", RequestID: "r"}) {
		t.Fatalf("got %+v", req)
	}
}

func TestDecodeBodyEmptyBody(t *testing.T) {
	var lease LeaseRequest
	if err := DecodeBody(strings.NewReader("  \n"), &lease, true); err != nil {
		t.Fatalf("empty body with emptyOK: %v", err)
	}
	var put PutRequest
	if err := DecodeBody(strings.NewReader(""), &put, false); err == nil {
		t.Fatal("empty body without emptyOK was accepted")
	}
}

func TestDecodeBodyRejects(t *testing.T) {
	required := []string{"expectedVersion", "value", "requestId"}
	cases := map[string]string{
		"case-variant duplicate":    `{"expectedVersion":0,"value":"1","Value":"999","requestId":"r"}`,
		"case-variant override":     `{"expectedVersion":0,"ExpectedVersion":7,"value":"1","requestId":"r"}`,
		"lowercase name":            `{"expectedversion":0,"value":"1","requestId":"r"}`,
		"exact duplicate":           `{"expectedVersion":0,"value":"1","value":"2","requestId":"r"}`,
		"unknown field":             `{"expectedVersion":0,"value":"1","requestId":"r","x":1}`,
		"missing required":          `{"value":"1","requestId":"r"}`,
		"null required":             `{"expectedVersion":0,"value":"1","requestId":null}`,
		"trailing garbage":          `{"expectedVersion":0,"value":"1","requestId":"r"} x`,
		"second object":             `{"expectedVersion":0,"value":"1","requestId":"r"}{}`,
		"array instead of object":   `[1,2]`,
		"wrong type":                `{"expectedVersion":"0","value":"1","requestId":"r"}`,
		"negative unsigned version": `{"expectedVersion":-1,"value":"1","requestId":"r"}`,
		"truncated":                 `{"expectedVersion":0,"value":"1"`,
	}
	for name, body := range cases {
		var req CommitOCCRequest
		if err := DecodeBody(strings.NewReader(body), &req, false, required...); err == nil {
			t.Errorf("%s: accepted %s as %+v", name, body, req)
		}
	}
}

func TestDecodeBodyRejectsOversizedBody(t *testing.T) {
	body := `{"value":"` + strings.Repeat("a", MaxBodyBytes) + `","requestId":"r"}`
	var req PutRequest
	if err := DecodeBody(strings.NewReader(body), &req, false); err == nil {
		t.Fatal("oversized body was accepted")
	}
}

func TestDecodeBodyAcceptsBodyOfExactlyMaxBytes(t *testing.T) {
	prefix, suffix := `{"value":"`, `","requestId":"r"}`
	body := prefix + strings.Repeat("a", MaxBodyBytes-len(prefix)-len(suffix)) + suffix
	if len(body) != MaxBodyBytes {
		t.Fatalf("test body is %d bytes, want %d", len(body), MaxBodyBytes)
	}
	var req PutRequest
	if err := DecodeBody(strings.NewReader(body), &req, false, "value", "requestId"); err != nil {
		t.Fatalf("body of exactly MaxBodyBytes rejected: %v", err)
	}
	if err := DecodeBody(strings.NewReader(body+" "), &req, false); err == nil {
		t.Fatal("body of MaxBodyBytes+1 accepted")
	}
}

// LeaseRequest's tag is "ttlMs,omitempty"; the field name must still be "ttlMs".
func TestDecodeBodyReadsOmitemptyFieldName(t *testing.T) {
	var req LeaseRequest
	if err := DecodeBody(strings.NewReader(`{"ttlMs":5}`), &req, true); err != nil {
		t.Fatal(err)
	}
	if req.TTLMs != 5 {
		t.Fatalf("TTLMs = %d, want 5", req.TTLMs)
	}
}

func TestCanonicalPath(t *testing.T) {
	for p, want := range map[string]bool{
		"/kv/a": true, "/kv/a/commit-occ": true, "/healthz": true,
		"/kv//a": false, "/kv/./a": false, "/kv/a/../b": false, "/kv/a/": false, "//healthz": false,
	} {
		if got := CanonicalPath(p); got != want {
			t.Errorf("CanonicalPath(%q) = %v, want %v", p, got, want)
		}
	}
}

// u returns the JSON escape for one UTF-16 code unit, built from parts so no
// editor or tool can turn it into the character itself.
func u(hex string) string { return `\` + "u" + hex }

// body wraps a JSON string literal's inside as a PutRequest body.
func body(value string) string { return `{"value":"` + value + `","requestId":"r"}` }

// encoding/json would turn these into U+FFFD and store a value the client never sent.
func TestDecodeBodyRejectsInvalidUnicode(t *testing.T) {
	for name, b := range map[string]string{
		"invalid UTF-8 in value":     body("\xff\xfe"),
		"invalid UTF-8 in requestId": "{\"value\":\"1\",\"requestId\":\"\xff\"}",
		"lone high surrogate":        body(u("d800")),
		"lone low surrogate":         body(u("dc00")),
		"high then non-surrogate":    body(u("d800") + u("0041")),
		"high at end of string":      body("a" + u("d800")),
		"pair then lone low":         body(u("d834") + u("dd1e") + u("dc00")),
		"pair then lone high":        body(u("d834") + u("dd1e") + u("d800")),
		"\u274c then lone high":      body(u("274c") + u("d800")),
		"low then high":              body(u("dd1e") + u("d834")),
	} {
		var req PutRequest
		if err := DecodeBody(strings.NewReader(b), &req, false, "value", "requestId"); err == nil {
			t.Errorf("%s: accepted as %+q", name, req)
		}
	}
}

func TestDecodeBodyAcceptsValidUnicode(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{"escaped surrogate pair", u("d834") + u("dd1e"), "\U0001D11E"},
		{"two pairs", u("d834") + u("dd1e") + u("d834") + u("dd1e"), "\U0001D11E\U0001D11E"},
		{"pair then other escape", u("d834") + u("dd1e") + "\\n", "\U0001D11E\n"},
		{"escaped \u2705", u("2705"), "\u2705"},
		{"escaped backslash before u", `\\` + "ud800", `\` + "ud800"},
		{"plain escapes", u("0041") + u("00e9"), "A\u00e9"},
		{"raw UTF-8", "\u2705 h\u00e9llo", "\u2705 h\u00e9llo"},
		{"escaped U+FFFD on purpose", u("fffd"), "\ufffd"},
		{"raw U+FFFD on purpose", "\ufffd", "\ufffd"},
	} {
		var req PutRequest
		if err := DecodeBody(strings.NewReader(body(tc.value)), &req, false, "value", "requestId"); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		} else if req.Value != tc.want {
			t.Errorf("%s: value %+q, want %+q", tc.name, req.Value, tc.want)
		}
	}
}

func TestDecodeLeaseBody(t *testing.T) {
	for body, wantErr := range map[string]bool{
		"": false, `{}`: false, `{"ttlMs":0}`: false, `{"ttlMs":500}`: false,
		`{"ttlMs":-1}`: true, "garbage": true, `{"ttl":5}`: true, `{"ttlMs":"5"}`: true,
	} {
		_, err := DecodeLeaseBody(strings.NewReader(body))
		if (err != nil) != wantErr {
			t.Errorf("%q: err %v, want error %v", body, err, wantErr)
		}
	}
}
