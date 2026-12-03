package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
)

func TestParseListenSpecShorthandAndJSON(t *testing.T) {
	s1, err := ParseListenSpec("nostr:relays=wss://r1.example|wss://r2.example,slot_in=aa,slot_out=bb")
	if err != nil {
		t.Fatalf("ParseListenSpec shorthand: %v", err)
	}
	if s1.Driver != "nostr" || len(s1.Relays) != 2 || s1.SlotIn != "aa" || s1.SlotOut != "bb" {
		t.Fatalf("unexpected spec: %+v", s1)
	}
	s2, err := ParseListenSpec(`{"driver":"tailscale","mode":"system","addr":"127.0.0.1:8653"}`)
	if err != nil {
		t.Fatalf("ParseListenSpec json: %v", err)
	}
	if s2.Driver != "tailscale" || s2.Mode != "system" || s2.Addr != "127.0.0.1:8653" {
		t.Fatalf("unexpected json spec: %+v", s2)
	}
	if _, err := ParseListenSpec("badformat"); !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("expected ErrInvalidTransport, got %v", err)
	}
}

func TestServeMultiListenersSharedSessionContinuity(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	relaySrv := NewBlindRelayServer("/v1/events")
	ts := httptest.NewServer(http.HandlerFunc(relaySrv.ServeHTTP))
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/events"

	slotA := hex.EncodeToString(bytes.Repeat([]byte{0x11}, RelaySlotSize))
	slotB := hex.EncodeToString(bytes.Repeat([]byte{0x22}, RelaySlotSize))

	serverID, _ := p2pcrypto.GenerateIdentity()
	clientID, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	history := map[string][]string{}
	handler := func(_ context.Context, p p2pwire.PromptEnvelope, emit func(string), _ AskCallback) (string, error) {
		mu.Lock()
		history[p.SessionID] = append(history[p.SessionID], p.Payload)
		out := strings.Join(history[p.SessionID], "|")
		mu.Unlock()
		emit(out)
		return out, nil
	}

	var readyBuf bytes.Buffer
	readyCh := make(chan string, 2)
	readyWriter := &lineNotifyWriter{buf: &readyBuf, ch: readyCh}

	specs := []TransportSpec{
		{Driver: "udp", Addr: "127.0.0.1:0"},
		{Driver: "relay", URL: wsURL, SlotIn: slotA, SlotOut: slotB},
	}
	nodeCtx, nodeCancel := context.WithCancel(ctx)
	nodeErr := make(chan error, 1)
	go func() {
		nodeErr <- ServeMultiListeners(
			nodeCtx, specs, serverID, []p2pcrypto.PeerPublic{clientID.Public()},
			p2pwire.ModeP2PPrivacyTier1, nil, []ed25519.PublicKey{ownerPub},
			false, 10*time.Second, handler, readyWriter,
		)
	}()

	var udpAddr string
	for i := 0; i < 2; i++ {
		select {
		case line := <-readyCh:
			if strings.HasPrefix(line, "READY UDP-DIRECT ") {
				udpAddr = strings.TrimSpace(strings.TrimPrefix(line, "READY UDP-DIRECT "))
			}
		case err := <-nodeErr:
			t.Fatalf("node exited early: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for READY lines")
		}
	}
	if udpAddr == "" {
		t.Fatalf("missing UDP ready addr in %q", readyBuf.String())
	}

	sharedSessionID := "sess-continuity-1"

	// Turn 1 over UDP
	fc1, tier1, err := DialTransport(ctx, TransportSpec{Driver: "udp", Addr: udpAddr}, DialContext{
		LocalID: clientID, RemotePub: serverID.Public(),
	})
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	ep1, err := DialSession(ctx, fc1, clientID, serverID.Public(), tier1, nil)
	if err != nil {
		t.Fatalf("DialSession udp: %v", err)
	}
	r1, err := ep1.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: sharedSessionID, TurnNonce: "n1", Runtime: "hermes", CWD: ".", Payload: "turn1-udp", Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || r1 != "turn1-udp" {
		t.Fatalf("turn1 got %q err=%v", r1, err)
	}
	_ = fc1.Close()

	// Turn 2 over Relay reusing the exact same sessionID
	fc2, tier2, err := DialTransport(ctx, TransportSpec{
		Driver: "relay", URL: wsURL, SlotIn: slotB, SlotOut: slotA,
	}, DialContext{LocalID: clientID, RemotePub: serverID.Public()})
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer fc2.Close()
	ep2, err := DialSession(ctx, fc2, clientID, serverID.Public(), tier2, nil)
	if err != nil {
		t.Fatalf("DialSession relay: %v", err)
	}
	r2, err := ep2.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: sharedSessionID, TurnNonce: "n2", Runtime: "hermes", CWD: ".", Payload: "turn2-relay", Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || r2 != "turn1-udp|turn2-relay" {
		t.Fatalf("turn2 got %q err=%v (want turn1-udp|turn2-relay)", r2, err)
	}

	nodeCancel()
	if err := <-nodeErr; err != nil {
		t.Fatalf("node shutdown error: %v", err)
	}
}

func TestServeMultiListenersTier2RejectsClearnet(t *testing.T) {
	serverID, _ := p2pcrypto.GenerateIdentity()
	clientID, _ := p2pcrypto.GenerateIdentity()
	err := ServeMultiListeners(
		context.Background(),
		[]TransportSpec{{Driver: "udp", Addr: "127.0.0.1:0"}},
		serverID, []p2pcrypto.PeerPublic{clientID.Public()},
		p2pwire.ModeP2PPrivacyTier2, nil, nil, false, 5*time.Second, nil, nil,
	)
	if !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("expected tier 2 rejection, got %v", err)
	}
}

type lineNotifyWriter struct {
	mu  sync.Mutex
	buf *bytes.Buffer
	ch  chan string
}

func (w *lineNotifyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		if line != "" {
			select {
			case w.ch <- line:
			default:
			}
		}
	}
	return len(p), nil
}
