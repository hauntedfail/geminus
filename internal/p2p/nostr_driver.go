package p2p

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

func init() {
	if err := RegisterTransport(nostrDriver{}); err != nil {
		panic(err)
	}
}

func normalizeNostrRelays(relays []string) ([]string, error) {
	seen := make(map[string]bool)
	var out []string
	for _, raw := range relays {
		u := strings.TrimSpace(raw)
		if u == "" || seen[u] {
			continue
		}
		parsed, err := url.Parse(u)
		if err != nil || (parsed.Scheme != "ws" && parsed.Scheme != "wss") || parsed.Host == "" {
			return nil, fmt.Errorf("%w: invalid nostr relay URL %q (must be ws:// or wss://)", ErrInvalidTransport, redactRelayURL(raw))
		}
		seen[u] = true
		out = append(out, u)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: nostr requires at least one relay URL", ErrInvalidTransport)
	}
	return out, nil
}

func redactRelayURLList(relays []string) string {
	labels := make([]string, len(relays))
	for i, u := range relays {
		labels[i] = redactRelayURL(u)
	}
	return strings.Join(labels, ",")
}

type nostrDriver struct{}

func (nostrDriver) Name() string                { return "nostr" }
func (nostrDriver) Tier() p2pwire.TransportMode { return p2pwire.ModeP2PPrivacyTier1 }

func (nostrDriver) Validate(spec TransportSpec, _ bool) error {
	relays := spec.Relays
	if len(relays) == 0 && strings.TrimSpace(spec.URL) != "" {
		relays = []string{spec.URL}
	}
	if _, err := normalizeNostrRelays(relays); err != nil {
		return err
	}
	if _, err := ParseSlotHex(spec.SlotIn); err != nil {
		return fmt.Errorf("%w: nostr slot_in: %w", ErrInvalidTransport, err)
	}
	if _, err := ParseSlotHex(spec.SlotOut); err != nil {
		return fmt.Errorf("%w: nostr slot_out: %w", ErrInvalidTransport, err)
	}
	return nil
}

func (nostrDriver) Dial(ctx context.Context, spec TransportSpec, dc DialContext) (FrameConn, error) {
	relays := spec.Relays
	if len(relays) == 0 && strings.TrimSpace(spec.URL) != "" {
		relays = []string{spec.URL}
	}
	slotIn, err := ParseSlotHex(spec.SlotIn)
	if err != nil {
		return nil, err
	}
	slotOut, err := ParseSlotHex(spec.SlotOut)
	if err != nil {
		return nil, err
	}
	fc, err := DialNostrRelays(ctx, relays, dc.TLSConfig, slotOut, slotIn)
	if err != nil {
		return nil, err
	}
	return fc, nil
}

func (nostrDriver) Listen(ctx context.Context, spec TransportSpec, lc ListenContext) (Listener, error) {
	relays := spec.Relays
	if len(relays) == 0 && strings.TrimSpace(spec.URL) != "" {
		relays = []string{spec.URL}
	}
	cleaned, err := normalizeNostrRelays(relays)
	if err != nil {
		return nil, err
	}
	slotIn, err := ParseSlotHex(spec.SlotIn)
	if err != nil {
		return nil, err
	}
	slotOut, err := ParseSlotHex(spec.SlotOut)
	if err != nil {
		return nil, err
	}
	relaysCopy := append([]string(nil), cleaned...)
	dialFn := func(dctx context.Context) (*NostrFrameConn, error) {
		return DialNostrRelays(dctx, relaysCopy, lc.TLSConfig, slotOut, slotIn)
	}
	initial, err := dialFn(ctx)
	if err != nil {
		return nil, err
	}
	return newNostrSharedListener(initial, redactRelayURLList(relaysCopy), dialFn), nil
}

// nostrSharedListener returns the initially dialed NostrFrameConn on its first
// Accept and dials a fresh NostrFrameConn on subsequent Accept calls so a
// shared listener loop recovers automatically after any bearer or session exit.
type nostrSharedListener struct {
	kind        string
	addr        string
	dialFn      func(ctx context.Context) (*NostrFrameConn, error)
	closeCtx    context.Context
	closeCancel context.CancelFunc
	closeCh     chan struct{}

	mu      sync.Mutex
	initial *NostrFrameConn
	active  *NostrFrameConn
	closed  bool
}

func newNostrSharedListener(initial *NostrFrameConn, addr string, dialFn func(ctx context.Context) (*NostrFrameConn, error)) *nostrSharedListener {
	closeCtx, closeCancel := context.WithCancel(context.Background())
	return &nostrSharedListener{
		kind:        initial.Kind(),
		addr:        addr,
		dialFn:      dialFn,
		closeCtx:    closeCtx,
		closeCancel: closeCancel,
		closeCh:     make(chan struct{}),
		initial:     initial,
	}
}

func (l *nostrSharedListener) Kind() string   { return l.kind }
func (l *nostrSharedListener) Addr() string   { return l.addr }
func (l *nostrSharedListener) IsShared() bool { return true }

func (l *nostrSharedListener) Accept(ctx context.Context) (FrameConn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil, ErrClosed
	}
	if l.initial != nil {
		fc := l.initial
		l.initial = nil
		l.active = fc
		l.mu.Unlock()
		return fc, nil
	}
	l.mu.Unlock()

	backoff := relayReconnectMinDelay
	for {
		select {
		case <-l.closeCh:
			return nil, ErrClosed
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		dialCtx, dialCancel := context.WithCancel(ctx)
		stopClose := context.AfterFunc(l.closeCtx, dialCancel)
		fc, err := l.dialFn(dialCtx)
		stopClose()
		dialCancel()
		if err == nil {
			l.mu.Lock()
			if l.closed {
				l.mu.Unlock()
				_ = fc.Close()
				return nil, ErrClosed
			}
			l.active = fc
			l.mu.Unlock()
			return fc, nil
		}
		select {
		case <-l.closeCh:
			return nil, ErrClosed
		default:
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		timer := time.NewTimer(jitterBackoff(backoff))
		select {
		case <-l.closeCh:
			timer.Stop()
			return nil, ErrClosed
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		if backoff < relayReconnectMaxDelay {
			backoff *= 2
			if backoff > relayReconnectMaxDelay {
				backoff = relayReconnectMaxDelay
			}
		}
	}
}

func (l *nostrSharedListener) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	l.closed = true
	initFC := l.initial
	activeFC := l.active
	l.initial = nil
	l.active = nil
	close(l.closeCh)
	l.mu.Unlock()

	l.closeCancel()
	var err error
	if initFC != nil {
		err = initFC.Close()
	}
	if activeFC != nil && activeFC != initFC {
		if cerr := activeFC.Close(); err == nil {
			err = cerr
		}
	}
	return err
}
