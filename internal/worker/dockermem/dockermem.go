// SPDX-License-Identifier: AGPL-3.0-or-later

// Package dockermem measures the memory of the Docker containers a task
// started. `docker run` hands the workload to the Docker daemon, outside the
// task's process tree, so the daemon is asked for it.
//
// A task names its containers with `docker run --cidfile`: every file in the
// session's working directory called sqi-*.cid holds one container's ID. The
// file is written by task code and the worker may be root, so only a small
// regular file holding a full container ID is read.
//
// The daemon is the one the worker's own environment names (DOCKER_HOST, else
// its current context), never the task's: that would let a task choose what
// the worker runs or connects to. Only a local socket or pipe is used; a
// remote daemon's containers use another host's memory.
package dockermem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	cidPrefix, cidSuffix = "sqi-", ".cid"

	maxCIDFiles  = 16      // per working directory
	maxCIDBytes  = 128     // a container ID is 64
	maxDirBatch  = 1024    // directory entries read at a time
	maxStatsBody = 1 << 20 // bytes of one stats answer

	requestTimeout = 2 * time.Second
	contextTimeout = 5 * time.Second
	resolveRetry   = time.Minute // before a daemon not found is looked for again
)

var containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// dialFunc opens a connection to the daemon.
type dialFunc func(ctx context.Context) (net.Conn, error)

// Reader reads containers' memory from the Docker daemon.
type Reader struct {
	logger *slog.Logger
	// resolve finds the daemon. Its first success is kept, and a failure for
	// resolveRetry: it can run the docker CLI, and a task is polled each second.
	resolve func(ctx context.Context) (dialFunc, error)
	now     func() time.Time
	warned  sync.Once

	mu       sync.Mutex
	client   *http.Client
	err      error
	failedAt time.Time
}

// New returns a reader for the daemon the worker's environment names. It
// contacts nothing until a task names a container.
func New(logger *slog.Logger) *Reader {
	return newReader(logger, func(ctx context.Context) (dialFunc, error) {
		host, err := workerHost(ctx)
		if err != nil {
			return nil, err
		}
		return dialerFor(host)
	})
}

func newReader(logger *slog.Logger, resolve func(context.Context) (dialFunc, error)) *Reader {
	return &Reader{logger: logger, resolve: resolve, now: time.Now}
}

// workerHost is the daemon address the worker itself would use. With no docker
// CLI to ask, it is the platform's default; a CLI that fails is an error, so the
// default is never taken for a daemon it could not name.
func workerHost(ctx context.Context) (string, error) {
	if h := os.Getenv("DOCKER_HOST"); h != "" {
		return h, nil
	}
	ctx, cancel := context.WithTimeout(ctx, contextTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}").Output()
	if errors.Is(err, exec.ErrNotFound) {
		return defaultHost, nil
	}
	if err != nil {
		return "", fmt.Errorf("docker context inspect: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// dialerFor returns how to reach the daemon at host, a unix:// socket or, on
// Windows, an npipe:// pipe.
func dialerFor(host string) (dialFunc, error) {
	if path, ok := strings.CutPrefix(host, "unix://"); ok {
		return func(ctx context.Context) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", path)
		}, nil
	}
	if path, ok := strings.CutPrefix(host, "npipe://"); ok && strings.HasPrefix(path, "//./pipe/") {
		return pipeDialer(filepath.FromSlash(path))
	}
	return nil, fmt.Errorf("docker daemon %q is not a local socket or pipe", host)
}

// Memory returns the memory, in bytes, of the containers named in workDir: 0
// when there are none or none could be read.
func (r *Reader) Memory(ctx context.Context, workDir string) (total uint64) {
	ids := containerIDs(workDir)
	if len(ids) == 0 {
		return 0
	}
	client, err := r.daemon(ctx)
	if err != nil {
		r.warn(ctx, err)
		return 0
	}
	for _, id := range ids {
		n, err := containerMemory(ctx, client, id)
		if err != nil {
			r.warn(ctx, err)
		}
		total += n
	}
	return total
}

// warn logs the first failure to read a container. The task's figure then
// counts the docker client alone.
func (r *Reader) warn(ctx context.Context, err error) {
	r.warned.Do(func() {
		r.logger.WarnContext(ctx, "dockermem: cannot read a container's memory; tasks' memory leaves their containers out",
			slog.Any("error", err))
	})
}

func (r *Reader) daemon(ctx context.Context) (*http.Client, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.client != nil {
		return r.client, nil
	}
	if r.err != nil && r.now().Sub(r.failedAt) < resolveRetry {
		return nil, r.err
	}
	dial, err := r.resolve(ctx)
	if err != nil {
		r.err, r.failedAt = err, r.now()
		return nil, err
	}
	r.client = &http.Client{
		Timeout: requestTimeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		},
	}
	return r.client, nil
}

// memoryStats is the part of the daemon's stats answer read here: anon on
// cgroup v2, total_rss on v1, commitbytes for Windows containers.
type memoryStats struct {
	MemoryStats struct {
		CommitBytes uint64 `json:"commitbytes"`
		Stats       struct {
			Anon     uint64 `json:"anon"`
			TotalRSS uint64 `json:"total_rss"`
		} `json:"stats"`
	} `json:"memory_stats"`
}

// containerMemory returns container id's private memory, 0 for one the daemon
// no longer has.
func containerMemory(ctx context.Context, client *http.Client, id string) (uint64, error) {
	// The host is not used: the transport dials the daemon whatever it is.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"http://docker/containers/"+id+"/stats?stream=false&one-shot=true", http.NoBody)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return 0, nil
	}
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("container %s stats: %s", id, resp.Status)
	}
	var s memoryStats
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxStatsBody)).Decode(&s); err != nil {
		return 0, fmt.Errorf("container %s stats: %w", id, err)
	}
	m := s.MemoryStats
	return max(m.Stats.Anon, m.Stats.TotalRSS, m.CommitBytes), nil
}

// containerIDs returns the IDs the sqi-*.cid files in dir hold, without
// repeats.
func containerIDs(dir string) []string {
	d, err := os.Open(dir)
	if err != nil {
		return nil
	}
	defer d.Close()
	var ids []string
	for files := 0; files < maxCIDFiles; {
		entries, err := d.ReadDir(maxDirBatch)
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, cidPrefix) || !strings.HasSuffix(name, cidSuffix) || !e.Type().IsRegular() {
				continue
			}
			files++
			if files > maxCIDFiles {
				break
			}
			if id := readID(filepath.Join(dir, name)); id != "" && !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
		if err != nil { // io.EOF at the end
			break
		}
	}
	return ids
}

// readID returns the container ID path holds, or "" when it holds none. The
// task can swap the file for a link or a pipe after it was listed, so it is
// opened without blocking and checked again.
func readID(path string) string {
	f, err := openNoFollow(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > maxCIDBytes {
		return ""
	}
	b, err := io.ReadAll(io.LimitReader(f, maxCIDBytes))
	if err != nil {
		return ""
	}
	if id := strings.TrimSpace(string(b)); containerID.MatchString(id) {
		return id
	}
	return ""
}
