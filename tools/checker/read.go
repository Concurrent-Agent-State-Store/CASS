package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
)

// eventFields and walFields are the exact JSON names of docs/api.md
// sections 5 and 8. Every line must carry all of them.
var eventFields = []string{
	"ts", "event", "txnId", "attemptId", "agentId", "requestId", "strategy", "key",
	"readValue", "readVersion", "proposedValue", "committedVersion", "leaseId",
	"fencingGeneration", "result", "thinkMs", "wastedMs", "waitMs", "unavailableMs",
}

var walFields = []string{"key", "value", "version", "requestId", "result", "fencingGeneration"}

// Fields that may never be null. Go would read a null int as 0 without
// complaint, so these are checked by hand.
var (
	eventNotNull = []string{"ts", "event", "strategy", "key", "thinkMs", "wastedMs", "waitMs", "unavailableMs"}
	walNotNull   = []string{"key", "value", "version", "requestId", "result"}
)

// historyName matches history-<run>-<clientId>.jsonl. The run part is
// greedy, so the clientId is the last dash-separated part.
var historyName = regexp.MustCompile(`^history-(.+)-([0-9a-fA-F]{4,})\.jsonl$`)

// event is one history line plus where it came from. It embeds api.Event,
// so e.Event.Event is the event name (the "event" JSON field).
type event struct {
	api.Event
	file     string
	line     int
	clientID string
	seq      int // position across all files, in the order they were read
}

// walLine is one line of a WAL dump plus where it came from.
type walLine struct {
	api.WALEntry
	path string
	line int
}

// walDump is the output of tools/waldump for one node.
type walDump struct {
	node    string
	path    string
	entries []walLine
}

// decodeStrict decodes one JSON object whose keys are exactly names: same
// case, each once, none missing, and the ones in notNull not null. Go's
// decoder matches names without case and keeps the last duplicate, so the
// names are checked by hand after json.Unmarshal has checked the syntax.
func decodeStrict(line []byte, names, notNull []string, dst any) error {
	if len(line) == 0 || line[0] != '{' {
		return errors.New("line is not a JSON object")
	}
	// Unmarshal also fails if anything but spaces follows the object.
	if err := json.Unmarshal(line, dst); err != nil {
		return err
	}
	seen := make(map[string]bool, len(names))
	for _, f := range topLevelFields(line) {
		if !slices.Contains(names, f.name) {
			return fmt.Errorf("unknown field %q", f.name)
		}
		if seen[f.name] {
			return fmt.Errorf("field %q appears twice", f.name)
		}
		seen[f.name] = true
		if f.null && slices.Contains(notNull, f.name) {
			return fmt.Errorf("field %q is null", f.name)
		}
	}
	for _, name := range names {
		if !seen[name] {
			return fmt.Errorf("missing field %q", name)
		}
	}
	return nil
}

type field struct {
	name string
	null bool
}

// topLevelFields lists the keys of a valid JSON object as written, and
// whether each value is null. It walks the bytes once: depth counts open
// brackets, and a string at depth 1 followed by a colon is a key. Reading
// tokens with json.Decoder also works but was too slow on large runs.
func topLevelFields(b []byte) []field {
	var fields []field
	depth := 0
	for i := 0; i < len(b); i++ {
		switch b[i] {
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		case '"':
			// Find the closing quote, stepping over escaped characters like \".
			end := i + 1
			for end < len(b) && b[end] != '"' {
				if b[end] == '\\' {
					end++
				}
				end++
			}
			rest := bytes.TrimLeft(b[min(end+1, len(b)):], " \t\r\n")
			if depth == 1 && len(rest) > 0 && rest[0] == ':' {
				value := bytes.TrimLeft(rest[1:], " \t\r\n")
				fields = append(fields, field{name: string(b[i+1 : end]), null: bytes.HasPrefix(value, []byte("null"))})
			}
			i = end
		}
	}
	return fields
}

// cutOff is true when line is the start of a JSON object that stops early,
// which is what a process killed mid-write leaves behind. A complete object
// with a bad field, or two objects on one line, is not cut off.
func cutOff(line []byte) bool {
	var v json.RawMessage
	err := json.NewDecoder(bytes.NewReader(line)).Decode(&v)
	return errors.Is(err, io.ErrUnexpectedEOF)
}

// readResult is what readLines found wrong in one file.
type readResult struct {
	bad       []string // "file:line: reason" for each line that did not decode
	truncated string   // "file:line" of a cut-off last line, or ""
}

// readLines decodes every line of path with decode. A last line with no
// newline that is cut off is skipped and reported as truncated. Any other
// bad line is listed in bad and skipped, so the rest of the file is still
// checked. err is only for a file that cannot be read.
func readLines(path string, decode func(line []byte, n int) error) (readResult, error) {
	var res readResult
	data, err := os.ReadFile(path)
	if err != nil {
		return res, err
	}
	all := bytes.Split(data, []byte("\n"))
	for i, l := range all {
		n := i + 1
		last := i == len(all)-1
		if last && len(l) == 0 {
			break // the file ended with a newline
		}
		l = bytes.TrimSuffix(l, []byte("\r"))
		if err := decode(l, n); err != nil {
			if last && cutOff(l) {
				res.truncated = fmt.Sprintf("%s:%d", path, n)
			} else {
				res.bad = append(res.bad, fmt.Sprintf("%s:%d: %v", path, n, err))
			}
		}
	}
	return res, nil
}

func readHistory(f historyFile, firstSeq int) ([]event, readResult, error) {
	var events []event
	// decode appends only on success, so a bad line adds nothing.
	res, err := readLines(f.path, func(line []byte, n int) error {
		var e api.Event
		if err := decodeStrict(line, eventFields, eventNotNull, &e); err != nil {
			return err
		}
		events = append(events, event{Event: e, file: f.path, line: n, clientID: f.clientID, seq: firstSeq + len(events)})
		return nil
	})
	return events, res, err
}

func readWAL(node, path string) (walDump, readResult, error) {
	d := walDump{node: node, path: path}
	res, err := readLines(path, func(line []byte, n int) error {
		var w api.WALEntry
		if err := decodeStrict(line, walFields, walNotNull, &w); err != nil {
			return err
		}
		switch {
		case w.Result != api.ResultCommitted:
			return fmt.Errorf("result %q, want %q", w.Result, api.ResultCommitted)
		case !api.ValidKey(w.Key):
			return fmt.Errorf("invalid key %q", w.Key)
		case w.RequestID == "":
			return errors.New("empty requestId")
		}
		d.entries = append(d.entries, walLine{WALEntry: w, path: path, line: n})
		return nil
	})
	return d, res, err
}

// historyFile is one history file to read and the clientId from its name.
type historyFile struct {
	path     string
	clientID string
}

// findHistories turns the positional arguments into history files. A dir is
// searched for history-<run>-<clientId>.jsonl and needs run. A file is taken
// as given but its name must still follow the pattern.
func findHistories(args []string, run string) ([]historyFile, error) {
	var files []historyFile
	seen := map[string]bool{}
	runsFound := map[string]bool{}
	add := func(path, clientID string) {
		abs, err := filepath.Abs(path)
		if err != nil {
			abs = path
		}
		if !seen[abs] {
			seen[abs] = true
			files = append(files, historyFile{path: path, clientID: clientID})
		}
	}
	for _, arg := range args {
		info, err := os.Stat(arg)
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			m := historyName.FindStringSubmatch(filepath.Base(arg))
			if m == nil {
				return nil, fmt.Errorf("%s: name is not history-<run>-<clientId>.jsonl", arg)
			}
			if run != "" && m[1] != run {
				return nil, fmt.Errorf("%s: run is %q, not %q", arg, m[1], run)
			}
			add(arg, m[2])
			continue
		}
		if run == "" {
			return nil, fmt.Errorf("%s is a directory: pass --run before the files to pick the run", arg)
		}
		entries, err := os.ReadDir(arg)
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			m := historyName.FindStringSubmatch(e.Name())
			if m == nil || e.IsDir() {
				continue
			}
			runsFound[m[1]] = true
			// Compare the whole run, so run r1 skips history-r1-x-abcd.jsonl.
			if m[1] == run {
				add(filepath.Join(arg, e.Name()), m[2])
			}
		}
	}
	if len(files) == 0 {
		var runs []string
		for r := range runsFound {
			runs = append(runs, r)
		}
		sort.Strings(runs)
		return nil, fmt.Errorf("no history-%s-<clientId>.jsonl files found (runs found: %s)", run, strings.Join(runs, ", "))
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	// Each process picks its own clientId (docs/api.md section 3), so two
	// files with the same one are the same process counted twice.
	byClient := map[string]string{}
	for _, f := range files {
		if other, ok := byClient[f.clientID]; ok {
			return nil, fmt.Errorf("%s and %s have the same clientId %s", other, f.path, f.clientID)
		}
		byClient[f.clientID] = f.path
	}
	return files, nil
}

// parseWALFlag splits NODE=FILE. Without a node name the path is the name.
// A prefix with a slash is part of the path, not a node.
func parseWALFlag(s string) (node, path string) {
	if i := strings.Index(s, "="); i > 0 && !strings.ContainsAny(s[:i], `/\`) {
		return s[:i], s[i+1:]
	}
	return "", s
}
