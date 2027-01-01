// SPDX-License-Identifier: AGPL-3.0-or-later

// Package containers measures and stops the Docker containers a task started.
// `docker run` hands the workload to the Docker daemon, outside the task's
// process tree, so neither the tree's memory nor a signal to it reaches the
// container: the daemon is asked instead.
//
// A task names its containers with `docker run --cidfile`: every file in the
// session's working directory called sqi-*.cid holds one container's ID. The
// file is written by task code and the worker may be root, so only a small
// regular file holding a full container ID is read, and only a container the
// daemon records as started with an ID file in that directory is stopped.
//
// The daemon is the one the worker's own environment names (DOCKER_HOST, else
// its current context), never the task's: that would let a task choose what
// the worker runs or connects to. Only a local socket or pipe is used; a
// remote daemon's containers use another host's memory.
package containers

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

	maxCIDFiles = 1024    // per working directory, the newest
	maxMeasured = 16      // containers asked for their memory each time
	maxStopping = 16      // containers stopped at once
	maxCIDBytes = 128     // a container ID is 64
	maxDirBatch = 1024    // directory entries read at a time
	maxAnswer   = 1 << 20 // bytes of one daemon answer

	requestTimeout = 2 * time.Second
	// StopTimeout bounds stopping one task's containers: it delays the task's
	// status, and a worker's shutdown.
	StopTimeout = 5 * time.Second
	// settle is how old a directory's last change must be for a scan of it to
	// be kept: a file added in the same tick of the filesystem's clock leaves
	// the directory's time as it was.
	settle         = 2 * time.Second
	contextTimeout = 5 * time.Second
	resolveRetry   = time.Minute // before a daemon not found is looked for again
)

var containerID = regexp.MustCompile(`^[0-9a-f]{64}$`)

// dialFunc opens a connection to the daemon.
type dialFunc func(ctx context.Context) (net.Conn, error)

// Client asks the Docker daemon about the containers tasks name.
type Client struct {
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

// New returns a client for the daemon the worker's environment names. It
// contacts nothing until a task names a container.
func New(logger *slog.Logger) *Client {
	return newClient(logger, func(ctx context.Context) (dialFunc, error) {
		host, err := workerHost(ctx)
		if err != nil {
			return nil, err
		}
		return dialerFor(host)
	})
}

func newClient(logger *slog.Logger, resolve func(context.Context) (dialFunc, error)) *Client {
	return &Client{logger: logger, resolve: resolve, now: time.Now}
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
	cmd := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
	// A wrapper script's child can hold the output open after the script has
	// exited or been killed.
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if errors.Is(err, exec.ErrWaitDelay) { // exited successfully all the same
		err = nil
	}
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

// Measure returns a function that reads the memory, in bytes, of the
// containers named in workDir: 0 when there are none or none could be read. It
// is for one caller at a time: it remembers the directory's ID files between
// calls, and the containers the daemon no longer has.
func (c *Client) Measure(workDir string) func(context.Context) uint64 {
	files := &idFiles{dir: workDir, now: c.now}
	gone := map[string]bool{}
	return func(ctx context.Context) (total uint64) {
		ids := files.ids(gone)
		if len(ids) == 0 {
			return 0
		}
		client, err := c.daemon(ctx, false)
		if err != nil {
			c.warn(ctx, err)
			return 0
		}
		for _, id := range ids {
			n, there, err := containerMemory(ctx, client, id)
			if err != nil {
				c.warn(ctx, err)
				continue
			}
			if !there {
				gone[id] = true
			}
			total += n
		}
		return total
	}
}

// idFiles is the ID files of one directory, which is scanned again only when
// it has changed. The files found are read on every call: the docker CLI
// creates one before the container and fills it after.
type idFiles struct {
	dir     string
	now     func() time.Time
	names   []string
	modTime time.Time
	settled bool // the last scan can be kept while modTime stands
}

// ids returns the IDs of the newest containers not in gone, at most
// maxMeasured, reading no further.
func (f *idFiles) ids(gone map[string]bool) (ids []string) {
	info, err := os.Stat(f.dir)
	if err != nil {
		return nil
	}
	if mod := info.ModTime(); !f.settled || !mod.Equal(f.modTime) {
		f.settled = f.now().Sub(mod) > settle
		f.modTime = mod
		f.names, _ = idFileNames(f.dir)
	}
	for _, name := range f.names {
		if len(ids) == maxMeasured {
			break
		}
		if id := readID(filepath.Join(f.dir, name)); id != "" && !gone[id] && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// Watch notes the ID files already in workDir and returns a function that stops
// the containers named since: an action's own, not one an earlier action of the
// session left running. Once the ID files are read and the daemon is known, it
// returns within StopTimeout.
func (c *Client) Watch(workDir string) (stop func()) {
	before, pending := snapshot(workDir)
	return func() {
		names := slices.DeleteFunc(c.stoppableIDFiles(workDir), func(name string) bool { return slices.Contains(pending, name) })
		ids := slices.DeleteFunc(readIDs(workDir, names), func(id string) bool { return slices.Contains(before, id) })
		if len(ids) > 0 {
			c.stopAll(context.Background(), targets(workDir, ids, ""))
		}
	}
}

// stoppableIDFiles returns the names of workDir's ID files, and logs when it
// left some out.
func (c *Client) stoppableIDFiles(workDir string) []string {
	names, dropped := idFileNames(workDir)
	if dropped > 0 {
		c.logger.WarnContext(context.Background(), "containers: too many ID files; the oldest containers are not stopped",
			slog.String("dir", workDir), slog.Int("left_out", dropped))
	}
	return names
}

// target is a container to stop, and the paths its session may have named its
// working directory by.
type target struct {
	id     string
	dirs   []string
	record string // the session's file in the [Ledger], for [Client.Sweep]
}

// targets returns the containers ids of the session working in workDir.
func targets(workDir string, ids []string, record string) []target {
	dirs := spellings(workDir)
	out := make([]target, len(ids))
	for i, id := range ids {
		out[i] = target{id, dirs, record}
	}
	return out
}

// stopAll stops every container of all, as [Client.stop] does, and returns those
// it could not, which it has logged. Once the daemon is known, it returns within
// StopTimeout.
func (c *Client) stopAll(ctx context.Context, all []target) (failed []target) {
	// Found before the timeout starts: it may mean waiting for the sampler
	// to run the docker CLI, which has a bound of its own.
	client, err := c.daemon(ctx, true)
	if err != nil {
		ids := make([]string, len(all))
		for i, t := range all {
			ids[i] = t.id
		}
		c.warnRunning(ids, err)
		return all
	}
	ctx, cancel := context.WithTimeout(ctx, StopTimeout)
	defer cancel()
	var (
		wg sync.WaitGroup
		mu sync.Mutex
	)
	slots := make(chan struct{}, maxStopping)
	for _, t := range all {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := c.stop(ctx, client, t.dirs, t.id); err != nil {
				c.warnRunning([]string{t.id}, err)
				mu.Lock()
				defer mu.Unlock()
				failed = append(failed, t)
			}
		})
	}
	wg.Wait()
	return failed
}

// warnRunning logs containers that could not be stopped.
func (c *Client) warnRunning(ids []string, err error) {
	c.logger.WarnContext(context.Background(), "containers: cannot stop a task's container; it may still be running",
		slog.Any("containers", ids), slog.Any("error", err))
}

// spellings returns the paths a task may have named its working directory by.
func spellings(dir string) []string {
	dirs := []string{filepath.Clean(dir)}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil && resolved != dirs[0] {
		dirs = append(dirs, resolved)
	}
	return dirs
}

// stop kills container id if the daemon records it as started with an ID file
// in one of dirs, and removes it if it has not started yet, so that a start
// still on its way fails. A container that is gone or has exited is left.
func (c *Client) stop(ctx context.Context, client *http.Client, dirs []string, id string) error {
	var info struct {
		State      struct{ Status string }
		HostConfig struct{ ContainerIDFile string }
	}
	there, err := get(ctx, client, "/containers/"+id+"/json", &info)
	if err != nil {
		return err
	}
	if !there {
		// Usual for a --rm container that has exited, and also what a container
		// of another daemon looks like.
		c.logger.DebugContext(ctx, "containers: the worker's daemon has no such container", slog.String("container", id))
		return nil
	}
	file := info.HostConfig.ContainerIDFile
	if file != "" && !filepath.IsAbs(file) {
		c.logger.WarnContext(ctx, "containers: not stopping a container whose --cidfile was given as a relative path, which does not show that the task started it; use {{Session.WorkingDirectory}}/"+filepath.Base(file),
			slog.String("container", id), slog.String("cidfile", file))
		return nil
	}
	if !slices.ContainsFunc(dirs, func(d string) bool { return samePath(d, filepath.Dir(file)) }) {
		c.logger.WarnContext(ctx, "containers: not stopping a container that was not started with --cidfile in the session's working directory",
			slog.String("container", id), slog.String("cidfile", file))
		return nil
	}
	method, path := http.MethodPost, "/containers/"+id+"/kill"
	switch info.State.Status {
	case "running", "paused", "restarting":
	case "created":
		method, path = http.MethodDelete, "/containers/"+id+"?force=true"
	default:
		return nil
	}
	resp, err := call(ctx, client, method, path)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		c.logger.InfoContext(ctx, "containers: stopped a task's container", slog.String("container", id))
	case http.StatusNotFound, http.StatusConflict: // gone, or no longer running
	default:
		return fmt.Errorf("%s container %s: %s", method, id, resp.Status)
	}
	return nil
}

// warn logs the first failure to read a container. The task's figure then
// counts the docker client alone.
func (c *Client) warn(ctx context.Context, err error) {
	c.warned.Do(func() {
		c.logger.WarnContext(ctx, "containers: cannot read a container's memory; tasks' memory leaves their containers out",
			slog.Any("error", err))
	})
}

// daemon returns a client for the daemon. After failing to find one it does not
// look again for resolveRetry, unless retry is set, as a stop has only the one
// chance. Callers that waited for a lookup take its failure.
func (c *Client) daemon(ctx context.Context, retry bool) (*http.Client, error) {
	asked := c.now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil {
		return c.client, nil
	}
	if c.err != nil && (c.failedAt.After(asked) || !retry && asked.Sub(c.failedAt) < resolveRetry) {
		return nil, c.err
	}
	dial, err := c.resolve(ctx)
	if err != nil {
		c.err, c.failedAt = err, c.now()
		return nil, err
	}
	c.client = &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		},
	}
	return c.client, nil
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

// call sends a request with no body to the daemon. The host is not used: the
// transport dials the daemon whatever it is.
func call(ctx context.Context, client *http.Client, method, path string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+path, http.NoBody)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

// get decodes the daemon's answer to path into v; there is false for a
// container the daemon no longer has.
func get(ctx context.Context, client *http.Client, path string, v any) (there bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	resp, err := call(ctx, client, http.MethodGet, path)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("GET %s: %s", path, resp.Status)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxAnswer)).Decode(v); err != nil {
		return false, fmt.Errorf("GET %s: %w", path, err)
	}
	return true, nil
}

// containerMemory returns container id's private memory; there is false for a
// container the daemon no longer has.
func containerMemory(ctx context.Context, client *http.Client, id string) (bytes uint64, there bool, err error) {
	var s memoryStats
	there, err = get(ctx, client, "/containers/"+id+"/stats?stream=false&one-shot=true", &s)
	m := s.MemoryStats
	return max(m.Stats.Anon, m.Stats.TotalRSS, m.CommitBytes), there, err
}

// snapshot returns the IDs dir's ID files hold, and the names of those that
// hold none. `docker run` creates its file before the container, so such a file
// may belong to one an earlier action is still starting.
func snapshot(dir string) (ids, pending []string) {
	names, _ := idFileNames(dir)
	for _, name := range names {
		if id := readID(filepath.Join(dir, name)); id != "" {
			ids = append(ids, id)
		} else {
			pending = append(pending, name)
		}
	}
	return ids, pending
}

// idFileNames returns the names of the ID files in dir, newest first, at most
// maxCIDFiles of them, and how many older ones it left out.
func idFileNames(dir string) (names []string, dropped int) {
	d, err := os.Open(dir)
	if err != nil {
		return nil, 0
	}
	defer d.Close()
	type idFile struct {
		name    string
		modTime time.Time
	}
	var found []idFile
	for {
		entries, err := d.ReadDir(maxDirBatch)
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, cidPrefix) || !strings.HasSuffix(name, cidSuffix) || !e.Type().IsRegular() {
				continue
			}
			if info, err := e.Info(); err == nil {
				found = append(found, idFile{name, info.ModTime()})
			}
		}
		if err != nil { // io.EOF at the end
			break
		}
	}
	slices.SortFunc(found, func(a, b idFile) int { return b.modTime.Compare(a.modTime) })
	kept := min(len(found), maxCIDFiles)
	for _, f := range found[:kept] {
		names = append(names, f.name)
	}
	return names, len(found) - kept
}

// readIDs returns the IDs the named files of dir hold, without repeats.
func readIDs(dir string, names []string) (ids []string) {
	for _, name := range names {
		if id := readID(filepath.Join(dir, name)); id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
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
