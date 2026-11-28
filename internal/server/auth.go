package server

import (
	"encoding/binary"
	"net"
	"sync"
	"time"
)

const (
	// rpcProcNull is the NULL procedure: a ping that reads and changes
	// nothing, sent by clients with any credential before mounting.
	rpcProcNull = 0
	// authSys is the AUTH_SYS (AUTH_UNIX) credential flavor, RFC 5531
	// appendix A.
	authSys = 1
	// maxMachineName is the bound RFC 5531 puts on AUTH_SYS machinename.
	maxMachineName = 255
	// reservedPorts is the end of the port range only root may bind on
	// Linux (net.ipv4.ip_unprivileged_port_start defaults to 1024).
	reservedPorts = 1024
	// refusalLogEvery is how often at most a refused connection is logged;
	// see refusalLog.
	refusalLogEvery = time.Minute
)

// ownerOnly returns the go-nfs Authorize hook that admits calls from the
// mounting user only.
//
// The NFS server listens on a loopback TCP port that every local account
// can reach, and go-nfs authenticates nothing, so without this another
// user could mount the port and read and write this user's share. The
// kernel NFS client sends AUTH_SYS with the uid of the process making each
// access, and root for some housekeeping calls, so uid and 0 are admitted
// and every other uid and flavor is refused, except for the NULL
// procedure, a ping that touches no state.
//
// AUTH_SYS is a claim, not a proof: a local program speaking RPC itself
// can put any uid in it. On Linux the reserved-port rule
// (reservedPortListener) stops unprivileged programs from connecting at
// all; macOS lets any user bind 0.0.0.0 below 1024, so there this check is
// the only barrier and a forged credential passes it.
//
// Each refusal goes to logf with the flavor and uid that were refused, the
// only place they are known; go-nfs's own refusal line names neither
// cause. The daemon passes a debug logger, which logs only at -vv.
func ownerOnly(uid uint32, logf func(format string, args ...any)) func(proc, flavor uint32, body []byte) bool {
	return func(proc, flavor uint32, body []byte) bool {
		if proc == rpcProcNull {
			return true
		}
		if flavor != authSys {
			logf("Refused NFS call: credential flavor %d is not AUTH_SYS", flavor)

			return false
		}
		caller, ok := authSysUID(body)
		switch {
		case !ok:
			logf("Refused NFS call: malformed AUTH_SYS credential")

			return false
		case caller != uid && caller != 0:
			logf("Refused NFS call from uid %d: only uid %d and root are admitted", caller, uid)

			return false
		}

		return true
	}
}

// authSysUID reads the uid from an AUTH_SYS credential body: stamp,
// machinename<255> (length-prefixed, padded to 4 bytes), uid, gid,
// gids<16>.
func authSysUID(body []byte) (uint32, bool) {
	if len(body) < 8 {
		return 0, false
	}
	nameLen := binary.BigEndian.Uint32(body[4:8])
	if nameLen > maxMachineName {
		return 0, false
	}
	off := 8 + int((nameLen+3)&^3)
	if len(body) < off+4 {
		return 0, false
	}

	return binary.BigEndian.Uint32(body[off : off+4]), true
}

// reservedPortListener closes every connection whose source port is not
// reserved, the classic NFS "secure" export rule. Kernel NFS clients bind
// a reserved port, and on Linux only root can, so unprivileged local
// programs cannot reach the server at all. Not used on macOS, where any
// user may bind 0.0.0.0 below 1024.
type reservedPortListener struct {
	net.Listener
	refused *refusalLog
}

// Accept returns the next connection from a reserved port, closing the
// others.
func (l reservedPortListener) Accept() (net.Conn, error) {
	for {
		c, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		if a, ok := c.RemoteAddr().(*net.TCPAddr); ok && a.Port < reservedPorts {
			return c, nil
		}
		l.refused.add(c.RemoteAddr())
		_ = c.Close()
	}
}

// refusalLog logs refused connections at most once per interval, with a
// count of those refused since the last line. Any local account can open
// connections to the NFS port as fast as it likes; one log line per
// refusal would let it rotate the daemon's whole log history away within
// minutes, failed uploads included.
type refusalLog struct {
	every time.Duration
	logf  func(format string, args ...any)

	mu     sync.Mutex
	last   time.Time // when the last line was logged
	missed int       // refusals since then that were not logged
}

// add records a connection from addr that was refused.
func (r *refusalLog) add(addr net.Addr) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	if !r.last.IsZero() && now.Sub(r.last) < r.every {
		r.missed++

		return
	}
	const msg = "Refused NFS connection from %v: source port is not reserved, so it is not a kernel NFS client"
	if r.missed > 0 {
		r.logf(
			msg+" (%d more refused since the last report, %v ago)",
			addr,
			r.missed,
			now.Sub(r.last).Round(time.Second),
		)
	} else {
		r.logf(msg, addr)
	}
	r.last, r.missed = now, 0
}
