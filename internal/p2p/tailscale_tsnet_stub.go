//go:build notsnet

package p2p

import (
	"context"
	"fmt"
)

func tsnetAvailable() bool { return false }

func dialTailscaleTSNet(_ context.Context, _ TransportSpec) (FrameConn, error) {
	return nil, fmt.Errorf("%w: embedded tsnet is disabled in this -tags notsnet build (use mode=system or standard release binary)", ErrInvalidTransport)
}

func listenTailscaleTSNet(_ context.Context, _ TransportSpec) (Listener, error) {
	return nil, fmt.Errorf("%w: embedded tsnet is disabled in this -tags notsnet build (use mode=system or standard release binary)", ErrInvalidTransport)
}

// SetTSNetUserLogSink is a no-op when built with -tags notsnet.
func SetTSNetUserLogSink(_ func(string)) func() {
	return func() {}
}

// CloseTSNetClients is a no-op when built with -tags notsnet.
func CloseTSNetClients() error {
	return nil
}
