// rewindd is the vault: it keeps Rewind's stores as a user of its own, so
// the agent's user cannot change or delete the record.
//
//	rewindd -root /var/lib/rewind -socket /var/run/rewind/vault.sock
//
// Run it as a dedicated user that owns -root (mode 700); point recorders
// at the socket. See the vault package for what the socket allows.
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"

	"github.com/Vasant18/rewind/internal/buildinfo"
	"github.com/Vasant18/rewind/vault"
)

func main() {
	root := flag.String("root", "/var/lib/rewind", "the directory the stores live in, owned by this user, mode 700")
	socket := flag.String("socket", "/var/run/rewind/vault.sock", "where recorders connect")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println(buildinfo.String("rewindd"))
		return
	}
	if err := run(*root, *socket); err != nil {
		fmt.Fprintln(os.Stderr, "rewindd:", err)
		os.Exit(1)
	}
}

func run(root, socket string) error {
	if os.Geteuid() == 0 {
		return fmt.Errorf("run as a user of its own, not root: one that owns %s and nothing else", root)
	}
	logger := log.New(os.Stderr, "rewindd: ", log.LstdFlags)
	srv, err := vault.NewServer(root, logger)
	if err != nil {
		return err
	}
	defer srv.Close()
	os.Remove(socket) // left over from a vault that did not shut down
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	// Anyone may connect, the agent's user included; what a connection may
	// do is up to the vault, not the socket.
	if err := os.Chmod(socket, 0o666); err != nil {
		return err
	}
	go func() {
		ch := make(chan os.Signal, 1)
		signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
		<-ch
		l.Close()
	}()
	logger.Printf("serving %s on %s", root, socket)
	return srv.Serve(l)
}
