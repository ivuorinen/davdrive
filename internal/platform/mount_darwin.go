package platform

import (
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Mount mounts the NFSv4 export served on 127.0.0.1:port at mountpoint.
// macOS lets the owner of the mountpoint mount NFS without root. The kernel
// forces nosuid and nodev on a non-root mount, but not on one made under
// sudo; passing them keeps a mount made by root just as safe once a dead
// server's unprivileged port can be bound by another local account. Only
// an explicit suid or dev in the user's options undoes them.
func Mount(port int, mountpoint string, options []string) error {
	opts := append([]string{"vers=4", "nosuid", "nodev", "port=" + strconv.Itoa(port)}, options...)

	return run("/sbin/mount_nfs", "-o", strings.Join(opts, ","), "127.0.0.1:/", mountpoint)
}

// Unmount unmounts mountpoint. force detaches it even while files are open.
// macOS needs no root to unmount a mount the user made, so interactive is
// unused here.
func Unmount(mountpoint string, force, _ bool) error {
	if force {
		return run("/usr/sbin/diskutil", "unmount", "force", mountpoint)
	}

	return run("/sbin/umount", mountpoint)
}

// IsMounted reports whether mountpoint is in the mount table. MNT_NOWAIT
// keeps a dead NFS server from blocking the call.
func IsMounted(mountpoint string) (bool, error) {
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil {
		return false, err
	}
	buf := make([]unix.Statfs_t, n)
	if n, err = unix.Getfsstat(buf, unix.MNT_NOWAIT); err != nil {
		return false, err
	}
	for i := range buf[:n] {
		if unix.ByteSliceToString(buf[i].Mntonname[:]) == mountpoint {
			return true, nil
		}
	}

	return false, nil
}

// PasswordCommands returns a password_command that prints the password
// kept for service and account in the login keychain, and the command
// that stores it there. With -w last, security prompts for the password,
// so it never appears in a command line.
func PasswordCommands(service, account string) (lookup, store string) {
	s, a := shellQuote(service), shellQuote(account)

	return "security find-generic-password -s " + s + " -a " + a + " -w",
		"security add-generic-password -U -s " + s + " -a " + a + " -w"
}
