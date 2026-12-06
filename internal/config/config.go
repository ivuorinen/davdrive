// Package config loads the mount definitions and resolves the paths and
// secrets that go with them.
package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"golang.org/x/term"
)

const (
	appName = "davdrive"

	// EnvConfig replaces the default config file path; --config still
	// overrides it.
	EnvConfig = "DAVDRIVE_CONFIG"
	// EnvPassword names the environment variable that supplies the WebDAV
	// password without a prompt or command. It is a variable name, not a
	// credential.
	EnvPassword = "DAVDRIVE_PASSWORD"
)

var validName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)

// Config is the parsed config file.
type Config struct {
	Path   string            `toml:"-"`
	Mounts map[string]*Mount `toml:"mounts,omitempty"`
}

// Mount is one WebDAV share and where it is mounted. omitempty keeps Encode
// from writing optional keys the file did not set.
type Mount struct {
	Name            string   `toml:"-"`
	URL             string   `toml:"url"`
	User            string   `toml:"user,omitempty"`
	PasswordCommand string   `toml:"password_command,omitempty"`
	Mountpoint      string   `toml:"mountpoint"`
	MountOptions    []string `toml:"mount_options,omitempty"`
	// VFS holds rclone VFS options by their config names, for example
	// vfs_cache_max_size. They override the defaults set by the server.
	VFS map[string]any `toml:"vfs,omitempty"`
}

// DefaultPath is $DAVDRIVE_CONFIG, else $XDG_CONFIG_HOME/davdrive/config.toml.
func DefaultPath() string {
	if p := os.Getenv(EnvConfig); p != "" {
		return p
	}

	return filepath.Join(xdgDir("XDG_CONFIG_HOME", ".config"), appName, "config.toml")
}

// StateDir holds the control sockets, lock files and logs.
func StateDir() string {
	return filepath.Join(xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state")), appName)
}

// CacheDir holds the rclone VFS cache.
func CacheDir() string {
	return filepath.Join(xdgDir("XDG_CACHE_HOME", ".cache"), appName)
}

// CheckDirs fails when the state and cache directories cannot be placed:
// with $HOME unset and no absolute XDG_STATE_HOME or XDG_CACHE_HOME, they
// would resolve against the working directory, scattering sockets, logs
// and caches by where each command ran so that commands lose track of
// their own daemons.
func CheckDirs() error {
	for _, dir := range []string{StateDir(), CacheDir()} {
		if !filepath.IsAbs(dir) {
			return errors.New(
				"cannot determine the home directory: set HOME, or absolute XDG_STATE_HOME and XDG_CACHE_HOME",
			)
		}
	}

	return nil
}

// xdgDir follows the XDG base directory spec on every platform: a relative
// value is invalid and falls back to the default under $HOME. Without a
// home directory the result is relative; CheckDirs rejects that for the
// state and cache directories.
func xdgDir(env, fallback string) string {
	if dir := os.Getenv(env); filepath.IsAbs(dir) {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fallback
	}

	return filepath.Join(home, fallback)
}

// Load reads and validates the config file at path.
func Load(path string) (*Config, error) {
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is the config file the user named
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("config file %s does not exist; run davdrive config, or see the README for an example",
			path)
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}

	return Parse(path, data)
}

// Decode reads data, the contents of the config file at path, without
// validating it: every value stays as written, so the config can be
// encoded back without replacing ~/x by the home directory. It refuses
// invalid TOML and unknown keys, which encoding would drop.
func Decode(path string, data []byte) (*Config, error) {
	cfg := &Config{Path: path}
	md, err := toml.Decode(string(data), cfg)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", path, err)
	}
	if undecoded := md.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, len(undecoded))
		for i, k := range undecoded {
			keys[i] = k.String()
		}

		return nil, fmt.Errorf("%s: unknown keys: %s", path, strings.Join(keys, ", "))
	}
	for name, m := range cfg.Mounts {
		m.Name = name
	}

	return cfg, nil
}

// Parse decodes and validates data, the contents of the config file at
// path, resolving each mountpoint to a clean absolute path.
func Parse(path string, data []byte) (*Config, error) {
	cfg, err := Decode(path, data)
	if err != nil {
		return nil, err
	}
	for name, m := range cfg.Mounts {
		if err := m.validate(); err != nil {
			return nil, fmt.Errorf("%s: mounts.%s: %w", path, name, err)
		}
	}
	if err := cfg.checkMountpoints(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}

	return cfg, nil
}

// Encode renders cfg as TOML with the values exactly as cfg holds them:
// pass a Decoded config, not a Parsed one, or resolved mountpoints replace
// the ones the user wrote. Comments and layout are not kept. Tables come
// unindented and separated by a blank line; the encoder never writes a
// line break inside a value, so every line starting with [ is a header.
func Encode(cfg *Config) ([]byte, error) {
	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	enc.Indent = ""
	if err := enc.Encode(cfg); err != nil {
		return nil, err
	}

	return bytes.ReplaceAll(buf.Bytes(), []byte("\n["), []byte("\n\n[")), nil
}

// Canonical reports whether data is exactly what Encode writes for it, so
// that rewriting it loses nothing: no comment, no hand layout.
func Canonical(data []byte) bool {
	cfg, err := Decode("", data)
	if err != nil {
		return false
	}
	encoded, err := Encode(cfg)

	return err == nil && bytes.Equal(encoded, data)
}

// ErrChanged is returned by Save when the file no longer holds what was
// read from it: someone changed it in between.
var ErrChanged = errors.New("changed on disk since it was read")

// Save writes cfg, a Decoded config, to path, and returns the bytes it
// wrote. base is what was read from path, nil when it did not exist; if
// the file holds anything else now, Save returns ErrChanged rather than
// overwrite someone's edit. It refuses a config Load would reject. A file
// that is not Canonical is copied to path.bak first: rewriting it drops
// its comments and layout. The write goes through a symlink, so a config
// kept in a dotfiles repository stays linked, keeps an existing file's
// mode, and replaces the file atomically.
func Save(path string, cfg *Config, base []byte) ([]byte, error) {
	data, err := Encode(cfg)
	if err != nil {
		return nil, err
	}
	if _, err := Parse(path, data); err != nil {
		return nil, err
	}
	target, mode, err := saveTarget(path)
	if err != nil {
		return nil, err
	}
	if err := guardOverwrite(path, target, base); err != nil {
		return nil, err
	}
	if err := writeAtomic(target, data, mode); err != nil {
		return nil, fmt.Errorf("writing %s: %w", path, err)
	}

	return data, nil
}

// guardOverwrite fails with ErrChanged when target, the file the save
// replaces, no longer holds base: reading path again would follow a link
// that may have moved since target was resolved. A file that is not
// Canonical is copied to path.bak, since the rewrite that follows loses
// its comments and layout. It refuses when path.bak is target, as when
// path links to path.bak: the save would overwrite the backup it just
// wrote.
func guardOverwrite(path, target string, base []byte) error {
	current, err := os.ReadFile(target) //nolint:gosec // G304: target is the config file the user named, resolved
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if !bytes.Equal(current, base) {
		return fmt.Errorf("%s: %w", path, ErrChanged)
	}
	if len(current) == 0 || Canonical(current) {
		return nil
	}
	// Stat follows .bak: every link from path to target resolves to target,
	// so this also refuses a .bak that is a link in that chain, which the
	// backup would replace with a file. Any other .bak link is replaced.
	bak := path + ".bak"
	if fb, err := os.Stat(bak); err == nil {
		if ft, err := os.Stat(target); err == nil && os.SameFile(fb, ft) {
			return fmt.Errorf("cannot back up %s: %s leads to the file it points to; rename or remove %s first",
				path, bak, bak)
		}
	}
	if err := writeAtomic(bak, current, 0o600); err != nil {
		return fmt.Errorf("backing up %s: %w", path, err)
	}

	return nil
}

// saveTarget resolves path through symlinks and returns the file to
// replace and the mode to give it: the existing file's, else 0600. A link
// to a file that does not exist, as a dotfiles checkout can leave it, is
// refused: replacing the link would unlink the config from its
// repository, and only the filesystem resolves where the link points.
func saveTarget(path string) (string, fs.FileMode, error) {
	target, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) {
		if link, err := os.Readlink(path); err == nil {
			return "", 0, fmt.Errorf("%s links to %s, which does not exist: create it, or remove the link", path, link)
		}

		return path, 0o600, nil
	}
	if err != nil {
		return "", 0, err
	}
	fi, err := os.Stat(target)
	if err != nil {
		return "", 0, err
	}

	return target, fi.Mode().Perm(), nil
}

// writeAtomic replaces path with data through a temp file renamed over
// it: readers see the old file or the new one, never part of either, and
// a symlink at path is replaced rather than followed. A missing directory
// is created 0700.
func writeAtomic(path string, data []byte, mode fs.FileMode) (err error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
		}
	}()
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}

	return os.Rename(f.Name(), path)
}

// ValidName fails for a name that cannot name a mount: it also names the
// mount's control socket, log and lock files.
func ValidName(name string) error {
	if !validName.MatchString(name) {
		return errors.New("name may contain only letters, digits, '.', '_' and '-'")
	}

	return nil
}

// ValidateURL fails for a url that is not https://, or http:// to a
// server on this machine.
func ValidateURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("url %q is not an http(s) URL", raw)
	}
	// Basic auth over http hands the password to everyone on the path;
	// only a server on this machine is exempt.
	if u.Scheme == "http" && !isLoopback(u.Hostname()) {
		return fmt.Errorf("use https:// for %s: http sends the password in cleartext", u.Host)
	}

	return nil
}

// resolveMountpoint expands ~ and requires an absolute result: a relative
// path would resolve against each command's working directory, and two
// commands run from different places would mount the same server twice.
func resolveMountpoint(p string) (string, error) {
	if p == "" {
		return "", errors.New("mountpoint is required")
	}
	mp, err := expandHome(p)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(mp) {
		return "", fmt.Errorf("mountpoint %q must be absolute or start with ~/", p)
	}
	mp = filepath.Clean(mp)
	if err := refuseHome(mp); err != nil {
		return "", err
	}

	return mp, nil
}

// refuseHome fails for a mountpoint at the home directory or above it, /
// included: while mounted, the share would hide every file below it. With
// no home directory known, only / is refused.
func refuseHome(mp string) error {
	if mp == string(filepath.Separator) {
		return errors.New("mountpoint / would cover every file; use a directory such as ~/kDrive")
	}
	if home, err := os.UserHomeDir(); err == nil {
		home = filepath.Clean(home)
		if mp == home || within(home, mp) {
			return fmt.Errorf(
				"mountpoint %s would cover the home directory %s; use a directory inside it, such as ~/kDrive",
				mp, home,
			)
		}
	}

	return nil
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)

	return ip != nil && ip.IsLoopback()
}

func expandHome(p string) (string, error) {
	if p != "~" && !strings.HasPrefix(p, "~/") {
		return p, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(home, p[1:]), nil
}

// Names lists the configured mounts, sorted.
func (c *Config) Names() []string {
	names := make([]string, 0, len(c.Mounts))
	for name := range c.Mounts {
		names = append(names, name)
	}
	slices.Sort(names)

	return names
}

// Mount returns the named mount. An empty name selects the only configured
// mount.
func (c *Config) Mount(name string) (*Mount, error) {
	if name != "" {
		if m, ok := c.Mounts[name]; ok {
			return m, nil
		}

		return nil, fmt.Errorf("no mount %q in %s (configured: %s)", name, c.Path, strings.Join(c.Names(), ", "))
	}
	switch len(c.Mounts) {
	case 0:
		return nil, fmt.Errorf("no mounts defined in %s", c.Path)
	case 1:
		return c.Mounts[c.Names()[0]], nil
	default:
		return nil, fmt.Errorf("several mounts configured, name one of: %s", strings.Join(c.Names(), ", "))
	}
}

// checkMountpoints refuses two mounts on one mountpoint, or one inside
// another's. Each command decides whether a share is mounted by its
// mountpoint alone, so a share sharing another's mountpoint would look like
// a stale mount of its own, and the advice to clear it, unmount --force,
// would tear down the other share. A mountpoint inside another share would
// be created on that share's server.
func (c *Config) checkMountpoints() error {
	names := c.Names()
	for i, a := range names {
		for _, b := range names[i+1:] {
			mpA, mpB := c.Mounts[a].Mountpoint, c.Mounts[b].Mountpoint
			switch {
			case mpA == mpB:
				return fmt.Errorf("mounts.%s and mounts.%s use the same mountpoint %s", a, b, mpA)
			case within(mpB, mpA):
				return fmt.Errorf("mounts.%s mountpoint %s is inside mounts.%s mountpoint %s", b, mpB, a, mpA)
			case within(mpA, mpB):
				return fmt.Errorf("mounts.%s mountpoint %s is inside mounts.%s mountpoint %s", a, mpA, b, mpB)
			}
		}
	}

	return nil
}

// within reports whether the clean absolute path p lies below dir.
func within(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)

	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// SocketPath is the daemon's control socket.
func (m *Mount) SocketPath() string { return filepath.Join(StateDir(), m.Name+".sock") }

// LogPath is the daemon's log file.
func (m *Mount) LogPath() string { return filepath.Join(StateDir(), m.Name+".log") }

// CrashLogPath is where the daemon's runtime writes a crash report. It is
// never rotated, unlike LogPath.
func (m *Mount) CrashLogPath() string { return filepath.Join(StateDir(), m.Name+".crash.log") }

// LockPath is the file the daemon holds a lock on while it runs.
func (m *Mount) LockPath() string { return filepath.Join(StateDir(), m.Name+".lock") }

// Password resolves the WebDAV password: $DAVDRIVE_PASSWORD, then
// password_command, then a prompt when stdin is a terminal. A password
// with a line break is refused, as Basic auth cannot carry one (RFC 7617
// forbids control characters), and the background daemon receives the
// password as one line on stdin: it would authenticate with the first line
// while mount -f sent all of it.
func (m *Mount) Password(ctx context.Context) (string, error) {
	if m.User == "" {
		return "", nil
	}
	if pw, ok := os.LookupEnv(EnvPassword); ok {
		if strings.ContainsAny(pw, "\r\n") {
			return "", fmt.Errorf("%s contains a line break; set it to the password alone", EnvPassword)
		}

		return pw, nil
	}
	if m.PasswordCommand != "" {
		// password_command is the user's own shell command from their own
		// config file, run as them through /bin/sh, as trusted as rclone's
		// --password-command.
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", m.PasswordCommand) //nolint:gosec // G204: see above
		cmd.Stdin = os.Stdin
		cmd.Stderr = os.Stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("password_command: %w", err)
		}
		pw := strings.TrimRight(string(out), "\r\n")
		switch {
		case pw == "":
			return "", errors.New("password_command printed nothing")
		case strings.ContainsAny(pw, "\r\n"):
			return "", errors.New("password_command printed more than one line; make it print only the password")
		}

		return pw, nil
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return "", fmt.Errorf("no password for %s: set password_command or %s", m.Name, EnvPassword)
	}
	fmt.Fprintf(os.Stderr, "Password for %s at %s: ", m.User, m.URL)
	pw, err := term.ReadPassword(fd)
	fmt.Fprintln(os.Stderr)
	if err != nil {
		return "", err
	}

	return string(pw), nil
}

func (m *Mount) validate() error {
	if err := ValidName(m.Name); err != nil {
		return err
	}
	if err := ValidateURL(m.URL); err != nil {
		return err
	}
	mp, err := resolveMountpoint(m.Mountpoint)
	if err != nil {
		return err
	}
	m.Mountpoint = mp

	return nil
}
