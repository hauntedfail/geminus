// Command geminised runs the standalone pure-Go P2P Privacy daemon and relay.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/SIDECHANNEL1/geminus/internal/p2p"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(p2p.RunCLI(ctx, os.Args[1:], os.Stdout, os.Stderr))
}
