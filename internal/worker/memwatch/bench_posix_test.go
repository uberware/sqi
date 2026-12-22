// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build linux || darwin

package memwatch

import (
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/uberware/sqi/internal/worker/proctree"
)

// BenchmarkSampleTick measures one sampling tick against this machine's real
// process table, with four open meters, each measuring a task tree of its own
// (one sleeping process in its own group), as a worker running four tasks
// does. Its cost grows with the number of processes on the machine: start
// some in sessions of their own (`setsid sleep 600 &` in a loop) to see a busy
// host's.
func BenchmarkSampleTick(b *testing.B) {
	s := New(Config{Ticks: make(chan time.Time)})
	for range 4 {
		cmd := exec.Command("sleep", "60") //nolint:noctx // killed in cleanup
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			b.Fatal(err)
		}
		b.Cleanup(func() {
			cmd.Process.Kill() //nolint:errcheck // cleanup
			cmd.Wait()         //nolint:errcheck // cleanup
		})
		m := s.NewMeter()
		m.addGroup(new(proctree.Tree), cmd.Process.Pid, "")
		b.Cleanup(func() { m.Close() })
	}
	procs, err := s.src.list()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(len(procs)), "procs")
	before := cpuTime(b)
	n := 0
	for b.Loop() {
		s.tick()
		n++
	}
	// ns/op is wall time, which on a loaded host includes waiting for a core;
	// cpu-ns/op is what a tick costs the worker.
	b.ReportMetric(float64((cpuTime(b)-before).Nanoseconds())/float64(n), "cpu-ns/op")
}

// cpuTime is the user and system CPU time this process has used.
func cpuTime(b *testing.B) time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		b.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
