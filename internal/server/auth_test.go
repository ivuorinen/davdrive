package server

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"
)

// authSysBody encodes an AUTH_SYS credential body as a kernel client
// sends it.
func authSysBody(machine string, uid, gid uint32) []byte {
	b := binary.BigEndian.AppendUint32(nil, 12345)             // stamp
	b = binary.BigEndian.AppendUint32(b, uint32(len(machine))) //nolint:gosec // G115: test names are a few bytes
	b = append(b, machine...)
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	b = binary.BigEndian.AppendUint32(b, uid)
	b = binary.BigEndian.AppendUint32(b, gid)

	return binary.BigEndian.AppendUint32(b, 0) // no supplementary gids
}

// TestOwnerOnly checks each admission decision and that every refusal is
// logged with what was refused: the flavor, a malformed credential, or the
// uid that is neither the owner's nor root's.
func TestOwnerOnly(t *testing.T) {
	const (
		owner     = 501
		malformed = "malformed AUTH_SYS"
	)
	var logged []string
	allow := ownerOnly(owner, func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	})
	for _, tc := range []struct {
		name         string
		proc, flavor uint32
		body         []byte
		want         bool
		log          string // wanted in the refusal's log line; empty when admitted
	}{
		{"owner", 1, authSys, authSysBody("mac", owner, 20), true, ""},
		{"root", 1, authSys, authSysBody("mac", 0, 0), true, ""},
		{"other user", 1, authSys, authSysBody("mac", 502, 20), false, "uid 502: only uid 501 and root"},
		{"name length a multiple of 4", 1, authSys, authSysBody("hostname", owner, 20), true, ""},
		{"unpadded name length", 1, authSys, authSysBody("abcde", 502, 20), false, "uid 502"},
		{"AUTH_NULL compound", 1, 0, nil, false, "flavor 0 is not AUTH_SYS"},
		{"AUTH_NULL ping", rpcProcNull, 0, nil, true, ""},
		{"truncated body", 1, authSys, authSysBody("mac", owner, 20)[:10], false, malformed},
		{"credential shorter than its header", 1, authSys, make([]byte, 4), false, malformed},
		{"oversized name", 1, authSys, binary.BigEndian.AppendUint32(make([]byte, 4), 4096), false, malformed},
	} {
		logged = nil
		if got := allow(tc.proc, tc.flavor, tc.body); got != tc.want {
			t.Errorf("%s: allowed = %v, want %v", tc.name, got, tc.want)
		}
		switch {
		case tc.log == "" && len(logged) != 0:
			t.Errorf("%s: admitted call logged %q", tc.name, logged)
		case tc.log != "" && (len(logged) != 1 || !strings.Contains(logged[0], tc.log)):
			t.Errorf("%s: logged %q, want one line mentioning %q", tc.name, logged, tc.log)
		}
	}
}

// TestRefusalLogIsRateLimited refuses a burst of connections and expects
// one log line for the first, nothing more within the interval, and then
// one line carrying the count of those not logged.
func TestRefusalLogIsRateLimited(t *testing.T) {
	var logged []string
	r := &refusalLog{every: 200 * time.Millisecond, logf: func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}}
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40000}
	for range 1000 {
		r.add(addr)
	}
	if len(logged) != 1 || strings.Contains(logged[0], "more refused") {
		t.Fatalf("after a burst logged %d lines (%q), want the first refusal only", len(logged), logged)
	}
	time.Sleep(250 * time.Millisecond)
	r.add(addr)
	if len(logged) != 2 || !strings.Contains(logged[1], "999 more refused") {
		t.Fatalf("after the interval logged %q, want a second line counting 999 more", logged)
	}
}

// TestReservedPortListenerRefusesEphemeralPorts connects from an ordinary
// (ephemeral, unprivileged) port, as a non-root program would, and expects
// the connection to be closed without being handed to the server.
func TestReservedPortListenerRefusesEphemeralPorts(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := reservedPortListener{Listener: ln, refused: &refusalLog{every: time.Minute, logf: t.Logf}}
	defer func() { _ = l.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			accepted <- c
		}
	}()

	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
		t.Fatalf("read from refused connection = %v, want EOF", err)
	}
	select {
	case <-accepted:
		t.Fatal("connection from an unreserved port was accepted")
	default:
	}
}

// TestReservedPortListenerAcceptsReservedPorts connects from a port below
// 1024, as a kernel NFS client does, and expects the connection handed on.
// macOS lets any user bind the wildcard address there; on Linux only root
// can, so elsewhere the test skips when no reserved port can be bound.
func TestReservedPortListenerAcceptsReservedPorts(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	l := reservedPortListener{Listener: ln, refused: &refusalLog{every: time.Minute, logf: t.Logf}}
	defer func() { _ = l.Close() }()
	accepted := make(chan net.Conn, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			accepted <- c
		}
	}()

	c := dialFromReservedPort(t, ln.Addr().String())
	defer func() { _ = c.Close() }()
	select {
	case got := <-accepted:
		defer func() { _ = got.Close() }()
		if got.RemoteAddr().String() != c.LocalAddr().String() {
			t.Fatalf("accepted %v, want the connection from %v", got.RemoteAddr(), c.LocalAddr())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("connection from a reserved port was not accepted")
	}
}

// dialFromReservedPort connects to addr from the first free port below
// 1024, skipping the test when this user may bind none.
func dialFromReservedPort(t *testing.T, addr string) net.Conn {
	t.Helper()
	for port := reservedPorts - 1; port >= 600; port-- {
		d := net.Dialer{LocalAddr: &net.TCPAddr{Port: port}}
		c, err := d.DialContext(t.Context(), "tcp", addr)
		if err == nil {
			return c
		}
		if errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) {
			t.Skipf("binding reserved port %d: %v", port, err)
		}
	}
	t.Skip("no free reserved port to dial from")

	return nil
}
