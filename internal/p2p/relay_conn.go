package p2p

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"sync"
	"sync/atomic"
	"time"
)

var (
	relayKeepaliveInterval     = 25 * time.Second
	relayKeepaliveWriteTimeout = 10 * time.Second
	// relayPongTimeout bounds how long a relay WebSocket may stay completely
	// silent (no binary frame, ping, or pong) before keepaliveLoop treats it as
	// a zombie/half-open TCP socket and closes it so callers can reconnect.
	relayPongTimeout = 75 * time.Second
)

const relayRecvQueueLen = 256

// RelayFrameConn implements FrameConn over a 1-hop or 2-hop zero-ID blind WSS relay.
// It runs a dedicated background readLoop so:
//   - RecvFrame(ctx) timeouts/cancellations return ctx.Err() without tearing down
//     a healthy WebSocket;
//   - idle server drops, close frames, and ping/pong replies are processed
//     continuously even while no turn is in flight;
//   - zombie half-open TCP sockets are detected via keepalive pong deadlines.
type RelayFrameConn struct {
	ws        *wsConn
	sendSlot  [RelaySlotSize]byte
	recvSlot  [RelaySlotSize]byte
	kind      string
	closed    atomic.Bool
	closeCh   chan struct{}
	closeOnce sync.Once
	inFrames  chan []byte
}

func newRelayFrameConn(ws *wsConn, sendSlot, recvSlot [RelaySlotSize]byte, kind string) *RelayFrameConn {
	rc := &RelayFrameConn{
		ws:       ws,
		sendSlot: sendSlot,
		recvSlot: recvSlot,
		kind:     kind,
		closeCh:  make(chan struct{}),
		inFrames: make(chan []byte, relayRecvQueueLen),
	}
	go rc.readLoop()
	go rc.keepaliveLoop()
	return rc
}

func (r *RelayFrameConn) readLoop() {
	defer func() { _ = r.Close() }()
	for {
		b, err := r.ws.ReadBinary()
		if err != nil {
			return
		}
		select {
		case r.inFrames <- b:
		case <-r.closeCh:
			return
		}
	}
}

// keepaliveLoop emits periodic RFC 6455 WebSocket Ping frames so intermediate
// TLS proxies/tunnels do not close idle relay sockets and half-open drops are
// detected promptly via pong/activity liveness deadlines.
func (r *RelayFrameConn) keepaliveLoop() {
	interval := relayKeepaliveInterval
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-r.closeCh:
			return
		case <-ticker.C:
			if r.closed.Load() {
				return
			}
			pongLimit := relayPongTimeout
			if pongLimit > 0 {
				last := r.ws.LastActivity()
				if !last.IsZero() && time.Since(last) > pongLimit {
					_ = r.Close()
					return
				}
			}
			pingCtx, cancel := context.WithTimeout(context.Background(), relayKeepaliveWriteTimeout)
			err := r.ws.writeFrameContext(pingCtx, wsOpPing, nil)
			cancel()
			if err != nil {
				_ = r.Close()
				return
			}
		}
	}
}

// DialRelay1Hop connects to one zero-ID blind WSS relay using separate opaque
// unidirectional send/recv slots (SimpleX SMP model).
func DialRelay1Hop(relayURL string, tlsCfg *tls.Config, sendSlot, recvSlot [RelaySlotSize]byte) (*RelayFrameConn, error) {
	return DialRelay1HopContext(context.Background(), relayURL, tlsCfg, sendSlot, recvSlot)
}

// DialRelay1HopContext connects to one zero-ID blind WSS relay honoring ctx.
func DialRelay1HopContext(ctx context.Context, relayURL string, tlsCfg *tls.Config, sendSlot, recvSlot [RelaySlotSize]byte) (*RelayFrameConn, error) {
	ws, err := dialWSContext(ctx, relayURL, tlsCfg, nil)
	if err != nil {
		return nil, err
	}
	sub := make([]byte, 1+RelaySlotSize)
	sub[0] = relayOpSub
	copy(sub[1:], recvSlot[:])
	if err := ws.WriteBinaryContext(ctx, sub); err != nil {
		_ = ws.Close()
		return nil, err
	}
	return newRelayFrameConn(ws, sendSlot, recvSlot, "ws-relay-1hop"), nil
}

// DialRelay2Hop connects to hop1URL (Operator A) and asks hop1 to blindly
// splice binary WebSocket frames to hop2URL (Operator B), where the opaque
// slot subscription/publishing lives. Neither relay ever observes both peer IPs.
func DialRelay2Hop(hop1URL, hop2URL string, tlsCfg *tls.Config, sendSlot, recvSlot [RelaySlotSize]byte) (*RelayFrameConn, error) {
	return DialRelay2HopContext(context.Background(), hop1URL, hop2URL, tlsCfg, sendSlot, recvSlot)
}

// DialRelay2HopContext connects via 2-hop blind relay splicing honoring ctx.
func DialRelay2HopContext(ctx context.Context, hop1URL, hop2URL string, tlsCfg *tls.Config, sendSlot, recvSlot [RelaySlotSize]byte) (*RelayFrameConn, error) {
	ws, err := dialWSContext(ctx, hop1URL, tlsCfg, nil)
	if err != nil {
		return nil, err
	}
	hopBytes := []byte(hop2URL)
	if len(hopBytes) == 0 || len(hopBytes) > 4096 {
		_ = ws.Close()
		return nil, ErrBearerFailed
	}
	fwd := make([]byte, 3+len(hopBytes))
	fwd[0] = relayOpHopFwd
	binary.BigEndian.PutUint16(fwd[1:3], uint16(len(hopBytes)))
	copy(fwd[3:], hopBytes)
	if err := ws.WriteBinaryContext(ctx, fwd); err != nil {
		_ = ws.Close()
		return nil, err
	}

	sub := make([]byte, 1+RelaySlotSize)
	sub[0] = relayOpSub
	copy(sub[1:], recvSlot[:])
	if err := ws.WriteBinaryContext(ctx, sub); err != nil {
		_ = ws.Close()
		return nil, err
	}
	return newRelayFrameConn(ws, sendSlot, recvSlot, "ws-relay-2hop"), nil
}

func (r *RelayFrameConn) Kind() string {
	return r.kind
}

// IsClosed reports whether the relay WebSocket has closed.
func (r *RelayFrameConn) IsClosed() bool {
	return r.closed.Load()
}

func (r *RelayFrameConn) SendFrame(ctx context.Context, frame []byte) error {
	if r.closed.Load() {
		return ErrClosed
	}
	if len(frame) == 0 || len(frame) > MaxWireFrameBytes {
		return ErrOversizedFrame
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pub := make([]byte, 1+RelaySlotSize+len(frame))
	pub[0] = relayOpPub
	copy(pub[1:1+RelaySlotSize], r.sendSlot[:])
	copy(pub[1+RelaySlotSize:], frame)
	if err := r.ws.WriteBinaryContext(ctx, pub); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = r.Close()
			return ctxErr
		}
		if r.closed.Load() {
			return ErrClosed
		}
		_ = r.Close()
		return err
	}
	return nil
}

// RecvFrame returns the next frame from the relay. Context timeouts and
// cancellations return ctx.Err() without closing the healthy WebSocket.
func (r *RelayFrameConn) RecvFrame(ctx context.Context) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.inFrames == nil {
		if r.closed.Load() {
			return nil, ErrClosed
		}
		stop := context.AfterFunc(ctx, func() { _ = r.Close() })
		defer stop()
		b, err := r.ws.ReadBinary()
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			return nil, ErrClosed
		}
		return b, nil
	}
	// Prefer any already-buffered frame before checking closed state.
	select {
	case b := <-r.inFrames:
		return b, nil
	default:
	}
	if r.closed.Load() {
		return nil, ErrClosed
	}
	select {
	case b := <-r.inFrames:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-r.closeCh:
		select {
		case b := <-r.inFrames:
			return b, nil
		default:
			return nil, ErrClosed
		}
	}
}

func (r *RelayFrameConn) Close() error {
	if r.closed.Swap(true) {
		return nil
	}
	var err error
	r.closeOnce.Do(func() {
		if r.closeCh != nil {
			close(r.closeCh)
		}
		if r.ws != nil {
			err = r.ws.Close()
		}
	})
	return err
}
