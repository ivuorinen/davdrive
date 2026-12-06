package main

import (
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ivuorinen/davdrive/internal/config"
	"github.com/ivuorinen/davdrive/internal/platform"
	"github.com/ivuorinen/davdrive/internal/server"
)

// runWizard runs the config wizard on path with input, and returns what it
// printed.
func runWizard(t *testing.T, path, input string) (string, error) {
	t.Helper()
	var out strings.Builder
	err := runConfig(t.Context(), strings.NewReader(input), &out, path)

	return out.String(), err
}

func writeTestFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: path is in t.TempDir()
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

func TestConfigQuitWritesNothing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "davdrive")
	if _, err := runWizard(t, filepath.Join(dir, "config.toml"), "q\n"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("quitting at once created %s: %v", dir, err)
	}
}

func TestConfigListsMountsAsWritten(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "config.toml")
	writeTestFile(t, path, "[mounts.kdrive]\nurl = \"https://dav.example\"\nmountpoint = \"~/kDrive\"\n")
	out, err := runWizard(t, path, "q\n")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "kdrive") || !strings.Contains(out, "~/kDrive") {
		t.Errorf("the list does not show the mount as written:\n%s", out)
	}
}

func TestConfigRefusesInvalidFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const bad = "[mounts.k]\nurl = \"ftp://dav.example\"\nmountpoint = \"/mnt/k\"\n"
	writeTestFile(t, path, bad)
	if _, err := runWizard(t, path, "q\n"); err == nil || !strings.Contains(err.Error(), "not an http(s) URL") {
		t.Errorf("wizard on an invalid file = %v, want the Load error", err)
	}
	if got := readTestFile(t, path); got != bad {
		t.Errorf("the invalid file was rewritten to %q", got)
	}
}

func TestConfigEndOfInput(t *testing.T) {
	if _, err := runWizard(t, filepath.Join(t.TempDir(), "config.toml"), ""); !errors.Is(err, errAborted) {
		t.Errorf("wizard at end of input = %v, want errAborted", err)
	}
}

// rawMount returns mount name from the file at path, values as written,
// after checking that Load accepts the file.
func rawMount(t *testing.T, path, name string) *config.Mount {
	t.Helper()
	if _, err := config.Load(path); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Decode(path, []byte(readTestFile(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := cfg.Mounts[name]
	if !ok {
		t.Fatalf("no mount %q in:\n%s", name, readTestFile(t, path))
	}

	return m
}

// lines joins wizard answers, one per line.
func lines(answers ...string) string {
	return strings.Join(answers, "\n") + "\n"
}

func TestConfigNewKDrive(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "config.toml")
	_, err := runWizard(t, path, lines(
		"n", "1",
		"12a", "123456", // a kDrive ID is a number
		"",                // name: kdrive
		"you@example.com", // user
		"",                // password_command: the keychain suggestion
		"",                // mountpoint: ~/kdrive
		"",                // no advanced options
		"s", "s",          // skip the checks, save
		"q",
	))
	if err != nil {
		t.Fatal(err)
	}
	m := rawMount(t, path, "kdrive")
	lookup, _ := platform.PasswordCommands("davdrive-kdrive", "you@example.com")
	if m.URL != "https://123456.connect.kdrive.infomaniak.com" || m.User != "you@example.com" ||
		m.PasswordCommand != lookup || m.Mountpoint != "~/kdrive" || m.MountOptions != nil || m.VFS != nil {
		t.Errorf("saved mount = %+v", m)
	}
}

func TestConfigNewNextcloud(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, tc := range []struct {
		addresses []string
		id, want  string
	}{
		{
			[]string{"http://cloud.example.com", "https://cloud.example.com/"}, "a b",
			"https://cloud.example.com/remote.php/dav/files/a%20b/",
		},
		{[]string{"cloud.example.com/nextcloud"}, "me", "https://cloud.example.com/nextcloud/remote.php/dav/files/me/"},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		mp := filepath.Join(t.TempDir(), "nc")
		answers := append([]string{"n", "2"}, tc.addresses...)
		answers = append(answers, tc.id,
			"",  // name: nextcloud
			"",  // user: the user ID
			"-", // no password_command
			mp, "", "s", "s", "q")
		out, err := runWizard(t, path, lines(answers...))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "(none: $"+config.EnvPassword+" or a prompt)") {
			t.Errorf("the summary does not say where the password comes from:\n%s", out)
		}
		m := rawMount(t, path, "nextcloud")
		if m.URL != tc.want || m.User != tc.id || m.PasswordCommand != "" || m.Mountpoint != mp {
			t.Errorf("saved mount = %+v, want url %s and user %q", m, tc.want, tc.id)
		}
	}
}

// TestConfigNewAsksAgain gives an invalid answer before each valid one: if
// any invalid answer were taken, every later answer would land on the
// wrong question and the saved mount would differ.
func TestConfigNewAsksAgain(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	path := filepath.Join(t.TempDir(), "config.toml")
	const existing = "# hand-written\n[mounts.k]\nurl = \"https://dav.example\"\nmountpoint = \"/mnt/k\"\n"
	writeTestFile(t, path, existing)
	_, err := runWizard(t, path, lines(
		"n", "3",
		"http://example.com", "http://127.0.0.1:8080", // http only on this machine
		"k", "bad name", "k2", // name taken, then invalid
		"",                    // no user, so no password_command
		"~", "/mnt/k/sub", "", // home, inside k, then ~/k2
		"y",            // advanced options
		"suid", "soft", // suid undoes nosuid
		"soon", "30s", // not a duration
		"", // cache size: the default, not written
		"s", "s",
		"q",
	))
	if err != nil {
		t.Fatal(err)
	}
	m := rawMount(t, path, "k2")
	if m.URL != "http://127.0.0.1:8080" || m.User != "" || m.Mountpoint != "~/k2" ||
		!slices.Equal(m.MountOptions, []string{"soft"}) ||
		!reflect.DeepEqual(m.VFS, map[string]any{"vfs_write_back": "30s"}) {
		t.Errorf("saved mount = %+v", m)
	}
	before, err := config.Decode(path, []byte(existing))
	if err != nil {
		t.Fatal(err)
	}
	if k := rawMount(t, path, "k"); !reflect.DeepEqual(k, before.Mounts["k"]) {
		t.Errorf("mount k changed to %+v", k)
	}
	if got := readTestFile(t, path+".bak"); got != existing {
		t.Errorf("backup = %q, want the hand-written file", got)
	}
}

// TestConfigNewMountpointInUse refuses a mountpoint something is mounted
// on, and asks before taking a directory whose files the mount would hide.
func TestConfigNewMountpointInUse(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	mounts := installFakeMounts(t)
	busy := filepath.Join(t.TempDir(), "busy")
	mounts.set(busy)
	full := t.TempDir()
	writeTestFile(t, filepath.Join(full, "file"), "x")
	empty := t.TempDir()
	for _, tc := range []struct {
		mountpoints []string
		want        string
	}{
		{[]string{busy, full, "n", empty}, empty}, // mounted, then not empty and declined
		{[]string{full, "y"}, full},               // not empty and accepted
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		answers := append([]string{"n", "3", "https://dav.example", "k", ""}, tc.mountpoints...)
		out, err := runWizard(t, path, lines(append(answers, "", "s", "s", "q")...))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, full+" is not empty") {
			t.Errorf("no question before mounting over %s:\n%s", full, out)
		}
		if m := rawMount(t, path, "k"); m.Mountpoint != tc.want {
			t.Errorf("answers %q: mountpoint = %q, want %q", tc.mountpoints, m.Mountpoint, tc.want)
		}
	}
}

func TestConfigNewCheck(t *testing.T) {
	e := newEnv(t)
	t.Setenv("HOME", t.TempDir())
	mp := filepath.Join(t.TempDir(), "c")
	path := filepath.Join(t.TempDir(), "config.toml")
	answers := func(passwordCommand, last string) string {
		return lines("n", "3", e.dav, "c", davUser, passwordCommand, mp, "", "c", last, "q")
	}

	out, err := runWizard(t, path, answers("printf wrong", "d"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "connection failed") {
		t.Errorf("a wrong password was not reported:\n%s", out)
	}
	if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a discarded mount was saved: %v", err)
	}

	out, err = runWizard(t, path, answers("printf "+davPassword, "s"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "connection: ok") {
		t.Errorf("the working connection was not reported:\n%s", out)
	}
	if m := rawMount(t, path, "c"); m.PasswordCommand != "printf "+davPassword {
		t.Errorf("saved mount = %+v", m)
	}
}

// TestConfigCheckWithoutCommand offers no password_command check for a
// user without one: the check would test $DAVDRIVE_PASSWORD or a prompt
// instead, and report the result as the command's.
func TestConfigCheckWithoutCommand(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(config.EnvPassword, "secret")
	path := filepath.Join(t.TempDir(), "config.toml")
	mp := filepath.Join(t.TempDir(), "k")
	out, err := runWizard(t, path, lines("n", "3", "https://dav.example", "k", "me", "-", mp, "", "s", "d", "q"))
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if strings.Contains(out, "password_command only") || !strings.Contains(out, "c) Check the connection") {
		t.Errorf("the checks offered a password_command that is not set:\n%s", out)
	}
}

// TestConfigCheckCommandWithEnv picks the password_command check while
// $DAVDRIVE_PASSWORD is set: Password returns the variable and never runs
// the command, so the check says the command was not run instead of
// reporting the password as found.
func TestConfigCheckCommandWithEnv(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv(config.EnvPassword, "secret")
	path := filepath.Join(t.TempDir(), "config.toml")
	mp := filepath.Join(t.TempDir(), "k")
	out, err := runWizard(t, path, lines("n", "3", "https://dav.example", "k", "me", "false", mp, "", "p", "d", "q"))
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if !strings.Contains(out, "password_command: not run") || strings.Contains(out, "password: ok") {
		t.Errorf("the unchecked command was reported as working:\n%s", out)
	}
}

func TestConfigMenuWithoutMounts(t *testing.T) {
	out, err := runWizard(t, filepath.Join(t.TempDir(), "config.toml"), "e\nd\nq\n")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(out, "type one of n, q") != 2 {
		t.Errorf("edit or delete was offered with no mounts:\n%s", out)
	}
}

func TestPick(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeTestFile(t, path, "[mounts.a]\nurl = \"https://dav.example\"\nmountpoint = \"/mnt/a\"\n"+
		"[mounts.b]\nurl = \"https://dav.example\"\nmountpoint = \"/mnt/b\"\n"+
		"[mounts.2]\nurl = \"https://dav.example\"\nmountpoint = \"/mnt/2\"\n")
	for input, want := range map[string]string{ // listed as 1) 2, 2) a, 3) b
		"3\n":            "b",
		"a\n":            "a",
		"2\n":            "2", // the name, not the second in the list
		"\n4\nc\n0\n3\n": "b", // no default with several mounts; 4, c and 0 name none
	} {
		var out strings.Builder
		w := &wizard{p: newPrompter(strings.NewReader(input), &out), out: &out, path: path}
		if err := w.load(); err != nil {
			t.Fatal(err)
		}
		if got, err := w.pick("Edit which mount"); err != nil || got != want {
			t.Errorf("pick with input %q = %q, %v; want %q", input, got, err, want)
		}
	}
}

// editFile writes a commented config with mount k, every optional field
// set, and returns its path and k's mountpoint. The state directory is
// the test's own, and short: a mountpoint change asks k's control socket
// whether k's server runs.
func editFile(t *testing.T) (path, mp string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", shortDir(t))
	mp = filepath.Join(t.TempDir(), "k")
	path = filepath.Join(t.TempDir(), "config.toml")
	writeTestFile(t, path, "# hand-written\n[mounts.k]\nurl = \"https://dav.example\"\nuser = \"me\"\n"+
		"password_command = \"printf x\"\nmountpoint = \""+mp+"\"\nmount_options = [\"soft\", \"timeo=600\"]\n"+
		"[mounts.k.vfs]\nvfs_write_back = \"10s\"\nvfs_cache_max_size = 1048576\ndir_cache_time = \"1m\"\n")

	return path, mp
}

// TestConfigEditNoChanges takes every default, skipping the advanced
// options and then going through them: nothing is written, not even the
// same bytes.
func TestConfigEditNoChanges(t *testing.T) {
	for _, advanced := range [][]string{{""}, {"y", "", "", ""}} {
		path, _ := editFile(t)
		old := time.Now().Add(-time.Hour).Truncate(time.Second)
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
		before := readTestFile(t, path)
		answers := append([]string{"e", "", "", "", "", ""}, advanced...)
		out, err := runWizard(t, path, lines(append(answers, "q")...))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, "No changes") {
			t.Errorf("advanced %q: no \"No changes\":\n%s", advanced, out)
		}
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := readTestFile(t, path); got != before || !fi.ModTime().Equal(old) {
			t.Errorf("advanced %q: file rewritten (mtime %v, was %v):\n%s", advanced, fi.ModTime(), old, got)
		}
		if _, err := os.Stat(path + ".bak"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("advanced %q: a backup was written: %v", advanced, err)
		}
	}
}

// TestConfigEditKeepsNoPasswordCommand keeps a user who has no
// password_command without one: the keychain suggestion is only for a new
// user.
func TestConfigEditKeepsNoPasswordCommand(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	const file = "[mounts.k]\nurl = \"https://dav.example\"\nuser = \"me\"\nmountpoint = \"/mnt/k/x\"\n"
	writeTestFile(t, path, file)
	out, err := runWizard(t, path, lines("e", "", "", "", "", "", "", "q"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "No changes") || readTestFile(t, path) != file {
		t.Errorf("Enter through every prompt changed the mount:\n%s", out)
	}
}

// TestConfigEditKeepsDefaults takes the defaults of a mount whose fields
// "-" would clear or a split would rewrite: an anonymous mount with a
// password_command, a user named "-", mount_options = [], and a [vfs] value
// written as "-". Only a typed answer changes a field; Enter keeps what is
// there.
func TestConfigEditKeepsDefaults(t *testing.T) {
	for _, tc := range []struct{ fields, answers string }{
		{"password_command = \"printf x\"\n", "e\n\n\n\n\n\nq\n"},
		{"user = \"-\"\n", "e\n\n\n\n\n\n\nq\n"},
		// The advanced options opened: an empty list stays [].
		{"mount_options = []\n", "e\n\n\n\n\ny\n\n\n\nq\n"},
		{"vfs = { vfs_write_back = \"-\" }\n", "e\n\n\n\n\ny\n\n\n\nq\n"},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		file := "[mounts.k]\nurl = \"https://dav.example\"\n" + tc.fields + "mountpoint = \"/mnt/k/x\"\n"
		writeTestFile(t, path, file)
		out, err := runWizard(t, path, tc.answers)
		if err != nil || !strings.Contains(out, "No changes") || readTestFile(t, path) != file {
			t.Errorf("%s: Enter through every prompt changed the mount (%v):\n%s", tc.fields, err, out)
		}
	}
}

// TestConfigEditTypedVFSDefault types the default upload delay for a mount
// that does not set it: the typed value is written, so it wins over an
// RCLONE_VFS_WRITE_BACK in the environment mount runs in.
func TestConfigEditTypedVFSDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeTestFile(t, path, "[mounts.k]\nurl = \"https://dav.example\"\nmountpoint = \"/mnt/k/x\"\n")
	out, err := runWizard(t, path, lines("e", "", "", "", "", "y", "", "5s", "", "s", "s", "q"))
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if got := rawMount(t, path, "k").VFS["vfs_write_back"]; got != "5s" {
		t.Errorf("vfs_write_back = %v, want the typed 5s:\n%s", got, readTestFile(t, path))
	}
}

func TestConfigEditUser(t *testing.T) {
	for _, tc := range []struct {
		answers               []string
		wantUser, wantCommand string
	}{
		// A new user keeps password_command as its default.
		{[]string{"other", ""}, "other", "printf x"},
		// No user: password_command goes too, and is not asked for.
		{[]string{"-"}, "", ""},
	} {
		path, _ := editFile(t)
		answers := append(append([]string{"e", "", ""}, tc.answers...), "", "", "s", "s", "q")
		out, err := runWizard(t, path, lines(answers...))
		if err != nil {
			t.Fatal(err)
		}
		m := rawMount(t, path, "k")
		if m.User != tc.wantUser || m.PasswordCommand != tc.wantCommand {
			t.Errorf("answers %q: saved %+v", tc.answers, m)
		}
		if !strings.Contains(out, "upload only if") {
			t.Errorf("answers %q: no cache note:\n%s", tc.answers, out)
		}
		if got := readTestFile(t, path+".bak"); !strings.HasPrefix(got, "# hand-written\n") {
			t.Errorf("answers %q: backup = %q, want the hand-written file", tc.answers, got)
		}
		if strings.Contains(out, "is mounted") {
			t.Errorf("answers %q: a share that is not mounted was reported mounted:\n%s", tc.answers, out)
		}
	}
}

// TestConfigEditClearsOptions removes mount_options and vfs keys with -,
// keeps the [vfs] key the wizard does not ask about, and keeps the type of
// a value left as it was.
func TestConfigEditClearsOptions(t *testing.T) {
	path, _ := editFile(t)
	out, err := runWizard(t, path, lines("e", "k", "", "", "", "", "y", "-", "-", "", "s", "s", "q"))
	if err != nil {
		t.Fatal(err)
	}
	m := rawMount(t, path, "k")
	want := map[string]any{"vfs_cache_max_size": int64(1048576), "dir_cache_time": "1m"}
	if m.MountOptions != nil || !reflect.DeepEqual(m.VFS, want) {
		t.Errorf("saved %+v, want no mount_options and vfs %v", m, want)
	}
	if strings.Contains(readTestFile(t, path), "mount_options") || strings.Contains(out, "upload only if") {
		t.Errorf("mount_options still written, or the cache note shown:\n%s\n%s", readTestFile(t, path), out)
	}
}

// TestConfigEditMounted edits a mounted share: its own mountpoint is not
// refused as taken, and the save says when the change takes effect.
func TestConfigEditMounted(t *testing.T) {
	path, mp := editFile(t)
	installFakeMounts(t).set(mp)
	out, err := runWizard(t, path, lines("e", "", "https://dav2.example", "", "", "", "", "s", "s", "q"))
	if err != nil {
		t.Fatal(err)
	}
	if m := rawMount(t, path, "k"); m.URL != "https://dav2.example" || m.Mountpoint != mp {
		t.Errorf("saved %+v", m)
	}
	for _, want := range []string{"k is mounted", "davdrive unmount k", "upload only if"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// TestConfigSaveNeedsAnswer presses Enter at the save question: it asks
// again rather than writing, since that question also follows a failed
// check.
func TestConfigSaveNeedsAnswer(t *testing.T) {
	path, _ := editFile(t)
	before := readTestFile(t, path)
	out, err := runWizard(t, path, lines("e", "", "https://dav2.example", "", "", "", "", "s", "", "d", "q"))
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if !strings.Contains(out, "Discarded.") || readTestFile(t, path) != before {
		t.Errorf("Enter at the save question wrote the file:\n%s", out)
	}
}

// TestConfigMountpointSymlink refuses a symlink as the mountpoint, which
// mount would refuse: the mount table records the target, not the link.
func TestConfigMountpointSymlink(t *testing.T) {
	path, _ := editFile(t)
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	before := readTestFile(t, path)
	out, err := runWizard(t, path, lines("e", "", "", "", "", link, "", "", "q"))
	if err != nil {
		t.Fatalf("%v:\n%s", err, out)
	}
	if want := "is a symlink; set mountpoint to its target"; !strings.Contains(out, want) {
		t.Errorf("output lacks %q:\n%s", want, out)
	}
	if got := readTestFile(t, path); got != before {
		t.Errorf("the file changed:\n%s", got)
	}
}

// TestConfigEditMoveMounted refuses a new mountpoint for a mounted share,
// at the question and again at the save, since the share may be mounted
// while the summary waits: unmount looks only at the configured
// mountpoint, so a share left at the old one by a server that died could
// no longer be cleared.
func TestConfigEditMoveMounted(t *testing.T) {
	const want = "run davdrive unmount --force k first, before changing its mountpoint"
	t.Run("at the question", func(t *testing.T) {
		path, mp := editFile(t)
		installFakeMounts(t).set(mp)
		before := readTestFile(t, path)
		out, err := runWizard(t, path, lines("e", "", "", "", "", mp+"2", "", "", "q"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out, want) || !strings.Contains(out, "No changes.") {
			t.Errorf("the new mountpoint was not refused, the old one kept:\n%s", out)
		}
		if got := readTestFile(t, path); got != before {
			t.Errorf("the file changed:\n%s", got)
		}
	})
	t.Run("at the save", func(t *testing.T) {
		path, mp := editFile(t)
		f := installFakeMounts(t)
		before := readTestFile(t, path)
		in := &stepReader{
			lines:  []string{"e", "", "", "", "", mp + "2", "", "s", "s", "q"},
			before: map[int]func(){8: func() { f.set(mp) }},
		}
		var out strings.Builder
		if err := runConfig(t.Context(), in, &out, path); err != nil {
			t.Fatalf("%v:\n%s", err, out.String())
		}
		if !strings.Contains(out.String(), "Not saved") || !strings.Contains(out.String(), want) {
			t.Errorf("the move was saved while k was mounted:\n%s", out.String())
		}
		if got := readTestFile(t, path); got != before {
			t.Errorf("the file changed:\n%s", got)
		}
	})
}

// deleteFile writes a config with mounts a and k in an isolated state
// directory, and returns its path and k as Load validates it.
func deleteFile(t *testing.T) (string, *config.Mount) {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", shortDir(t))
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeTestFile(t, path, "[mounts.a]\nurl = \"https://dav.example\"\nmountpoint = \""+filepath.Join(dir, "a")+"\"\n"+
		"[mounts.k]\nurl = \"https://dav.example\"\nmountpoint = \""+filepath.Join(dir, "k")+"\"\n")
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	k, err := cfg.Mount("k")
	if err != nil {
		t.Fatal(err)
	}

	return path, k
}

// TestConfigDeleteDeclined answers the confirmation with Enter. It checks
// that the question was asked: a delete refused before it would leave the
// file unchanged too, with the empty answer spent at the menu.
func TestConfigDeleteDeclined(t *testing.T) {
	path, _ := deleteFile(t)
	before := readTestFile(t, path)
	out, err := runWizard(t, path, lines("d", "k", "", "q"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Delete k? [y/N]") {
		t.Errorf("the delete was not offered:\n%s", out)
	}
	if got := readTestFile(t, path); got != before {
		t.Errorf("declining the delete rewrote the file:\n%s", got)
	}
}

// stepReader hands the wizard one line per Read, and runs before[i] just
// before it hands over line i: the test acts while the wizard waits at
// that prompt, as another terminal would.
type stepReader struct {
	lines  []string
	before map[int]func()
	next   int
}

func (r *stepReader) Read(p []byte) (int, error) {
	if r.next == len(r.lines) {
		return 0, io.EOF
	}
	if f := r.before[r.next]; f != nil {
		f()
	}
	n := copy(p, r.lines[r.next]+"\n")
	r.next++

	return n, nil
}

// TestConfigDeleteRechecks mounts k while the wizard waits for the delete
// to be confirmed: the delete is refused, as it is for a share mounted
// before the wizard started.
func TestConfigDeleteRechecks(t *testing.T) {
	path, k := deleteFile(t)
	f := installFakeMounts(t)
	before := readTestFile(t, path)
	in := &stepReader{lines: []string{"d", "k", "y", "q"}, before: map[int]func(){2: func() { f.set(k.Mountpoint) }}}
	var out strings.Builder
	if err := runConfig(t.Context(), in, &out, path); err != nil {
		t.Fatalf("%v:\n%s", err, out.String())
	}
	if want := "run davdrive unmount --force k first"; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
	if got := readTestFile(t, path); got != before {
		t.Errorf("k was deleted while mounted:\n%s", got)
	}
}

// TestConfigDelete deletes one of two mounts, then the last one: each
// time the file left behind loads.
func TestConfigDelete(t *testing.T) {
	path, k := deleteFile(t)
	out, err := runWizard(t, path, lines("d", "k", "y", "q"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil || !slices.Equal(cfg.Names(), []string{"a"}) {
		t.Fatalf("after deleting k: %v, %v; want only a", cfg, err)
	}
	for _, want := range []string{k.LogPath(), config.CacheDir()} {
		if !strings.Contains(out, want) {
			t.Errorf("the delete does not say %s stays:\n%s", want, out)
		}
	}

	if _, err := runWizard(t, path, lines("d", "", "y", "q")); err != nil {
		t.Fatal(err)
	}
	if cfg, err := config.Load(path); err != nil || len(cfg.Mounts) != 0 {
		t.Errorf("after deleting the last mount: %v, %v; want a config with no mounts", cfg, err)
	}
}

// TestConfigDeleteInUse refuses to delete a share that is mounted or whose
// server may run, with the command that frees it: once deleted, unmount
// could no longer find it.
func TestConfigDeleteInUse(t *testing.T) {
	answers := statusReply(server.Status{PID: 4242})
	for _, tc := range []struct {
		name     string
		mounted  bool
		starting bool
		reply    http.HandlerFunc
		table    error
		want     string
	}{
		{name: "mounted, server answers", mounted: true, reply: answers, want: "run davdrive unmount k first"},
		{name: "server answers", reply: answers, want: "run davdrive unmount k first"},
		{name: "mounted, no server", mounted: true, want: "run davdrive unmount --force k first"},
		{name: "mounted, server broken", mounted: true, reply: brokenReply, want: "davdrive unmount --force k"},
		{name: "server broken", reply: brokenReply, want: "pgrep -fl 'davdrive daemon'"},
		{name: "server starting", starting: true, want: "k's server is starting"},
		{name: "mount table unreadable", table: errors.New("table gone"), want: "table gone"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, k := deleteFile(t)
			f := installFakeMounts(t)
			if tc.mounted {
				f.set(k.Mountpoint)
			}
			if tc.starting {
				holdLock(t, k.LockPath())
			}
			if tc.reply != nil {
				serveControl(t, k.SocketPath(), tc.reply)
			}
			if tc.table != nil {
				f.queue(&f.tableErrs, tc.table)
			}
			before := readTestFile(t, path)
			out, err := runWizard(t, path, lines("d", "k", "q"))
			if err != nil {
				t.Fatalf("%v; the delete was not refused:\n%s", err, out)
			}
			if !strings.Contains(out, tc.want) {
				t.Errorf("refusal lacks %q:\n%s", tc.want, out)
			}
			if got := readTestFile(t, path); got != before {
				t.Errorf("the file changed:\n%s", got)
			}
		})
	}
}

// holdLock takes the flock at path until the test ends, as a server does
// from the start of its start-up, before its control socket exists.
func holdLock(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) //nolint:gosec // G304: path is in the test's state dir
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
}

// TestConfigCommand runs davdrive config through cobra and checks that it
// edits the file --config or $DAVDRIVE_CONFIG names.
func TestConfigCommand(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	flagPath := filepath.Join(t.TempDir(), "flag.toml")
	envPath := filepath.Join(t.TempDir(), "env.toml")
	t.Setenv(config.EnvConfig, envPath)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--config", flagPath, "config"}, flagPath},
		{[]string{"config"}, envPath},
	} {
		out, err := executeWithInput(t.Context(), "q\n", tc.args...)
		if err != nil || !strings.Contains(out, "Config file: "+tc.want) {
			t.Errorf("davdrive %v = %v, output:\n%s\nwant it to edit %s", tc.args, err, out, tc.want)
		}
	}
}

// prompt returns a prompter reading input, and the buffer it writes to.
func prompt(input string) (*prompter, *strings.Builder) {
	var out strings.Builder

	return newPrompter(strings.NewReader(input), &out), &out
}

func TestAsk(t *testing.T) {
	nonEmpty := func(s string) error {
		if s == "" || s == "bad" {
			return errors.New("not that one")
		}

		return nil
	}
	for _, tc := range []struct {
		name, input, def string
		check            func(string) error
		want             string
		wantErr          error
	}{
		{name: "empty takes the default", input: "\n", def: "d", want: "d"},
		{name: "answer is trimmed", input: "  x  \n", def: "d", want: "x"},
		{name: "invalid is asked again", input: "bad\n\ngood\n", check: nonEmpty, want: "good"},
		{name: "last line without a newline", input: "x", want: "x"},
		{name: "empty without a default", input: "\n", want: ""},
		{name: "end of input", input: "", def: "d", wantErr: errAborted},
		{name: "end of input while asking again", input: "bad\n", check: nonEmpty, wantErr: errAborted},
	} {
		p, out := prompt(tc.input)
		got, err := p.ask("Name", tc.def, tc.check)
		switch {
		case tc.wantErr != nil:
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("%s: err = %v, want %v", tc.name, err, tc.wantErr)
			}
		case err != nil || got != tc.want:
			t.Errorf("%s: ask = %q, %v; want %q", tc.name, got, err, tc.want)
		}
		if tc.check != nil && !strings.Contains(out.String(), "not that one") {
			t.Errorf("%s: the reason for asking again was not shown:\n%s", tc.name, out)
		}
	}
}

func TestChoose(t *testing.T) {
	options := []option{{'e', "Edit a mount"}, {'q', "Quit"}}
	for _, tc := range []struct {
		name, input string
		def         byte
		want        byte
	}{
		{"letter", "e\n", 0, 'e'},
		{"upper case", "Q\n", 0, 'q'},
		{"default", "\n", 'q', 'q'},
		{"not offered, then offered", "z\nedit\n\ne\n", 0, 'e'},
	} {
		p, _ := prompt(tc.input)
		if got, err := p.choose(options, tc.def); err != nil || got != tc.want {
			t.Errorf("%s: choose = %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	p, _ := prompt("z\n")
	if _, err := p.choose(options, 0); !errors.Is(err, errAborted) {
		t.Errorf("choose at end of input = %v, want errAborted", err)
	}
}

func TestConfirm(t *testing.T) {
	for _, tc := range []struct {
		name, input string
		def, want   bool
	}{
		{"default yes", "\n", true, true},
		{"default no", "\n", false, false},
		{"yes", "y\n", false, true},
		{"YES", "YES\n", false, true},
		{"unclear, then no", "maybe\nno\n", true, false},
	} {
		p, _ := prompt(tc.input)
		if got, err := p.confirm("Save", tc.def); err != nil || got != tc.want {
			t.Errorf("%s: confirm = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
}
