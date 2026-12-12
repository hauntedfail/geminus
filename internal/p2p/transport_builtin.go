package p2p

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

// ToleratesStaleFrames implements StaleFrameTolerant for RelayFrameConn.
func (r *RelayFrameConn) ToleratesStaleFrames() bool { return true }

// DatagramSessionBearer adapter methods for UDPPeerEndpoint.
func (u *UDPPeerEndpoint) RecvFrameWithSource(ctx context.Context) ([]byte, any, error) {
	frame, src, err := u.recvFrameWithAddr(ctx)
	return frame, src, err
}

func (u *UDPPeerEndpoint) CommitSource(src any) {
	if addr, ok := src.(*net.UDPAddr); ok {
		u.commitRemoteAddr(addr)
	}
}

func (u *UDPPeerEndpoint) PrepareSessionRecvTags(demuxRoot [32]byte, isInitiator bool) error {
	return u.prepareSessionRecvTags(demuxRoot, isInitiator)
}

func (u *UDPPeerEndpoint) ActivateSessionSendTags(demuxRoot [32]byte, isInitiator bool) {
	u.activateSessionSendTags(demuxRoot, isInitiator)
}

func (u *UDPPeerEndpoint) SingleActiveSession() bool { return true }

func init() {
	for _, d := range []Driver{
		udpDriver{},
		relay1Driver{},
		relay2Driver{},
		torDriver{},
	} {
		if err := RegisterTransport(d); err != nil {
			panic(err)
		}
	}
}

type singleSharedListener struct {
	fc     FrameConn
	addr   string
	served atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func newSingleSharedListener(fc FrameConn, addr string) *singleSharedListener {
	return &singleSharedListener{fc: fc, addr: addr, closed: make(chan struct{})}
}

func (l *singleSharedListener) Kind() string   { return l.fc.Kind() }
func (l *singleSharedListener) Addr() string   { return l.addr }
func (l *singleSharedListener) IsShared() bool { return true }

func (l *singleSharedListener) Accept(ctx context.Context) (FrameConn, error) {
	if l.served.CompareAndSwap(false, true) {
		return l.fc, nil
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-l.closed:
		return nil, ErrClosed
	}
}

func (l *singleSharedListener) Close() error {
	var err error
	l.once.Do(func() {
		close(l.closed)
		err = l.fc.Close()
	})
	return err
}

type reconnectSharedListener struct {
	kind    string
	addr    string
	dialFn  func(ctx context.Context) (FrameConn, error)
	initial FrameConn
	mu      sync.Mutex
	closed  bool
	closeCh chan struct{}
}

func newReconnectSharedListener(kind, addr string, initial FrameConn, dialFn func(ctx context.Context) (FrameConn, error)) *reconnectSharedListener {
	return &reconnectSharedListener{
		kind:    kind,
		addr:    addr,
		dialFn:  dialFn,
		initial: initial,
		closeCh: make(chan struct{}),
	}
}

func (l *reconnectSharedListener) Kind() string   { return l.kind }
func (l *reconnectSharedListener) Addr() string   { return l.addr }
func (l *reconnectSharedListener) IsShared() bool { return true }

func (l *reconnectSharedListener) Accept(ctx context.Context) (FrameConn, error) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, ErrClosed
	}
	if l.initial != nil {
		fc := l.initial
		l.initial = nil
		l.mu.Unlock()
		return fc, nil
	}
	l.mu.Unlock()

	backoff := relayReconnectMinDelay
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-l.closeCh:
			return nil, ErrClosed
		default:
		}
		fc, err := l.dialFn(ctx)
		if err == nil {
			return fc, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !sleepContext(ctx, backoff) {
			return nil, ctx.Err()
		}
		if backoff < relayReconnectMaxDelay {
			backoff *= 2
			if backoff > relayReconnectMaxDelay {
				backoff = relayReconnectMaxDelay
			}
		}
	}
}

func (l *reconnectSharedListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	initFC := l.initial
	l.initial = nil
	close(l.closeCh)
	l.mu.Unlock()
	if initFC != nil {
		return initFC.Close()
	}
	return nil
}

type netStreamListener struct {
	ln   net.Listener
	kind string
}

func newNetStreamListener(ln net.Listener, kind string) *netStreamListener {
	return &netStreamListener{ln: ln, kind: kind}
}

func (l *netStreamListener) Kind() string   { return l.kind }
func (l *netStreamListener) Addr() string   { return l.ln.Addr().String() }
func (l *netStreamListener) IsShared() bool { return false }

func (l *netStreamListener) Accept(ctx context.Context) (FrameConn, error) {
	stop := context.AfterFunc(ctx, func() { _ = l.ln.Close() })
	conn, err := l.ln.Accept()
	stop()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return WrapNamedStreamFrameConn(conn, l.kind), nil
}

func (l *netStreamListener) Close() error { return l.ln.Close() }

type udpDriver struct{}

func (udpDriver) Name() string                { return "udp" }
func (udpDriver) Tier() p2pwire.TransportMode { return p2pwire.ModeP2PPrivacyTier1 }

func (udpDriver) Validate(spec TransportSpec, _ bool) error {
	if strings.TrimSpace(spec.Addr) == "" {
		return fmt.Errorf("%w: udp requires addr", ErrInvalidTransport)
	}
	if _, _, err := net.SplitHostPort(strings.TrimSpace(spec.Addr)); err != nil {
		return fmt.Errorf("%w: invalid udp addr %q: %v", ErrInvalidTransport, spec.Addr, err)
	}
	return nil
}

func (udpDriver) Dial(_ context.Context, spec TransportSpec, dc DialContext) (FrameConn, error) {
	if dc.LocalID == nil {
		return nil, fmt.Errorf("%w: udp dial requires local identity", ErrInvalidTransport)
	}
	intro, err := p2pcrypto.PairStaticIntroSecret(dc.LocalID, dc.RemotePub)
	if err != nil {
		return nil, err
	}
	target := strings.TrimSpace(spec.Addr)
	bindAddr := ":0"
	if host, _, splitErr := net.SplitHostPort(target); splitErr == nil && IsLoopbackHost(host) {
		if host == "::1" {
			bindAddr = "[::1]:0"
		} else {
			bindAddr = "127.0.0.1:0"
		}
	}
	return NewUDPPeerEndpoint(bindAddr, target, "peer", intro)
}

func (udpDriver) Listen(_ context.Context, spec TransportSpec, lc ListenContext) (Listener, error) {
	if lc.LocalID == nil || len(lc.AllowedPeers) == 0 {
		return nil, fmt.Errorf("%w: udp listen requires local identity and allowed peer", ErrInvalidTransport)
	}
	intro, err := p2pcrypto.PairStaticIntroSecret(lc.LocalID, lc.AllowedPeers[0])
	if err != nil {
		return nil, err
	}
	ep, err := NewUDPPeerEndpoint(strings.TrimSpace(spec.Addr), "", "client", intro)
	if err != nil {
		return nil, err
	}
	return newSingleSharedListener(ep, ep.LocalAddr().String()), nil
}

type relay1Driver struct{}

func (relay1Driver) Name() string                { return "relay" }
func (relay1Driver) Tier() p2pwire.TransportMode { return p2pwire.ModeP2PPrivacyTier1 }

func (relay1Driver) Validate(spec TransportSpec, _ bool) error {
	if strings.TrimSpace(spec.URL) == "" {
		return fmt.Errorf("%w: relay requires url", ErrInvalidTransport)
	}
	if _, err := ParseSlotHex(spec.SlotIn); err != nil {
		return fmt.Errorf("%w: relay slot_in: %v", ErrInvalidTransport, err)
	}
	if _, err := ParseSlotHex(spec.SlotOut); err != nil {
		return fmt.Errorf("%w: relay slot_out: %v", ErrInvalidTransport, err)
	}
	return nil
}

func (relay1Driver) Dial(ctx context.Context, spec TransportSpec, dc DialContext) (FrameConn, error) {
	slotIn, err := ParseSlotHex(spec.SlotIn)
	if err != nil {
		return nil, err
	}
	slotOut, err := ParseSlotHex(spec.SlotOut)
	if err != nil {
		return nil, err
	}
	return DialRelay1HopContext(ctx, strings.TrimSpace(spec.URL), dc.TLSConfig, slotOut, slotIn)
}

func (relay1Driver) Listen(ctx context.Context, spec TransportSpec, lc ListenContext) (Listener, error) {
	slotIn, err := ParseSlotHex(spec.SlotIn)
	if err != nil {
		return nil, err
	}
	slotOut, err := ParseSlotHex(spec.SlotOut)
	if err != nil {
		return nil, err
	}
	url := strings.TrimSpace(spec.URL)
	dialFn := func(dctx context.Context) (FrameConn, error) {
		return DialRelay1HopContext(dctx, url, lc.TLSConfig, slotOut, slotIn)
	}
	initial, err := dialFn(ctx)
	if err != nil {
		return nil, err
	}
	return newReconnectSharedListener(initial.Kind(), url, initial, dialFn), nil
}

type relay2Driver struct{}

func (relay2Driver) Name() string                { return "relay2" }
func (relay2Driver) Tier() p2pwire.TransportMode { return p2pwire.ModeP2PPrivacyTier1 }

func (relay2Driver) Validate(spec TransportSpec, forListen bool) error {
	if forListen {
		return fmt.Errorf("%w: relay2 is dial-only (node listens on hop2 via relay)", ErrInvalidTransport)
	}
	if strings.TrimSpace(spec.Hop1) == "" || strings.TrimSpace(spec.Hop2) == "" {
		return fmt.Errorf("%w: relay2 requires both hop1 and hop2", ErrInvalidTransport)
	}
	if _, err := ParseSlotHex(spec.SlotIn); err != nil {
		return fmt.Errorf("%w: relay2 slot_in: %v", ErrInvalidTransport, err)
	}
	if _, err := ParseSlotHex(spec.SlotOut); err != nil {
		return fmt.Errorf("%w: relay2 slot_out: %v", ErrInvalidTransport, err)
	}
	return nil
}

func (relay2Driver) Dial(ctx context.Context, spec TransportSpec, dc DialContext) (FrameConn, error) {
	slotIn, err := ParseSlotHex(spec.SlotIn)
	if err != nil {
		return nil, err
	}
	slotOut, err := ParseSlotHex(spec.SlotOut)
	if err != nil {
		return nil, err
	}
	return DialRelay2HopContext(ctx, strings.TrimSpace(spec.Hop1), strings.TrimSpace(spec.Hop2), dc.TLSConfig, slotOut, slotIn)
}

func (relay2Driver) Listen(_ context.Context, _ TransportSpec, _ ListenContext) (Listener, error) {
	return nil, errors.New("p2p: relay2 listen is not supported; listen on hop2 with relay")
}

type torDriver struct{}

func (torDriver) Name() string                { return "tor" }
func (torDriver) Tier() p2pwire.TransportMode { return p2pwire.ModeP2PPrivacyTier2 }

func (torDriver) Validate(spec TransportSpec, forListen bool) error {
	if forListen {
		if _, err := normalizeTier2TCPListen(spec.Addr); err != nil {
			return fmt.Errorf("%w: tor listen: %v", ErrInvalidTransport, err)
		}
		return nil
	}
	if strings.TrimSpace(spec.Proxy) == "" || strings.TrimSpace(spec.Addr) == "" {
		return fmt.Errorf("%w: tor dial requires proxy and onion addr", ErrInvalidTransport)
	}
	if err := ValidateOnionTarget(spec.Addr); err != nil {
		return fmt.Errorf("%w: tor addr: %v", ErrInvalidTransport, err)
	}
	return nil
}

func (torDriver) Dial(ctx context.Context, spec TransportSpec, _ DialContext) (FrameConn, error) {
	return DialSOCKS5(ctx, strings.TrimSpace(spec.Proxy), strings.TrimSpace(spec.Addr))
}

func (torDriver) Listen(_ context.Context, spec TransportSpec, _ ListenContext) (Listener, error) {
	normalized, err := normalizeTier2TCPListen(spec.Addr)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", normalized)
	if err != nil {
		return nil, err
	}
	if err := verifyLoopbackListener(ln); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return newNetStreamListener(ln, "tor-socks5"), nil
}
