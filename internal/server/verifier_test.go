package server

import (
	"io/fs"
	"strconv"
	"testing"
	"time"

	"github.com/willscott/go-nfs/helpers"
)

// entryInfo is a directory entry with nothing but a name, which is all
// the READDIR verifier hash reads.
type entryInfo string

func (e entryInfo) Name() string       { return string(e) }
func (e entryInfo) Size() int64        { return 0 }
func (e entryInfo) Mode() fs.FileMode  { return 0o644 }
func (e entryInfo) ModTime() time.Time { return time.Time{} }
func (e entryInfo) IsDir() bool        { return false }
func (e entryInfo) Sys() any           { return nil }

// TestReadDirVerifiersAreBounded lists one directory with a new set of
// names more often than verifierLimit, as a folder being filled while it
// is re-listed is, and expects the oldest listings to be dropped: each
// is a full copy of the directory, and keeping as many as file handles
// holds memory that grows with the square of the folder's size.
func TestReadDirVerifiersAreBounded(t *testing.T) {
	isolate(t)
	dav := newDAV(t, davOptions{})
	s, _ := startServer(t, newMount("verifiers", dav.URL), "")
	c, ok := s.nfs.Handler.(*helpers.CachingHandler)
	if !ok {
		t.Fatalf("NFS handler is %T, want *helpers.CachingHandler", s.nfs.Handler)
	}
	listing := func(n int) []fs.FileInfo { return []fs.FileInfo{entryInfo(strconv.Itoa(n))} }

	first := c.VerifierFor("dir", listing(0))
	var last uint64
	for n := 1; n <= verifierLimit; n++ {
		last = c.VerifierFor("dir", listing(n))
	}
	if c.DataForVerifier("dir", first) != nil {
		t.Errorf("the oldest of %d listings is still kept; want at most %d", verifierLimit+1, verifierLimit)
	}
	if c.DataForVerifier("dir", last) == nil {
		t.Error("the newest listing was dropped")
	}
}
