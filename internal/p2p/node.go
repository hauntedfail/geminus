package p2p

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
)

// Endpoint composes Layer 1 (FrameConn), Layer 2 (Hybrid PQ Noise_IK +
// Double Ratchet + strict bucket padding), and Layer 3 (canonical Ed25519
// owner-authority records + fail-closed policy + encrypted LocalStore).
type Endpoint struct {
	Bearer    FrameConn
	Session   *p2pcrypto.Session
	LocalID   *p2pcrypto.PeerIdentity
	RemotePub p2pcrypto.PeerPublic
	Policy    *p2pwire.Policy
	Store     *p2pwire.LocalStore
	DemuxRoot [32]byte
	sendMu    sync.Mutex
}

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
	if err := bearer.SendFrame(ctx, msg1); err != nil {
		_ = pol.ApplyAutomatic(p2pwire.EventNetworkDrop)
		return nil, fmt.Errorf("%w: send msg1: %v", p2pwire.ErrFailClosed, err)
	}
	const maxRelayStaleFrames = 16
	_, isRelay := bearer.(*RelayFrameConn)
	var keys *p2pcrypto.SessionKeys
	var udpSrc *net.UDPAddr
	for attempt := 0; ; attempt++ {
		var msg2 []byte
		if udp, ok := bearer.(*UDPPeerEndpoint); ok {
			msg2, udpSrc, err = udp.recvFrameWithAddr(ctx)
		} else {
			msg2, err = bearer.RecvFrame(ctx)
		}
		if err != nil {
			_ = pol.ApplyAutomatic(p2pwire.EventNetworkDrop)
			return nil, fmt.Errorf("%w: recv msg2: %v", p2pwire.ErrFailClosed, err)
		}
		if !isRelay {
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
		if attempt >= maxRelayStaleFrames || (!errors.Is(err, p2pcrypto.ErrHandshakeInvalid) && !errors.Is(err, p2pcrypto.ErrHandshakeAuthFail)) {
			return nil, err
		}
	}
	if udp, ok := bearer.(*UDPPeerEndpoint); ok {
		udp.commitRemoteAddr(udpSrc)
		if err := udp.ActivateSessionTags(keys.DemuxRoot, true); err != nil {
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
	if !tier.IsPrivacyP2P() {
		return nil, p2pwire.ErrFailClosed
	}
	pol := p2pwire.NewPolicy(tier)
	var msg1 []byte
	var udpSrc *net.UDPAddr
	var err error
	if udp, ok := bearer.(*UDPPeerEndpoint); ok {
		udp.ResetHandshakeTags()
		msg1, udpSrc, err = udp.recvFrameWithAddr(ctx)
	} else {
		msg1, err = bearer.RecvFrame(ctx)
	}
	if err != nil {
		_ = pol.ApplyAutomatic(p2pwire.EventNetworkDrop)
		return nil, fmt.Errorf("%w: recv msg1: %v", p2pwire.ErrFailClosed, err)
	}
	return acceptSessionFromMsg1(ctx, bearer, local, allowedPeers, tier, store, msg1, udpSrc)
}

func acceptSessionFromMsg1(
	ctx context.Context,
	bearer FrameConn,
	local *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	msg1 []byte,
	udpSrc *net.UDPAddr,
) (*Endpoint, error) {
	if !tier.IsPrivacyP2P() {
		return nil, p2pwire.ErrFailClosed
	}
	pol := p2pwire.NewPolicy(tier)
	keys, remote, msg2, err := p2pcrypto.AcceptResponderHandshake(local, allowedPeers, msg1)
	if err != nil {
		return nil, err
	}
	if udp, ok := bearer.(*UDPPeerEndpoint); ok {
		udp.ResetHandshakeTags()
		udp.commitRemoteAddr(udpSrc)
		if err := udp.prepareSessionRecvTags(keys.DemuxRoot, false); err != nil {
			return nil, err
		}
	}
	if err := bearer.SendFrame(ctx, msg2); err != nil {
		_ = pol.ApplyAutomatic(p2pwire.EventNetworkDrop)
		return nil, fmt.Errorf("%w: send msg2: %v", p2pwire.ErrFailClosed, err)
	}
	if udp, ok := bearer.(*UDPPeerEndpoint); ok {
		udp.activateSessionSendTags(keys.DemuxRoot, false)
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

// SendEncrypted seals payload into a strictly bucket-padded Layer 2 frame and sends it.
func (e *Endpoint) SendEncrypted(ctx context.Context, streamClass, kind uint8, payload []byte) error {
	e.sendMu.Lock()
	defer e.sendMu.Unlock()
	frame, err := e.Session.Seal(streamClass, kind, payload)
	if err != nil {
		return err
	}
	if err := e.Bearer.SendFrame(ctx, frame); err != nil {
		_ = e.Policy.ApplyAutomatic(p2pwire.EventNetworkDrop)
		return fmt.Errorf("%w: %v", p2pwire.ErrFailClosed, err)
	}
	return nil
}

// RecvEncrypted reads the next authenticated Layer 2 data frame, silently discarding
// authenticated cover ticks after verifying their AEAD tag and replay sequence.
func (e *Endpoint) RecvEncrypted(ctx context.Context) (*p2pcrypto.DecodedFrame, error) {
	udp, isUDP := e.Bearer.(*UDPPeerEndpoint)
	for {
		var raw []byte
		var udpSrc *net.UDPAddr
		var err error
		if isUDP {
			raw, udpSrc, err = udp.recvFrameWithAddr(ctx)
		} else {
			raw, err = e.Bearer.RecvFrame(ctx)
		}
		if err != nil {
			_ = e.Policy.ApplyAutomatic(p2pwire.EventNetworkDrop)
			return nil, fmt.Errorf("%w: %v", p2pwire.ErrFailClosed, err)
		}
		dec, err := e.Session.Open(raw)
		if err != nil {
			// On a shared blind relay slot, multiple concurrent Noise_IK
			// sessions for the same peer share the return slot. Frames sealed
			// under a different session's keys (or another session's msg2)
			// fail the O(1) session-bound tag check without mutating ratchet
			// state; skip them while still failing closed on replay/rollback.
			if _, isRelay := e.Bearer.(*RelayFrameConn); isRelay &&
				!errors.Is(err, p2pcrypto.ErrReplayDetected) &&
				!errors.Is(err, p2pcrypto.ErrEpochRollback) {
				continue
			}
			return nil, err
		}
		if isUDP {
			udp.commitRemoteAddr(udpSrc)
		}
		if dec.Kind == p2pcrypto.FrameKindCover {
			continue
		}
		return dec, nil
	}
}

// TurnHandler runs on the bridge peer after canonical Ed25519 owner-authority
// and target_peer_pubkey verification succeeds. Calling emitDelta pushes
// coalesced real-time token deltas; returning finalText emits the authoritative
// signed final output record.
type TurnHandler func(ctx context.Context, prompt p2pwire.PromptEnvelope, emitDelta func(string)) (string, error)

// ServeOneTurn receives one owner-signed PromptEnvelope, strictly enforces
// target_peer_pubkey binding, persists to encrypted LocalStore (if configured),
// streams coalesced/bucketed deltas (with optional cover ticks), and emits the
// peer-signed final output record.
func (e *Endpoint) ServeOneTurn(
	ctx context.Context,
	ownerPubs []ed25519.PublicKey,
	coalesceWindow time.Duration,
	emitCover bool,
	handler TurnHandler,
) error {
	dec, err := e.RecvEncrypted(ctx)
	if err != nil {
		return err
	}
	return e.serveDecodedTurn(ctx, dec, ownerPubs, coalesceWindow, emitCover, handler)
}

func (e *Endpoint) serveDecodedTurn(
	ctx context.Context,
	dec *p2pcrypto.DecodedFrame,
	ownerPubs []ed25519.PublicKey,
	coalesceWindow time.Duration,
	emitCover bool,
	handler TurnHandler,
) error {
	if dec.StreamClass != p2pwire.StreamInteractive {
		return errors.New("p2p: unexpected stream class for turn")
	}
	var prompt p2pwire.PromptEnvelope
	if err := json.Unmarshal(dec.Payload, &prompt); err != nil {
		return p2pwire.ErrInvalidEnvelope
	}
	if err := p2pwire.VerifyPromptForTarget(prompt, e.LocalID.SignPub, ownerPubs); err != nil {
		return err
	}
	if e.Store != nil {
		if err := e.Store.Append(prompt.SessionID, prompt); err != nil {
			return err
		}
	}

	var seq uint64
	sendErrCh := make(chan error, 1)
	coal := p2pcrypto.NewStreamCoalescer(coalesceWindow, emitCover, func(b p2pcrypto.CoalescedBatch) error {
		if b.Cover {
			return e.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindCover, nil)
		}
		seq++
		body, _ := json.Marshal(map[string]string{"delta": string(b.Data)})
		rec, err := p2pwire.SignPeerRecord(e.LocalID.SignPriv, p2pwire.PeerRecord{
			Kind:      "stream_delta",
			SessionID: prompt.SessionID,
			TurnNonce: prompt.TurnNonce,
			Seq:       seq,
			Final:     false,
			OK:        true,
			Body:      body,
			Timestamp: time.Now().Unix(),
		})
		if err != nil {
			return err
		}
		raw, err := p2pwire.MarshalJSON(rec)
		if err != nil {
			return err
		}
		return e.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindData, raw)
	})
	coal.Start()

	finalText, runErr := handler(ctx, prompt, func(delta string) {
		coal.Push([]byte(delta))
	})
	if err := coal.Close(); err != nil {
		select {
		case sendErrCh <- err:
		default:
		}
	}
	select {
	case err := <-sendErrCh:
		return err
	default:
	}

	seq++
	okFlag := runErr == nil
	if runErr != nil && finalText == "" {
		finalText = runErr.Error()
	}
	body, _ := json.Marshal(map[string]string{"text": finalText})
	finalRec, err := p2pwire.SignPeerRecord(e.LocalID.SignPriv, p2pwire.PeerRecord{
		Kind:      "output",
		SessionID: prompt.SessionID,
		TurnNonce: prompt.TurnNonce,
		Seq:       seq,
		Final:     true,
		OK:        okFlag,
		Body:      body,
		Timestamp: time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	if e.Store != nil {
		if err := e.Store.Append(prompt.SessionID, finalRec); err != nil {
			return err
		}
	}
	raw, err := p2pwire.MarshalJSON(finalRec)
	if err != nil {
		return err
	}
	return e.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindData, raw)
}

// SendPromptAndRecv signs a PromptEnvelope canonically to e.RemotePub.SignPub,
// sends it encrypted, verifies all peer-signed streaming deltas, and returns
// the final peer-signed output text.
func (e *Endpoint) SendPromptAndRecv(
	ctx context.Context,
	ownerPriv ed25519.PrivateKey,
	prompt p2pwire.PromptEnvelope,
	onDelta func(string),
) (string, error) {
	signed, err := p2pwire.SignPrompt(ownerPriv, e.RemotePub.SignPub, prompt)
	if err != nil {
		return "", err
	}
	raw, err := p2pwire.MarshalJSON(signed)
	if err != nil {
		return "", err
	}
	if err := e.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindData, raw); err != nil {
		return "", err
	}
	for {
		dec, err := e.RecvEncrypted(ctx)
		if err != nil {
			return "", err
		}
		var rec p2pwire.PeerRecord
		if err := json.Unmarshal(dec.Payload, &rec); err != nil {
			return "", p2pwire.ErrInvalidEnvelope
		}
		if err := p2pwire.VerifyPeerRecord(rec, e.RemotePub.SignPub); err != nil {
			return "", err
		}
		switch rec.Kind {
		case "stream_delta":
			var d struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(rec.Body, &d) == nil && onDelta != nil {
				onDelta(d.Delta)
			}
		case "output":
			var o struct {
				Text string `json:"text"`
			}
			if err := json.Unmarshal(rec.Body, &o); err != nil {
				return "", err
			}
			if !rec.OK {
				return o.Text, errors.New(o.Text)
			}
			return o.Text, nil
		}
	}
}
