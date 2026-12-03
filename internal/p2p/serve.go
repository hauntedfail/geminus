package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
)

const (
	msg1ReplayCapacity      = 1024
	relayReconnectMinDelay  = 250 * time.Millisecond
	relayReconnectMaxDelay  = 5 * time.Second
)

// msg1ReplayGuard tracks recent SHA-256 digests of accepted Noise_IK msg1
// handshakes in a bounded FIFO ring so a replayed msg1 can never reset an
// active session on a shared relay or UDP bearer.
type msg1ReplayGuard struct {
	seen  map[[32]byte]struct{}
	order [][32]byte
	cap   int
}

func newMsg1ReplayGuard(capacity int) *msg1ReplayGuard {
	if capacity <= 0 {
		capacity = msg1ReplayCapacity
	}
	return &msg1ReplayGuard{
		seen:  make(map[[32]byte]struct{}, capacity),
		order: make([][32]byte, 0, capacity),
		cap:   capacity,
	}
}

func (g *msg1ReplayGuard) Seen(msg1 []byte) bool {
	if g == nil {
		return false
	}
	sum := sha256.Sum256(msg1)
	_, ok := g.seen[sum]
	return ok
}

func (g *msg1ReplayGuard) Record(msg1 []byte) {
	if g == nil {
		return
	}
	sum := sha256.Sum256(msg1)
	if _, exists := g.seen[sum]; exists {
		return
	}
	if len(g.order) >= g.cap {
		oldest := g.order[0]
		delete(g.seen, oldest)
		copy(g.order, g.order[1:])
		g.order = g.order[:len(g.order)-1]
	}
	g.seen[sum] = struct{}{}
	g.order = append(g.order, sum)
}

// serveSharedBearerSessions runs a persistent --serve responder loop over a
// shared FrameConn (blind WSS relay or direct UDP). Unlike a one-shot session,
// it seamlessly accepts a fresh, non-replayed, allowlist-authenticated Noise_IK
// msg1 whenever a client reconnects (even after an abrupt Ctrl-C or drop),
// without crashing the daemon or losing the new msg1.
func serveSharedBearerSessions(
	ctx context.Context,
	bearer FrameConn,
	localID *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	replay *msg1ReplayGuard,
	handler TurnHandler,
) error {
	udp, isUDP := bearer.(*UDPPeerEndpoint)
	if isUDP {
		udp.ResetHandshakeTags()
	}
	var ep *Endpoint

	for {
		var raw []byte
		var udpSrc *net.UDPAddr
		var err error
		if isUDP {
			raw, udpSrc, err = udp.recvFrameWithAddr(ctx)
		} else {
			raw, err = bearer.RecvFrame(ctx)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}

		if ep != nil {
			dec, openErr := ep.Session.Open(raw)
			if openErr == nil {
				if isUDP {
					udp.commitRemoteAddr(udpSrc)
				}
				if dec.Kind == p2pcrypto.FrameKindCover {
					continue
				}
				if turnErr := ep.serveDecodedTurn(ctx, dec, ownerPubs, p2pcrypto.DefaultCoalesceWindow, emitCover, handler); turnErr != nil {
					if ctx.Err() != nil {
						return nil
					}
					if errors.Is(turnErr, p2pwire.ErrFailClosed) || errors.Is(turnErr, ErrClosed) {
						return turnErr
					}
					// Non-fatal prompt/envelope error (e.g. rejected signature); keep serving.
				}
				continue
			}
			// Never allow replayed ratchet frames or epoch rollbacks to trigger re-handshake.
			if errors.Is(openErr, p2pcrypto.ErrReplayDetected) || errors.Is(openErr, p2pcrypto.ErrEpochRollback) {
				continue
			}
		}

		// Either no active session yet, or an incoming frame did not open under the
		// current session: try authenticating it as a fresh Noise_IK msg1.
		if replay.Seen(raw) {
			continue
		}
		newEp, hsErr := acceptSessionFromMsg1(ctx, bearer, localID, allowedPeers, tier, store, raw, udpSrc)
		if hsErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(hsErr, p2pwire.ErrFailClosed) || errors.Is(hsErr, ErrClosed) {
				return hsErr
			}
			// Invalid, tampered, or unauthorized frame: discard silently and preserve live session.
			continue
		}
		replay.Record(raw)
		ep = newEp
	}
}

// runCLIRelayServeNode runs a persistent blind-relay node in --serve mode with
// automatic WebSocket reconnect on idle/network drop and zero-downtime session
// re-handshakes across client reconnects.
func runCLIRelayServeNode(
	ctx context.Context,
	relayURL string,
	slotOut, slotIn [RelaySlotSize]byte,
	localID *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	handler TurnHandler,
	stdout io.Writer,
) error {
	replay := newMsg1ReplayGuard(msg1ReplayCapacity)
	announced := false
	backoff := relayReconnectMinDelay

	for {
		if ctx.Err() != nil {
			return nil
		}
		rc, err := DialRelay1HopContext(ctx, relayURL, nil, slotOut, slotIn)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !announced {
				// Fail fast on initial misconfiguration/unreachable relay.
				return err
			}
			if !sleepContext(ctx, backoff) {
				return nil
			}
			if backoff < relayReconnectMaxDelay {
				backoff *= 2
				if backoff > relayReconnectMaxDelay {
					backoff = relayReconnectMaxDelay
				}
			}
			continue
		}

		backoff = relayReconnectMinDelay
		if !announced {
			fmt.Fprintf(stdout, "READY RELAY\n")
			announced = true
		}
		err = serveSharedBearerSessions(ctx, rc, localID, allowedPeers, tier, store, ownerPubs, emitCover, replay, handler)
		_ = rc.Close()
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			if !sleepContext(ctx, backoff) {
				return nil
			}
		}
	}
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
