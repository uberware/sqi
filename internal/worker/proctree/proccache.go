// SPDX-License-Identifier: AGPL-3.0-or-later

package proctree

import (
	"errors"
	"sync"
	"time"
)

// refreshAfter is how long a cached process record is reused before every
// record is read again.
const refreshAfter = 10 * time.Second

// procCache lists processes, reading each one's record only when it first
// appears, and every one again once refreshAfter has passed since the last
// full read, for a platform where reading a record costs a file read per
// process (Linux's /proc/<pid>/stat). Between refreshes a process's parent and
// group are as first read: a tree remembers the members it has seen, so it
// does not need them later. A reused PID keeps its earlier record until the
// next refresh, or until [procCache.current] sees the reuse.
type procCache struct {
	listPIDs func() ([]int, error)
	readProc func(pid int) (Proc, error)
	now      func() time.Time

	mu        sync.Mutex
	procs     map[int]Proc
	spare     map[int]Proc
	refreshed time.Time
}

func (c *procCache) list() ([]Proc, error) {
	pids, err := c.listPIDs()
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	refresh := c.refreshed.IsZero() || now.Sub(c.refreshed) >= refreshAfter
	if refresh {
		c.refreshed = now
	}
	if c.spare == nil {
		c.spare = make(map[int]Proc, len(pids))
	}
	next := c.spare
	clear(next)
	out := make([]Proc, 0, len(pids))
	for _, pid := range pids {
		p, ok := c.procs[pid]
		read := !ok || refresh
		if read {
			p, err = c.readProc(pid)
			if errors.Is(err, ErrGone) {
				continue
			}
			if err != nil {
				return nil, err
			}
		}
		next[pid] = p
		p.fresh = read
		out = append(out, p)
	}
	c.procs, c.spare = next, c.procs
	return out, nil
}

// current reports false only when the PID of p is seen to have been taken by
// another process, and forgets the cached record then. A process that has
// exited, or cannot be read just now, is not a reuse: what it started is still
// its own.
func (c *procCache) current(p Proc) bool {
	if p.fresh {
		return true
	}
	now, err := c.readProc(p.PID)
	if err != nil || now.Start == p.Start {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.procs, p.PID)
	return false
}

// forget drops pid's cached record, so that the next listing reads it afresh.
// It is for a process known to be new, whose PID an earlier one may have had.
func (c *procCache) forget(pid int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.procs, pid)
}
