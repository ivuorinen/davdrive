package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/ivuorinen/davdrive/internal/config"
	"github.com/ivuorinen/davdrive/internal/platform"
	"github.com/ivuorinen/davdrive/internal/server"
)

func (a *app) configCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "config",
		Short: "Create the config file, or add, edit and delete mounts, step by step",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runConfig(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout(), a.configPath)
		},
	}
}

// errAborted ends the wizard when its input ends (Ctrl-D): nothing more
// can be asked, so the change in progress is dropped.
var errAborted = errors.New("aborted: input ended; changes not yet saved were dropped")

// wizard is the state of one davdrive config session.
type wizard struct {
	p    *prompter
	out  io.Writer
	path string
	// base is the file as last read or written, nil while it does not
	// exist; Save refuses to overwrite anything else.
	base []byte
	// raw holds the values as written, which the flows edit and Save
	// writes; parsed holds them validated and resolved, for the checks
	// that look at a mountpoint or a running server.
	raw, parsed *config.Config
}

// runConfig runs the wizard on the config file at path, reading answers
// from in and writing to out, until the user quits or the input ends.
func runConfig(ctx context.Context, in io.Reader, out io.Writer, path string) error {
	w := &wizard{p: newPrompter(in, out), out: out, path: path}
	if err := w.load(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(out, "Config file: %s\n", path)
	for {
		w.list()
		key, err := w.p.choose(w.menu(), 0)
		if err != nil {
			return err
		}
		var actionErr error
		switch key {
		case 'e':
			actionErr = w.edit(ctx)
		case 'n':
			actionErr = w.add(ctx)
		case 'd':
			actionErr = w.remove(ctx)
		case 'q':
			return nil
		}
		if err := w.report(actionErr); err != nil {
			return err
		}
	}
}

// load reads the config file. A missing file is an empty config; a file
// Load would reject is refused, never rewritten.
func (w *wizard) load() error {
	data, err := os.ReadFile(w.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("reading %s: %w", w.path, err)
	}
	parsed, err := config.Parse(w.path, data)
	if err != nil {
		return fmt.Errorf("%w\nfix it by hand: davdrive config does not rewrite a file it cannot read", err)
	}
	raw, err := config.Decode(w.path, data)
	if err != nil {
		return err
	}
	w.base, w.raw, w.parsed = data, raw, parsed

	return nil
}

// list prints the configured mounts as written.
func (w *wizard) list() {
	_, _ = fmt.Fprintln(w.out)
	if len(w.raw.Mounts) == 0 {
		_, _ = fmt.Fprintln(w.out, "No mounts configured yet.")

		return
	}
	tw := tabwriter.NewWriter(w.out, 0, 0, 3, ' ', 0)
	for i, name := range w.raw.Names() {
		m := w.raw.Mounts[name]
		_, _ = fmt.Fprintf(tw, "  %d) %s\t%s\t%s\n", i+1, name, m.URL, m.Mountpoint)
	}
	_ = tw.Flush()
	_, _ = fmt.Fprintln(w.out)
}

// menu is the main menu: editing and deleting need a mount to act on.
func (w *wizard) menu() []option {
	if len(w.raw.Mounts) == 0 {
		return []option{{'n', "New mount"}, {'q', "Quit"}}
	}

	return []option{{'e', "Edit a mount"}, {'n', "New mount"}, {'d', "Delete a mount"}, {'q', "Quit"}}
}

// remove deletes a mount that is not in use, after a confirmation. The
// check runs again once confirmed: the share may have been mounted while
// the question waited.
func (w *wizard) remove(ctx context.Context) error {
	name, err := w.pick("Delete which mount")
	if err != nil {
		return err
	}
	m := w.parsed.Mounts[name]
	if err := inUse(ctx, m); err != nil {
		return err
	}
	w.rewriteNotice()
	ok, err := w.p.confirm("Delete "+name+"?", false)
	if err != nil || !ok {
		return err
	}
	if err := inUse(ctx, m); err != nil {
		return err
	}
	if err := w.commit(with(w.raw, name, nil)); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(w.out, "Deleted %s. Its log stays at %s, and cached files under %s.\n",
		name, m.LogPath(), config.CacheDir())

	return nil
}

// inUse returns why m cannot be deleted now: it is mounted, or its server
// may run, or the mount table cannot tell. Once deleted, unmount could no
// longer find it by name. The error names the command that frees it,
// matching what unmount does in each state. A server that is starting has
// no control socket yet and no mount, so only its lock shows it; a mount
// appears only after the socket, so once both are absent and the lock is
// free, no mount can be under way.
func inUse(ctx context.Context, m *config.Mount) error {
	mounted, err := isMounted(platform.Canonical(m.Mountpoint))
	if err != nil {
		return fmt.Errorf("cannot tell whether %s is mounted: %w", m.Name, err)
	}
	_, err = server.Query(ctx, m.SocketPath())
	switch {
	case err == nil:
		return fmt.Errorf("%s is in use: run davdrive unmount %s first", m.Name, m.Name)
	case !errors.Is(err, server.ErrNotRunning) && !mounted:
		return notAnsweringAfterUnmount(m, err)
	case !errors.Is(err, server.ErrNotRunning):
		return fmt.Errorf("%s is mounted, but its server does not answer (%w): run davdrive unmount --force %s first",
			m.Name, err, m.Name)
	case mounted:
		return fmt.Errorf("%s is mounted, but its server is gone: run davdrive unmount --force %s first",
			m.Name, m.Name)
	}
	locked, err := server.Locked(m.LockPath())
	if err != nil {
		return fmt.Errorf("cannot tell whether %s's server runs: %w", m.Name, err)
	}
	if locked {
		return fmt.Errorf("%s's server is starting: once it has, run davdrive unmount %s first", m.Name, m.Name)
	}

	return nil
}

// pick asks for a mount by its name or its number in the list; a name
// wins over a number. The only mount is the default.
func (w *wizard) pick(label string) (string, error) {
	names := w.raw.Names()
	find := func(s string) (string, error) {
		if _, ok := w.raw.Mounts[s]; ok {
			return s, nil
		}
		if i, err := strconv.Atoi(s); err == nil && i >= 1 && i <= len(names) {
			return names[i-1], nil
		}

		return "", fmt.Errorf("no mount %q; type its name or its number in the list", s)
	}
	def := ""
	if len(names) == 1 {
		def = names[0]
	}
	s, err := w.p.ask(label+" (name or number)", def, func(s string) error {
		_, err := find(s)

		return err
	})
	if err != nil {
		return "", err
	}

	return find(s)
}

// edit asks a mount's questions again, its current values as defaults,
// and saves the result if anything changed.
func (w *wizard) edit(ctx context.Context) error {
	name, err := w.pick("Edit which mount")
	if err != nil {
		return err
	}
	old := w.raw.Mounts[name]
	m := *old
	if err := w.askFields(ctx, &m); err != nil {
		return err
	}
	if reflect.DeepEqual(&m, old) {
		_, _ = fmt.Fprintln(w.out, "No changes.")

		return nil
	}
	// Read before the save, while parsed still holds the mountpoint the
	// share may be mounted on.
	mounted, mountErr := isMounted(platform.Canonical(w.parsed.Mounts[name].Mountpoint))
	saved, err := w.finish(ctx, &m)
	if err != nil || !saved {
		return err
	}
	if m.URL != old.URL || m.User != old.User {
		_, _ = fmt.Fprintln(w.out, "Files still waiting to upload under the old url and user stay in their cache, "+
			"and upload only if those values return.")
	}
	restart := fmt.Sprintf("the change takes effect after davdrive unmount %s and davdrive mount %s", name, name)
	switch {
	case mountErr != nil:
		_, _ = fmt.Fprintf(
			w.out,
			"Reading the mount table failed (%v); if %s is mounted, %s.\n",
			mountErr,
			name,
			restart,
		)
	case mounted:
		_, _ = fmt.Fprintf(w.out, "%s is mounted: %s.\n", name, restart)
	}

	return nil
}

// report prints the error a menu action ended with, and returns the ones
// that end the session.
func (w *wizard) report(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, errAborted):
		return err
	case errors.Is(err, config.ErrChanged):
		return fmt.Errorf("%w; run davdrive config again", err)
	}
	_, _ = fmt.Fprintf(w.out, "Not saved: %v\n", err)

	return nil
}

// providers are the WebDAV services the new-mount flow builds a URL for.
var providers = []option{{'1', "Infomaniak kDrive"}, {'2', "Nextcloud"}, {'3', "Other WebDAV server"}}

// add asks for a new mount and saves it.
func (w *wizard) add(ctx context.Context) error {
	_, _ = fmt.Fprintln(w.out, "Where is the share?")
	m := &config.Mount{}
	defName, defUser, err := w.askURL(m)
	if err != nil {
		return err
	}
	if _, taken := w.raw.Mounts[defName]; taken {
		defName = ""
	}
	if m.Name, err = w.p.ask("Name", defName, w.checkNewName); err != nil {
		return err
	}
	if err := w.askAccount(m, defUser); err != nil {
		return err
	}
	if err := w.askMountpoint(ctx, m, "~/"+m.Name); err != nil {
		return err
	}
	if err := w.askAdvanced(ctx, m); err != nil {
		return err
	}

	_, err = w.finish(ctx, m)

	return err
}

// askURL sets m's URL from a provider's own identifiers, and returns the
// name and user to offer as defaults.
func (w *wizard) askURL(m *config.Mount) (defName, defUser string, err error) {
	key, err := w.p.choose(providers, 0)
	if err != nil {
		return "", "", err
	}
	switch key {
	case '1':
		m.URL, err = w.askKDrive()

		return "kdrive", "", err
	case '2':
		m.URL, defUser, err = w.askNextcloud()

		return "nextcloud", defUser, err
	default:
		m.URL, err = w.p.ask("URL", "", config.ValidateURL)

		return "dav", "", err
	}
}

var kDriveID = regexp.MustCompile(`^[0-9]+$`)

func (w *wizard) askKDrive() (string, error) {
	_, _ = fmt.Fprintln(w.out, "  The kDrive ID is the number in the web app's URL. With two-factor")
	_, _ = fmt.Fprintln(w.out, "  authentication on, use an application password.")
	id, err := w.p.ask("kDrive ID", "", func(s string) error {
		if !kDriveID.MatchString(s) {
			return errors.New("a kDrive ID is a number")
		}

		return nil
	})

	return "https://" + id + ".connect.kdrive.infomaniak.com", err
}

func (w *wizard) askNextcloud() (davURL, userID string, err error) {
	address, err := w.p.ask("Nextcloud address, such as cloud.example.com", "", func(s string) error {
		_, err := nextcloudURL(s, "id")

		return err
	})
	if err != nil {
		return "", "", err
	}
	_, _ = fmt.Fprintln(w.out, "  The user ID can differ from the login name; the Files app's settings show the")
	_, _ = fmt.Fprintln(w.out, "  full WebDAV address. When unsure, choose Other and paste that address.")
	if userID, err = w.p.ask("Nextcloud user ID", "", required); err != nil {
		return "", "", err
	}
	davURL, err = nextcloudURL(address, userID)

	return davURL, userID, err
}

// nextcloudURL is the WebDAV address of userID's files on the Nextcloud
// server at address, which may leave out https:// and name a subpath.
func nextcloudURL(address, userID string) (string, error) {
	if !strings.Contains(address, "://") {
		address = "https://" + address
	}
	u, err := url.Parse(address)
	if err != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%q is not a server address", address)
	}
	davURL := strings.TrimSuffix(u.String(), "/") + "/remote.php/dav/files/" + url.PathEscape(userID) + "/"

	return davURL, config.ValidateURL(davURL)
}

func required(s string) error {
	if s == "" {
		return errors.New("an answer is required")
	}

	return nil
}

func (w *wizard) checkNewName(name string) error {
	if err := config.ValidName(name); err != nil {
		return err
	}
	if _, taken := w.raw.Mounts[name]; taken {
		return fmt.Errorf("a mount named %s exists already", name)
	}

	return nil
}

// askAccount asks for the user and, with one, how to get the password.
// The password itself is never asked for or stored. A keychain command is
// suggested only for a new user: an unchanged user without a
// password_command keeps having none. A typed "-" for the user drops the
// password_command with it; Enter keeps both as they are.
func (w *wizard) askAccount(m *config.Mount, defUser string) error {
	prev := m.User
	if prev != "" {
		defUser = prev
	}
	user, typed, err := w.p.answer("User; - for none", defUser, nil)
	if err != nil {
		return err
	}
	if typed {
		user = noneIfDash(user)
	}
	m.User = user
	if m.User == "" {
		if typed {
			m.PasswordCommand = ""
		}

		return nil
	}
	def := m.PasswordCommand
	if def == "" && m.User != prev {
		lookup, store := platform.PasswordCommands("davdrive-"+m.Name, m.User)
		def = lookup
		_, _ = fmt.Fprintf(w.out, "  password_command prints the password. To use the suggestion, store the\n"+
			"  password first with:\n    %s\n  Enter - for none: the password then comes from $%s or a prompt.\n",
			store, config.EnvPassword)
	}
	command, typed, err := w.p.answer("password_command; - for none", def, nil)
	if err != nil {
		return err
	}
	if typed {
		command = noneIfDash(command)
	}
	m.PasswordCommand = command

	return nil
}

// noneIfDash maps a typed "-", which empties an optional field, to "".
func noneIfDash(s string) string {
	if s == "-" {
		return ""
	}

	return s
}

func (w *wizard) askMountpoint(ctx context.Context, m *config.Mount, def string) error {
	mp, err := w.p.ask("Mountpoint", def, func(s string) error { return w.checkMountpoint(ctx, m, s) })
	if err != nil {
		return err
	}
	m.Mountpoint = mp

	return nil
}

// checkMountpoint validates mp as m's mountpoint within the config, then
// refuses to move a share in use, refuses a mountpoint something is
// mounted on or a symlink, as mount does, and asks before hiding files.
// The mount table is read first: examining a dead mount would hang.
func (w *wizard) checkMountpoint(ctx context.Context, m *config.Mount, mp string) error {
	candidate := *m
	candidate.Mountpoint = mp
	resolved, err := w.resolve(&candidate)
	if err != nil {
		return err
	}
	if old, ok := w.parsed.Mounts[m.Name]; ok && old.Mountpoint == resolved {
		return nil
	}
	if err := w.checkMove(ctx, m.Name, resolved); err != nil {
		return err
	}
	mounted, err := isMounted(platform.Canonical(resolved))
	if err != nil {
		return fmt.Errorf("reading the mount table: %w", err)
	}
	if mounted {
		return fmt.Errorf("something is mounted on %s already", resolved)
	}
	if err := refuseSymlink(resolved); err != nil {
		return err
	}

	return w.confirmHidden(resolved)
}

// resolve validates m within the config, as Load would, and returns its
// resolved mountpoint.
func (w *wizard) resolve(m *config.Mount) (string, error) {
	data, err := config.Encode(with(w.raw, m.Name, m))
	if err != nil {
		return "", err
	}
	parsed, err := config.Parse(w.path, data)
	if err != nil {
		return "", errors.New(strings.TrimPrefix(err.Error(), w.path+": "))
	}

	return parsed.Mounts[m.Name].Mountpoint, nil
}

// confirmHidden asks before mounting over a directory that holds files:
// the mount hides them until it is unmounted.
func (w *wizard) confirmHidden(dir string) error {
	entries, err := os.ReadDir(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("cannot use %s: %w", dir, err)
	case len(entries) == 0:
		return nil
	}
	ok, err := w.p.confirm(dir+" is not empty: its files are hidden while the share is mounted. Use it anyway?", false)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("choose another mountpoint")
	}

	return nil
}

// vfsQuestions are the [vfs] options the wizard asks about, with the
// values davdrive uses when they are not set.
var vfsQuestions = []struct{ key, def, label string }{
	{"vfs_write_back", "5s", "Upload delay after a file is closed (vfs_write_back)"},
	{"vfs_cache_max_size", "2G", "Cache size limit (vfs_cache_max_size)"},
}

// askAdvanced asks for mount_options and the [vfs] options above; other
// [vfs] keys are kept as they are.
func (w *wizard) askAdvanced(ctx context.Context, m *config.Mount) error {
	ok, err := w.p.confirm("Edit advanced options (mount_options, upload delay, cache size)?", false)
	if err != nil || !ok {
		return err
	}
	options, typed, err := w.p.answer("mount_options, comma-separated; - for none",
		strings.Join(m.MountOptions, ","), checkMountOptions)
	if err != nil {
		return err
	}
	if typed {
		m.MountOptions = splitOptions(options)
	}
	vfs := maps.Clone(m.VFS)
	if vfs == nil {
		vfs = map[string]any{}
	}
	for _, q := range vfsQuestions {
		if err := w.askVFS(ctx, vfs, q.key, q.def, q.label); err != nil {
			return err
		}
	}
	m.VFS = nil
	if len(vfs) > 0 {
		m.VFS = vfs
	}

	return nil
}

// askVFS asks for one [vfs] option, checked as the server applies it.
// Enter leaves the option as it is: unset, or set with its type kept, as
// does typing the value it is set to. A typed value is written even when
// it equals the default, so that it wins over an RCLONE_* variable in the
// environment mount runs in.
func (w *wizard) askVFS(ctx context.Context, vfs map[string]any, key, def, label string) error {
	current, set := vfs[key]
	shown := def
	if set {
		shown = fmt.Sprint(current)
	}
	s, typed, err := w.p.answer(label+"; - for the default", shown, func(s string) error {
		if s == "-" {
			return nil
		}

		return server.CheckVFS(ctx, map[string]any{key: s})
	})
	switch {
	case err != nil:
		return err
	case !typed:
	case s == "-":
		delete(vfs, key)
	case set && s == shown:
	default:
		vfs[key] = s
	}

	return nil
}

// checkMountOptions refuses options that undo what davdrive's own mount
// options protect; see platform.Mount.
func checkMountOptions(s string) error {
	for _, o := range splitOptions(s) {
		switch name, _, _ := strings.Cut(strings.ToLower(o), "="); name {
		case "suid", "dev":
			return fmt.Errorf("%s undoes the nosuid and nodev davdrive sets: once a dead server's port is free, "+
				"another local account could serve setuid or device files there", o)
		case "port":
			return fmt.Errorf("%s points the mount away from davdrive's server, at whatever listens there", o)
		}
	}

	return nil
}

// splitOptions splits comma-separated mount options; "-" means none.
func splitOptions(s string) []string {
	var options []string
	for o := range strings.SplitSeq(noneIfDash(s), ",") {
		if o = strings.TrimSpace(o); o != "" {
			options = append(options, o)
		}
	}

	return options
}

// finish offers the checks, shows m, and saves it, discards it, or asks
// its questions again. It reports whether m was saved.
func (w *wizard) finish(ctx context.Context, m *config.Mount) (bool, error) {
	for {
		if err := w.check(ctx, m); err != nil {
			return false, err
		}
		w.summary(m)
		w.rewriteNotice()
		// No default: Enter right after a failed check must not save.
		key, err := w.p.choose([]option{{'s', "Save"}, {'e', "Edit again"}, {'d', "Discard"}}, 0)
		if err != nil {
			return false, err
		}
		switch key {
		case 's':
			// Checked again: the share may have been mounted while the
			// questions waited.
			resolved, err := w.resolve(m)
			if err != nil {
				return false, err
			}
			if err := w.checkMove(ctx, m.Name, resolved); err != nil {
				return false, err
			}

			return true, w.commit(with(w.raw, m.Name, m))
		case 'd':
			_, _ = fmt.Fprintln(w.out, "Discarded.")

			return false, nil
		}
		if err := w.askFields(ctx, m); err != nil {
			return false, err
		}
	}
}

// checkMove refuses to give mount name the resolved mountpoint while the
// share is in use at its current one. unmount and inUse look only at the
// configured mountpoint: once the new one is saved, a share left mounted
// at the old one by a server that died could no longer be cleared with
// unmount --force. A new mount, or an unchanged mountpoint, passes.
func (w *wizard) checkMove(ctx context.Context, name, mountpoint string) error {
	old, ok := w.parsed.Mounts[name]
	if !ok || old.Mountpoint == mountpoint {
		return nil
	}
	if err := inUse(ctx, old); err != nil {
		return fmt.Errorf("%w, before changing its mountpoint", err)
	}

	return nil
}

// rewriteNotice says, before a save, that a file not in the wizard's own
// layout is rewritten and where its current text is kept.
func (w *wizard) rewriteNotice() {
	if len(w.base) > 0 && !config.Canonical(w.base) {
		_, _ = fmt.Fprintf(w.out, "Saving rewrites %s in a standard layout without comments;\n"+
			"the current file is kept as %s.bak.\n", w.path, w.path)
	}
}

// askFields asks m's questions again, its current values as defaults.
func (w *wizard) askFields(ctx context.Context, m *config.Mount) error {
	u, err := w.p.ask("URL", m.URL, config.ValidateURL)
	if err != nil {
		return err
	}
	m.URL = u
	if err := w.askAccount(m, ""); err != nil {
		return err
	}
	if err := w.askMountpoint(ctx, m, m.Mountpoint); err != nil {
		return err
	}

	return w.askAdvanced(ctx, m)
}

// check offers to run password_command and connect to the share, and
// reports the outcome; a failure does not stop the save. The
// password_command checks are offered only for a user with a command.
func (w *wizard) check(ctx context.Context, m *config.Mount) error {
	options := []option{
		{'c', "Check password_command and the connection"},
		{'p', "Check password_command only"},
		{'s', "Skip the checks"},
	}
	if m.User == "" || m.PasswordCommand == "" {
		options = []option{{'c', "Check the connection"}, {'s', "Skip the checks"}}
	}
	key, err := w.p.choose(options, 'c')
	if err != nil || key == 's' {
		return err
	}
	password, ok := w.checkPassword(ctx, m, key == 'p')
	if !ok || key == 'p' {
		return nil
	}
	if err := server.Check(ctx, m, password); err != nil {
		_, _ = fmt.Fprintf(w.out, "  connection failed: %v\n", err)

		return nil
	}
	_, _ = fmt.Fprintf(w.out, "  connection: ok, listed %s\n", m.URL)

	return nil
}

// checkPassword gets m's password as mount would and reports where it came
// from, or why it failed; ok is false when the check ends there.
// commandOnly is the password_command check: Password prefers
// $DAVDRIVE_PASSWORD and would never run the command, so with the variable
// set the check says the command was not run rather than report a
// password the command did not give.
func (w *wizard) checkPassword(ctx context.Context, m *config.Mount, commandOnly bool) (string, bool) {
	if _, set := os.LookupEnv(config.EnvPassword); set && commandOnly {
		_, _ = fmt.Fprintf(w.out, "  password_command: not run, since $%s is set and comes first\n",
			config.EnvPassword)

		return "", false
	}
	password, err := m.Password(ctx)
	if err != nil {
		_, _ = fmt.Fprintf(w.out, "  password failed: %v\n", err)

		return "", false
	}
	if m.User != "" {
		_, _ = fmt.Fprintf(w.out, "  password: ok, %s\n", passwordSource(m))
	}

	return password, true
}

// passwordSource says where Password found the password, never what it is.
func passwordSource(m *config.Mount) string {
	if _, ok := os.LookupEnv(config.EnvPassword); ok {
		return "from $" + config.EnvPassword
	}
	if m.PasswordCommand != "" {
		return "password_command printed one line"
	}

	return "typed"
}

func (w *wizard) summary(m *config.Mount) {
	tw := tabwriter.NewWriter(w.out, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintf(tw, "\n  name:\t%s\n  url:\t%s\n", m.Name, m.URL)
	if m.User != "" {
		command := m.PasswordCommand
		if command == "" {
			command = "(none: $" + config.EnvPassword + " or a prompt)"
		}
		_, _ = fmt.Fprintf(tw, "  user:\t%s\n  password_command:\t%s\n", m.User, command)
	}
	_, _ = fmt.Fprintf(tw, "  mountpoint:\t%s\n", m.Mountpoint)
	if len(m.MountOptions) > 0 {
		_, _ = fmt.Fprintf(tw, "  mount_options:\t%s\n", strings.Join(m.MountOptions, ","))
	}
	for _, key := range slices.Sorted(maps.Keys(m.VFS)) {
		_, _ = fmt.Fprintf(tw, "  %s:\t%v\n", key, m.VFS[key])
	}
	_ = tw.Flush()
}

// commit saves next and makes it the session's config.
func (w *wizard) commit(next *config.Config) error {
	backup := len(w.base) > 0 && !config.Canonical(w.base)
	written, err := config.Save(w.path, next, w.base)
	if err != nil {
		return err
	}
	parsed, err := config.Parse(w.path, written)
	if err != nil {
		return err
	}
	w.base, w.raw, w.parsed = written, next, parsed
	_, _ = fmt.Fprintf(w.out, "Saved %s\n", w.path)
	if backup {
		_, _ = fmt.Fprintf(w.out, "The previous file is kept as %s.bak\n", w.path)
	}

	return nil
}

// with returns cfg with mount name set to m, or removed when m is nil,
// leaving cfg itself unchanged.
func with(cfg *config.Config, name string, m *config.Mount) *config.Config {
	mounts := maps.Clone(cfg.Mounts)
	if mounts == nil {
		mounts = map[string]*config.Mount{}
	}
	if m == nil {
		delete(mounts, name)
	} else {
		mounts[name] = m
	}

	return &config.Config{Path: cfg.Path, Mounts: mounts}
}

// prompter asks the wizard's questions on out and reads one line per
// answer from in.
type prompter struct {
	in  *bufio.Reader
	out io.Writer
}

func newPrompter(in io.Reader, out io.Writer) *prompter {
	return &prompter{in: bufio.NewReader(in), out: out}
}

// option is one choice of a menu, picked by its key.
type option struct {
	key  byte
	text string
}

// line prints label and returns the next line of input, trimmed. A last
// line without a line break still counts; after it, the input has ended.
func (p *prompter) line(label string) (string, error) {
	_, _ = fmt.Fprint(p.out, label)
	s, err := p.in.ReadString('\n')
	switch {
	case errors.Is(err, io.EOF) && s == "":
		_, _ = fmt.Fprintln(p.out)

		return "", errAborted
	case err != nil && !errors.Is(err, io.EOF):
		return "", err
	}

	return strings.TrimSpace(s), nil
}

// ask asks for a value, showing def in brackets; an empty answer takes
// def. While check rejects the answer, it shows why and asks again.
func (p *prompter) ask(label, def string, check func(string) error) (string, error) {
	s, _, err := p.answer(label, def, check)

	return s, err
}

// answer is ask that also reports whether the value was typed, not taken
// from def by an empty answer. Only a typed "-" clears an optional field:
// Enter keeps a value that happens to be "-", or a list written as [],
// exactly as it is, and a typed value is kept even when it equals def.
func (p *prompter) answer(label, def string, check func(string) error) (string, bool, error) {
	prompt := label + ": "
	if def != "" {
		prompt = label + " [" + def + "]: "
	}
	for {
		s, err := p.line(prompt)
		if err != nil {
			return "", false, err
		}
		typed := s != ""
		if !typed {
			s = def
		}
		if check == nil {
			return s, typed, nil
		}
		if err := check(s); err != nil {
			if errors.Is(err, errAborted) {
				return "", false, err
			}
			_, _ = fmt.Fprintf(p.out, "  %v\n", err)

			continue
		}

		return s, typed, nil
	}
}

// choose lists options and returns the key picked, or def (0 for none) on
// an empty answer.
func (p *prompter) choose(options []option, def byte) (byte, error) {
	keys := make([]string, len(options))
	for i, o := range options {
		keys[i] = string(o.key)
		_, _ = fmt.Fprintf(p.out, "%c) %s\n", o.key, o.text)
	}
	for {
		s, err := p.line(strings.Join(keys, "/") + "> ")
		if err != nil {
			return 0, err
		}
		if s == "" && def != 0 {
			return def, nil
		}
		if s = strings.ToLower(s); len(s) == 1 {
			for _, o := range options {
				if s[0] == o.key {
					return o.key, nil
				}
			}
		}
		_, _ = fmt.Fprintf(p.out, "  type one of %s\n", strings.Join(keys, ", "))
	}
}

// confirm asks a yes/no question; an empty answer takes def.
func (p *prompter) confirm(label string, def bool) (bool, error) {
	hint := " [y/N]: "
	if def {
		hint = " [Y/n]: "
	}
	for {
		s, err := p.line(label + hint)
		if err != nil {
			return false, err
		}
		switch strings.ToLower(s) {
		case "":
			return def, nil
		case "y", "yes":
			return true, nil
		case "n", "no":
			return false, nil
		}
		_, _ = fmt.Fprintln(p.out, "  type y or n")
	}
}
