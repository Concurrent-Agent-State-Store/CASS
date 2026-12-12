package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

const maxExamples = 10

const (
	statusPass = "PASS"
	statusFail = "FAIL"
	statusSkip = "SKIP"
)

// checkResult is the outcome of one check over every key. ID is a stable
// name for scripts; Name is for people.
type checkResult struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Status   string   `json:"status"`
	Failures int      `json:"failures"`
	Examples []string `json:"examples,omitempty"`
	Note     string   `json:"note,omitempty"`

	judgedCount int            // items the check could judge
	skipReasons map[string]int // why it could not judge the others, and how often
	reasonOrder []string       // reasons in the order first seen
}

func (c *checkResult) fail(format string, args ...any) {
	c.Failures++
	if len(c.Examples) < maxExamples {
		c.Examples = append(c.Examples, fmt.Sprintf(format, args...))
	}
}

// judged records that the check looked at one more item.
func (c *checkResult) judged() { c.judgedCount++ }

// skip records one key the check could not judge.
func (c *checkResult) skip(reason string) {
	if c.skipReasons == nil {
		c.skipReasons = map[string]int{}
	}
	if c.skipReasons[reason] == 0 {
		c.reasonOrder = append(c.reasonOrder, reason)
	}
	c.skipReasons[reason]++
}

// finish sets the status. A check that could judge nothing is SKIP, never PASS.
func (c *checkResult) finish() {
	var reasons []string
	for _, r := range c.reasonOrder {
		reasons = append(reasons, fmt.Sprintf("%s (%d key(s))", r, c.skipReasons[r]))
	}
	switch {
	case c.Failures > 0:
		c.Status = statusFail
	case c.judgedCount == 0:
		c.Status = statusSkip
		c.Note = strings.Join(reasons, "; ")
	default:
		c.Status = statusPass
		if len(reasons) > 0 {
			c.Note = "not judged for " + strings.Join(reasons, "; ")
		}
	}
}

// note lists things that are reported but are not failures.
type note struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Count    int      `json:"count"`
	Examples []string `json:"examples,omitempty"`
}

func (n *note) add(format string, args ...any) {
	n.Count++
	if len(n.Examples) < maxExamples {
		n.Examples = append(n.Examples, fmt.Sprintf(format, args...))
	}
}

// counts are totals for the run. Unknown is the number of requestIds whose
// outcome an agent did not get on the first try, which is also the number
// of requestIds that were retried; UnknownAnswered is how many of those a
// retry finally answered.
type counts struct {
	Committed       int   `json:"committed"`
	Conflicts       int   `json:"conflicts"`
	Rejected        int   `json:"rejected"`
	Unknown         int   `json:"unknown"`
	UnknownAnswered int   `json:"unknownAnswered"`
	Done            int   `json:"done"`
	Abandoned       int   `json:"abandoned"`
	WastedMs        int64 `json:"wastedMs"`
	WaitMs          int64 `json:"waitMs"`
	UnavailableMs   int64 `json:"unavailableMs"`
}

type report struct {
	Strategy string         `json:"strategy"`
	Files    int            `json:"files"`
	Dumps    int            `json:"dumps"`
	Events   int            `json:"events"`
	Keys     int            `json:"keys"`
	Pass     bool           `json:"pass"`
	Skipped  int            `json:"skipped"`
	Error    string         `json:"error,omitempty"`
	Checks   []*checkResult `json:"checks"`
	Counts   *counts        `json:"counts,omitempty"` // nil with --validate-only
	Notes    []*note        `json:"notes"`
}

// settle finishes every check and sets the verdict: PASS when no check
// failed. Skipped checks do not fail the run but are counted in the header.
func (r *report) settle() {
	r.Pass = true
	for _, c := range r.Checks {
		c.finish()
		switch c.Status {
		case statusFail:
			r.Pass = false
		case statusSkip:
			r.Skipped++
		}
	}
}

func (r *report) writeJSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

func (r *report) writeText(w io.Writer) {
	verdict := "PASS"
	if !r.Pass {
		verdict = "FAIL"
	}
	if r.Skipped > 0 {
		verdict += fmt.Sprintf(" (%d check(s) skipped)", r.Skipped)
	}
	fmt.Fprintf(w, "%s: strategy %s, %d history file(s), %d WAL dump(s), %d events, %d key(s)\n\n",
		verdict, r.Strategy, r.Files, r.Dumps, r.Events, r.Keys)
	for _, c := range r.Checks {
		line := fmt.Sprintf("%-4s  %s", c.Status, c.Name)
		if c.Failures > 0 {
			line += fmt.Sprintf(" (%d failure(s))", c.Failures)
		}
		if c.Note != "" {
			line += ": " + c.Note
		}
		fmt.Fprintln(w, line)
		for _, ex := range c.Examples {
			fmt.Fprintln(w, "        "+ex)
		}
		if more := c.Failures - len(c.Examples); more > 0 {
			fmt.Fprintf(w, "        ... and %d more\n", more)
		}
	}
	if t := r.Counts; t != nil {
		fmt.Fprintf(w, "\ncommitted %d, conflicts %d, rejected %d, unknown %d (answered by a retry %d), done %d, abandoned %d\n",
			t.Committed, t.Conflicts, t.Rejected, t.Unknown, t.UnknownAnswered, t.Done, t.Abandoned)
		fmt.Fprintf(w, "wastedMs %d, waitMs %d, unavailableMs %d\n", t.WastedMs, t.WaitMs, t.UnavailableMs)
	}
	var notes []string
	for _, n := range r.Notes {
		if n.Count == 0 {
			continue
		}
		notes = append(notes, fmt.Sprintf("%s: %d", n.Name, n.Count))
		for _, ex := range n.Examples {
			notes = append(notes, "    "+ex)
		}
	}
	if len(notes) > 0 {
		fmt.Fprintln(w, "\nreported, not failures:")
		fmt.Fprintln(w, "  "+strings.Join(notes, "\n  "))
	}
}
