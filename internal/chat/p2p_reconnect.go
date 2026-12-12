package chat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2p"
	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

var (
	p2pClientTSNetReconnectDialCap = 45 * time.Second
	p2pClientTSNetMidTurnRecoverCap = 30 * time.Second
	p2pStreamKeepaliveInterval      = 30 * time.Second
	p2pStreamKeepaliveWriteTimeout  = 10 * time.Second
)

const (
	p2pClientReconnectMaxAttempts   = 4
	p2pClientReconnectMinDelay      = 250 * time.Millisecond
	p2pClientReconnectMaxDelay      = 2 * time.Second
	p2pClientReconnectDialCap       = 15 * time.Second
	p2pClientMidTurnRecoverCap      = 10 * time.Second
)

func isTSNetConfig(cfg p2pConfig) bool {
	if cfg.transportSpec == nil || cfg.transportSpec.NormalizedDriver() != "tailscale" {
		return false
	}
	m := strings.ToLower(strings.TrimSpace(cfg.transportSpec.Mode))
	return m == "" || m == "tsnet"
}

func reconnectDialTimeout(cfg p2pConfig) time.Duration {
	capTimeout := p2pClientReconnectDialCap
	if isTSNetConfig(cfg) {
		capTimeout = p2pClientTSNetReconnectDialCap
	}
	if cfg.timeout > 0 && cfg.timeout < capTimeout {
		return cfg.timeout
	}
	return capTimeout
}

func midTurnRecoverTimeout(cfg p2pConfig) time.Duration {
	capTimeout := p2pClientMidTurnRecoverCap
	if isTSNetConfig(cfg) {
		capTimeout = p2pClientTSNetMidTurnRecoverCap
	}
	if cfg.timeout > 0 && cfg.timeout < capTimeout {
		return cfg.timeout
	}
	return capTimeout
}

func isStreamKeepaliveBearer(kind string) bool {
	return kind == "tailscale-tsnet" || kind == "tailscale-system"
}

// p2pConnector owns the active fail-closed P2P Endpoint and its optional cover
// loop for a live chat session. When the underlying bearer closes due to a
// relay restart, idle proxy recycle, or transient network drop, it re-dials
// the exact same configured P2P bearer and completes a fresh Hybrid PQ
// Noise_IK handshake without ever touching Honcho or downgrading the tier.
type p2pConnector struct {
	runCtx  context.Context
	cfg     p2pConfig
	localID *p2pcrypto.PeerIdentity
	peerPub p2pcrypto.PeerPublic
	tier    p2pwire.TransportMode
	store   *p2pwire.LocalStore

	opMu        sync.Mutex // Serializes reconnects and transport switches.
	mu          sync.Mutex
	ep          *p2p.Endpoint
	reconnects  int
	closed      bool
	coverCancel context.CancelFunc
	coverWg     sync.WaitGroup
}

func newP2PConnector(
	runCtx context.Context,
	cfg p2pConfig,
	localID *p2pcrypto.PeerIdentity,
	peerPub p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	initial *p2p.Endpoint,
) *p2pConnector {
	if tier == p2pwire.ModeP2PPrivacyTier2 {
		cfg.tier = 2
	}
	c := &p2pConnector{
		runCtx:  runCtx,
		cfg:     cfg,
		localID: localID,
		peerPub: peerPub,
		tier:    tier,
		store:   store,
		ep:      initial,
	}
	c.startCoverLocked(initial)
	return c
}

func (c *p2pConnector) startCoverLocked(ep *p2p.Endpoint) {
	if ep == nil {
		return
	}
	var interval, timeout time.Duration
	switch {
	case c.cfg.cover:
		interval = p2pCoverInterval
		timeout = c.cfg.timeout
		if timeout <= 0 {
			timeout = p2pDefaultTimeout
		}
	case ep.Bearer != nil && isStreamKeepaliveBearer(ep.Bearer.Kind()) && p2pStreamKeepaliveInterval > 0:
		interval = p2pStreamKeepaliveInterval
		timeout = p2pStreamKeepaliveWriteTimeout
		if timeout <= 0 {
			timeout = 10 * time.Second
		}
	default:
		return
	}
	coverCtx, coverCancel := context.WithCancel(c.runCtx)
	c.coverCancel = coverCancel
	c.coverWg.Add(1)
	go func() {
		defer c.coverWg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-coverCtx.Done():
				return
			case <-ticker.C:
				tickCtx, tickCancel := context.WithTimeout(coverCtx, timeout)
				err := ep.SendEncrypted(tickCtx, p2pwire.StreamInteractive, p2pcrypto.FrameKindCover, nil)
				tickCancel()
				if err != nil {
					if coverCtx.Err() == nil && ep.Bearer != nil {
						_ = ep.Bearer.Close()
					}
					return
				}
			}
		}
	}()
}

func (c *p2pConnector) stopCoverLocked() {
	if c.coverCancel != nil {
		c.coverCancel()
		c.coverCancel = nil
	}
	c.coverWg.Wait()
}

func (c *p2pConnector) Endpoint() *p2p.Endpoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ep
}

func (c *p2pConnector) Config() p2pConfig {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cfg
}

func (c *p2pConnector) Tier() p2pwire.TransportMode {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.tier
}

// SwitchTransport commits the endpoint, reconnect route and tier together.
// Session IDs belong to prompt envelopes and are never regenerated here.
func (c *p2pConnector) SwitchTransport(ctx context.Context, cfg p2pConfig, name string) (*p2p.Endpoint, error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: %w", p2pwire.ErrFailClosed, p2p.ErrClosed)
	}
	tier := c.tier
	c.mu.Unlock()
	newEP, newTier, err := switchP2PTransport(ctx, tier, &cfg, name, c.localID, c.peerPub, c.store)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		_ = newEP.Bearer.Close()
		return nil, fmt.Errorf("%w: %w", p2pwire.ErrFailClosed, p2p.ErrClosed)
	}
	c.stopCoverLocked()
	oldEP := c.ep
	c.ep, c.cfg, c.tier = newEP, cfg, newTier
	if oldEP != nil && oldEP.Bearer != nil {
		_ = oldEP.Bearer.Close()
	}
	c.startCoverLocked(newEP)
	return newEP, nil
}

func (c *p2pConnector) ReconnectCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reconnects
}

func (c *p2pConnector) IsClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.ep == nil {
		return true
	}
	return p2p.IsBearerClosed(c.ep.Bearer)
}

func (c *p2pConnector) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.stopCoverLocked()
	ep := c.ep
	c.ep = nil
	c.mu.Unlock()
	if ep != nil && ep.Bearer != nil {
		_ = ep.Bearer.Close()
	}
}

// Reconnect dials a fresh bearer for the exact configured P2P tier and performs
// a new Hybrid PQ Noise_IK handshake with bounded jittered exponential backoff.
func (c *p2pConnector) Reconnect(ctx context.Context) (*p2p.Endpoint, error) {
	c.opMu.Lock()
	defer c.opMu.Unlock()
	if ctx == nil {
		ctx = c.runCtx
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("%w: %w", p2pwire.ErrFailClosed, p2p.ErrClosed)
	}
	c.stopCoverLocked()
	oldEp := c.ep
	c.mu.Unlock()

	if oldEp != nil && oldEp.Bearer != nil {
		_ = oldEp.Bearer.Close()
	}

	dialTimeout := reconnectDialTimeout(c.cfg)

	var lastErr error
	backoff := p2pClientReconnectMinDelay
	for attempt := 0; attempt < p2pClientReconnectMaxAttempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%w: %w", p2pwire.ErrFailClosed, err)
		}
		if attempt > 0 {
			if !p2pSleepJitter(ctx, backoff) {
				return nil, fmt.Errorf("%w: %w", p2pwire.ErrFailClosed, ctx.Err())
			}
			backoff *= 2
			if backoff > p2pClientReconnectMaxDelay {
				backoff = p2pClientReconnectMaxDelay
			}
		}

		hsCtx, hsCancel := context.WithTimeout(ctx, dialTimeout)
		bearer, err := dialP2PBearer(hsCtx, c.cfg, c.localID, c.peerPub)
		if err != nil {
			hsCancel()
			lastErr = err
			continue
		}
		newEp, err := p2p.DialSession(hsCtx, bearer, c.localID, c.peerPub, c.tier, c.store)
		hsCancel()
		if err != nil {
			_ = bearer.Close()
			lastErr = err
			continue
		}

		c.mu.Lock()
		if c.closed {
			c.mu.Unlock()
			_ = bearer.Close()
			return nil, fmt.Errorf("%w: %w", p2pwire.ErrFailClosed, p2p.ErrClosed)
		}
		c.ep = newEp
		c.reconnects++
		c.startCoverLocked(newEp)
		c.mu.Unlock()
		return newEp, nil
	}

	if lastErr == nil {
		lastErr = p2p.ErrBearerFailed
	}
	if errors.Is(lastErr, p2pwire.ErrFailClosed) {
		return nil, lastErr
	}
	return nil, fmt.Errorf("%w: reconnect failed: %w", p2pwire.ErrFailClosed, lastErr)
}

// SendTurn executes one interactive P2P turn with fail-closed auto-recovery:
//   - If the bearer died while idle (or before the prompt left the socket),
//     it reconnects and sends the prompt transparently with zero duplicate execution.
//   - If the bearer died mid-turn after the prompt was already transmitted, it
//     never replays the non-idempotent prompt; instead it reconnects the bearer
//     for subsequent turns and reports the mid-turn drop cleanly.
func (c *p2pConnector) SendTurn(
	ctx context.Context,
	ownerPriv ed25519.PrivateKey,
	prompt p2pwire.PromptEnvelope,
	onDelta func(string),
	onAsk p2p.ClientAskHandler,
	onStatus func(string),
) (string, error) {
	notify := func(msg string) {
		if onStatus != nil && msg != "" {
			onStatus(msg)
		}
	}

	ep := c.Endpoint()
	if ep == nil || p2p.IsBearerClosed(ep.Bearer) {
		notify("P2P connection closed; reconnecting…")
		var err error
		ep, err = c.Reconnect(ctx)
		if err != nil {
			return "", err
		}
		notify("P2P reconnected (fresh Noise_IK session)")
	}

	reply, err := ep.SendPromptAndRecvInteractive(ctx, ownerPriv, prompt, onDelta, onAsk)
	if err == nil {
		return reply, nil
	}

	// Pre-send drop: the prompt never left the socket, so reconnecting and
	// sending once cannot duplicate remote side effects.
	if errors.Is(err, p2p.ErrPromptNotSent) && ctx.Err() == nil {
		notify("P2P connection dropped before send; reconnecting…")
		newEp, rerr := c.Reconnect(ctx)
		if rerr != nil {
			return "", rerr
		}
		notify("P2P reconnected; sending prompt…")
		return newEp.SendPromptAndRecvInteractive(ctx, ownerPriv, prompt, onDelta, onAsk)
	}

	// Mid-turn drop (not caller cancel / timeout): never replay the in-flight
	// prompt, but restore the bearer immediately so the next turn works.
	if ctx.Err() == nil && !errors.Is(err, context.DeadlineExceeded) &&
		(errors.Is(err, p2p.ErrClosed) || errors.Is(err, p2pwire.ErrFailClosed) || p2p.IsBearerClosed(ep.Bearer)) {
		recTimeout := midTurnRecoverTimeout(c.Config())
		recCtx, recCancel := context.WithTimeout(c.runCtx, recTimeout)
		_, rerr := c.Reconnect(recCtx)
		recCancel()
		if rerr == nil {
			notify("P2P reconnected for next turn (in-flight turn was not replayed)")
		}
	}
	return reply, err
}

func p2pSleepJitter(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return true
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		d += time.Duration(binary.BigEndian.Uint64(b[:]) % uint64(d/4+1))
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
