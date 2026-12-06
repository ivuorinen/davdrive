package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const testURL = "https://dav.example"

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	return p
}

// mountTOML is one [mounts.<name>] table.
func mountTOML(name, url, mountpoint string) string {
	return "[mounts." + name + "]\nurl = \"" + url + "\"\nmountpoint = \"" + mountpoint + "\"\n"
}

func TestLoadValidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	const https = "https://dav.example"
	for _, tc := range []struct {
		name, body, wantErr string
	}{
		{"https", mountTOML("k", https, "/mnt/k"), ""},
		{"http to loopback", mountTOML("k", "http://127.0.0.1:8080", "/mnt/k"), ""},
		{"http to another loopback address", mountTOML("k", "http://127.0.0.2:8080", "/mnt/k"), ""},
		{"http to IPv4-mapped loopback", mountTOML("k", "http://[::ffff:127.0.0.1]:8080", "/mnt/k"), ""},
		{"http to localhost", mountTOML("k", "http://localhost", "/mnt/k"), ""},
		{"http to a remote host", mountTOML("k", "http://dav.example", "/mnt/k"), "use https://"},
		{"not http", mountTOML("k", "ftp://dav.example", "/mnt/k"), "not an http(s) URL"},
		{"unknown key", mountTOML("k", https, "/mnt/k") + "mountpiont = \"x\"\n", "unknown keys"},
		{"bad name", mountTOML(`"a b"`, https, "/mnt/k"), "name may contain only"},
		{"relative mountpoint", mountTOML("k", https, "kDrive"), "must be absolute"},
		{"missing mountpoint", "[mounts.k]\nurl = \"" + https + "\"\n", "mountpoint is required"},
		{
			"shared mountpoint", mountTOML("a", https, "~/kDrive") + mountTOML("b", https, "~/kDrive/"),
			"mounts.a and mounts.b use the same mountpoint " + filepath.Join(home, "kDrive"),
		},
		{
			"mountpoint inside another", mountTOML("a", https, "/mnt/k/sub") + mountTOML("b", https, "/mnt/k"),
			"mounts.a mountpoint /mnt/k/sub is inside mounts.b mountpoint /mnt/k",
		},
		{
			"mountpoint containing another", mountTOML("a", https, "/mnt/k") + mountTOML("b", https, "/mnt/k/sub"),
			"mounts.b mountpoint /mnt/k/sub is inside mounts.a mountpoint /mnt/k",
		},
		{"sibling mountpoints", mountTOML("a", https, "/mnt/k") + mountTOML("b", https, "/mnt/k2"), ""},
	} {
		_, err := Load(writeConfig(t, tc.body))
		switch {
		case tc.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error %v", tc.name, err)
		case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
			t.Errorf("%s: error = %v, want one containing %q", tc.name, err, tc.wantErr)
		}
	}
}

func TestLoadExpandsHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, err := Load(writeConfig(t, "[mounts.k]\nurl = \"https://dav.example\"\nmountpoint = \"~/kDrive/\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Mounts["k"].Mountpoint, filepath.Join(home, "kDrive"); got != want {
		t.Fatalf("mountpoint = %q, want %q", got, want)
	}
}

// TestDecodeKeepsValuesAsWritten checks that Decode leaves every value as
// the file has it, so a config can be written back without replacing ~/x
// with the home directory.
func TestDecodeKeepsValuesAsWritten(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	data := []byte(mountTOML("k", testURL, "~/x") + mountTOML("rel", testURL, "relative"))
	raw, err := Decode("c.toml", data)
	if err != nil {
		t.Fatalf("Decode = %v; it must not validate", err)
	}
	if m := raw.Mounts["k"]; raw.Path != "c.toml" || m.Name != "k" || m.Mountpoint != "~/x" {
		t.Errorf("Decode = path %q, mount name %q, mountpoint %q; want c.toml, k, ~/x", raw.Path, m.Name, m.Mountpoint)
	}
	if _, err := Decode("c.toml", []byte(mountTOML("k", testURL, "/m")+"mountpiont = \"x\"\n")); err == nil ||
		!strings.Contains(err.Error(), "unknown keys") {
		t.Errorf("Decode with an unknown key = %v, want it refused", err)
	}
}

func TestParseValidatesAndResolves(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if _, err := Parse("c.toml", []byte(mountTOML("rel", testURL, "relative"))); err == nil ||
		!strings.Contains(err.Error(), "c.toml: mounts.rel: ") {
		t.Errorf("Parse with a relative mountpoint = %v, want it refused and named", err)
	}
	parsed, err := Parse("c.toml", []byte(mountTOML("k", testURL, "~/x")))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := parsed.Mounts["k"].Mountpoint, filepath.Join(home, "x"); got != want {
		t.Errorf("Parse mountpoint = %q, want %q", got, want)
	}
}

func TestEncode(t *testing.T) {
	cfg, err := Decode("c.toml", []byte(`# The README example, comments and all.
[mounts.kdrive]
url = "https://123456.connect.kdrive.infomaniak.com"  # trailing comment
user = "you@example.com"
password_command = "security find-generic-password -s kdrive -a you@example.com -w"
mountpoint = "~/kDrive"
# mount_options = []

[mounts.kdrive.vfs]
vfs_write_back = "30s"
`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := Encode(cfg)
	if err != nil {
		t.Fatal(err)
	}
	const want = `[mounts]

[mounts.kdrive]
url = "https://123456.connect.kdrive.infomaniak.com"
user = "you@example.com"
password_command = "security find-generic-password -s kdrive -a you@example.com -w"
mountpoint = "~/kDrive"

[mounts.kdrive.vfs]
vfs_write_back = "30s"
`
	if string(got) != want {
		t.Errorf("Encode =\n%s\nwant\n%s", got, want)
	}
}

func TestEncodeRoundTrip(t *testing.T) {
	in := &Config{Mounts: map[string]*Mount{
		"my.drive": {
			Name:         "my.drive",
			URL:          testURL,
			User:         `o"brien`,
			Mountpoint:   "~/a",
			MountOptions: []string{"soft", "timeo=50"},
			VFS: map[string]any{
				"vfs_cache_max_size": int64(2147483648),
				"read_only":          true,
				"vfs_write_back":     "30s",
			},
		},
		"plain": {Name: "plain", URL: testURL, Mountpoint: "/mnt/b"},
	}}
	data, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `[mounts."my.drive"]`) {
		t.Errorf("a name with a dot is not quoted, so it would decode as nested tables:\n%s", data)
	}
	out, err := Decode("c.toml", data)
	if err != nil {
		t.Fatalf("Decode of Encode output: %v\n%s", err, data)
	}
	if !reflect.DeepEqual(out.Mounts, in.Mounts) {
		t.Errorf("round trip changed the mounts:\n got %#v\nwant %#v", out.Mounts, in.Mounts)
	}
	if strings.Contains(string(data), "mount_options = []") || strings.Contains(string(data), `user = ""`) {
		t.Errorf("Encode wrote empty optional fields:\n%s", data)
	}

	for _, empty := range []*Config{{}, {Mounts: map[string]*Mount{}}} {
		data, err := Encode(empty)
		if err != nil || len(data) != 0 {
			t.Errorf("Encode of a config with no mounts = %q, %v; want empty", data, err)
		}
	}
}

func TestCanonical(t *testing.T) {
	handWritten := []byte("[mounts.k]\nurl = \"" + testURL + "\" # the server\nmountpoint = \"/mnt/k\"\n")
	if Canonical(handWritten) {
		t.Error("a file with a comment counts as canonical, so saving would drop it without a backup")
	}
	cfg, err := Decode("c.toml", handWritten)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := Encode(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !Canonical(encoded) {
		t.Errorf("Encode output does not count as canonical:\n%s", encoded)
	}
	if !Canonical(nil) {
		t.Error("an empty file does not count as canonical")
	}
	if Canonical([]byte("[mounts.k\n")) {
		t.Error("invalid TOML counts as canonical")
	}
}

// oneMount is a valid config with one mount, as Decode returns it.
func oneMount(mountpoint string) *Config {
	return &Config{Mounts: map[string]*Mount{"k": {Name: "k", URL: testURL, Mountpoint: mountpoint}}}
}

// dirNames lists dir, so a test can tell a temp file was left behind.
func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}

	return names
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: path is in t.TempDir()
	if err != nil {
		t.Fatal(err)
	}

	return string(b)
}

func writeFile(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func encode(t *testing.T, cfg *Config) string {
	t.Helper()
	data, err := Encode(cfg)
	if err != nil {
		t.Fatal(err)
	}

	return string(data)
}

func isSymlink(t *testing.T, path string) bool {
	t.Helper()
	fi, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}

	return fi.Mode()&os.ModeSymlink != 0
}

func perm(t *testing.T, path string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}

	return fi.Mode().Perm()
}

func TestSaveNewFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "config", "davdrive")
	path := filepath.Join(dir, "config.toml")
	written, err := Save(path, oneMount("/mnt/k"), nil)
	if err != nil {
		t.Fatal(err)
	}
	const want = "[mounts]\n\n[mounts.k]\nurl = \"" + testURL + "\"\nmountpoint = \"/mnt/k\"\n"
	if got := readFile(t, path); got != want || string(written) != want {
		t.Errorf("file = %q, returned %q; want %q", got, written, want)
	}
	for p, mode := range map[string]os.FileMode{path: 0o600, dir: 0o700} {
		if got := perm(t, p); got != mode {
			t.Errorf("%s mode = %v, want %v", p, got, mode)
		}
	}
	if names := dirNames(t, dir); len(names) != 1 {
		t.Errorf("directory holds %v, want only config.toml", names)
	}
}

func TestSaveKeepsMode(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	old := encode(t, oneMount("/mnt/old"))
	writeFile(t, path, old)
	if err := os.Chmod(path, 0o640); err != nil { //nolint:gosec // G302: a mode other than Save's default
		t.Fatal(err)
	}
	if _, err := Save(path, oneMount("/mnt/new"), []byte(old)); err != nil {
		t.Fatal(err)
	}
	if got := perm(t, path); got != 0o640 {
		t.Errorf("mode = %v, want 0640 kept", got)
	}
}

func TestSaveThroughSymlink(t *testing.T) {
	target := filepath.Join(t.TempDir(), "config.toml")
	old := encode(t, oneMount("/mnt/old"))
	writeFile(t, target, old)
	link := filepath.Join(t.TempDir(), "config.toml")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Save(link, oneMount("/mnt/new"), []byte(old)); err != nil {
		t.Fatal(err)
	}
	if !isSymlink(t, link) {
		t.Fatal("the config is no longer a symlink")
	}
	if got := readFile(t, target); !strings.Contains(got, "/mnt/new") {
		t.Errorf("symlink target = %q, want the new config", got)
	}
	if names := dirNames(t, filepath.Dir(link)); len(names) != 1 {
		t.Errorf("link directory holds %v: a canonical file needs no backup", names)
	}
}

// TestSaveRefusesDanglingSymlink saves through a link whose target does
// not exist, as a dotfiles checkout can leave it: Save refuses, and the
// link stays. The second link climbs out of a symlinked directory, which
// only the filesystem resolves correctly; joining it by hand names the
// link itself again.
func TestSaveRefusesDanglingSymlink(t *testing.T) {
	top, actual := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(actual, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(actual, "sub"), filepath.Join(top, "jump")); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ name, dir, target string }{
		{"missing target", t.TempDir(), filepath.Join(t.TempDir(), "dotfiles", "config.toml")},
		{"through a symlinked directory", top, "jump/../config.toml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			link := filepath.Join(tc.dir, "config.toml")
			if err := os.Symlink(tc.target, link); err != nil {
				t.Fatal(err)
			}
			if _, err := Save(link, oneMount("/mnt/new"), nil); err == nil {
				t.Error("Save wrote through a link to a missing file")
			}
			if !isSymlink(t, link) {
				t.Error("the link was replaced by a file")
			}
		})
	}
}

// TestSaveBackupIsTarget saves through a link to path.bak itself: the
// backup and the save would write the same file, and the hand-written
// text would be lost, so Save refuses.
func TestSaveBackupIsTarget(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeFile(t, path+".bak", handWritten)
	if err := os.Symlink("config.toml.bak", path); err != nil {
		t.Fatal(err)
	}
	if _, err := Save(path, oneMount("/mnt/new"), []byte(handWritten)); err == nil {
		t.Error("Save backed up the config onto the file it then replaced")
	}
	if got := readFile(t, path+".bak"); got != handWritten {
		t.Errorf("the hand-written file holds %q", got)
	}
}

// TestSaveBackupInChain saves through config.toml -> config.toml.bak ->
// hand.toml: the backup would replace the middle link with a file, and
// config.toml would no longer reach the saved config, so Save refuses.
func TestSaveBackupInChain(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFile(t, filepath.Join(dir, "hand.toml"), handWritten)
	if err := os.Symlink("hand.toml", path+".bak"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("config.toml.bak", path); err != nil {
		t.Fatal(err)
	}
	if _, err := Save(path, oneMount("/mnt/new"), []byte(handWritten)); err == nil {
		t.Error("Save replaced a link in the config's own chain")
	}
	if !isSymlink(t, path+".bak") || readFile(t, path) != handWritten {
		t.Errorf("the chain changed: config.toml holds %q", readFile(t, path))
	}
}

// TestGuardChecksTarget runs the guard after the link moved: it points to
// a file that still holds base, while the save replaces the hand-written
// file the link pointed to when the target was resolved. The guard checks
// the file the save replaces, so it reports the change.
func TestGuardChecksTarget(t *testing.T) {
	dir := t.TempDir()
	base := encode(t, oneMount("/mnt/k"))
	moved, target := filepath.Join(dir, "moved.toml"), filepath.Join(dir, "target.toml")
	writeFile(t, moved, base)
	writeFile(t, target, handWritten)
	link := filepath.Join(dir, "config.toml")
	if err := os.Symlink("moved.toml", link); err != nil {
		t.Fatal(err)
	}
	if err := guardOverwrite(link, target, []byte(base)); !errors.Is(err, ErrChanged) {
		t.Errorf("guardOverwrite = %v, want ErrChanged: the file the save replaces is not base", err)
	}
}

func TestSaveRefuses(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	old := []byte(encode(t, oneMount("/mnt/k")))
	writeFile(t, path, string(old))

	if _, err := Save(path, oneMount("/mnt/new"), []byte("what was read earlier")); !errors.Is(err, ErrChanged) {
		t.Errorf("Save over a file changed since it was read = %v, want ErrChanged", err)
	}
	if _, err := Save(path, oneMount("/mnt/new"), nil); !errors.Is(err, ErrChanged) {
		t.Errorf("Save over a file created since it was found missing = %v, want ErrChanged", err)
	}

	shared := oneMount("/mnt/k")
	shared.Mounts["b"] = &Mount{Name: "b", URL: testURL, Mountpoint: "/mnt/k"}
	if _, err := Save(path, shared, old); err == nil || !strings.Contains(err.Error(), "same mountpoint") {
		t.Errorf("Save of an invalid config = %v, want the validation error", err)
	}

	if got := readFile(t, path); got != string(old) {
		t.Errorf("a refused Save changed the file to %q", got)
	}
	if names := dirNames(t, filepath.Dir(path)); len(names) != 1 {
		t.Errorf("a refused Save left %v", names)
	}
}

const handWritten = "# my kDrive\n[mounts.k]\nurl = \"" + testURL + "\"\nmountpoint = \"/mnt/k\"\n"

func TestSaveBackup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeFile(t, path, handWritten)
	written, err := Save(path, oneMount("/mnt/new"), []byte(handWritten))
	if err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path+".bak"); got != handWritten {
		t.Errorf("backup = %q, want the hand-written file", got)
	}

	// The file is now in Encode's layout: saving again loses nothing, so
	// the backup of the hand-written file stays.
	if _, err := Save(path, oneMount("/mnt/newer"), written); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path+".bak"); got != handWritten {
		t.Errorf("a save of a canonical file replaced the backup with %q", got)
	}
}

// TestSaveBackupReplacesSymlink plants a symlink where the backup goes: it
// must be replaced, not followed into the file it points at.
func TestSaveBackupReplacesSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	writeFile(t, path, handWritten)
	victim := filepath.Join(dir, "victim")
	writeFile(t, victim, "keep")
	if err := os.Symlink(victim, path+".bak"); err != nil {
		t.Fatal(err)
	}
	if _, err := Save(path, oneMount("/mnt/new"), []byte(handWritten)); err != nil {
		t.Fatal(err)
	}
	if isSymlink(t, path+".bak") {
		t.Error("the backup is still the planted symlink")
	}
	if got := readFile(t, path+".bak"); got != handWritten {
		t.Errorf("backup = %q, want the hand-written file", got)
	}
	if got := readFile(t, victim); got != "keep" {
		t.Errorf("the backup followed the planted symlink and overwrote it with %q", got)
	}
}

func TestSaveUnwritableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes to a read-only directory")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil { //nolint:gosec // G302: a directory Save cannot write to
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) }) //nolint:gosec // G302: lets TempDir cleanup delete it
	if _, err := Save(filepath.Join(dir, "config.toml"), oneMount("/mnt/k"), nil); err == nil {
		t.Fatal("Save into a read-only directory succeeded")
	}
	if names := dirNames(t, dir); len(names) != 0 {
		t.Errorf("a failed Save left %v", names)
	}
}

// TestWriteAtomicCleansUp makes the final rename fail, over a directory,
// after the temp file exists: the temp file must not stay behind.
func TestWriteAtomicCleansUp(t *testing.T) {
	dir := t.TempDir()
	busy := filepath.Join(dir, "busy")
	if err := os.MkdirAll(filepath.Join(busy, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeAtomic(busy, []byte("data"), 0o600); err == nil {
		t.Fatal("writeAtomic replaced a directory")
	}
	if names := dirNames(t, dir); len(names) != 1 || names[0] != "busy" {
		t.Errorf("a failed write left %v", names)
	}
}

func TestMountSelection(t *testing.T) {
	one, err := Load(writeConfig(t, "[mounts.a]\nurl = \"https://dav.example\"\nmountpoint = \"/mnt/a\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if m, err := one.Mount(""); err != nil || m.Name != "a" {
		t.Fatalf("Mount(\"\") with one mount = %v, %v; want a", m, err)
	}
	two, err := Load(writeConfig(t, "[mounts.a]\nurl = \"https://dav.example\"\nmountpoint = \"/mnt/a\"\n"+
		"[mounts.b]\nurl = \"https://dav.example\"\nmountpoint = \"/mnt/b\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := two.Mount(""); err == nil || !strings.Contains(err.Error(), "a, b") {
		t.Fatalf("Mount(\"\") with two mounts = %v, want an error naming a, b", err)
	}
	if _, err := two.Mount("c"); err == nil {
		t.Fatal("Mount(\"c\") succeeded for an unconfigured name")
	}
}

func TestCheckDirs(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", "")
	if err := CheckDirs(); err == nil {
		t.Fatal("CheckDirs succeeded with no home directory, so state would land in the working directory")
	}
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	if err := CheckDirs(); err != nil {
		t.Fatalf("CheckDirs with absolute XDG directories = %v", err)
	}
}

// TestPathsFollowXDG checks where the config, the daemon's socket, log and
// lock, and the cache live: the locations the README documents.
func TestPathsFollowXDG(t *testing.T) {
	home, cfgHome, state, cache := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(EnvConfig, "")
	t.Setenv("XDG_CONFIG_HOME", cfgHome)
	t.Setenv("XDG_STATE_HOME", state)
	t.Setenv("XDG_CACHE_HOME", cache)
	m := &Mount{Name: "k"}
	for _, tc := range []struct{ name, got, want string }{
		{"config", DefaultPath(), filepath.Join(cfgHome, "davdrive", "config.toml")},
		{"socket", m.SocketPath(), filepath.Join(state, "davdrive", "k.sock")},
		{"log", m.LogPath(), filepath.Join(state, "davdrive", "k.log")},
		{"crash log", m.CrashLogPath(), filepath.Join(state, "davdrive", "k.crash.log")},
		{"lock", m.LockPath(), filepath.Join(state, "davdrive", "k.lock")},
		{"cache", CacheDir(), filepath.Join(cache, "davdrive")},
	} {
		if tc.got != tc.want {
			t.Errorf("%s path = %q, want %q", tc.name, tc.got, tc.want)
		}
	}

	// The spec ignores a relative XDG value; the default under HOME applies.
	t.Setenv("XDG_CONFIG_HOME", "relative")
	if got, want := DefaultPath(), filepath.Join(home, ".config", "davdrive", "config.toml"); got != want {
		t.Errorf("DefaultPath with a relative XDG_CONFIG_HOME = %q, want %q", got, want)
	}
	t.Setenv(EnvConfig, "/etc/davdrive.toml")
	if got := DefaultPath(); got != "/etc/davdrive.toml" {
		t.Errorf("DefaultPath with %s set = %q", EnvConfig, got)
	}
}

func TestLoadErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "config.toml")
	_, err := Load(missing)
	if want := missing + " does not exist; run davdrive config"; err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("Load of a missing file = %v, want it named as missing, pointing at davdrive config", err)
	}
	broken := writeConfig(t, "[mounts.k\n")
	if _, err := Load(broken); err == nil || !strings.HasPrefix(err.Error(), "reading "+broken+": ") {
		t.Errorf("Load of invalid TOML = %v, want a read error naming the file", err)
	}
	for _, raw := range []string{"https://", "http://[::1"} {
		if _, err := Load(writeConfig(t, mountTOML("k", raw, "/mnt/k"))); err == nil ||
			!strings.Contains(err.Error(), "not an http(s) URL") {
			t.Errorf("Load with url %q = %v, want it rejected", raw, err)
		}
	}
}

// TestMountpointHome checks that a mountpoint at the home directory or
// above it is refused: while mounted, the share would hide every file
// below it.
func TestMountpointHome(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home", "me")
	t.Setenv("HOME", home)
	for _, tc := range []struct {
		mountpoint string
		refused    bool
	}{
		{"~", true},
		{"~/", true},
		{home, true},
		{home + "/", true},
		{filepath.Join(root, "home"), true},
		{"/", true},
		{"~/kDrive", false},
		{filepath.Join(root, "home", "other"), false},
		{"/tmp/x", false},
		{"/srv/kdrive", false},
	} {
		_, err := Load(writeConfig(t, mountTOML("k", testURL, tc.mountpoint)))
		switch {
		case tc.refused && (err == nil || !strings.Contains(err.Error(), "would cover")):
			t.Errorf("mountpoint %q: error = %v, want it refused", tc.mountpoint, err)
		case !tc.refused && err != nil:
			t.Errorf("mountpoint %q: unexpected error %v", tc.mountpoint, err)
		}
	}

	t.Setenv("HOME", "")
	if _, err := Load(writeConfig(t, mountTOML("k", testURL, "~/kDrive"))); err == nil {
		t.Error("a ~/ mountpoint loaded with no home directory")
	}
	if _, err := Load(writeConfig(t, mountTOML("k", testURL, "/"))); err == nil {
		t.Error("mountpoint / loaded with no home directory")
	}
	if _, err := Load(writeConfig(t, mountTOML("k", testURL, "/mnt/k"))); err != nil {
		t.Errorf("mountpoint /mnt/k with no home directory: %v", err)
	}
}

func TestMountLookup(t *testing.T) {
	none, err := Load(writeConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := none.Mount(""); err == nil || !strings.Contains(err.Error(), "no mounts defined") {
		t.Errorf("Mount(\"\") with no mounts = %v", err)
	}
	one, err := Load(writeConfig(t, mountTOML("a", testURL, "/mnt/a")))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := one.Mount("b"); err == nil || err.Error() != `no mount "b" in `+one.Path+" (configured: a)" {
		t.Errorf("Mount(\"b\") = %v, want it to list the configured mounts", err)
	}
	if m, err := one.Mount("a"); err != nil || m.Name != "a" || m.Mountpoint != "/mnt/a" {
		t.Errorf("Mount(\"a\") = %v, %v; want mount a", m, err)
	}
}

// withStdin points os.Stdin at a file holding content for the test.
func withStdin(t *testing.T, content string) {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() {
		os.Stdin = old
		_ = f.Close()
	})
}

func TestPassword(t *testing.T) {
	for _, tc := range []struct {
		name, command, stdin string
		noUser               bool
		env                  *string
		want, wantErr        string
	}{
		{name: "no user needs none", noUser: true, command: "exit 1", want: ""},
		{name: "environment wins", command: "exit 1", env: new("from-env"), want: "from-env"},
		{name: "empty environment value counts", env: new(""), want: ""},
		{name: "command, newline trimmed", command: `printf 'secret\r\n'`, want: "secret"},
		{name: "command reads stdin", command: "head -n 1", stdin: "typed\n", want: "typed"},
		{name: "command fails", command: "exit 3", wantErr: "password_command: exit status 3"},
		{name: "command prints nothing", command: "true", wantErr: "password_command printed nothing"},
		{
			name: "command prints several lines", command: `printf 'secret\nlogin: me\n'`,
			wantErr: "password_command printed more than one line; make it print only the password",
		},
		{
			name: "environment value with a line break", env: new("secret\nmore"),
			wantErr: EnvPassword + " contains a line break; set it to the password alone",
		},
		{
			name: "environment value with a carriage return", env: new("secret\r"),
			wantErr: EnvPassword + " contains a line break; set it to the password alone",
		},
		{name: "no terminal", wantErr: "no password for k: set password_command or " + EnvPassword},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(EnvPassword, "")
			if tc.env == nil {
				_ = os.Unsetenv(EnvPassword)
			} else {
				t.Setenv(EnvPassword, *tc.env)
			}
			withStdin(t, tc.stdin)
			m := &Mount{Name: "k", URL: testURL, User: "me", PasswordCommand: tc.command}
			if tc.noUser {
				m.User = ""
			}
			got, err := m.Password(t.Context())
			switch {
			case tc.wantErr != "":
				if err == nil || err.Error() != tc.wantErr {
					t.Errorf("Password() error = %v, want %q", err, tc.wantErr)
				}
			case err != nil || got != tc.want:
				t.Errorf("Password() = %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
