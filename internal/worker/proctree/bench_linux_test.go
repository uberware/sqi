// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"syscall"
	"testing"
	"time"
)

// BenchmarkLister_Refresh measures a listing that re-reads every process's
// /proc/<pid>/stat, which [NewLister] does once every refreshAfter; the
// listings between are what memwatch's BenchmarkSampleTick measures. Start
// processes in sessions of their own (`setsid sleep 600 &` in a loop) to see
// a busy host's cost.
func BenchmarkLister_Refresh(b *testing.B) {
	now := time.Unix(0, 0)
	c := &procCache{listPIDs: listPIDs, readProc: readProc, now: func() time.Time {
		now = now.Add(refreshAfter)
		return now
	}}
	procs, err := c.list()
	if err != nil {
		b.Fatal(err)
	}
	b.ReportMetric(float64(len(procs)), "procs")
	before := selfCPU(b)
	n := 0
	for b.Loop() {
		if _, err := c.list(); err != nil {
			b.Fatal(err)
		}
		n++
	}
	b.ReportMetric(float64((selfCPU(b)-before).Nanoseconds())/float64(n), "cpu-ns/op")
}

// selfCPU is the user and system CPU time this process has used.
func selfCPU(b *testing.B) time.Duration {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		b.Fatal(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
