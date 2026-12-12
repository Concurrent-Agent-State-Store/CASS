// Command checker proves single-key correctness of a CASS run from its
// history files and the WAL dump of each node (issue #8). See
// docs/plan-8-checker.md for every check and edge case.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/shard"
)

const usage = `usage: checker [flags] <history file or dir>...

Flags go before the files. A dir needs --run; a file must be named
history-<run>-<clientId>.jsonl.

Exit codes: 0 no check failed, 1 a check failed (a bad line fails the
"input format" check), 2 the input could not be read or a flag is wrong.

Example:
  checker --run r1 --wal node-1=wal-1.jsonl --wal node-2=wal-2.jsonl --shards shards.json histories/

Flags:
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// walFlags collects repeated --wal values.
type walFlags []string

func (w *walFlags) String() string     { return strings.Join(*w, ",") }
func (w *walFlags) Set(s string) error { *w = append(*w, s); return nil }

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("checker", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, usage)
		fs.PrintDefaults()
	}
	runName := fs.String("run", "", "in a directory, read only history-NAME-<clientId>.jsonl")
	var wals walFlags
	fs.Var(&wals, "wal", "WAL dump from tools/waldump as [NODE=]FILE; repeat for each node")
	shardsPath := fs.String("shards", "", "shard map; with it each --wal must be NODE=FILE")
	validateOnly := fs.Bool("validate-only", false, "check the history format only")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}

	rep, err := buildReport(fs.Args(), *runName, wals, *shardsPath, *validateOnly)
	if err != nil {
		fmt.Fprintln(stderr, "checker:", err)
		if *asJSON {
			// Scripts reading stdout still get one JSON object.
			(&report{Error: err.Error()}).writeJSON(stdout)
		}
		return 2
	}
	if *asJSON {
		if err := rep.writeJSON(stdout); err != nil {
			fmt.Fprintln(stderr, "checker:", err)
			return 2
		}
	} else {
		rep.writeText(stdout)
	}
	if !rep.Pass {
		return 1
	}
	return 0
}

// buildReport reads every input and runs the checks. An error means the
// input could not be read at all (exit 2), not that a check failed.
func buildReport(paths []string, runName string, wals []string, shardsPath string, validateOnly bool) (*report, error) {
	for _, p := range paths {
		if strings.HasPrefix(p, "-") {
			return nil, fmt.Errorf("flags must come before the files: %s", p)
		}
	}
	if validateOnly && (len(wals) > 0 || shardsPath != "") {
		return nil, errors.New("--validate-only takes no --wal or --shards")
	}
	files, err := findHistories(paths, runName)
	if err != nil {
		return nil, err
	}
	var ring *shard.Ring
	var shardMap *shard.Map
	if shardsPath != "" {
		if shardMap, err = shard.Load(shardsPath); err != nil {
			return nil, err
		}
		ring = shard.NewRing(shardMap)
	}

	var bad, truncated []string
	keep := func(res readResult) {
		bad = append(bad, res.bad...)
		if res.truncated != "" {
			truncated = append(truncated, res.truncated)
		}
	}
	dumps, err := readDumps(wals, shardMap, keep)
	if err != nil {
		return nil, err
	}
	v := newValidator()
	var events []event
	for _, f := range files {
		evs, res, err := readHistory(f, len(events))
		if err != nil {
			return nil, err
		}
		keep(res)
		for _, e := range evs {
			v.check(e)
		}
		events = append(events, evs...)
	}

	c := newChecker(v.strategy, ring, dumps)
	c.formatCheck.judged()
	if len(events) == 0 {
		c.formatCheck.fail("no events in any history file")
	}
	for _, msg := range append(bad, v.errs...) {
		c.formatCheck.fail("%s", msg)
	}
	for _, t := range truncated {
		c.truncated.add("%s", t)
	}
	rep := &report{Strategy: v.strategy, Files: len(files), Dumps: len(dumps), Events: len(events)}
	if validateOnly {
		keys := map[string]bool{}
		for _, e := range events {
			keys[e.Key] = true
		}
		rep.Keys = len(keys)
		rep.Checks = []*checkResult{c.formatCheck}
		rep.Notes = []*note{c.truncated}
		rep.settle()
		return rep, nil
	}
	for _, e := range events {
		c.addEvent(e)
	}
	c.run()
	c.finish(rep)
	return rep, nil
}

// readDumps reads every --wal file. With a shard map each must name a node
// from the map; without one, the path is the node name.
func readDumps(wals []string, shardMap *shard.Map, keep func(readResult)) ([]walDump, error) {
	var dumps []walDump
	nodes := map[string]bool{}
	for _, s := range wals {
		node, path := parseWALFlag(s)
		if shardMap != nil {
			if node == "" || shardMap.ByID(node) == nil {
				var ids []string
				for _, n := range shardMap.Nodes {
					ids = append(ids, n.ID)
				}
				return nil, fmt.Errorf("--wal %s: with --shards it must be NODE=FILE, NODE one of: %s", s, strings.Join(ids, ", "))
			}
		} else if node == "" {
			node = path
		}
		if nodes[node] {
			return nil, fmt.Errorf("--wal %s: node %s given twice", s, node)
		}
		nodes[node] = true
		d, res, err := readWAL(node, path)
		if err != nil {
			return nil, err
		}
		keep(res)
		dumps = append(dumps, d)
	}
	return dumps, nil
}
