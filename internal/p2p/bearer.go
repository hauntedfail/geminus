// Package p2p implements Layer 1 pluggable outer bearers (Direct UDP with
// Briar/Bramble BTP rotating ephemeral demux tags and Silent Drop, TLS 1.3/WSS
// zero-ID stateless 1-hop and 2-hop blind relays, Tier 2 Tor v3 SOCKS5, and
// extensible drivers via Registry) plus the Layer 1+2+3 P2P session runtime.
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
	// ErrPromptNotSent wraps transport failures that happened before the initial
	// PromptEnvelope left the local bearer, allowing fail-closed callers to
	// reconnect and transmit without risking duplicate remote execution.
	ErrPromptNotSent = errors.New("p2p: prompt not sent")
)

// CloseReporter is optionally implemented by FrameConn bearers that track
// closed state synchronously (e.g. background readLoop detecting idle EOF).
type CloseReporter interface {
	IsClosed() bool
}

// IsBearerClosed reports whether bearer is nil or has already closed.
func IsBearerClosed(b FrameConn) bool {
	if b == nil {
		return true
	}
	if cr, ok := b.(CloseReporter); ok {
		return cr.IsClosed()
	}
	return false
}

// FrameConn is the transport-agnostic Layer 1 bearer contract shared by
// Tier 1 and Tier 2 transports.
type FrameConn interface {
	SendFrame(ctx context.Context, frame []byte) error
	RecvFrame(ctx context.Context) ([]byte, error)
	Close() error
	Kind() string
}

// StaleFrameTolerant is optionally implemented by shared or queued bearers
// (such as blind WSS relays or Nostr multi-relay pools) whose receive stream
// may still contain frames from an earlier session during Noise_IK handshake.
type StaleFrameTolerant interface {
	ToleratesStaleFrames() bool
}

// DatagramSessionBearer is optionally implemented by connectionless datagram
// bearers (such as direct UDP with rotating BTP tags) that defer peer-address
// commitment until cryptographic verification and promote session tags after
// Noise_IK completion.
type DatagramSessionBearer interface {
	RecvFrameWithSource(ctx context.Context) (frame []byte, src any, err error)
	CommitSource(src any)
	ResetHandshakeTags()
	PrepareSessionRecvTags(demuxRoot [32]byte, isInitiator bool) error
	ActivateSessionSendTags(demuxRoot [32]byte, isInitiator bool)
	ActivateSessionTags(demuxRoot [32]byte, isInitiator bool) error
	SingleActiveSession() bool
}

func bearerToleratesStaleFrames(b FrameConn) bool {
	if t, ok := b.(StaleFrameTolerant); ok {
		return t.ToleratesStaleFrames()
	}
	return false
}
