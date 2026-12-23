package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

// The agent closes the connection when the session is over, and npiperelay must
// then exit although stdin is still open.
func TestAssuanRelay(t *testing.T) {
	t.Parallel()
	r, conn := startAssuanRelay(t)
	r.expectEcho(conn)
	r.expectNoNonce()
}

// The agent must see EOF on stdin, or both sides wait for each other.
func TestAssuanStdinEOF(t *testing.T) {
	t.Parallel()
	r, conn := startAssuanRelay(t)
	send(t, r.stdin, "request")
	_ = r.stdin.Close()
	expectAll(t, conn, "request")
	send(t, conn, "response")
	_ = conn.Close()
	expect(t, r.stdout, "response")
	r.expectExit(0)
}

// With -ei, npiperelay exits on EOF on stdin. The agent can still read the input,
// unless it writes to the closed connection first.
func TestAssuanStdinEOFExit(t *testing.T) {
	t.Parallel()
	r, conn := startAssuanRelay(t, "-ei")
	send(t, r.stdin, "request")
	_ = r.stdin.Close()
	r.expectExit(0)
	expectAll(t, conn, "request")
}

// Another npiperelay that is reading the socket file must not get in the way.
func TestAssuanSocketFileInUse(t *testing.T) {
	t.Parallel()
	path := socketPath(t)
	l := startAgent(t, path)
	openFile(t, path, windows.GENERIC_READ)
	r := startRelay(t, "-a", path)
	r.expectEcho(acceptAgent(t, l))
}

func TestAssuanInvalidSocketFile(t *testing.T) {
	t.Parallel()
	for name, tt := range map[string]struct{ content, want string }{
		"empty":             {"", "read: "},
		"no line break":     {"12345" + nonceText, "invalid Assuan socket file"},
		"port not a number": {nonceText + "\n" + nonce, "invalid Assuan socket file"},
		"nonce too short":   {"12345\n" + nonceText, "invalid Assuan socket file"},
		"nonce too long":    {"12345\n" + nonce + "!", "invalid Assuan socket file"},
		"port too high":     {"123456\n" + nonce, "connect to port 123456: "},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			path := socketPath(t)
			if err := os.WriteFile(path, []byte(tt.content), 0o600); err != nil {
				t.Fatal(err)
			}
			r := startRelay(t, "-a", path)
			r.expectError(tt.want)
			r.expectNoNonce()
		})
	}
}

func TestAssuanRefused(t *testing.T) {
	t.Parallel()
	path := socketPath(t)
	port := stoppedAgent(t, path)
	startRelay(t, "-a", path).expectError(fmt.Sprintf("connect to port %d: ", port))
}

// A restarted agent has a new port and nonce, so the socket file must be read
// again for each attempt.
func TestAssuanPollRestartedAgent(t *testing.T) {
	t.Parallel()
	path := socketPath(t)
	port := stoppedAgent(t, path)
	r := startRelay(t, "-a", "-p", path)
	r.waitLog(fmt.Sprintf("Port: %d", port))
	l := startAgent(t, path)
	r.expectEcho(acceptAgent(t, l))
}

// GnuPG creates the directory of its socket files on first use.
func TestAssuanPollMissingDirectory(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "gnupg", "S.gpg-agent")
	r := startRelay(t, "-a", "-p", path)
	r.waitPoll()
	if err := os.Mkdir(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	l := startAgent(t, path)
	r.expectEcho(acceptAgent(t, l))
}

// gpg-agent creates the socket file before it writes the port and nonce to it.
// It lets others read the empty file, but npiperelay must wait for the content.
func TestAssuanPollStartingAgent(t *testing.T) {
	t.Parallel()
	l, port := listenAgent(t)
	path := socketPath(t)
	f := openFile(t, path, windows.GENERIC_WRITE)
	r := startRelay(t, "-a", "-p", path)
	r.waitPoll()
	send(t, f, socketFile(port, nonce))
	_ = f.Close()
	r.expectEcho(acceptAgent(t, l))
}
