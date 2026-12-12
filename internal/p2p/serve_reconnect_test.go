package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func mustRandomSlot(t *testing.T) [RelaySlotSize]byte {
	t.Helper()
	var s [RelaySlotSize]byte
	if _, err := rand.Read(s[:]); err != nil {
		t.Fatal(err)
	}
	return s
}

func startTestRelay(t *testing.T) (*BlindRelayServer, *httptest.Server, string) {
	t.Helper()
	relay := NewBlindRelayServer("/geminise/relay")
	srv := httptest.NewServer(relay)
	t.Cleanup(srv.Close)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/geminise/relay"
	return relay, srv, wsURL
}

func TestServeRelayImmediateReconnectAfterAbruptDisconnectAndReplayDefense(t *testing.T) {
	_, _, wsURL := startTestRelay(t)
	idClient, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idPeer, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idRogue, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	slotC2S := mustRandomSlot(t)
	slotS2C := mustRandomSlot(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var nodeOut syncBuffer
	nodeDone := make(chan error, 1)
	go func() {
		nodeDone <- runCLIRelayServeNode(
			ctx,
			wsURL,
			slotS2C, // server sends on S2C
			slotC2S, // server receives on C2S
			idPeer,
			[]p2pcrypto.PeerPublic{idClient.Public()},
			p2pwire.ModeP2PPrivacyTier1,
			nil,
			[]ed25519.PublicKey{ownerPub},
			false,
			func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
				out := "OK:" + p.Payload
				emit(out)
				return out, nil
			},
			&nodeOut,
		)
	}()

	// Wait briefly for server relay subscription.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(nodeOut.String(), "READY RELAY") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Capture a raw msg1 from Client #1 to test replay defense later.
	hs1, rawMsg1, err := p2pcrypto.NewInitiatorHandshake(idClient, idPeer.Public())
	if err != nil {
		t.Fatal(err)
	}
	defer hs1.Close()

	// 1) Client #1 connects and IMMEDIATELY disconnects (simulating ^C at prompt with 0 turns).
	c1, err := DialRelay1HopContext(ctx, wsURL, nil, slotC2S, slotS2C)
	if err != nil {
		t.Fatalf("client 1 dial relay: %v", err)
	}
	if err := c1.SendFrame(ctx, rawMsg1); err != nil {
		t.Fatalf("client 1 send msg1: %v", err)
	}
	msg2, err := c1.RecvFrame(ctx)
	if err != nil {
		t.Fatalf("client 1 recv msg2: %v", err)
	}
	if _, err := hs1.Complete(msg2); err != nil {
		t.Fatalf("client 1 complete handshake: %v", err)
	}
	// Abrupt close with zero turns (exact ^C scenario).
	_ = c1.Close()

	// 2) Client #2 connects IMMEDIATELY after Client #1's abrupt close.
	c2, err := DialRelay1HopContext(ctx, wsURL, nil, slotC2S, slotS2C)
	if err != nil {
		t.Fatalf("client 2 dial relay: %v", err)
	}
	defer func() { _ = c2.Close() }()
	ep2, err := DialSession(ctx, c2, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("client 2 DialSession after abrupt disconnect failed: %v", err)
	}

	// 3) Adversarial check: inject (a) replayed rawMsg1 from Client #1, (b) rogue peer msg1,
	// and (c) random garbage into slotC2S while Client #2 is live. None may reset or crash ep2!
	attacker, err := DialRelay1HopContext(ctx, wsURL, nil, slotC2S, mustRandomSlot(t))
	if err != nil {
		t.Fatalf("attacker dial relay: %v", err)
	}
	defer func() { _ = attacker.Close() }()
	if err := attacker.SendFrame(ctx, rawMsg1); err != nil {
		t.Fatalf("inject replayed msg1: %v", err)
	}
	_, rogueMsg1, err := p2pcrypto.NewInitiatorHandshake(idRogue, idPeer.Public())
	if err != nil {
		t.Fatal(err)
	}
	if err := attacker.SendFrame(ctx, rogueMsg1); err != nil {
		t.Fatalf("inject rogue msg1: %v", err)
	}
	garbage := make([]byte, 256)
	_, _ = rand.Read(garbage)
	if err := attacker.SendFrame(ctx, garbage); err != nil {
		t.Fatalf("inject garbage: %v", err)
	}

	// Client #2's active session must still work cleanly after the attack frames.
	got2, err := ep2.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "sess-2",
		TurnNonce: "turn-2",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "HELLO_AFTER_CTRL_C",
		Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil {
		t.Fatalf("client 2 turn failed: %v", err)
	}
	if got2 != "OK:HELLO_AFTER_CTRL_C" {
		t.Fatalf("client 2 got %q, want %q", got2, "OK:HELLO_AFTER_CTRL_C")
	}

	// 4) Pre-queue a stale frame on slotS2C (simulating unread output from an interrupted turn),
	// close Client #2 abruptly, and verify Client #3 still completes DialSession and a turn!
	_ = c2.Close()
	staleSender, err := DialRelay1HopContext(ctx, wsURL, nil, slotS2C, mustRandomSlot(t))
	if err != nil {
		t.Fatal(err)
	}
	staleFrame := make([]byte, 256)
	_, _ = rand.Read(staleFrame)
	if err := staleSender.SendFrame(ctx, staleFrame); err != nil {
		t.Fatal(err)
	}
	_ = staleSender.Close()

	c3, err := DialRelay1HopContext(ctx, wsURL, nil, slotC2S, slotS2C)
	if err != nil {
		t.Fatalf("client 3 dial relay: %v", err)
	}
	defer func() { _ = c3.Close() }()
	ep3, err := DialSession(ctx, c3, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("client 3 DialSession with stale frame queued failed: %v", err)
	}
	got3, err := ep3.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "sess-3",
		TurnNonce: "turn-3",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "HELLO_SESSION_3",
		Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil {
		t.Fatalf("client 3 turn failed: %v", err)
	}
	if got3 != "OK:HELLO_SESSION_3" {
		t.Fatalf("client 3 got %q, want %q", got3, "OK:HELLO_SESSION_3")
	}

	cancel()
	if err := <-nodeDone; err != nil {
		t.Fatalf("serve node exited with error on cancel: %v", err)
	}
}

func TestServeRelayAutoReconnectsAfterDrop(t *testing.T) {
	relay := NewBlindRelayServer("/geminise/relay")
	var currentSub *wsConn
	// Wrap ServeHTTP so we can forcefully drop the first server connection to simulate
	// an idle Cloudflare Tunnel / network disconnect.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		relay.ServeHTTP(w, r)
	}))
	defer srv.Close()
	_ = currentSub
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/geminise/relay"

	idClient, _ := p2pcrypto.GenerateIdentity()
	idPeer, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, _ := ed25519.GenerateKey(rand.Reader)
	slotC2S := mustRandomSlot(t)
	slotS2C := mustRandomSlot(t)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var nodeOut syncBuffer
	nodeDone := make(chan error, 1)
	go func() {
		nodeDone <- runCLIRelayServeNode(
			ctx, wsURL, slotS2C, slotC2S,
			idPeer, []p2pcrypto.PeerPublic{idClient.Public()},
			p2pwire.ModeP2PPrivacyTier1, nil, []ed25519.PublicKey{ownerPub}, false,
			func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
				return "RECOVERED:" + p.Payload, nil
			},
			&nodeOut,
		)
	}()

	// Wait until server subscribes to slotC2S.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		relay.mu.Lock()
		sc := relay.slots[slotC2S]
		var sub *wsConn
		if sc != nil && len(sc.subs) > 0 {
			sub = sc.subs[0]
		}
		relay.mu.Unlock()
		if sub != nil {
			// Forcefully close the server's relay WebSocket to simulate Cloudflare 120s idle drop!
			_ = sub.Close()
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Wait for automatic reconnect to re-subscribe on slotC2S.
	time.Sleep(500 * time.Millisecond)

	c, err := DialRelay1HopContext(ctx, wsURL, nil, slotC2S, slotS2C)
	if err != nil {
		t.Fatalf("dial relay after server drop: %v", err)
	}
	defer func() { _ = c.Close() }()
	ep, err := DialSession(ctx, c, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("DialSession after relay drop failed: %v", err)
	}
	got, err := ep.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "sess-rec",
		TurnNonce: "turn-rec",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "PING",
		Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil {
		t.Fatalf("turn after relay drop failed: %v", err)
	}
	if got != "RECOVERED:PING" {
		t.Fatalf("got %q, want RECOVERED:PING", got)
	}

	cancel()
	if err := <-nodeDone; err != nil {
		t.Fatalf("nodeDone err: %v", err)
	}
}

func TestServeUDPImmediateReconnectAfterAbruptDisconnect(t *testing.T) {
	idClient, _ := p2pcrypto.GenerateIdentity()
	idPeer, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, _ := ed25519.GenerateKey(rand.Reader)
	intro, err := p2pcrypto.PairStaticIntroSecret(idPeer, idClient.Public())
	if err != nil {
		t.Fatal(err)
	}
	udpServer, err := NewUDPPeerEndpoint("127.0.0.1:0", "", "client", intro)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpServer.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	nodeDone := make(chan error, 1)
	go func() {
		nodeDone <- serveSharedBearerSessions(
			ctx, udpServer, idPeer, []p2pcrypto.PeerPublic{idClient.Public()},
			p2pwire.ModeP2PPrivacyTier1, nil, []ed25519.PublicKey{ownerPub}, false,
			newMsg1ReplayGuard(msg1ReplayCapacity),
			func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
				return "UDP_OK:" + p.Payload, nil
			},
		)
	}()

	// Client 1 dials and abruptly closes without sending any turn.
	c1, err := NewUDPPeerEndpoint("127.0.0.1:0", udpServer.LocalAddr().String(), "peer", intro)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DialSession(ctx, c1, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil); err != nil {
		t.Fatalf("udp client 1 DialSession: %v", err)
	}
	_ = c1.Close()

	// Client 2 dials immediately and runs a turn.
	c2, err := NewUDPPeerEndpoint("127.0.0.1:0", udpServer.LocalAddr().String(), "peer", intro)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()
	ep2, err := DialSession(ctx, c2, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("udp client 2 DialSession after abrupt disconnect: %v", err)
	}
	got, err := ep2.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "udp-2",
		TurnNonce: hex.EncodeToString([]byte("udp-turn-2")),
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "UDP_RECONNECT",
		Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil {
		t.Fatalf("udp client 2 turn: %v", err)
	}
	if got != "UDP_OK:UDP_RECONNECT" {
		t.Fatalf("got %q, want UDP_OK:UDP_RECONNECT", got)
	}

	cancel()
	if err := <-nodeDone; err != nil {
		t.Fatalf("udp serve node error: %v", err)
	}
}
