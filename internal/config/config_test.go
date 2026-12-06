package config

import (
	"os"
	"path/filepath"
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
	if _, err := Load(missing); err == nil || !strings.Contains(err.Error(), missing+" does not exist") {
		t.Errorf("Load of a missing file = %v, want it named as missing", err)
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
