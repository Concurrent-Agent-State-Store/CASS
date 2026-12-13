package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/api"
)

// experiment is one experiment file in config/experiments/ (issue #12).
// Every entry in Vary is laid over Base to make one configuration, and each
// configuration runs once per strategy per repeat.
type experiment struct {
	Name       string            `json:"name"`
	Repeats    int               `json:"repeats"`
	Strategies []string          `json:"strategies"`
	Base       json.RawMessage   `json:"base"`
	Vary       []json.RawMessage `json:"vary"`
	// Reuse names a configuration of another experiment that stands in for
	// this experiment's default point, as "<experiment>/<configId>". The
	// runner does not run it; plots read it from there.
	Reuse string `json:"reuse,omitempty"`
}

// params are the workload settings of one configuration.
type params struct {
	ID         string  `json:"id"`
	Agents     int     `json:"agents"`
	Keys       int     `json:"keys"`
	HotKeyP    float64 `json:"hotKeyP"`
	Think      string  `json:"think"`
	ThinkFile  string  `json:"thinkFile"`
	MaxCommits int     `json:"maxCommits"`
	Duration   string  `json:"duration"`
}

// run is one workload run: a configuration, a strategy and a repeat.
type run struct {
	Experiment string
	Params     params
	Strategy   string
	Repeat     int // 1-based; also the seed
}

// Name is the workload's --run value and the history file prefix.
func (r run) Name() string {
	return fmt.Sprintf("%s-%s-%s-r%d", r.Experiment, r.Params.ID, r.Strategy, r.Repeat)
}

// Dir is the run's folder under the results root.
func (r run) Dir() string {
	return fmt.Sprintf("%s/%s/%s/r%d", r.Experiment, r.Params.ID, r.Strategy, r.Repeat)
}

// Ids end up in file and folder names, so keep them simple.
var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*$`)

func loadExperiment(path string) (experiment, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return experiment{}, err
	}
	e, err := decodeExperiment(data)
	if err != nil {
		return experiment{}, fmt.Errorf("%s: %v", path, err)
	}
	return e, nil
}

func decodeExperiment(data []byte) (experiment, error) {
	fields := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &fields); err != nil {
		return experiment{}, err
	}
	if err := checkKeys(fields, experimentKeys); err != nil {
		return experiment{}, err
	}
	var e experiment
	if err := decodeStrict(data, &e); err != nil {
		return experiment{}, err
	}
	return e, nil
}

// Field names as they must be spelled. Go's JSON decoder matches names
// without regard to case even with DisallowUnknownFields, so "hotkeyp" would
// quietly set hotKeyP; checkKeys catches that.
var (
	experimentKeys = []string{"name", "repeats", "strategies", "base", "vary", "reuse"}
	paramKeys      = []string{"id", "agents", "keys", "hotKeyP", "think", "thinkFile", "maxCommits", "duration"}
)

// checkKeys fails on any key of a JSON object that is not spelled exactly as
// one of the allowed names.
func checkKeys(fields map[string]json.RawMessage, allowed []string) error {
	for k := range fields {
		if !slices.Contains(allowed, k) {
			return fmt.Errorf("unknown field %q (field names are case-sensitive)", k)
		}
	}
	return nil
}

// decodeStrict refuses unknown fields and extra data after the value.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("extra data after the JSON value")
	}
	return nil
}

// expand checks the experiment and lists its runs: for each configuration,
// for each repeat, for each strategy. That order puts the three strategies of
// one configuration and repeat next to each other, so a sweep cut short still
// has comparable runs.
func expand(e experiment) ([]run, error) {
	if !idPattern.MatchString(e.Name) {
		return nil, fmt.Errorf("name %q: use lowercase letters, digits, dots and dashes", e.Name)
	}
	if e.Repeats < 1 {
		return nil, errors.New("repeats must be at least 1")
	}
	if len(e.Strategies) == 0 {
		return nil, errors.New("strategies is empty")
	}
	seen := map[string]bool{}
	for _, s := range e.Strategies {
		if _, ok := api.ParseStrategy(s); !ok {
			return nil, fmt.Errorf("strategy %q: want baseline, occ or locking", s)
		}
		if seen[s] {
			return nil, fmt.Errorf("strategy %q listed twice", s)
		}
		seen[s] = true
	}
	if len(e.Vary) == 0 {
		return nil, errors.New("vary is empty")
	}
	if e.Reuse != "" {
		exp, id, ok := strings.Cut(e.Reuse, "/")
		if !ok || !idPattern.MatchString(exp) || !idPattern.MatchString(id) {
			return nil, fmt.Errorf("reuse %q: want <experiment>/<configId>", e.Reuse)
		}
	}

	var runs []run
	ids := map[string]bool{}
	for i, v := range e.Vary {
		p, err := merge(e.Base, v)
		if err != nil {
			return nil, fmt.Errorf("vary[%d]: %v", i, err)
		}
		if err := p.check(); err != nil {
			return nil, fmt.Errorf("vary[%d] (%s): %v", i, p.ID, err)
		}
		if ids[p.ID] {
			return nil, fmt.Errorf("vary[%d]: id %q used twice", i, p.ID)
		}
		ids[p.ID] = true
		for rep := 1; rep <= e.Repeats; rep++ {
			for _, s := range e.Strategies {
				runs = append(runs, run{Experiment: e.Name, Params: p, Strategy: s, Repeat: rep})
			}
		}
	}
	return runs, nil
}

// merge lays one vary entry over the base: a field set in the entry wins.
// Both are decoded into a map first so "set to 0" and "not set" differ.
func merge(base, over json.RawMessage) (params, error) {
	fields := map[string]json.RawMessage{}
	if len(base) > 0 {
		if err := json.Unmarshal(base, &fields); err != nil {
			return params{}, fmt.Errorf("base: %v", err)
		}
	}
	extra := map[string]json.RawMessage{}
	if err := json.Unmarshal(over, &extra); err != nil {
		return params{}, err
	}
	if err := checkKeys(fields, paramKeys); err != nil {
		return params{}, fmt.Errorf("base: %v", err)
	}
	if err := checkKeys(extra, paramKeys); err != nil {
		return params{}, err
	}
	for k, v := range extra {
		fields[k] = v
	}
	joined, err := json.Marshal(fields)
	if err != nil {
		return params{}, err
	}
	var p params
	if err := decodeStrict(joined, &p); err != nil {
		return params{}, err
	}
	return p, nil
}

// check applies the same limits the workload does, so a bad file fails
// before a sweep starts instead of on run 40.
func (p params) check() error {
	if !idPattern.MatchString(p.ID) {
		return fmt.Errorf("id %q: use lowercase letters, digits, dots and dashes", p.ID)
	}
	if p.Agents < 1 {
		return errors.New("agents must be at least 1")
	}
	if p.Keys < 1 {
		return errors.New("keys must be at least 1")
	}
	if p.HotKeyP < 0 || p.HotKeyP > 1 {
		return errors.New("hotKeyP must be from 0 to 1")
	}
	if (p.Think == "") == (p.ThinkFile == "") {
		return errors.New("set exactly one of think and thinkFile")
	}
	if p.Think != "" {
		d, err := time.ParseDuration(p.Think)
		if err != nil || d < 0 {
			return fmt.Errorf("think %q is not a duration of 0 or more", p.Think)
		}
	}
	if p.ThinkFile != "" {
		if _, err := os.Stat(p.ThinkFile); err != nil {
			return fmt.Errorf("thinkFile: %v (paths are relative to the repo root)", err)
		}
	}
	if p.MaxCommits < 1 {
		return errors.New("maxCommits must be at least 1")
	}
	d, err := time.ParseDuration(p.Duration)
	if err != nil || d <= 0 {
		return fmt.Errorf("duration %q is not a positive duration", p.Duration)
	}
	return nil
}
