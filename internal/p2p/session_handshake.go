package p2p

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

const msg1RetryInterval = 750 * time.Millisecond

// DialSession performs a Hybrid PQ Noise_IK initiator handshake over bearer,
// promotes UDP endpoints to rotating one-time session BTP tags, and returns
// a live fail-closed P2P Endpoint.
func DialSession(
	ctx context.Context,
	bearer FrameConn,
	local *p2pcrypto.PeerIdentity,
	remote p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
) (*Endpoint, error) {
	if !tier.IsPrivacyP2P() {
		return nil, p2pwire.ErrFailClosed
	}
	pol := p2pwire.NewPolicy(tier)
	hs, msg1, err := p2pcrypto.NewInitiatorHandshake(local, remote)
	if err != nil {
		return nil, err
	}
	defer hs.Close()
	const maxRelayStaleFrames = 16
	toleratesStale := bearerToleratesStaleFrames(bearer)
	if err := bearer.SendFrame(ctx, msg1); err != nil {
		if !(toleratesStale && ctx.Err() == nil && !IsBearerClosed(bearer) && isRecoverablePublishReject(err)) {
			_ = pol.ApplyAutomatic(p2pwire.EventNetworkDrop)
			return nil, fmt.Errorf("%w: send msg1: %w", p2pwire.ErrFailClosed, err)
		}
	}
	dg, isDG := bearer.(DatagramSessionBearer)
	var keys *p2pcrypto.SessionKeys
	var peerSrc any
	nextRetry := time.Now().Add(msg1RetryInterval)
	for attempt := 0; ; {
		// Ephemeral relays may accept or reject msg1 before the peer is subscribed.
		// Retransmit the identical handshake, never create new handshake state.
		if toleratesStale && !time.Now().Before(nextRetry) {
			if err := bearer.SendFrame(ctx, msg1); err != nil {
				if !(ctx.Err() == nil && !IsBearerClosed(bearer) && isRecoverablePublishReject(err)) {
					_ = pol.ApplyAutomatic(p2pwire.EventNetworkDrop)
					return nil, fmt.Errorf("%w: resend msg1: %w", p2pwire.ErrFailClosed, err)
				}
			}
			nextRetry = time.Now().Add(msg1RetryInterval)
		}
		recvCtx := ctx
		cancel := func() {}
		if toleratesStale {
			recvCtx, cancel = context.WithDeadline(ctx, nextRetry)
		}
		var msg2 []byte
		if isDG {
			msg2, peerSrc, err = dg.RecvFrameWithSource(recvCtx)
		} else {
			msg2, err = bearer.RecvFrame(recvCtx)
		}
		cancel()
		if toleratesStale && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			continue
		}
		if err != nil {
			_ = pol.ApplyAutomatic(p2pwire.EventNetworkDrop)
			return nil, fmt.Errorf("%w: recv msg2: %w", p2pwire.ErrFailClosed, err)
		}
		if !toleratesStale {
			keys, err = hs.Complete(msg2)
			if err != nil {
				return nil, err
			}
			break
		}
		keys, err = hs.TryComplete(msg2)
		if err == nil {
			break
		}
		attempt++
		if attempt > maxRelayStaleFrames || (!errors.Is(err, p2pcrypto.ErrHandshakeInvalid) && !errors.Is(err, p2pcrypto.ErrHandshakeAuthFail)) {
			return nil, err
		}
	}
	if isDG {
		dg.CommitSource(peerSrc)
		if err := dg.ActivateSessionTags(keys.DemuxRoot, true); err != nil {
			return nil, err
		}
	}
	return &Endpoint{
		Bearer:    bearer,
		Session:   p2pcrypto.NewSession(keys, true),
		LocalID:   local,
		RemotePub: remote,
		Policy:    pol,
		Store:     store,
		DemuxRoot: keys.DemuxRoot,
	}, nil
}

// AcceptSession completes a Hybrid PQ Noise_IK responder handshake over bearer
// against an explicit pinned allowlist of authorized peers.
func AcceptSession(
	ctx context.Context,
	bearer FrameConn,
	local *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
) (*Endpoint, error) {
	return acceptSessionGuarded(ctx, bearer, local, allowedPeers, tier, store, nil)
}

func acceptSessionGuarded(
	ctx context.Context, bearer FrameConn, local *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic, tier p2pwire.TransportMode,
	store *p2pwire.LocalStore, replay *msg1ReplayGuard,
) (*Endpoint, error) {
	if !tier.IsPrivacyP2P() {
		return nil, p2pwire.ErrFailClosed
	}
	pol := p2pwire.NewPolicy(tier)
	var msg1 []byte
	var peerSrc any
	var err error
	if dg, ok := bearer.(DatagramSessionBearer); ok {
		dg.ResetHandshakeTags()
		msg1, peerSrc, err = dg.RecvFrameWithSource(ctx)
	} else {
		msg1, err = bearer.RecvFrame(ctx)
	}
	if err != nil {
		_ = pol.ApplyAutomatic(p2pwire.EventNetworkDrop)
		return nil, fmt.Errorf("%w: recv msg1: %w", p2pwire.ErrFailClosed, err)
	}
	return acceptSessionFromMsg1Guarded(ctx, bearer, local, allowedPeers, tier, store, msg1, peerSrc, replay)
}

func acceptSessionFromMsg1(
	ctx context.Context,
	bearer FrameConn,
	local *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	msg1 []byte,
	peerSrc any,
) (*Endpoint, error) {
	return acceptSessionFromMsg1Guarded(ctx, bearer, local, allowedPeers, tier, store, msg1, peerSrc, nil)
}

func acceptSessionFromMsg1Guarded(
	ctx context.Context, bearer FrameConn, local *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic, tier p2pwire.TransportMode,
	store *p2pwire.LocalStore, msg1 []byte, peerSrc any, replay *msg1ReplayGuard,
) (*Endpoint, error) {
	if !tier.IsPrivacyP2P() {
		return nil, p2pwire.ErrFailClosed
	}
	pol := p2pwire.NewPolicy(tier)
	keys, remote, msg2, err := p2pcrypto.AcceptResponderHandshake(local, allowedPeers, msg1)
	if err != nil {
		return nil, err
	}
	if !replay.RecordIfNew(msg1) {
		return nil, p2pcrypto.ErrReplayDetected
	}
	dg, isDG := bearer.(DatagramSessionBearer)
	if isDG {
		dg.ResetHandshakeTags()
		dg.CommitSource(peerSrc)
		if err := dg.PrepareSessionRecvTags(keys.DemuxRoot, false); err != nil {
			return nil, err
		}
	}
	if err := bearer.SendFrame(ctx, msg2); err != nil {
		_ = pol.ApplyAutomatic(p2pwire.EventNetworkDrop)
		return nil, fmt.Errorf("%w: send msg2: %w", p2pwire.ErrFailClosed, err)
	}
	if !isDG && bearerToleratesStaleFrames(bearer) {
		replay.CacheReply(msg1, bearer, msg2)
	}
	if isDG {
		dg.ActivateSessionSendTags(keys.DemuxRoot, false)
	}
	return &Endpoint{
		Bearer:    bearer,
		Session:   p2pcrypto.NewSession(keys, false),
		LocalID:   local,
		RemotePub: remote,
		Policy:    pol,
		Store:     store,
		DemuxRoot: keys.DemuxRoot,
	}, nil
}
