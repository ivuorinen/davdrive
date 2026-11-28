package server

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// queryWithin asks the server for its status and fails the test unless
// it answers within limit.
func queryWithin(t *testing.T, socket string, limit time.Duration) (*Status, error) {
	t.Helper()
	begin := time.Now()
	st, err := Query(t.Context(), socket)
	if took := time.Since(begin); took > limit {
		t.Fatalf("Query took %v (err %v), want at most %v", took, err, limit)
	}

	return st, err
}

// waitHeld waits until the WebDAV server holds a listing of h.path.
func waitHeld(t *testing.T, h *heldListing) {
	t.Helper()
	select {
	case <-h.held:
	case <-time.After(10 * time.Second):
		t.Fatalf("no listing of %q reached the WebDAV server", h.path)
	}
}

// TestStatusAnswersDuringSlowListing holds a directory listing open on the
// remote, which keeps that directory locked in the VFS, and expects the
// control socket to answer anyway: a status that waited for it would make
// a busy server look dead to status, mount and unmount.
func TestStatusAnswersDuringSlowListing(t *testing.T) {
	isolate(t)
	held := newHeldListing(t, "/slow")
	dav := newDAV(t, davOptions{holdList: held})
	if err := dav.files.Mkdir(context.Background(), "/slow", 0o755); err != nil {
		t.Fatal(err)
	}
	m := newMount("slowlist", dav.URL)
	s, _ := startServer(t, m, "")
	t.Cleanup(held.done) // runs before the server stops
	if _, err := queryWithin(t, m.SocketPath(), 2*time.Second); err != nil {
		t.Fatalf("Query before the listing: %v", err)
	}

	go func() { _, _ = s.vfs.ReadDir("slow") }()
	waitHeld(t, held)

	for range 2 {
		st, err := queryWithin(t, m.SocketPath(), 2*time.Second)
		if err != nil {
			t.Fatalf("Query during the listing: %v", err)
		}
		if st.Port != s.Port() {
			t.Fatalf("status port = %d, want %d", st.Port, s.Port())
		}
	}
}

// TestQueryDuringStartUp holds the remote's root listing, which keeps
// Start connecting, and expects a query to report the share not running
// at once instead of hanging on a socket nothing answers yet.
func TestQueryDuringStartUp(t *testing.T) {
	isolate(t)
	held := newHeldListing(t, "")
	dav := newDAV(t, davOptions{holdList: held})
	m := newMount("starting", dav.URL)
	started := make(chan *Server, 1)
	go func() {
		s, err := Start(context.WithoutCancel(t.Context()), m, "")
		if err != nil {
			t.Errorf("Start: %v", err)
		}
		started <- s
	}()
	waitHeld(t, held)

	if _, err := queryWithin(t, m.SocketPath(), time.Second); !errors.Is(err, ErrNotRunning) {
		t.Errorf("Query during start-up: err = %v, want ErrNotRunning", err)
	}

	held.done()
	if s := <-started; s != nil {
		if _, err := Query(t.Context(), m.SocketPath()); err != nil {
			t.Errorf("Query after start-up: %v", err)
		}
		s.Stop(context.WithoutCancel(t.Context()))
	}
}

// TestStatusReportsFailingUploads makes the remote refuse every upload,
// as kDrive does for an account over its quota, and expects status to
// count the upload as failing while rclone retries it.
func TestStatusReportsFailingUploads(t *testing.T) {
	isolate(t)
	var fail atomic.Bool
	fail.Store(true)
	dav := newDAV(t, davOptions{failPUT: &fail})
	m := newMount("failing", dav.URL)
	m.VFS = map[string]any{optWriteBack: fastWriteBack}
	s, _ := startServer(t, m, "")
	// Stop waits for the upload, so the remote takes it before then.
	t.Cleanup(func() { fail.Store(false) })

	if err := s.vfs.WriteFile("big.bin", []byte("does not fit"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the failing upload to be reported", func() bool {
		st, err := Query(t.Context(), m.SocketPath())
		if err != nil {
			t.Fatalf("Query: %v", err)
		}

		return st.UploadsFailing == 1 && st.UploadsQueued == 1
	})

	fail.Store(false)
	waitFor(t, "the upload to succeed", func() bool {
		st, err := Query(t.Context(), m.SocketPath())
		if err != nil {
			t.Fatalf("Query: %v", err)
		}

		return st.UploadsFailing == 0 && st.UploadsQueued == 0 && st.UploadsInProgress == 0
	})
}
