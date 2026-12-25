// Package sshtest provides a fake ssh client for tests. It runs the remote
// command line on this machine the way sshd would: in its own session, under
// another home directory and a clean environment, with stdio relayed so that
// killing the client leaves the remote command running.
package sshtest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const dirEnv = "LAMBE_SSHTEST_DIR"

// Server is one fake remote host.
type Server struct {
	// Home is the remote user's home directory.
	Home string
	dir  string
}

// Install puts the fake first on PATH as ssh. The remote host's sh is shell,
// which also serves as the user's login shell; empty means this host's sh.
// The test binary must call Main from TestMain.
func Install(t *testing.T, shell string) *Server {
	t.Helper()
	dir := t.TempDir()
	s := &Server{Home: filepath.Join(dir, "home"), dir: dir}
	for _, sub := range []string{"home", "client", "remote"} {
		if err := os.Mkdir(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if shell == "" {
		shell = "/bin/sh"
	}
	for link, target := range map[string]string{"client/ssh": self, "remote/sh": shell} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", filepath.Join(dir, "client")+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv(dirEnv, dir)
	return s
}

// SetDown makes connections fail, or work again.
func (s *Server) SetDown(t *testing.T, down bool) {
	t.Helper()
	path := filepath.Join(s.dir, "down")
	var err error
	if down {
		err = os.WriteFile(path, nil, 0o600)
	} else {
		err = os.Remove(path)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// FailNext makes only the nth connection from now fail; 1 is the next one.
func (s *Server) FailNext(t *testing.T, nth int) {
	t.Helper()
	n := strconv.Itoa(len(s.Clients(t)) + nth)
	if err := os.WriteFile(filepath.Join(s.dir, "fail"), []byte(n), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Client is one recorded ssh invocation.
type Client struct {
	// PID is the client's process id.
	PID int
	// Argv is its complete command line.
	Argv []string
}

// Clients returns the invocations so far, oldest first.
func (s *Server) Clients(t *testing.T) []Client {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(s.dir, "clients"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []Client
	for line := range strings.Lines(string(data)) {
		var c Client
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

// Main runs the fake client and exits when this process is one.
func Main() {
	dir := os.Getenv(dirEnv)
	if dir == "" || filepath.Base(os.Args[0]) != "ssh" {
		return
	}
	code, err := run(dir)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "ssh:", err)
		code = 255
	}
	os.Exit(code)
}

func run(dir string) (int, error) {
	record, err := json.Marshal(Client{PID: os.Getpid(), Argv: os.Args})
	if err != nil {
		return 0, err
	}
	log, err := os.OpenFile(filepath.Join(dir, "clients"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600) //nolint:gosec // G304: test directory
	if err != nil {
		return 0, err
	}
	if _, err := log.Write(append(record, '\n')); err != nil {
		return 0, err
	}
	_ = log.Close()
	_, downErr := os.Stat(filepath.Join(dir, "down"))        //nolint:gosec // G703: test directory
	failing, _ := os.ReadFile(filepath.Join(dir, "fail"))    //nolint:gosec // G304: test directory
	clients, _ := os.ReadFile(filepath.Join(dir, "clients")) //nolint:gosec // G304: test directory
	if downErr == nil || string(failing) == strconv.Itoa(strings.Count(string(clients), "\n")) {
		return 0, errors.New("connect to host box port 22: Connection refused")
	}

	//nolint:gosec // G204: running the given command is this program's purpose.
	cmd := exec.Command(filepath.Join(dir, "remote", "sh"), "-c", os.Args[len(os.Args)-1])
	home := filepath.Join(dir, "home")
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "PATH=" + filepath.Join(dir, "remote") + ":/usr/bin:/bin:/usr/sbin:/sbin"}
	// Pipes rather than inherited files: they break when this client dies.
	cmd.Stdout, cmd.Stderr = struct{ io.Writer }{os.Stdout}, struct{ io.Writer }{os.Stderr}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return 0, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	terminated := make(chan os.Signal, 1)
	signal.Notify(terminated, syscall.SIGTERM)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	go func() {
		_, _ = io.Copy(stdin, os.Stdin)
		_ = stdin.Close()
	}()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case <-terminated: // a real client exits 255 and leaves the command alone
		return 0, errors.New("killed by signal 15")
	case err = <-done:
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return 0, err
	}
	if code := cmd.ProcessState.ExitCode(); code >= 0 {
		return code, nil
	}
	return 255, nil
}

// Eventually waits for ok to hold.
func Eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}
