package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
)

const (
	msg1ReplayCapacity     = 1024
	maxConcurrentSessions  = 32
	sessionTurnQueueDepth  = 16
	relayReconnectMinDelay = 250 * time.Millisecond
	relayReconnectMaxDelay = 5 * time.Second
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

type managedSession struct {
	ep      *Endpoint
	queue   chan *p2pcrypto.DecodedFrame
	answers chan *p2pcrypto.DecodedFrame
	cancel  context.CancelFunc
}

func isAnswerFrame(payload []byte) bool {
	var probe struct {
		RequestID string `json:"request_id"`
		Payload   string `json:"payload"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return false
	}
	return strings.TrimSpace(probe.RequestID) != "" && probe.Payload == ""
}

// serveSharedBearerSessions runs a persistent --serve responder loop over a
// shared FrameConn (blind WSS relay or direct UDP). Unlike a single-session
// loop, it maintains up to maxConcurrentSessions authenticated Noise_IK
// sessions concurrently so multiple terminals can talk to the same peer at the
// same time without stealing each other's slot or dropping in-flight turns.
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
	return serveSharedBearerSessionsInteractive(ctx, bearer, localID, allowedPeers, tier, store, ownerPubs, emitCover, replay, func(tctx context.Context, prompt p2pwire.PromptEnvelope, emitDelta func(string), _ AskCallback) (string, error) {
		return handler(tctx, prompt, emitDelta)
	})
}

func serveSharedBearerSessionsInteractive(
	ctx context.Context,
	bearer FrameConn,
	localID *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	replay *msg1ReplayGuard,
	handler InteractiveTurnHandler,
) error {
	dg, isDG := bearer.(DatagramSessionBearer)
	singleSession := isDG && dg.SingleActiveSession()
	if isDG {
		dg.ResetHandshakeTags()
	}
	sessCtx, sessCancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	var sessions []*managedSession
	fatalErrCh := make(chan error, 1)

	closeAll := func() {
		sessCancel()
		for _, ms := range sessions {
			ms.cancel()
		}
		workers.Wait()
	}
	defer closeAll()

	startSession := func(ep *Endpoint) *managedSession {
		epCtx, epCancel := context.WithCancel(sessCtx)
		ms := &managedSession{
			ep:      ep,
			queue:   make(chan *p2pcrypto.DecodedFrame, sessionTurnQueueDepth),
			answers: make(chan *p2pcrypto.DecodedFrame, sessionTurnQueueDepth),
			cancel:  epCancel,
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case <-epCtx.Done():
					return
				case dec := <-ms.queue:
					if dec == nil {
						return
					}
					turnErr := ms.ep.serveDecodedTurnInteractive(epCtx, dec, ownerPubs, p2pcrypto.DefaultCoalesceWindow, emitCover, ms.answers, handler)
					if turnErr != nil && epCtx.Err() == nil && (errors.Is(turnErr, p2pwire.ErrFailClosed) || errors.Is(turnErr, ErrClosed)) {
						select {
						case fatalErrCh <- turnErr:
						default:
						}
						return
					}
				}
			}
		}()
		return ms
	}

	for {
		select {
		case fatalErr := <-fatalErrCh:
			return fatalErr
		default:
		}
		var raw []byte
		var peerSrc any
		var err error
		if isDG {
			raw, peerSrc, err = dg.RecvFrameWithSource(ctx)
		} else {
			raw, err = bearer.RecvFrame(ctx)
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}

		matched := false
		replayed := false
		for i := len(sessions) - 1; i >= 0; i-- {
			ms := sessions[i]
			dec, openErr := ms.ep.Session.Open(raw)
			if openErr == nil {
				matched = true
				// Move matched session to MRU tail.
				if i != len(sessions)-1 {
					copy(sessions[i:], sessions[i+1:])
					sessions[len(sessions)-1] = ms
				}
				if isDG {
					dg.CommitSource(peerSrc)
				}
				if dec.Kind != p2pcrypto.FrameKindCover {
					targetCh := ms.queue
					if isAnswerFrame(dec.Payload) {
						targetCh = ms.answers
					}
					select {
					case targetCh <- dec:
					default:
						// Session queue saturated; drop backpressure gracefully.
					}
				}
				break
			}
			if errors.Is(openErr, p2pcrypto.ErrReplayDetected) || errors.Is(openErr, p2pcrypto.ErrEpochRollback) {
				replayed = true
				break
			}
		}
		if matched || replayed {
			continue
		}

		// Incoming frame did not match any active session: try authenticating
		// it as a fresh, non-replayed, allowlist-authenticated Noise_IK msg1.
		if replay.Seen(raw) {
			continue
		}
		newEp, hsErr := acceptSessionFromMsg1(ctx, bearer, localID, allowedPeers, tier, store, raw, peerSrc)
		if hsErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(hsErr, p2pwire.ErrFailClosed) || errors.Is(hsErr, ErrClosed) {
				return hsErr
			}
			// Invalid, tampered, or unauthorized frame: discard silently and preserve live sessions.
			continue
		}
		replay.Record(raw)
		if singleSession {
			// Direct UDP binds one active session BTP tag stream per socket.
			for _, old := range sessions {
				old.cancel()
			}
			sessions = sessions[:0]
		} else if len(sessions) >= maxConcurrentSessions {
			sessions[0].cancel()
			sessions = sessions[1:]
		}
		sessions = append(sessions, startSession(newEp))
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
	return runCLIRelayServeNodeInteractive(ctx, relayURL, slotOut, slotIn, localID, allowedPeers, tier, store, ownerPubs, emitCover, func(tctx context.Context, prompt p2pwire.PromptEnvelope, emitDelta func(string), _ AskCallback) (string, error) {
		return handler(tctx, prompt, emitDelta)
	}, stdout)
}

func runCLIRelayServeNodeInteractive(
	ctx context.Context,
	relayURL string,
	slotOut, slotIn [RelaySlotSize]byte,
	localID *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	handler InteractiveTurnHandler,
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
		err = serveSharedBearerSessionsInteractive(ctx, rc, localID, allowedPeers, tier, store, ownerPubs, emitCover, replay, handler)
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
