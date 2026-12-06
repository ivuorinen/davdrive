package platform

import (
	"slices"
	"strings"
	"testing"
)

// TestPasswordCommands runs the suggested commands as password_command is
// run, through /bin/sh, and checks that security receives the service and
// the account as single arguments, whatever the account holds. -w last
// makes add-generic-password prompt for the password.
func TestPasswordCommands(t *testing.T) {
	for _, account := range trickyNames {
		lookup, store := PasswordCommands("davdrive-k", account)
		if got, want := argvOf(t, lookup), []string{
			"find-generic-password", "-s", "davdrive-k", "-a", account, "-w",
		}; !slices.Equal(got, want) {
			t.Errorf("lookup for %q ran security %q, want %q", account, got, want)
		}
		if got, want := argvOf(t, store), []string{
			"add-generic-password", "-U", "-s", "davdrive-k", "-a", account, "-w",
		}; !slices.Equal(got, want) {
			t.Errorf("store for %q ran security %q, want %q", account, got, want)
		}
	}
}

// A mountpoint whose parent does not exist makes each tool fail at once,
// before mount_nfs contacts a server or umount touches a mount.
const missingMountpoint = "/nonexistent-davdrive-parent/kDrive"

// TestMountToolErrors checks the command lines Mount and Unmount run, the
// user's mount_options included, and that the tool's message reaches the
// error.
func TestMountToolErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{
			"mount",
			Mount(2049, missingMountpoint, []string{"soft", "timeo=10"}),
			"/sbin/mount_nfs -o vers=4,nosuid,nodev,port=2049,soft,timeo=10 127.0.0.1:/ " + missingMountpoint +
				": mount_nfs: ",
		},
		{"unmount", Unmount(missingMountpoint, false, true), "/sbin/umount " + missingMountpoint + ": umount: "},
		{
			"forced unmount",
			Unmount(missingMountpoint, true, false),
			"/usr/sbin/diskutil unmount force " + missingMountpoint + ": Unmount failed",
		},
	} {
		if tc.err == nil || !strings.HasPrefix(tc.err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want one starting %q", tc.name, tc.err, tc.want)
		}
	}
}
