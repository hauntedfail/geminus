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
