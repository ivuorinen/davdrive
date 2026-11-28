package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/rclone/rclone/fs"
	rlog "github.com/rclone/rclone/fs/log"
	"github.com/spf13/cobra"
	nfs "github.com/willscott/go-nfs"

	"github.com/ivuorinen/davdrive/internal/config"
	"github.com/ivuorinen/davdrive/internal/platform"
	"github.com/ivuorinen/davdrive/internal/server"
)

// daemonEnv makes this test binary act as davdrive itself: mount spawns
// os.Executable(), which under test is this binary, as "daemon ...".
const daemonEnv = "DAVDRIVE_TEST_DAEMON"

func TestMain(m *testing.M) {
	if os.Getenv(daemonEnv) != "" {
		if err := newRootCmd().Execute(); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestVersion checks that --version prints the version GoReleaser stamps.
func TestVersion(t *testing.T) {
	const stamped = "v2.0.0"
	old := version
	version = stamped
	t.Cleanup(func() { version = old })
	root := newRootCmd()
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetArgs([]string{"--version"})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "davdrive version "+stamped+"\n"; got != want {
		t.Errorf("--version printed %q, want %q", got, want)
	}
}

func TestVersionOf(t *testing.T) {
	const fallback = "dev"
	module := func(v string) *debug.BuildInfo { return &debug.BuildInfo{Main: debug.Module{Version: v}} }
	for _, tc := range []struct {
		name, stamped string
		bi            *debug.BuildInfo
		want          string
	}{
		{"stamped by GoReleaser", "v1.2.3", module("v1.0.0"), "v1.2.3"},
		{"go install or a tagged checkout", "", module("v1.0.0"), "v1.0.0"},
		{"built without version control", "", module("(devel)"), fallback},
		{"no module version", "", module(""), fallback},
		{"no build info", "", nil, fallback},
	} {
		if got := versionOf(tc.stamped, tc.bi); got != tc.want {
			t.Errorf("%s: versionOf = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestCheckDirs refuses to run when the state directory would be relative.
func TestCheckDirs(t *testing.T) {
	newEnv(t)
	t.Setenv("HOME", "")
	t.Setenv("XDG_STATE_HOME", "relative")
	err := execute(t.Context(), "status")
	if err == nil || !strings.Contains(err.Error(), "cannot determine the home directory") {
		t.Fatalf("err = %v, want the home directory error", err)
	}
}

func TestCompleteNames(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(t, e.share("k"), e.share("a"))
	a := &app{configPath: e.cfg}
	names, dir := a.completeNames(nil, nil, "")
	if !slices.Equal(names, []string{"a", "k"}) || dir != cobra.ShellCompDirectiveNoFileComp {
		t.Errorf("completeNames = %v, %v; want [a k], no file completion", names, dir)
	}

	a.configPath = filepath.Join(t.TempDir(), "missing.toml")
	names, dir = a.completeNames(nil, nil, "")
	if names != nil || dir != cobra.ShellCompDirectiveNoFileComp {
		t.Errorf("completeNames without config = %v, %v; want nothing, no file completion", names, dir)
	}
}

// TestCompletionThroughCobra checks the names reach the shell completion
// protocol of every user-facing command that takes one.
func TestCompletionThroughCobra(t *testing.T) {
	e := newEnv(t)
	e.writeConfig(t, e.share("k"), e.share("a"))
	for _, cmd := range nameCommands {
		root := newRootCmd()
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetArgs([]string{cobra.ShellCompRequestCmd, cmd, ""})
		if err := root.Execute(); err != nil {
			t.Fatal(err)
		}
		if got := out.String(); !strings.HasPrefix(got, "a\nk\n:4\n") {
			t.Errorf("%s completion = %q, want a, k and no file completion", cmd, got)
		}
	}
}

// TestSetupLogging checks the rclone and go-nfs levels each -v level sets,
// and which messages rclone's log handler then lets through.
func TestSetupLogging(t *testing.T) {
	for _, tc := range []struct {
		verbose   int
		passed    []fs.LogLevel
		dropped   []fs.LogLevel
		nfsLevel  nfs.LogLevel
		rcloneLvl fs.LogLevel
	}{
		{
			0,
			[]fs.LogLevel{fs.LogLevelError, fs.LogLevelNotice},
			[]fs.LogLevel{fs.LogLevelInfo, fs.LogLevelDebug},
			nfs.WarnLevel, fs.LogLevelNotice,
		},
		{
			1,
			[]fs.LogLevel{fs.LogLevelNotice, fs.LogLevelInfo},
			[]fs.LogLevel{fs.LogLevelDebug},
			nfs.WarnLevel, fs.LogLevelInfo,
		},
		{2, []fs.LogLevel{fs.LogLevelInfo, fs.LogLevelDebug}, nil, nfs.DebugLevel, fs.LogLevelDebug},
	} {
		t.Run("v="+strconv.Itoa(tc.verbose), func(t *testing.T) {
			logs := captureLogs(t)
			ctx, ci := fs.AddConfig(t.Context())
			setupLogging(ctx, "", tc.verbose)
			if ci.LogLevel != tc.rcloneLvl {
				t.Errorf("rclone level = %v, want %v", ci.LogLevel, tc.rcloneLvl)
			}
			if got := nfs.Log.GetLevel(); got != tc.nfsLevel {
				t.Errorf("go-nfs level = %v, want %v", got, tc.nfsLevel)
			}
			for _, l := range tc.passed {
				fs.LogPrintf(l, nil, "message at %v", l)
				if !logs.contains("message at " + l.String()) {
					t.Errorf("a %v message was dropped", l)
				}
			}
			for _, l := range tc.dropped {
				fs.LogPrintf(l, nil, "message at %v", l)
				if logs.contains("message at " + l.String()) {
					t.Errorf("a %v message was logged", l)
				}
			}
		})
	}
}

// TestSetupLoggingFile checks that the daemon's log goes to its log file.
func TestSetupLoggingFile(t *testing.T) {
	isolateLogging(t)
	path := filepath.Join(t.TempDir(), "k.log")
	setupLogging(ownConfig(t.Context()), path, 0)
	if rlog.Opt.MaxBackups != 3 || rlog.Opt.MaxSize != 10*fs.Mebi {
		t.Errorf("rotation = %d backups of %v, want 3 of 10Mi", rlog.Opt.MaxBackups, rlog.Opt.MaxSize)
	}
	fs.Logf(nil, "into the log file")
	data, err := os.ReadFile(path) //nolint:gosec // G304: path is in t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "into the log file") {
		t.Errorf("log file = %q, want the message", data)
	}
}

// TestUnmountIfMounted covers each way the unmount before a server stops
// can go, and the verdict on whether stopping is safe.
func TestUnmountIfMounted(t *testing.T) {
	errBusy := errors.New("resource busy")
	errTable := errors.New("getfsstat failed")
	for _, tc := range []struct {
		name        string
		mounted     bool
		tableErrs   []error
		unmountErrs []error
		want        bool
		forces      []bool // force flag of each unmount call
		log         string
	}{
		{"nothing mounted", false, nil, nil, true, nil, ""},
		{"unmounts", true, nil, nil, true, []bool{false}, ""},
		{"busy, forced", true, nil, []error{errBusy}, true, []bool{false, true}, "resource busy; forcing"},
		{"forcing fails", true, nil, []error{errBusy, errBusy}, false, []bool{false, true}, "Forced unmount of"},
		{"mount table unreadable", true, []error{errTable}, nil, false, nil, "Reading the mount table"},
		{"mount table unreadable after", true, []error{nil, errTable}, nil, false, []bool{false}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLogs(t)
			f := installFakeMounts(t)
			mp := filepath.Join(t.TempDir(), "mnt")
			if tc.mounted {
				f.set(mp)
			}
			f.queue(&f.tableErrs, tc.tableErrs...)
			f.queue(&f.unmountErrs, tc.unmountErrs...)
			m := &config.Mount{Name: "k", Mountpoint: mp}
			if got := unmountIfMounted(m, true); got != tc.want {
				t.Errorf("unmountIfMounted = %v, want %v", got, tc.want)
			}
			_, unmounts := f.calls()
			checkUnmounts(t, unmounts, mp, tc.forces)
			if tc.log != "" && !logs.contains(tc.log) {
				t.Errorf("log = %q, want %q", logs, tc.log)
			}
		})
	}
}

// startServer starts a real server for m and stops it at the end of the
// test unless the test already did.
func startServer(t *testing.T, m *config.Mount) *server.Server {
	t.Helper()
	ctx := context.WithoutCancel(t.Context())
	srv, err := server.Start(ctx, m, davPassword)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if !notRunning(ctx, m) {
			srv.Stop(ctx)
		}
	})

	return srv
}

// TestServeUntilStoppedWhileMounted checks that a stop request the unmount
// cannot honor keeps the server running, and that it stops once the share
// is unmounted.
func TestServeUntilStoppedWhileMounted(t *testing.T) {
	e := newEnv(t)
	logs := captureLogs(t)
	m := e.mount(t, "k")
	srv := startServer(t, m)
	e.mounts.set(m.Mountpoint)
	errSudo := errors.New("sudo: a password is required")
	e.mounts.queue(&e.mounts.unmountErrs, errSudo, errSudo)

	done := make(chan struct{})
	sig := stopSignals(t)
	go func() {
		serveUntilStopped(t.Context(), srv, sig, m, false)
		close(done)
	}()
	stopped := func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}
	interruptUntil(t, "the server refuses to stop", func() bool { return logs.contains("keeps running") })
	if stopped() {
		t.Fatal("serveUntilStopped returned while the share was still mounted")
	}
	if notRunning(t.Context(), m) {
		t.Fatal("the server stopped while the share was still mounted")
	}
	if !logs.contains("davdrive unmount --force k") {
		t.Errorf("log = %q, want the unmount --force hint", logs)
	}

	interruptUntil(t, "serveUntilStopped returns", stopped)
	if !notRunning(t.Context(), m) {
		t.Error("the server still answers after serveUntilStopped returned")
	}
	if e.mounts.isMountedAt(m.Mountpoint) {
		t.Error("the share is still mounted")
	}
}

// stopSignals is captureStop for a test: the capture also ends with the
// test, so a test that fails early leaves no signal caught for the next.
func stopSignals(t *testing.T) chan os.Signal {
	t.Helper()
	sig := captureStop()
	t.Cleanup(func() { signal.Stop(sig) })

	return sig
}

// TestServeUntilStoppedSignalDuringUnmount sends a second SIGINT while
// the unmount is under way, as Ctrl-C at its sudo prompt does. The process
// must survive it with the server running, since the share is still
// mounted, and must not retry the unmount at once for it.
func TestServeUntilStoppedSignalDuringUnmount(t *testing.T) {
	e := newEnv(t)
	logs := captureLogs(t)
	m := e.mount(t, "k")
	e.mounts.set(m.Mountpoint)
	errSudo := errors.New("sudo: a password is required")
	e.mounts.queue(&e.mounts.unmountErrs, errSudo, errSudo)
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	e.mounts.onUnmount = func() { once.Do(func() { close(entered); <-release }) }
	srv := newFakeServer()
	sig := stopSignals(t)
	done := make(chan struct{})
	go func() {
		serveUntilStopped(t.Context(), srv, sig, m, true)
		close(done)
	}()
	stopped := func() bool {
		select {
		case <-done:
			return true
		default:
			return false
		}
	}

	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(waitTimeout):
		t.Fatal("serveUntilStopped did not start unmounting")
	}
	// Under default signal handling this ends the test binary.
	if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	waitFor(t, "the server refuses to stop", func() bool { return logs.contains("keeps running") })
	time.Sleep(100 * time.Millisecond)
	if stopped() {
		t.Fatal("serveUntilStopped returned while the share was still mounted")
	}
	_, unmounts := e.mounts.calls()
	checkUnmounts(t, unmounts, m.Mountpoint, []bool{false, true})

	interruptUntil(t, "serveUntilStopped returns", stopped)
	select {
	case <-srv.stopped:
	default:
		t.Error("the server was not stopped once the share was unmounted")
	}
}

// fakeServer is a server whose failure a test controls: Done delivers
// what is sent on done.
type fakeServer struct {
	done    chan error
	stopped chan struct{}
}

func newFakeServer() *fakeServer {
	return &fakeServer{done: make(chan error, 1), stopped: make(chan struct{})}
}

// newFailedServer returns a server that has already failed with err.
func newFailedServer(err error) *fakeServer {
	s := newFakeServer()
	s.done <- err

	return s
}

func (s *fakeServer) Done() <-chan error { return s.done }

func (s *fakeServer) Stop(context.Context) { close(s.stopped) }

// TestServeUntilStoppedServerFailure expects a failed server to be
// stopped even though the share cannot be unmounted: it can no longer
// serve the mount either way.
func TestServeUntilStoppedServerFailure(t *testing.T) {
	e := newEnv(t)
	logs := captureLogs(t)
	m := e.mount(t, "k")
	e.mounts.set(m.Mountpoint)
	errBusy := errors.New("resource busy")
	e.mounts.queue(&e.mounts.unmountErrs, errBusy, errBusy)
	srv := newFailedServer(errors.New("NFS server: listener gone"))

	serveUntilStopped(t.Context(), srv, stopSignals(t), m, true)

	select {
	case <-srv.stopped:
	default:
		t.Fatal("the failed server was not stopped")
	}
	if want := "Server failed: NFS server: listener gone; unmounting and stopping"; !logs.contains(want) {
		t.Errorf("log = %q, want %q", logs, want)
	}
	_, unmounts := e.mounts.calls()
	checkUnmounts(t, unmounts, m.Mountpoint, []bool{false, true})
	if !e.mounts.isMountedAt(m.Mountpoint) {
		t.Error("the fake mount table lost a mount whose unmount failed")
	}
}

// exhaustFDs lowers the open file limit and fills it, leaving free
// descriptors. The returned func undoes both; so does the test's end.
func exhaustFDs(t *testing.T, free int) (release func()) {
	t.Helper()
	var orig syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &orig); err != nil {
		t.Fatal(err)
	}
	probe, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	limit := orig
	limit.Cur = uint64(probe.Fd()) + 32
	_ = probe.Close()
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	var files []*os.File
	release = func() {
		for _, f := range files {
			_ = f.Close()
		}
		files = nil
		if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &orig); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(release)
	files = openUntilFull(t)
	if len(files) < free {
		t.Fatal("too few descriptors to free")
	}
	for _, f := range files[len(files)-free:] {
		_ = f.Close()
	}
	files = files[:len(files)-free]

	return release
}

// openUntilFull opens files until the open file limit is reached.
func openUntilFull(t *testing.T) []*os.File {
	t.Helper()
	var files []*os.File
	for {
		f, err := os.Open(os.DevNull)
		if errors.Is(err, syscall.EMFILE) {
			return files
		}
		if err != nil {
			for _, f := range files {
				_ = f.Close()
			}
			t.Fatal(err)
		}
		files = append(files, f)
	}
}

// stateCommands are the command lines that read a share's state before
// acting: each user-facing command, and mount -f.
func stateCommands() [][]string {
	cases := make([][]string, 0, 1+len(nameCommands))
	cases = append(cases, []string{"mount", "-f"})
	for _, cmd := range nameCommands {
		cases = append(cases, []string{cmd})
	}

	return cases
}

// TestMountTableError checks every command reports an unreadable mount
// table instead of guessing.
func TestMountTableError(t *testing.T) {
	e := newEnv(t)
	for _, args := range stateCommands() {
		e.mounts.queue(&e.mounts.tableErrs, errors.New("getfsstat failed"))
		if _, err := e.run(t, args...); err == nil || err.Error() != "getfsstat failed" {
			t.Errorf("%v: err = %v, want the mount table error", args, err)
		}
	}
}

// symlinkMountpoint points share k's mountpoint at a symlink to a
// directory, and returns that directory and the refusal every command must
// report.
func symlinkMountpoint(t *testing.T, e *testEnv) (target, want string) {
	t.Helper()
	dir := t.TempDir()
	target = filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	s := e.share("k")
	s.mountpoint = filepath.Join(dir, "link")
	if err := os.Symlink("target", s.mountpoint); err != nil {
		t.Fatal(err)
	}
	e.writeConfig(t, s)

	return target, "mountpoint " + s.mountpoint + " is a symlink; set mountpoint to its target, " +
		platform.Canonical(target)
}

// TestSymlinkMountpoint checks every command refuses a symlinked
// mountpoint whose target the kernel has mounted. The mount table lists
// the target, never the symlink, so unmount would otherwise stop the server
// under the live mount and mount would stack a second mount on it.
func TestSymlinkMountpoint(t *testing.T) {
	e := newEnv(t)
	target, want := symlinkMountpoint(t, e)
	e.mounts.set(target)
	m := e.mount(t, "k")
	pid, interrupted := fakeDaemon(t)
	serveControl(t, m.SocketPath(), statusReply(server.Status{PID: pid, Port: 4321, Mountpoint: m.Mountpoint}))
	for _, args := range stateCommands() {
		_, err := e.run(t, args...)
		if err == nil || err.Error() != want {
			t.Errorf("%v: err = %v, want %q", args, err, want)
		}
	}
	mounts, unmounts := e.mounts.calls()
	if len(mounts) != 0 || len(unmounts) != 0 {
		t.Errorf("mount calls %+v, unmount calls %+v; want none", mounts, unmounts)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	if interrupted() {
		t.Error("the daemon was sent SIGINT")
	}
}

// TestUnknownMount checks every command names the shares it knows.
func TestUnknownMount(t *testing.T) {
	e := newEnv(t)
	for _, cmd := range nameCommands {
		_, err := e.run(t, cmd, "x")
		if err == nil || !strings.Contains(err.Error(), `no mount "x"`) || !strings.Contains(err.Error(), "k") {
			t.Errorf("%s x: err = %v, want the unknown mount error listing k", cmd, err)
		}
	}
}

// TestConfigError checks every command reports a missing config file.
func TestConfigError(t *testing.T) {
	e := newEnv(t)
	missing := filepath.Join(t.TempDir(), "missing.toml")
	for _, cmd := range nameCommands {
		_, err := e.run(t, cmd, "--config", missing)
		checkErr(t, err, "config file "+missing+" does not exist")
	}
}
