// Package p2p implements Layer 1 pluggable outer bearers (Direct UDP with
// Briar/Bramble BTP rotating ephemeral demux tags and Silent Drop, TLS 1.3/WSS
// zero-ID stateless 1-hop and 2-hop blind relays, and Tier 2 Tor v3 SOCKS5)
// plus the Layer 1+2+3 P2P session runtime. Zero third-party dependencies.
package p2p

import (
	"context"
	"errors"
)

const (
	// MaxWireFrameBytes bounds any single Layer 2 frame accepted over a bearer.
	MaxWireFrameBytes = 1 << 20 // 1 MiB
)

var (
	ErrClosed         = errors.New("p2p: bearer closed")
	ErrBearerFailed   = errors.New("p2p: bearer transport failed")
	ErrOversizedFrame = errors.New("p2p: frame exceeds maximum allowed size")
)

// FrameConn is the transport-agnostic Layer 1 bearer contract shared by
// Tier 1 (Direct UDP, 1-Hop/2-Hop WSS Blind Relay) and Tier 2 (Tor v3 SOCKS5).
type FrameConn interface {
	SendFrame(ctx context.Context, frame []byte) error
	RecvFrame(ctx context.Context) ([]byte, error)
	Close() error
	Kind() string
}
