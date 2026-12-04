package chat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"go/parser"
	"go/token"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hauntedfail/geminus/internal/p2p"
	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
)

func mustRandomRelaySlotHex(t *testing.T) (string, [p2p.RelaySlotSize]byte) {
	t.Helper()
	var s [p2p.RelaySlotSize]byte
	if _, err := rand.Read(s[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(s[:]), s
}

func startRelayAndNodeForChatTest(
	t *testing.T,
	ctx context.Context,
	peerID *p2pcrypto.PeerIdentity,
	clientPub p2pcrypto.PeerPublic,
	ownerPub ed25519.PublicKey,
	handler p2p.TurnHandler,
) (relay *p2p.BlindRelayServer, wsURL, slotC2SHex, slotS2CHex string) {
	t.Helper()
	relay = p2p.NewBlindRelayServer("/geminise/relay")
	srv := httptest.NewServer(relay)
	t.Cleanup(srv.Close)
	wsURL = "ws" + strings.TrimPrefix(srv.URL, "http") + "/geminise/relay"

	slotC2SHex, slotC2S := mustRandomRelaySlotHex(t)
	slotS2CHex, slotS2C := mustRandomRelaySlotHex(t)

	// Start a persistent serve loop that reconnects when relay.CloseAll() fires.
	go func() {
		for ctx.Err() == nil {
			rc, err := p2p.DialRelay1HopContext(ctx, wsURL, nil, slotS2C, slotC2S)
			if err != nil {
				time.Sleep(30 * time.Millisecond)
				continue
			}
			ep, err := p2p.AcceptSession(ctx, rc, peerID, []p2pcrypto.PeerPublic{clientPub}, p2pwire.ModeP2PPrivacyTier1, nil)
			if err != nil {
				_ = rc.Close()
				time.Sleep(30 * time.Millisecond)
				continue
			}
			for ctx.Err() == nil {
				if err := ep.ServeOneTurn(ctx, []ed25519.PublicKey{ownerPub}, 15*time.Millisecond, false, handler); err != nil {
					break
				}
			}
			_ = rc.Close()
			time.Sleep(20 * time.Millisecond)
		}
	}()
	// Allow initial subscription to register.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if relay.Metrics().ActiveConns >= 1 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	return relay, wsURL, slotC2SHex, slotS2CHex
}

func TestP2PConnectorAutoReconnectsAfterIdleRelayDrop(t *testing.T) {
	dir, clientID, peerID, ownerPub, clientKeyPath, peerPubPath, ownerKeyPath := setupP2PTestKeys(t)
	_ = dir
	ownerPriv, err := p2p.LoadOwnerPrivateKey(ownerKeyPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	relay, wsURL, slotC2SHex, slotS2CHex := startRelayAndNodeForChatTest(
		t, ctx, peerID, clientID.Public(), ownerPub,
		func(tctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
			out := "OK:" + p.SessionID + ":" + p.Payload
			emit(out)
			return out, nil
		},
	)

	cfg := p2pConfig{
		enabled:     true,
		tier:        1,
		identity:    clientKeyPath,
		peerPub:     peerPubPath,
		ownerKey:    ownerKeyPath,
		relayURL:    wsURL,
		slotIn:      slotS2CHex,
		slotOut:     slotC2SHex,
		runtime:     "hermes",
		cwd:         ".",
		timeout:     5 * time.Second,
		turnTimeout: 5 * time.Second,
	}
	bearer, err := dialP2PBearer(ctx, cfg, clientID, peerID.Public())
	if err != nil {
		t.Fatalf("initial dial: %v", err)
	}
	ep, err := p2p.DialSession(ctx, bearer, clientID, peerID.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("initial DialSession: %v", err)
	}
	conn := newP2PConnector(ctx, cfg, clientID, peerID.Public(), p2pwire.ModeP2PPrivacyTier1, nil, ep)
	defer conn.Close()

	// Turn 1 succeeds over initial connection.
	got1, err := conn.SendTurn(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "sess-resil",
		TurnNonce: "n1",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "FIRST",
		Timestamp: time.Now().Unix(),
	}, nil, nil, nil)
	if err != nil || got1 != "OK:sess-resil:FIRST" {
		t.Fatalf("turn 1 = (%q, %v), want OK:sess-resil:FIRST", got1, err)
	}

	// Simulate relay restart / Cloudflare idle drop by closing every active WS.
	relay.CloseAll()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !conn.IsClosed() {
		time.Sleep(15 * time.Millisecond)
	}
	if !conn.IsClosed() {
		t.Fatalf("expected client bearer to detect idle close promptly")
	}

	// Turn 2 must automatically reconnect (same sessionID) and succeed cleanly!
	var statuses []string
	got2, err := conn.SendTurn(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "sess-resil",
		TurnNonce: "n2",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "SECOND_AFTER_DROP",
		Timestamp: time.Now().Unix(),
	}, nil, nil, func(s string) { statuses = append(statuses, s) })
	if err != nil || got2 != "OK:sess-resil:SECOND_AFTER_DROP" {
		t.Fatalf("turn 2 after idle drop = (%q, %v), want OK:sess-resil:SECOND_AFTER_DROP", got2, err)
	}
	if conn.ReconnectCount() < 1 {
		t.Fatalf("expected ReconnectCount >= 1, got %d", conn.ReconnectCount())
	}
	if len(statuses) == 0 {
		t.Fatalf("expected user-visible reconnect status message")
	}
}

func TestP2PConnectorMidTurnDropDoesNotReplayButRecoversNextTurn(t *testing.T) {
	_, clientID, peerID, ownerPub, clientKeyPath, peerPubPath, ownerKeyPath := setupP2PTestKeys(t)
	ownerPriv, err := p2p.LoadOwnerPrivateKey(ownerKeyPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var relayRef *p2p.BlindRelayServer
	var dropOnce sync.Once
	var turn1Executions atomic.Int32
	relay, wsURL, slotC2SHex, slotS2CHex := startRelayAndNodeForChatTest(
		t, ctx, peerID, clientID.Public(), ownerPub,
		func(tctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
			if p.Payload == "MID_TURN_DROP" {
				turn1Executions.Add(1)
				// Kill the relay connection mid-turn after the prompt is already executing.
				dropOnce.Do(func() {
					relayRef.CloseAll()
				})
				time.Sleep(50 * time.Millisecond)
				return "SHOULD_NOT_ARRIVE", nil
			}
			out := "RECOVERED:" + p.Payload
			emit(out)
			return out, nil
		},
	)
	relayRef = relay

	cfg := p2pConfig{
		enabled:     true,
		tier:        1,
		identity:    clientKeyPath,
		peerPub:     peerPubPath,
		ownerKey:    ownerKeyPath,
		relayURL:    wsURL,
		slotIn:      slotS2CHex,
		slotOut:     slotC2SHex,
		runtime:     "hermes",
		cwd:         ".",
		timeout:     5 * time.Second,
		turnTimeout: 5 * time.Second,
	}
	bearer, err := dialP2PBearer(ctx, cfg, clientID, peerID.Public())
	if err != nil {
		t.Fatal(err)
	}
	ep, err := p2p.DialSession(ctx, bearer, clientID, peerID.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn := newP2PConnector(ctx, cfg, clientID, peerID.Public(), p2pwire.ModeP2PPrivacyTier1, nil, ep)
	defer conn.Close()

	// Turn 1 drops mid-turn: must fail (no duplicate replay) AND reconnect for next turn.
	_, err = conn.SendTurn(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "sess-mid",
		TurnNonce: "mid-1",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "MID_TURN_DROP",
		Timestamp: time.Now().Unix(),
	}, nil, nil, nil)
	if err == nil {
		t.Fatalf("expected error on mid-turn drop")
	}
	if turn1Executions.Load() != 1 {
		t.Fatalf("non-idempotent mid-turn prompt executed %d times, want exactly 1", turn1Executions.Load())
	}

	// Turn 2 must succeed without reopening the client!
	got2, err := conn.SendTurn(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "sess-mid",
		TurnNonce: "mid-2",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "NEXT_TURN",
		Timestamp: time.Now().Unix(),
	}, nil, nil, nil)
	if err != nil || got2 != "RECOVERED:NEXT_TURN" {
		t.Fatalf("turn 2 after mid-turn drop = (%q, %v), want RECOVERED:NEXT_TURN", got2, err)
	}
}

func TestP2PConnectorTurnTimeoutKeepsConnectionAlive(t *testing.T) {
	_, clientID, peerID, ownerPub, clientKeyPath, peerPubPath, ownerKeyPath := setupP2PTestKeys(t)
	ownerPriv, err := p2p.LoadOwnerPrivateKey(ownerKeyPath)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	_, wsURL, slotC2SHex, slotS2CHex := startRelayAndNodeForChatTest(
		t, ctx, peerID, clientID.Public(), ownerPub,
		func(tctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
			if p.Payload == "SLOW_TURN" {
				time.Sleep(250 * time.Millisecond)
				return "LATE", nil
			}
			return "FAST:" + p.Payload, nil
		},
	)

	cfg := p2pConfig{
		enabled:     true,
		tier:        1,
		identity:    clientKeyPath,
		peerPub:     peerPubPath,
		ownerKey:    ownerKeyPath,
		relayURL:    wsURL,
		slotIn:      slotS2CHex,
		slotOut:     slotC2SHex,
		runtime:     "hermes",
		cwd:         ".",
		timeout:     5 * time.Second,
		turnTimeout: 5 * time.Second,
	}
	bearer, err := dialP2PBearer(ctx, cfg, clientID, peerID.Public())
	if err != nil {
		t.Fatal(err)
	}
	ep, err := p2p.DialSession(ctx, bearer, clientID, peerID.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn := newP2PConnector(ctx, cfg, clientID, peerID.Public(), p2pwire.ModeP2PPrivacyTier1, nil, ep)
	defer conn.Close()

	// Turn 1 times out cleanly without tearing down the WebSocket.
	tctx, tcancel := context.WithTimeout(ctx, 80*time.Millisecond)
	_, err = conn.SendTurn(tctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "sess-to",
		TurnNonce: "to-1",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "SLOW_TURN",
		Timestamp: time.Now().Unix(),
	}, nil, nil, nil)
	tcancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded on slow turn, got %v", err)
	}
	if conn.IsClosed() {
		t.Fatalf("connection should stay open after a turn timeout")
	}
	// Turn 2 must succeed directly on the SAME surviving socket while discarding
	// Turn 1's late "LATE" output record via turn_nonce matching.
	got, err := conn.SendTurn(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "sess-to",
		TurnNonce: "to-2",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "AFTER_TIMEOUT",
		Timestamp: time.Now().Unix(),
	}, nil, nil, nil)
	if err != nil || got != "FAST:AFTER_TIMEOUT" {
		t.Fatalf("turn after timeout = (%q, %v), want FAST:AFTER_TIMEOUT", got, err)
	}
	if conn.ReconnectCount() != 0 {
		t.Fatalf("expected 0 reconnects when surviving socket handles post-timeout turn, got %d", conn.ReconnectCount())
	}
}

func TestP2PConnectorSwitchReconnectUsesNewRouteAndSession(t *testing.T) {
	for _, tor := range []bool{false, true} {
		name := "tier1"
		if tor {
			name = "tier2"
		}
		t.Run(name, func(t *testing.T) {
			_, clientID, peerID, ownerPub, _, _, ownerKeyPath := setupP2PTestKeys(t)
			ownerPriv, err := p2p.LoadOwnerPrivateKey(ownerKeyPath)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			old, oldAccepts := startChatStreamPeer(t, ctx, peerID, clientID, ownerPub, false)
			next, newAccepts := startChatStreamPeer(t, ctx, peerID, clientID, ownerPub, tor)
			cfg := p2pConfig{tier: 1, timeout: time.Second, cover: true, transportName: "old", transportSpec: &old,
				transports: map[string]p2p.TransportSpec{"old": old, "next": next}}
			fc, err := dialP2PBearer(ctx, cfg, clientID, peerID.Public())
			if err != nil {
				t.Fatal(err)
			}
			ep, err := p2p.DialSession(ctx, fc, clientID, peerID.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
			if err != nil {
				_ = fc.Close()
				t.Fatal(err)
			}
			conn := newP2PConnector(ctx, cfg, clientID, peerID.Public(), p2pwire.ModeP2PPrivacyTier1, nil, ep)
			defer conn.Close()
			send := func(nonce string) {
				t.Helper()
				got, err := conn.SendTurn(ctx, ownerPriv, p2pwire.PromptEnvelope{
					SessionID: "preserved", TurnNonce: nonce, Payload: nonce, Runtime: "hermes", CWD: ".", Timestamp: time.Now().Unix(),
				}, nil, nil, nil)
				if err != nil || got != "preserved:"+nonce {
					t.Fatalf("turn %s = %q, %v", nonce, got, err)
				}
			}
			send("before-switch")
			if _, err := conn.SwitchTransport(ctx, cfg, "missing"); err == nil {
				t.Fatal("missing route accepted")
			}
			if conn.Endpoint() != ep || conn.Config().transportName != "old" || p2p.IsBearerClosed(fc) {
				t.Fatal("failed switch replaced or closed old endpoint")
			}
			// Read accessors concurrently with switch/reconnect under the race detector.
			readCtx, stopReads := context.WithCancel(ctx)
			var readers sync.WaitGroup
			readers.Add(1)
			go func() {
				defer readers.Done()
				for readCtx.Err() == nil {
					_ = conn.Config()
					_ = conn.Tier()
					_ = conn.Endpoint()
					_ = conn.ReconnectCount()
				}
			}()
			defer func() { stopReads(); readers.Wait() }()
			newEP, err := conn.SwitchTransport(ctx, cfg, "next")
			if err != nil {
				t.Fatal(err)
			}
			if !p2p.IsBearerClosed(fc) || newEP == ep || conn.Endpoint() != newEP {
				t.Fatal("old endpoint not closed or new endpoint not published")
			}
			send("after-switch")
			// Force the idle-drop path, then explicitly reconnect too.
			_ = newEP.Bearer.Close()
			send("after-auto-reconnect")
			if _, err := conn.Reconnect(ctx); err != nil {
				t.Fatal(err)
			}
			send("after-manual-reconnect")
			if oldAccepts.Load() != 1 || newAccepts.Load() != 3 || conn.ReconnectCount() != 2 {
				t.Fatalf("wrong route dialed: old=%d new=%d reconnects=%d", oldAccepts.Load(), newAccepts.Load(), conn.ReconnectCount())
			}
			wantTier := p2pwire.ModeP2PPrivacyTier1
			if tor {
				wantTier = p2pwire.ModeP2PPrivacyTier2
			}
			if conn.Tier() != wantTier || conn.Config().transportName != "next" || conn.Config().transportSpec.Addr != next.Addr {
				t.Fatal("connector retained stale config or tier")
			}
			conn.mu.Lock()
			coverActive := conn.coverCancel != nil
			conn.mu.Unlock()
			if !coverActive {
				t.Fatal("cover loop not restarted")
			}
		})
	}
}

func TestP2PReconnectZeroHonchoOrOTAImports(t *testing.T) {
	for _, file := range []string{"p2p_reconnect.go", "p2p_session.go", "p2p_transport.go"} {
		f, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("parse %s: %v", file, err)
		}
		forbidden := []string{"internal/honcho", "internal/updates", "net/http"}
		if file != "p2p_transport.go" {
			forbidden = append(forbidden, "internal/profile")
		}
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			for _, bad := range forbidden {
				if strings.Contains(path, bad) {
					t.Fatalf("IF-5/IF-9 violation: %s imports forbidden package %q", file, path)
				}
			}
		}
	}
}
