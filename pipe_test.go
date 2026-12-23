package main

import (
	"errors"
	"io"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestUsage(t *testing.T) {
	t.Parallel()
	startRelay(t).expectError("usage:")
}

func TestPipeRelay(t *testing.T) {
	t.Parallel()
	for name, mode := range map[string]uint32{
		"byte":    windows.PIPE_TYPE_BYTE,
		"message": windows.PIPE_TYPE_MESSAGE,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, conn := startPipeRelay(t, mode)
			r.expectEcho(conn)
		})
	}
}

// Without -ei and -s, the server does not notice EOF on stdin, and its output is
// still relayed.
func TestPipeStdinEOF(t *testing.T) {
	t.Parallel()
	r, conn := startPipeRelay(t, windows.PIPE_TYPE_MESSAGE)
	send(t, r.stdin, "request")
	_ = r.stdin.Close()
	expect(t, conn, "request")
	r.waitLog("copy from stdin to pipe finished")
	if err := conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if n, err := conn.Read(make([]byte, 1)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("got %d bytes (error: %v), want nothing", n, err)
	}
	send(t, conn, "response")
	expect(t, r.stdout, "response")
	_ = conn.Close()
	r.expectExit(0)
}

// With -ei, npiperelay exits on EOF on stdin, also when the pipe is still open.
func TestPipeStdinEOFExit(t *testing.T) {
	t.Parallel()
	r, conn := startPipeRelay(t, windows.PIPE_TYPE_BYTE, "-ei")
	send(t, r.stdin, "request")
	_ = r.stdin.Close()
	r.expectExit(0)
	expectAll(t, conn, "request")
}

// With -s, EOF on stdin is passed on as an empty message, and the server can
// still respond after it. Docker reads in byte mode, where the empty message is
// lost if it is sent before the server has read the data.
func TestPipeStdinEOFMessage(t *testing.T) {
	t.Parallel()
	r, conn := startPipeRelay(t, windows.PIPE_TYPE_MESSAGE, "-s")
	send(t, r.stdin, "request")
	_ = r.stdin.Close()
	r.waitLog("copy from stdin to pipe finished")
	time.Sleep(100 * time.Millisecond)
	expectAll(t, conn, "request")
	send(t, conn, "response")
	_ = conn.Close()
	expect(t, r.stdout, "response")
	r.expectExit(0)
}

// With -ep, npiperelay exits on EOF from the pipe, also when the pipe and stdin
// are still open.
func TestPipeEOFExit(t *testing.T) {
	t.Parallel()
	r, conn := startPipeRelay(t, windows.PIPE_TYPE_MESSAGE, "-ep")
	send(t, conn, "response")
	expect(t, r.stdout, "response")
	send(t, conn, "")
	r.expectExit(0)
}

// Without -ep, input is still relayed after EOF from the pipe, until EOF on
// stdin. If the server writes more anyway, npiperelay must discard it rather than
// use a full CPU core.
func TestPipeEOF(t *testing.T) {
	t.Parallel()
	r, conn := startPipeRelay(t, windows.PIPE_TYPE_MESSAGE)
	send(t, conn, "response")
	expect(t, r.stdout, "response")
	send(t, conn, "")
	expectAll(t, r.stdout, "")
	send(t, conn, "more")
	time.Sleep(time.Second)
	send(t, conn, "") // Must not make a difference
	time.Sleep(100 * time.Millisecond)
	send(t, r.stdin, "request")
	expect(t, conn, "request")
	_ = r.stdin.Close()
	r.expectExit(0)
	if cpu := r.cmd.ProcessState.UserTime() + r.cmd.ProcessState.SystemTime(); cpu > time.Second/2 {
		t.Errorf("npiperelay used %v of CPU time in the second it was idle", cpu)
	}
}

// After EOF from the pipe, npiperelay exits on EOF on stdin. With -s, it must not
// wait for a server that keeps the pipe open but doesn't read the input.
func TestPipeEOFUnreadInput(t *testing.T) {
	t.Parallel()
	r, conn := startPipeRelay(t, windows.PIPE_TYPE_MESSAGE, "-s")
	send(t, conn, "")
	expectAll(t, r.stdout, "")
	send(t, r.stdin, "unread")
	_ = r.stdin.Close()
	r.expectExit(0)
}

// The server can end the session by closing the pipe or by disconnecting the
// client, also after EOF, and npiperelay must then exit although stdin is open.
func TestPipeClosed(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ eof, disconnect bool }{
		"closed":                 {false, false},
		"closed after EOF":       {true, false},
		"disconnected":           {false, true},
		"disconnected after EOF": {true, true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r, conn := startPipeRelay(t, windows.PIPE_TYPE_MESSAGE)
			if tt.eof {
				send(t, conn, "")
				expectAll(t, r.stdout, "")
				send(t, conn, "") // Must not make a difference
			}
			if tt.disconnect {
				if err := windows.DisconnectNamedPipe(windows.Handle(conn.Fd())); err != nil {
					t.Fatal(err)
				}
			} else {
				_ = conn.Close()
			}
			r.expectExit(0)
		})
	}
}

// The server can answer and close the pipe while the client is still sending, for
// example when it rejects a request. The client must still get the whole answer,
// and notice that nothing reads the rest of its input. The answer is larger than
// the buffer of stdout, so npiperelay is still relaying it at that point.
func TestPipeClosedWhileSending(t *testing.T) {
	t.Parallel()
	r, conn := startPipeRelay(t, windows.PIPE_TYPE_BYTE)
	answer := make([]byte, 16<<10)
	if _, err := conn.Write(answer); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if _, err := r.stdin.Write(make([]byte, 1<<20)); err == nil {
		t.Error("npiperelay read all input, although the pipe was closed")
	}
	if n, err := io.ReadFull(r.stdout, answer); err != nil {
		t.Fatalf("got %d of %d bytes: %v", n, len(answer), err)
	}
	r.expectExit(0)
}

func TestPipeMissing(t *testing.T) {
	t.Parallel()
	startRelay(t, pipePath(t)).expectError(windows.ERROR_FILE_NOT_FOUND.Error())
}

func TestPipePoll(t *testing.T) {
	t.Parallel()
	r := startRelay(t, "-p", pipePath(t))
	r.waitPoll()
	r.expectEcho(listenPipe(t, windows.PIPE_TYPE_BYTE))
}

// A busy pipe is retried without -p too, until the server creates its next
// instance.
func TestPipeBusy(t *testing.T) {
	t.Parallel()
	connectOtherClient(t)
	r := startRelay(t, pipePath(t))
	r.waitLog("all pipe instances are busy")
	r.expectEcho(listenPipe(t, windows.PIPE_TYPE_BYTE))
}

// Without -p, npiperelay gives up when the pipe stays busy.
func TestPipeStaysBusy(t *testing.T) {
	t.Parallel()
	connectOtherClient(t)
	startRelay(t, pipePath(t)).expectError(windows.ERROR_PIPE_BUSY.Error())
}

// With -p, npiperelay keeps trying when the pipe stays busy.
func TestPipeBusyPoll(t *testing.T) {
	t.Parallel()
	connectOtherClient(t)
	r := startRelay(t, "-p", pipePath(t))
	r.waitLog("all pipe instances are busy")
	time.Sleep(2 * cBUSY_ATTEMPTS * cBUSY_TIMEOUT)
	r.expectEcho(listenPipe(t, windows.PIPE_TYPE_BYTE))
}

// Without -a, a file such as an Assuan socket file is refused.
func TestRegularFile(t *testing.T) {
	t.Parallel()
	path := socketPath(t)
	startAgent(t, path)
	startRelay(t, path).expectError("use -a")
}

// With -l, npiperelay gives up polling after a number of attempts.
func TestPollLimit(t *testing.T) {
	t.Parallel()
	stopped := socketPath(t)
	stoppedAgent(t, stopped)
	atLeast := time.Duration(cPOLL_ATTEMPTS) * cPOLL_TIMEOUT * 9 / 10 // Timers are not exact
	for name, tt := range map[string]struct {
		args []string
		want string
	}{
		"missing pipe":        {[]string{"-p", "-l", pipePath(t)}, windows.ERROR_FILE_NOT_FOUND.Error()},
		"missing socket file": {[]string{"-a", "-p", "-l", socketPath(t)}, windows.ERROR_FILE_NOT_FOUND.Error()},
		"stopped agent":       {[]string{"-a", "-p", "-l", stopped}, "connect to port "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			startRelay(t, tt.args...).expectError(tt.want)
			if elapsed := time.Since(start); elapsed < atLeast {
				t.Errorf("npiperelay gave up after %v, want at least %v", elapsed, atLeast)
			}
		})
	}
}
