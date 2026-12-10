// Command waldump prints every record in a CASS WAL file as a line of JSON,
// one record per line. Intended for debugging a crashed node's state without
// starting the server. Example:
//
//	waldump /path/to/data/WAL
//
// Exit codes:
//
//	0  every record decoded cleanly (or a torn trailing record was ignored)
//	1  I/O error opening the file
//	2  mid-log corruption: bytes printed up to the bad record, offset in message
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/Concurrent-Agent-State-Store/CASS/internal/wal"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: waldump <path-to-WAL>")
		os.Exit(2)
	}
	f, err := os.Open(os.Args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	defer f.Close()
	enc := json.NewEncoder(os.Stdout)
	var at int64
	for {
		r, n, err := wal.Decode(f, at)
		if err == io.EOF {
			return
		}
		if wal.IsTornTrailing(err) {
			fmt.Fprintf(os.Stderr, "note: torn trailing record at offset %d (ignored)\n", at)
			return
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "corruption at offset %d: %v\n", at, err)
			os.Exit(2)
		}
		// json.Encode adds a trailing newline per record, exactly the shape
		// the plan calls for.
		if err := enc.Encode(r); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		at += int64(n)
	}
}
