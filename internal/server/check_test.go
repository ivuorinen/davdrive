package server

import (
	"strings"
	"testing"
	"time"
)

func TestCheck(t *testing.T) {
	isolate(t)
	dav := newDAV(t, davOptions{user: davUser, password: davPassword})
	m := newMount("k", dav.URL)
	m.User = davUser
	if err := Check(t.Context(), m, davPassword); err != nil {
		t.Errorf("Check with the right password = %v", err)
	}
	if err := Check(t.Context(), m, "wrong"); err == nil || !strings.Contains(err.Error(), dav.URL) {
		t.Errorf("Check with a wrong password = %v, want an error naming %s", err, dav.URL)
	}
	m.VFS = map[string]any{"vfs_write_bak": "1s"}
	if err := Check(t.Context(), m, davPassword); err == nil || !strings.Contains(err.Error(), "unknown option") {
		t.Errorf("Check with a misspelled vfs option = %v, want it refused", err)
	}
}

func TestCheckVFS(t *testing.T) {
	for _, tc := range []struct {
		name string
		vfs  map[string]any
		ok   bool
	}{
		{"known options", map[string]any{optWriteBack: fastWriteBack, optCacheMaxSize: "2G"}, true},
		{"none", nil, true},
		{"unknown option", map[string]any{"vfs_write_bak": fastWriteBack}, false},
		{"invalid duration", map[string]any{optWriteBack: "soon"}, false},
		{"invalid size", map[string]any{optCacheMaxSize: "big"}, false},
	} {
		if err := CheckVFS(t.Context(), tc.vfs); (err == nil) != tc.ok {
			t.Errorf("%s: CheckVFS = %v, want ok %v", tc.name, err, tc.ok)
		}
	}
}

// TestCheckTimeout points Check at a server that never answers: Check
// must give up after checkTimeout instead of retrying for minutes.
func TestCheckTimeout(t *testing.T) {
	isolate(t)
	held := newHeldListing(t, "")
	dav := newDAV(t, davOptions{holdList: held})
	old := checkTimeout
	checkTimeout = 200 * time.Millisecond
	t.Cleanup(func() { checkTimeout = old })

	result := make(chan error, 1)
	go func() { result <- Check(t.Context(), newMount("k", dav.URL), "") }()
	var err error
	returned := false
	select {
	case err = <-result:
		returned = true
	case <-time.After(5 * time.Second):
	}
	// Released here, not in cleanup: the held request's body is never
	// read, so the server cannot see the client give up, and closing the
	// server first would wait on the hold forever.
	held.done()
	if !returned {
		t.Fatalf("Check still waiting 5s into a %v timeout; returned %v once released", checkTimeout, <-result)
	}
	if err == nil {
		t.Fatal("Check succeeded against a server that never answered")
	}
}
