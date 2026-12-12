// Command geminus talks to agents on other computers.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/SIDECHANNEL1/geminus/internal/chat"
	"github.com/SIDECHANNEL1/geminus/internal/p2p"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "p2p" {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		os.Exit(p2p.RunCLI(ctx, os.Args[2:], os.Stdout, os.Stderr))
	}
	os.Exit(chat.Run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
