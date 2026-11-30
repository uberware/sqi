// SPDX-License-Identifier: AGPL-3.0-or-later

package stall

import (
	"io"
	"sync/atomic"
)

// Activity counts the bytes a task has written. The reader goroutine adds to it
// and the watcher reads it, so it is safe for concurrent use. The zero value is
// ready to use.
type Activity struct {
	n atomic.Uint64
}

// Reader returns a reader that counts every byte read from r, whether or not
// the bytes form a complete line: a progress meter that rewrites one line with
// carriage returns is output too.
func (a *Activity) Reader(r io.Reader) io.Reader {
	return &countingReader{r: r, a: a}
}

// Bytes reports the number of bytes counted so far.
func (a *Activity) Bytes() uint64 { return a.n.Load() }

type countingReader struct {
	r io.Reader
	a *Activity
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.a.n.Add(uint64(n))
	}
	return n, err
}
