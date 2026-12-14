package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// cpuTimes is the first line of /proc/stat, in clock ticks since boot.
type cpuTimes struct {
	total, idle, steal uint64
}

// parseProcStat reads the aggregate "cpu" line of /proc/stat:
// cpu user nice system idle iowait irq softirq steal guest guest_nice.
// Idle counts idle and iowait. Guest time is already inside user and nice,
// so it is not added again.
func parseProcStat(text string) (cpuTimes, error) {
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 9 || f[0] != "cpu" {
			continue
		}
		var v [8]uint64
		for i := range v {
			n, err := strconv.ParseUint(f[i+1], 10, 64)
			if err != nil {
				return cpuTimes{}, fmt.Errorf("/proc/stat field %d: %v", i+1, err)
			}
			v[i] = n
		}
		var t cpuTimes
		for _, n := range v {
			t.total += n
		}
		t.idle = v[3] + v[4]
		t.steal = v[7]
		return t, nil
	}
	return cpuTimes{}, errors.New("no cpu line in /proc/stat")
}

// cpuLine is one cpu.txt line between two samples: busy and steal as a
// percentage of all CPU time in between.
func cpuLine(at time.Time, a, b cpuTimes) string {
	total := float64(b.total - a.total)
	if total <= 0 {
		return fmt.Sprintf("%d 0.0 0.0", at.UnixMilli())
	}
	busy := 100 * (total - float64(b.idle-a.idle)) / total
	steal := 100 * float64(b.steal-a.steal) / total
	return fmt.Sprintf("%d %.1f %.1f", at.UnixMilli(), busy, steal)
}

// sampleCPU writes "<unix ms> <busy %> <steal %>" every interval until ctx
// ends, then closes done. #12 wants the workload machine under about 70%
// busy, and steal shows a throttled burstable instance. Linux only: elsewhere
// it writes one comment line saying so.
func sampleCPU(ctx context.Context, path string, interval time.Duration, done chan<- struct{}) {
	defer close(done)
	f, err := os.Create(path)
	if err != nil {
		return
	}
	defer f.Close()
	read := func() (cpuTimes, error) {
		b, err := os.ReadFile("/proc/stat")
		if err != nil {
			return cpuTimes{}, err
		}
		return parseProcStat(string(b))
	}
	prev, err := read()
	if err != nil {
		fmt.Fprintln(f, "# no CPU samples: /proc/stat is Linux only")
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			cur, err := read()
			if err != nil {
				return
			}
			fmt.Fprintln(f, cpuLine(now, prev, cur))
			prev = cur
		}
	}
}
