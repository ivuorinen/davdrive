package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"syscall"
	"time"

	"github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs/vfscache/writeback"
)

// statsWait is how long status waits for the cache figures before it
// answers with the previous ones; see cacheUse. It stays well inside
// Query's 5 s timeout.
const statsWait = time.Second

// ErrNotRunning means nothing listens on the control socket: no socket
// file, or a connection refused.
var ErrNotRunning = errors.New("not running")

// Status is what a daemon reports on its control socket.
type Status struct {
	Name              string    `json:"name"`
	URL               string    `json:"url"`
	Mountpoint        string    `json:"mountpoint"`
	PID               int       `json:"pid"`
	Port              int       `json:"port"`
	Started           time.Time `json:"started"`
	Stopping          bool      `json:"stopping"`
	UploadsInProgress int       `json:"uploads_in_progress"`
	UploadsQueued     int       `json:"uploads_queued"`
	// UploadsFailing counts the queued uploads whose last attempt failed;
	// rclone retries them with a growing delay, forever, and logs why.
	UploadsFailing int   `json:"uploads_failing"`
	CacheFiles     int   `json:"cache_files"`
	CacheBytes     int64 `json:"cache_bytes"`
	CacheMaxBytes  int64 `json:"cache_max_bytes"`
}

// lockMount takes the share's lock file for the server's lifetime. The
// control socket alone cannot settle a race between two servers starting
// together: both find no listener, the second removes the first one's
// socket file and listens, and the first keeps serving NFS where the CLI
// can no longer reach it. The kernel drops the flock when the process
// exits, so a crash leaves nothing to clean up.
func lockMount(path string) (*os.File, error) {
	// path is Mount.LockPath(): a fixed name under the user's state directory.
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: see above
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errors.New("a server is already running for this share")
		}

		return nil, fmt.Errorf("locking %s: %w", path, err)
	}

	return f, nil
}

// Locked reports whether a server holds the lock file at path, a
// Mount.LockPath(). A server takes the lock before it connects to the
// remote and opens its control socket only once started, so while it
// starts Query reports it not running and only the lock shows it. A lock
// file left by a server that exited is not locked: the kernel dropped its
// flock. The probe takes the lock for a moment; a server starting in that
// moment fails as already running.
func Locked(path string) (bool, error) {
	f, err := os.Open(path) //nolint:gosec // G304: path is Mount.LockPath(), see lockMount
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() { _ = f.Close() }()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return true, nil
		}

		return false, fmt.Errorf("locking %s: %w", path, err)
	}

	return false, nil
}

// listenControl claims the control socket. A socket nobody answers on is
// left over from a daemon that died, and is replaced.
func listenControl(path string) (net.Listener, error) {
	if c, err := net.Dial("unix", path); err == nil {
		_ = c.Close()

		return nil, fmt.Errorf("a server is already running on %s", path)
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = ln.Close()

		return nil, err
	}

	return ln, nil
}

func (s *Server) serveControl(ln net.Listener) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(s.status(r.Context()))
	})
	s.control = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	s.controlLn = ln
	go func() {
		if err := s.control.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.fail(fmt.Errorf("control socket: %w", err))
		}
	}()
}

func (s *Server) status(ctx context.Context) Status {
	st := Status{
		Name:          s.mount.Name,
		URL:           s.mount.URL,
		Mountpoint:    s.mount.Mountpoint,
		PID:           os.Getpid(),
		Port:          s.port,
		Started:       s.started,
		Stopping:      s.stopping.Load(),
		CacheMaxBytes: int64(s.vfs.Opt.CacheMaxSize),
	}
	st.UploadsInProgress, st.UploadsQueued, st.UploadsFailing = s.uploads(ctx)
	use := s.cacheUse()
	st.CacheFiles, st.CacheBytes = use.files, use.bytes

	return st
}

// uploads counts the write-back queue through rclone's vfs/queue call, the
// only public view of it. That call reads the queue under the queue's own
// lock and nothing else, so it answers while a directory listing is slow.
//
// A failed attempt doubles the item's retry delay (capped at 5 min) and a
// canceled one, after the file changed during its upload, resets it to
// vfs_write_back, so a delay other than vfs_write_back marks an item whose
// last attempt failed. rclone's own "erroredFiles" figure counts cache
// items that could not be reset, never failed uploads. Not counted: a
// failing upload when vfs_write_back is 0 or exactly 5 min.
func (s *Server) uploads(ctx context.Context) (inProgress, queued, failing int) {
	out, err := rc.Calls.Get("vfs/queue").Fn(ctx, rc.Params{"fs": fs.ConfigString(s.vfs.Fs())})
	if err != nil {
		fs.Debugf(nil, "Reading the upload queue: %v", err)

		return 0, 0, 0
	}
	items, _ := out["queue"].([]writeback.QueueInfo)
	writeBack := time.Duration(s.vfs.Opt.WriteBack).Seconds()
	for _, item := range items {
		switch {
		case item.Uploading:
			inProgress++
		case item.Delay != writeBack:
			queued++
			failing++
		default:
			queued++
		}
	}

	return inProgress, queued, failing
}

// cacheStats is the disk cache use status reports.
type cacheStats struct {
	files int
	bytes int64
}

// cacheUse returns the disk cache's file count and size. Only VFS.Stats
// reports them, and it locks every cached directory in turn, while a
// directory being listed from the remote stays locked for the whole
// request, minutes on a slow server. So one Stats call runs in the
// background at a time, status waits for it at most statsWait, and it
// answers with the previous figures when the call takes longer.
func (s *Server) cacheUse() cacheStats {
	s.statsMu.Lock()
	if s.statsDone == nil {
		done := make(chan struct{})
		s.statsDone = done
		go func() {
			var use cacheStats
			if cache, ok := s.vfs.Stats()["diskCache"].(rc.Params); ok {
				use = cacheStats{files: int(asInt64(cache["files"])), bytes: asInt64(cache["bytesUsed"])}
			}
			s.statsMu.Lock()
			s.stats, s.statsDone = use, nil
			s.statsMu.Unlock()
			close(done)
		}()
	}
	done := s.statsDone
	s.statsMu.Unlock()
	timer := time.NewTimer(statsWait)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
	}
	s.statsMu.Lock()
	defer s.statsMu.Unlock()

	return s.stats
}

func asInt64(v any) int64 {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	}

	return 0
}

// Query asks the daemon listening on socket for its status.
func Query(ctx context.Context, socket string) (*Status, error) {
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer

				return d.DialContext(ctx, "unix", socket)
			},
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://daemon/status", nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		return nil, ErrNotRunning
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("status request: %s", resp.Status)
	}
	var st Status
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return nil, err
	}

	return &st, nil
}
