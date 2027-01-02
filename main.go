// Command agd is a graphical debugger that runs in the browser.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

const usage = `usage: agd start [-no-browser] [folder]

Serves the folder (default: the current one) and opens it in Firefox.
`

func main() {
	if len(os.Args) < 2 || os.Args[1] != "start" {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err := start(os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "agd:", err)
		os.Exit(1)
	}
}

func start(args []string) error {
	flags := flag.NewFlagSet("start", flag.ExitOnError)
	flags.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	noBrowser := flags.Bool("no-browser", false, "print the URL without opening Firefox")
	flags.Parse(args)
	if flags.NArg() > 1 {
		return errors.New("start takes at most one folder")
	}

	folder := "."
	if flags.NArg() == 1 {
		folder = flags.Arg(0)
	}
	folder, err := filepath.Abs(folder)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer root.Close()

	dbg, err := newDebugger(folder, "codelldb")
	if err != nil {
		return err
	}
	if message := dbg.finishUse(); message != "" {
		fmt.Fprintln(os.Stderr, "agd:", message)
		dbg.update(func(st *debugState) { st.Message = message })
	}
	if _, err := exec.LookPath("codelldb"); err != nil {
		fmt.Fprintln(os.Stderr, "agd: codelldb is not on the PATH, so programs can't be debugged")
	}

	// Port 0 makes the kernel pick a free port. Loopback only: the server
	// hands out source files.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	url := "http://" + listener.Addr().String() + "/"
	fmt.Printf("agd: serving %s at %s (Ctrl+C to stop)\n", folder, url)

	if !*noBrowser {
		if err := openFirefox(url); err != nil {
			fmt.Fprintf(os.Stderr, "agd: could not start Firefox (%v), open the URL yourself\n", err)
		}
	}

	server := &http.Server{
		Handler:           newHandler(root, dbg, filepath.Base(folder), listener.Addr().String()),
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Stop the debugged program before exiting, so it isn't left running.
	interrupted, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err = <-served:
	case <-interrupted.Done():
		err = nil
	}
	dbg.stop()
	dbg.writing.Lock() // for good, so that no change of the files is cut off
	dbg.navigator.stop()
	return err
}

// openFirefox runs Firefox in its own session, so Ctrl+C on agd doesn't also
// close a browser that agd happened to launch.
func openFirefox(url string) error {
	cmd := exec.Command("firefox", url)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}
