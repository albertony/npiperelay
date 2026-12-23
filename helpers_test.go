package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// How long to wait for something that should happen, before the test fails
const testTimeout = 30 * time.Second

// The environment variable that makes the test binary work as npiperelay
const relayVariable = "NPIPERELAY_TEST_MAIN"

// TestMain makes the test binary work as npiperelay when startRelay runs it
// again as a separate process. This way the tests always run the current code,
// without having to build npiperelay.exe first.
func TestMain(m *testing.M) {
	cPOLL_ATTEMPTS = 3 // Reaching the normal limit takes a minute
	if os.Getenv(relayVariable) != "" {
		// If the tests are aborted, nothing else stops it
		time.AfterFunc(2*testTimeout, func() { os.Exit(2) })
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// relay is a running npiperelay process.
type relay struct {
	t      *testing.T
	ctx    context.Context
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout io.Reader
	log    logBuffer
}

// logBuffer collects what npiperelay logs to stderr.
type logBuffer struct {
	m sync.Mutex
	b bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.m.Lock()
	defer l.m.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.m.Lock()
	defer l.m.Unlock()
	return l.b.String()
}

// startRelay starts npiperelay with verbose logging and the given arguments. It
// is killed after testTimeout, so that a hang fails the test.
func startRelay(t *testing.T, args ...string) *relay {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	t.Cleanup(cancel)

	r := &relay{t: t, ctx: ctx}
	r.cmd = exec.CommandContext(ctx, exe, append([]string{"-v"}, args...)...)
	r.cmd.Env = append(os.Environ(), relayVariable+"=1")
	r.cmd.Stderr = &r.log
	if r.stdin, err = r.cmd.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if r.stdout, err = r.cmd.StdoutPipe(); err != nil {
		t.Fatal(err)
	}
	if err := r.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = r.cmd.Wait()
		if t.Failed() {
			t.Logf("npiperelay %s (%v, %v) logged:\n%s", strings.Join(args, " "), r.cmd.ProcessState, ctx.Err(), r.log.String())
		}
	})
	return r
}

// waitLog waits until npiperelay has logged the text.
func (r *relay) waitLog(text string) {
	r.t.Helper()
	for !strings.Contains(r.log.String(), text) {
		if r.ctx.Err() != nil {
			r.t.Fatalf("npiperelay did not log %q", text)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitPoll gives npiperelay time to fail more often with -p than -l allows,
// before the test lets it succeed.
func (r *relay) waitPoll() {
	r.t.Helper()
	r.waitLog("connecting to")
	time.Sleep(time.Duration(cPOLL_ATTEMPTS+2) * cPOLL_TIMEOUT)
}

// expectExit waits for npiperelay to close stdout without writing more to it,
// and to exit with the given code.
func (r *relay) expectExit(code int) {
	r.t.Helper()
	expectAll(r.t, r.stdout, "")
	_ = r.cmd.Wait()
	if r.ctx.Err() != nil {
		r.t.Fatal("npiperelay did not exit")
	}
	if got := r.cmd.ProcessState.ExitCode(); got != code {
		r.t.Fatalf("npiperelay exited with code %d, want %d", got, code)
	}
}

// expectError waits for npiperelay to fail, and checks that it logs the text.
func (r *relay) expectError(text string) {
	r.t.Helper()
	r.expectExit(1)
	if !strings.Contains(r.log.String(), text) {
		r.t.Errorf("npiperelay did not log %q", text)
	}
}

// expectEcho sends data through npiperelay to conn, which sends it back and then
// closes. The data must arrive unchanged, and npiperelay must exit.
func (r *relay) expectEcho(conn io.ReadWriteCloser) {
	r.t.Helper()
	r.waitLog(" connected\n")
	data := make([]byte, 1<<20)
	_, _ = rand.Read(data)
	go func() { _, _ = r.stdin.Write(data) }()
	go func() {
		_, _ = io.CopyN(conn, conn, int64(len(data)))
		_ = conn.Close()
	}()
	got := make([]byte, len(data))
	if n, err := io.ReadFull(r.stdout, got); err != nil {
		r.t.Fatalf("got %d of %d bytes back: %v", n, len(data), err)
	}
	if !bytes.Equal(got, data) {
		r.t.Fatal("the data changed on the way")
	}
	r.expectExit(0)
}

// expectNoNonce checks that npiperelay did not log the nonce, since it is what
// clients use to authenticate to the agent.
func (r *relay) expectNoNonce() {
	r.t.Helper()
	log := strings.ToLower(r.log.String())
	for _, format := range []string{"%s", "%x", "% x", "%d"} {
		if strings.Contains(log, strings.Trim(fmt.Sprintf(format, []byte(nonceText)), "[]")) {
			r.t.Errorf("npiperelay logged the nonce as %s", format)
		}
	}
}

func send(t *testing.T, w io.Writer, data string) {
	t.Helper()
	if _, err := io.WriteString(w, data); err != nil {
		t.Fatalf("sending %q failed: %v", data, err)
	}
}

func expect(t *testing.T, r io.Reader, want string) {
	t.Helper()
	got := make([]byte, len(want))
	if n, err := io.ReadFull(r, got); err != nil || string(got) != want {
		t.Fatalf("got %q (error: %v), want %q", got[:n], err, want)
	}
}

// expectAll checks that want is all there is to read before EOF.
func expectAll(t *testing.T, r io.Reader, want string) {
	t.Helper()
	got, err := io.ReadAll(io.LimitReader(r, int64(len(want)+100)))
	if err != nil || string(got) != want {
		t.Fatalf("got %q (error: %v), want %q and then EOF", got, err, want)
	}
}

// pipePath returns the path of the test's named pipe.
func pipePath(t *testing.T) string {
	return fmt.Sprintf("//./pipe/npiperelay-%d-%s", os.Getpid(), strings.ReplaceAll(t.Name(), "/", "-"))
}

// listenPipe creates an instance of the test's named pipe, for one client. It
// can be used once the client has connected, without calling ConnectNamedPipe.
func listenPipe(t *testing.T, mode uint32) *os.File {
	t.Helper()
	name, err := windows.UTF16PtrFromString(filepath.FromSlash(pipePath(t)))
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED,
		mode, windows.PIPE_UNLIMITED_INSTANCES, 4096, 4096, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn := os.NewFile(uintptr(h), "pipe")
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(testTimeout)); err != nil {
		t.Fatal(err)
	}
	return conn
}

// startPipeRelay starts npiperelay with the given flags, and returns it with the
// server's end of the pipe that it has connected to.
func startPipeRelay(t *testing.T, mode uint32, flags ...string) (*relay, *os.File) {
	t.Helper()
	conn := listenPipe(t, mode)
	r := startRelay(t, append(flags, pipePath(t))...)
	r.waitLog(" connected\n")
	return r, conn
}

// connectOtherClient connects a client to the only instance of the pipe.
func connectOtherClient(t *testing.T) {
	t.Helper()
	listenPipe(t, windows.PIPE_TYPE_BYTE)
	client, err := os.OpenFile(pipePath(t), os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
}

// The nonce of the fake gpg-agent. The line break and binary bytes in it must not
// confuse npiperelay, and the text must not end up in the log.
const (
	nonce     = "\n\r\x00\xff" + nonceText
	nonceText = "secret-nonce"
)

// socketPath returns a path for an Assuan socket file.
func socketPath(t *testing.T) string {
	return filepath.Join(t.TempDir(), "S.gpg-agent")
}

// listenAgent starts a fake gpg-agent without a socket file, and returns its
// listener and TCP port.
func listenAgent(t *testing.T) (*net.TCPListener, int) {
	t.Helper()
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, l.Addr().(*net.TCPAddr).Port
}

// startAgent starts a fake gpg-agent with the given socket file.
func startAgent(t *testing.T, path string) *net.TCPListener {
	t.Helper()
	l, port := listenAgent(t)
	writeSocketFile(t, path, port, nonce)
	return l
}

// acceptAgent waits for npiperelay to connect to the fake gpg-agent, and checks
// that it sends the nonce first.
func acceptAgent(t *testing.T, l *net.TCPListener) *net.TCPConn {
	t.Helper()
	deadline := time.Now().Add(testTimeout)
	if err := l.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	conn, err := l.AcceptTCP()
	if err != nil {
		t.Fatal("npiperelay did not connect to the agent:", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	expect(t, conn, nonce)
	return conn
}

// startAssuanRelay is startPipeRelay for a fake gpg-agent.
func startAssuanRelay(t *testing.T, flags ...string) (*relay, *net.TCPConn) {
	t.Helper()
	path := socketPath(t)
	l := startAgent(t, path)
	r := startRelay(t, append(flags, "-a", path)...)
	return r, acceptAgent(t, l)
}

// stoppedAgent writes the socket file of a gpg-agent that no longer runs, and
// returns its port. A socket is bound to the port, so that nothing else can use
// it, but does not listen, so that connections are refused.
func stoppedAgent(t *testing.T, path string) int {
	t.Helper()
	s, err := windows.Socket(windows.AF_INET, windows.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.Closesocket(s) })
	if err := windows.Bind(s, &windows.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	sa, err := windows.Getsockname(s)
	if err != nil {
		t.Fatal(err)
	}
	port := sa.(*windows.SockaddrInet4).Port
	writeSocketFile(t, path, port, "another-nonce...")
	return port
}

// socketFile returns the content of an Assuan socket file.
func socketFile(port int, nonce string) string {
	return fmt.Sprintf("%d\n%s", port, nonce)
}

func writeSocketFile(t *testing.T, path string, port int, nonce string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(socketFile(port, nonce)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// openFile opens or creates a file, and lets others only read it until it is
// closed. The functions in the os package would also let them write.
func openFile(t *testing.T, path string, access uint32) *os.File {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, access, windows.FILE_SHARE_READ, nil, windows.OPEN_ALWAYS, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(h), path)
	t.Cleanup(func() { _ = f.Close() })
	return f
}
