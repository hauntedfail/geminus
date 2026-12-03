package p2p

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strings"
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
		return nil, fmt.Errorf("%w: send msg1: %w", p2pwire.ErrFailClosed, err)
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
			return nil, fmt.Errorf("%w: recv msg2: %w", p2pwire.ErrFailClosed, err)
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
		return nil, fmt.Errorf("%w: recv msg1: %w", p2pwire.ErrFailClosed, err)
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
		return nil, fmt.Errorf("%w: send msg2: %w", p2pwire.ErrFailClosed, err)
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
		return fmt.Errorf("%w: %w", p2pwire.ErrFailClosed, err)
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
			return nil, fmt.Errorf("%w: %w", p2pwire.ErrFailClosed, err)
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

// AskCallback is invoked by an interactive bridge handler when a remote agent
// needs owner approval or an answer to a structured question mid-turn.
// It sends a peer-signed PeerRecord{Kind: "ask"} and returns the verified
// owner-signed AnswerEnvelope.
type AskCallback func(ctx context.Context, ask p2pwire.AskPayload) (p2pwire.AnswerEnvelope, error)

// ClientAskHandler is invoked on the client side when a peer-signed ask record
// arrives mid-turn. It returns the owner's decision string (choice or JSON answers)
// to be signed in AnswerEnvelope.
type ClientAskHandler func(ctx context.Context, ask p2pwire.AskPayload) (string, error)

// TurnHandler runs on the bridge peer after canonical Ed25519 owner-authority
// and target_peer_pubkey verification succeeds. Calling emitDelta pushes
// coalesced real-time token deltas; returning finalText emits the authoritative
// signed final output record.
type TurnHandler func(ctx context.Context, prompt p2pwire.PromptEnvelope, emitDelta func(string)) (string, error)

// InteractiveTurnHandler extends TurnHandler with bidirectional mid-turn owner
// asks (both tool permissions and general agent questions).
type InteractiveTurnHandler func(ctx context.Context, prompt p2pwire.PromptEnvelope, emitDelta func(string), askOwner AskCallback) (string, error)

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
	return e.ServeOneTurnInteractive(ctx, ownerPubs, coalesceWindow, emitCover, func(tctx context.Context, prompt p2pwire.PromptEnvelope, emitDelta func(string), _ AskCallback) (string, error) {
		return handler(tctx, prompt, emitDelta)
	})
}

// ServeOneTurnInteractive serves one turn with bidirectional ask/answer support.
func (e *Endpoint) ServeOneTurnInteractive(
	ctx context.Context,
	ownerPubs []ed25519.PublicKey,
	coalesceWindow time.Duration,
	emitCover bool,
	handler InteractiveTurnHandler,
) error {
	dec, err := e.RecvEncrypted(ctx)
	if err != nil {
		return err
	}
	return e.serveDecodedTurnInteractive(ctx, dec, ownerPubs, coalesceWindow, emitCover, nil, handler)
}

func (e *Endpoint) serveDecodedTurn(
	ctx context.Context,
	dec *p2pcrypto.DecodedFrame,
	ownerPubs []ed25519.PublicKey,
	coalesceWindow time.Duration,
	emitCover bool,
	handler TurnHandler,
) error {
	return e.serveDecodedTurnInteractive(ctx, dec, ownerPubs, coalesceWindow, emitCover, nil, func(tctx context.Context, prompt p2pwire.PromptEnvelope, emitDelta func(string), _ AskCallback) (string, error) {
		return handler(tctx, prompt, emitDelta)
	})
}

func (e *Endpoint) serveDecodedTurnInteractive(
	ctx context.Context,
	dec *p2pcrypto.DecodedFrame,
	ownerPubs []ed25519.PublicKey,
	coalesceWindow time.Duration,
	emitCover bool,
	answersCh <-chan *p2pcrypto.DecodedFrame,
	handler InteractiveTurnHandler,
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

	var sendMu sync.Mutex
	var seq uint64
	sendRecord := func(rec p2pwire.PeerRecord) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		seq++
		rec.Seq = seq
		signed, err := p2pwire.SignPeerRecord(e.LocalID.SignPriv, rec)
		if err != nil {
			return err
		}
		if rec.Final && e.Store != nil {
			if err := e.Store.Append(prompt.SessionID, signed); err != nil {
				return err
			}
		}
		raw, err := p2pwire.MarshalJSON(signed)
		if err != nil {
			return err
		}
		return e.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindData, raw)
	}

	sendErrCh := make(chan error, 1)
	coal := p2pcrypto.NewStreamCoalescer(coalesceWindow, emitCover, func(b p2pcrypto.CoalescedBatch) error {
		if b.Cover {
			sendMu.Lock()
			defer sendMu.Unlock()
			return e.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindCover, nil)
		}
		body, _ := json.Marshal(map[string]string{"delta": string(b.Data)})
		return sendRecord(p2pwire.PeerRecord{
			Kind:      "stream_delta",
			SessionID: prompt.SessionID,
			TurnNonce: prompt.TurnNonce,
			Final:     false,
			OK:        true,
			Body:      body,
			Timestamp: time.Now().Unix(),
		})
	})
	coal.Start()

	askOwner := func(askCtx context.Context, ask p2pwire.AskPayload) (p2pwire.AnswerEnvelope, error) {
		if strings.TrimSpace(ask.RequestID) == "" {
			return p2pwire.AnswerEnvelope{}, p2pwire.ErrInvalidEnvelope
		}
		body, err := json.Marshal(ask)
		if err != nil {
			return p2pwire.AnswerEnvelope{}, err
		}
		if err := sendRecord(p2pwire.PeerRecord{
			Kind:      "ask",
			SessionID: prompt.SessionID,
			TurnNonce: prompt.TurnNonce,
			Final:     false,
			OK:        true,
			Body:      body,
			Timestamp: time.Now().Unix(),
		}); err != nil {
			return p2pwire.AnswerEnvelope{}, err
		}
		for {
			var ansFrame *p2pcrypto.DecodedFrame
			if answersCh != nil {
				select {
				case <-askCtx.Done():
					return p2pwire.AnswerEnvelope{}, askCtx.Err()
				case <-ctx.Done():
					return p2pwire.AnswerEnvelope{}, ctx.Err()
				case f, ok := <-answersCh:
					if !ok || f == nil {
						return p2pwire.AnswerEnvelope{}, ErrClosed
					}
					ansFrame = f
				}
			} else {
				var rerr error
				ansFrame, rerr = e.RecvEncrypted(askCtx)
				if rerr != nil {
					return p2pwire.AnswerEnvelope{}, rerr
				}
			}
			var ans p2pwire.AnswerEnvelope
			if err := json.Unmarshal(ansFrame.Payload, &ans); err != nil {
				continue
			}
			if err := p2pwire.VerifyAnswerForTarget(ans, e.LocalID.SignPub, ownerPubs); err != nil {
				return p2pwire.AnswerEnvelope{}, err
			}
			if ans.SessionID != prompt.SessionID || ans.TurnNonce != prompt.TurnNonce || ans.RequestID != ask.RequestID {
				continue
			}
			return ans, nil
		}
	}

	finalText, runErr := handler(ctx, prompt, func(delta string) {
		coal.Push([]byte(delta))
	}, askOwner)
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

	okFlag := runErr == nil
	if runErr != nil && finalText == "" {
		finalText = runErr.Error()
	}
	body, _ := json.Marshal(map[string]string{"text": finalText})
	return sendRecord(p2pwire.PeerRecord{
		Kind:      "output",
		SessionID: prompt.SessionID,
		TurnNonce: prompt.TurnNonce,
		Final:     true,
		OK:        okFlag,
		Body:      body,
		Timestamp: time.Now().Unix(),
	})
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
	return e.SendPromptAndRecvInteractive(ctx, ownerPriv, prompt, onDelta, nil)
}

// SendPromptAndRecvInteractive executes one P2P turn while handling any
// peer-signed mid-turn ask records (both tool permissions and general agent
// questions) by invoking onAsk and returning an owner-signed AnswerEnvelope.
func (e *Endpoint) SendPromptAndRecvInteractive(
	ctx context.Context,
	ownerPriv ed25519.PrivateKey,
	prompt p2pwire.PromptEnvelope,
	onDelta func(string),
	onAsk ClientAskHandler,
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
		return "", fmt.Errorf("%w: %w", ErrPromptNotSent, err)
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
		// Discard stale frames belonging to a previous timed-out or canceled turn
		// so a surviving connection stays cleanly synchronized across turns.
		if (rec.SessionID != "" && rec.SessionID != prompt.SessionID) ||
			(rec.TurnNonce != "" && rec.TurnNonce != prompt.TurnNonce) {
			continue
		}
		switch rec.Kind {
		case "stream_delta":
			var d struct {
				Delta string `json:"delta"`
			}
			if json.Unmarshal(rec.Body, &d) == nil && onDelta != nil {
				onDelta(d.Delta)
			}
		case "ask":
			var ask p2pwire.AskPayload
			if err := json.Unmarshal(rec.Body, &ask); err != nil || strings.TrimSpace(ask.RequestID) == "" {
				return "", p2pwire.ErrInvalidEnvelope
			}
			decision := "deny"
			if onAsk != nil {
				ans, askErr := onAsk(ctx, ask)
				if askErr != nil {
					if ctx.Err() != nil {
						return "", ctx.Err()
					}
					decision = "deny"
				} else if strings.TrimSpace(ans) != "" {
					decision = ans
				}
			}
			signedAns, err := p2pwire.SignAnswer(ownerPriv, e.RemotePub.SignPub, p2pwire.AnswerEnvelope{
				SessionID: prompt.SessionID,
				TurnNonce: prompt.TurnNonce,
				RequestID: ask.RequestID,
				Decision:  decision,
				Timestamp: time.Now().Unix(),
			})
			if err != nil {
				return "", err
			}
			ansRaw, err := p2pwire.MarshalJSON(signedAns)
			if err != nil {
				return "", err
			}
			if err := e.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindData, ansRaw); err != nil {
				return "", err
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
