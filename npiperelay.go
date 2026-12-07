// Package main contains the npiperelay application
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"runtime"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

// How long to sleep between failures while polling
const (
	cSECURITY_SQOS_PRESENT = 0x100000               //nolint:revive // Don't include revive when running golangci-lint to stop complain about use of underscores in Go names
	cSECURITY_ANONYMOUS    = 0                      //nolint:revive // Don't include revive when running golangci-lint to stop complain about use of underscores in Go names
	cPOLL_TIMEOUT          = 200 * time.Millisecond //nolint:revive // Don't include revive when running golangci-lint to stop complain about use of underscores in Go names
	cPOLL_ATTEMPTS         = 300                    //nolint:revive // Don't include revive when running golangci-lint to stop complain about use of underscores in Go names
	cBUSY_TIMEOUT          = 10 * time.Millisecond  //nolint:revive // Don't include revive when running golangci-lint to stop complain about use of underscores in Go names
	cBUSY_ATTEMPTS         = 200                    //nolint:revive // Don't include revive when running golangci-lint to stop complain about use of underscores in Go names
)

var (
	poll            = flag.Bool("p", false, "poll every 200ms until the the named pipe exists and is not busy")
	limit           = flag.Bool("l", false, "when polling do not poll indefinitely, fail after 300 attempts")
	closeWrite      = flag.Bool("s", false, "send a 0-byte message to the pipe after EOF on stdin")
	closeOnEOF      = flag.Bool("ep", false, "terminate on EOF reading from the pipe, even if there is more data to write")
	closeOnStdinEOF = flag.Bool("ei", false, "terminate on EOF reading from stdin, even if there is more data to write")
	runInBackground = flag.Bool("bg", false, "hide console window and run in background")
	assuan          = flag.Bool("a", false, "treat the target as an Assuan file socket (used by GnuPG)")
	verbose         = flag.Bool("v", false, "verbose output on stderr")

	version = "0.0.0-dev" // Replaced with value from ldflag in build by GoReleaser: Current Git tag with the v prefix stripped
	commit  = "unknown"   // Replaced with value from ldflag in build by GoReleaser: Current git commit SHA
	date    = "unknown"   // Replaced with value from ldflag in build by GoReleaser: Date according RFC3339
	builtBy = "unknown"   // Replaced with value from ldflag in build by GoReleaser
)

func hideConsole() error {
	getConsoleWindow := windows.NewLazySystemDLL("kernel32.dll").NewProc("GetConsoleWindow")
	if err := getConsoleWindow.Find(); err != nil {
		return err
	}
	showWindow := windows.NewLazySystemDLL("user32.dll").NewProc("ShowWindow")
	if err := showWindow.Find(); err != nil {
		return err
	}
	hwnd, _, _ := getConsoleWindow.Call()
	if hwnd == 0 {
		return errors.New("no console associated")
	}
	iret, _, _ := showWindow.Call(hwnd, 0) // SW_HIDE (0): Hides the window and activates another window.
	if uint32(iret) == 0 {
		return errors.New("console window is already hidden")
	}
	return nil
}

func dialPipe(p string, access uint32, share uint32, poll bool, limit bool) (*overlappedFile, error) {
	p16, err := windows.UTF16FromString(p)
	if err != nil {
		return nil, err
	}
	for attempts, busyAttempts := 0, 0; ; {
		h, err := windows.CreateFile(&p16[0], access, share, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OVERLAPPED|cSECURITY_SQOS_PRESENT|cSECURITY_ANONYMOUS, 0)
		if err == nil {
			return newOverlappedFile(h), nil
		}
		// A busy pipe is transient, also without polling: all server instances
		// are momentarily taken, typically by concurrent clients connecting
		// before the server has created its next instance. Retry quickly a
		// bounded number of times first; with -p, polling takes over after that.
		if err == windows.ERROR_PIPE_BUSY && busyAttempts < cBUSY_ATTEMPTS {
			if *verbose && busyAttempts == 0 {
				log.Println("all pipe instances are busy, retrying")
			}
			busyAttempts++
			time.Sleep(cBUSY_TIMEOUT)
			continue
		}
		if poll && attempts < cPOLL_ATTEMPTS && (err == windows.ERROR_FILE_NOT_FOUND || err == windows.ERROR_PIPE_BUSY || err == windows.ERROR_SHARING_VIOLATION) {
			if limit {
				attempts++
			}
			time.Sleep(cPOLL_TIMEOUT)
			continue
		}
		return nil, &os.PathError{Path: p, Op: "open", Err: err}
	}
}

func dialPort(p int, _ bool) (*overlappedFile, error) {
	if p < 0 || p > 65535 {
		return nil, errors.New("invalid port value")
	}

	h, err := windows.Socket(windows.AF_INET, windows.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}

	// Create a SockaddrInet4 for connecting to
	sa := &windows.SockaddrInet4{Addr: [4]byte{0x7F, 0x00, 0x00, 0x01}, Port: p}

	// Bind to a randomly assigned local port
	err = windows.Bind(h, &windows.SockaddrInet4{})
	if err != nil {
		_ = windows.Closesocket(h)
		return nil, err
	}

	// Wrap our socket up to be properly handled
	conn := newOverlappedFile(h)

	// Connect to the Assuan TCP port using overlapped ConnectEx operation
	_, err = conn.asyncIo(func(h windows.Handle, _ *uint32, o *windows.Overlapped) error {
		return windows.ConnectEx(h, sa, nil, 0, nil, o)
	})
	if err != nil {
		_ = windows.Closesocket(h)
		for _, e := range conn.e {
			_ = windows.Close(e)
		}
		return nil, err
	}

	return conn, nil
}

// LibAssaun file socket: Attempt to read contents of the target file and connect to a TCP port
func dialAssuan(p string, poll bool, limit bool) (*overlappedFile, error) {
	lastPort := -1
	for attempts := 0; ; {
		pipeConn, err := dialPipe(p, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_DELETE, poll, limit)
		if err != nil {
			return nil, err
		}

		var port int
		var nonce [16]byte

		reader := bufio.NewReader(pipeConn)

		// Read the target port number from the first line
		tmp, _, err := reader.ReadLine()
		if err == nil {
			port, err = strconv.Atoi(string(tmp))
		}
		if err != nil {
			return nil, err
		}

		// Read the rest of the nonce from the file
		n, err := reader.Read(nonce[:])
		if err != nil {
			return nil, err
		}

		if n != 16 {
			err = fmt.Errorf("Read incorrect number of bytes for nonce. Expected 16, got %d", n)
			return nil, err
		}

		if *verbose && port != lastPort {
			log.Printf("Port: %d", port)
			lastPort = port
		}

		err = pipeConn.Close()
		if err != nil {
			return nil, err
		}

		// Try to connect to the Assuan TCP socket hosted on localhost
		conn, err := dialPort(port, poll)

		if poll && attempts < cPOLL_ATTEMPTS && (err == windows.WSAETIMEDOUT || err == windows.WSAECONNREFUSED || err == windows.WSAENETUNREACH || err == windows.WSAEHOSTUNREACH ||
			err == windows.ERROR_SEM_TIMEOUT || err == windows.ERROR_CONNECTION_REFUSED || err == windows.ERROR_NETWORK_UNREACHABLE || err == windows.ERROR_HOST_UNREACHABLE) {
			if limit {
				attempts++
			}
			time.Sleep(cPOLL_TIMEOUT)
			continue
		}

		if err != nil {
			err = os.NewSyscallError("ConnectEx", err)
			return nil, err
		}

		_, err = conn.Write(nonce[:])
		if err != nil {
			return nil, err
		}

		return conn, nil
	}
}

func main() {
	flag.Usage = func() {
		// Custom usage message (default documented here: https://pkg.go.dev/flag#pkg-variables)
		if _, err := fmt.Fprintf(flag.CommandLine.Output(),
			"npiperelay v%s\n"+
				"  commit %s\n"+
				"  build date %s\n"+
				"  built by %s\n"+
				"  built with %s\n"+
				"\nusage:\n",
			version, commit, date, builtBy, runtime.Version()); err != nil {
			log.Fatalln(err)
		}
		flag.PrintDefaults()
	}
	flag.Parse()
	args := flag.Args()
	if len(args) != 1 {
		flag.Usage()
		os.Exit(1)
	}

	if *runInBackground {
		if err := hideConsole(); err != nil {
			log.Println("hide console window to run in background failed:", err)
		}
	}

	if *verbose {
		log.Println("connecting to", args[0])
	}

	var conn *overlappedFile
	var err error

	if !*assuan {
		conn, err = dialPipe(args[0], windows.GENERIC_READ|windows.GENERIC_WRITE, 0, *poll, *limit)
	} else {
		conn, err = dialAssuan(args[0], *poll, *limit)
	}
	if err != nil {
		log.Fatalln(err)
	}

	if *verbose {
		log.Println("connected")
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		if _, err := io.Copy(conn, os.Stdin); err != nil {
			log.Fatalln("copy from stdin to pipe failed:", err)
		}

		if *verbose {
			log.Println("copy from stdin to pipe finished")
		}

		if *closeOnStdinEOF {
			os.Exit(0)
		}

		if *closeWrite {
			// A zero-byte write on a message pipe indicates that no more data is coming.
			if _, err := conn.Write(nil); err != nil {
				log.Println("sending 0-byte message to the pipe after EOF on stdin failed:", err)
			}
		}
		if err := os.Stdin.Close(); err != nil {
			log.Println("closing stdin failed:", err)
		}
		wg.Done()
	}()

	_, err = io.Copy(os.Stdout, conn)
	if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) {
		// The named pipe is closed and there is no more data to read. Since
		// named pipes are not bidirectional, there is no way for the other side
		// of the pipe to get more data, so do not wait for the stdin copy to
		// finish.
		if *verbose {
			log.Println("copy from pipe to stdout finished: pipe closed")
		}
		os.Exit(0)
	}

	if err != nil {
		log.Fatalln("copy from pipe to stdout failed:", err)
	}

	if *verbose {
		log.Println("copy from pipe to stdout finished")
	}

	if !*closeOnEOF && !*assuan {
		if err := os.Stdout.Close(); err != nil {
			log.Println("closing stdout failed:", err)
		}

		// Keep reading until the pipe is closed or the copy from stdin finishes.
		go func() {
			for {
				_, err := io.Copy(io.Discard, conn)
				if errors.Is(err, windows.ERROR_BROKEN_PIPE) || errors.Is(err, windows.ERROR_PIPE_NOT_CONNECTED) {
					if *verbose {
						log.Println("pipe closed")
					}
					os.Exit(0)
				} else if err != nil {
					log.Fatalln("pipe error:", err)
				}
			}
		}()

		wg.Wait()
	}
}
