package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

func TestTailscaleDriverRegisteredAndValidation(t *testing.T) {
	if _, ok := LookupTransport("tailscale"); !ok {
		t.Fatal("tailscale driver not registered")
	}
	ctx := context.Background()
	if _, _, err := DialTransport(ctx, TransportSpec{Driver: "tailscale", Mode: "bogus", Addr: "127.0.0.1:8653"}, DialContext{}); !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("expected invalid mode error, got %v", err)
	}
	if _, _, err := DialTransport(ctx, TransportSpec{Driver: "tailscale", Mode: "system", Addr: "missing-port"}, DialContext{}); !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("expected invalid addr error, got %v", err)
	}
	if _, _, err := DialTransport(ctx, TransportSpec{Driver: "tailscale", Mode: "system", Tier: 2, Addr: "127.0.0.1:8653"}, DialContext{}); !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("expected tier 2 rejection for tailscale, got %v", err)
	}
	t.Setenv("TEST_GEMINUS_TS_KEY", "tskey-auth-test-value")
	if got := resolveTailscaleAuthKey(TransportSpec{AuthKeyEnv: "TEST_GEMINUS_TS_KEY"}); got != "tskey-auth-test-value" {
		t.Fatalf("resolveTailscaleAuthKey=%q", got)
	}
}

func TestTailscaleSystemModePQRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	serverID, _ := p2pcrypto.GenerateIdentity()
	clientID, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	ln, tier, err := ListenTransport(ctx, TransportSpec{
		Driver: "tailscale",
		Mode:   "system",
		Addr:   "127.0.0.1:0",
	}, ListenContext{LocalID: serverID, AllowedPeers: []p2pcrypto.PeerPublic{clientID.Public()}})
	if err != nil {
		t.Fatalf("listen tailscale system: %v", err)
	}
	defer ln.Close()
	if ln.IsShared() || ln.Kind() != "tailscale-system" {
		t.Fatalf("unexpected listener kind=%q shared=%v", ln.Kind(), ln.IsShared())
	}

	srvErr := make(chan error, 1)
	go func() {
		fc, err := ln.Accept(ctx)
		if err != nil {
			srvErr <- err
			return
		}
		defer fc.Close()
		ep, err := AcceptSession(ctx, fc, serverID, []p2pcrypto.PeerPublic{clientID.Public()}, tier, nil)
		if err != nil {
			srvErr <- err
			return
		}
		srvErr <- ep.ServeOneTurnInteractive(ctx, []ed25519.PublicKey{ownerPub}, p2pcrypto.DefaultCoalesceWindow, false, func(_ context.Context, p p2pwire.PromptEnvelope, emit func(string), _ AskCallback) (string, error) {
			out := "ts:" + p.Payload
			emit(out)
			return out, nil
		})
	}()

	dialFC, dialTier, err := DialTransport(ctx, TransportSpec{
		Driver: "tailscale",
		Mode:   "system",
		Addr:   ln.Addr(),
	}, DialContext{LocalID: clientID, RemotePub: serverID.Public()})
	if err != nil {
		t.Fatalf("dial tailscale system: %v", err)
	}
	defer dialFC.Close()
	if dialFC.Kind() != "tailscale-system" {
		t.Fatalf("unexpected dial kind=%q", dialFC.Kind())
	}

	ep, err := DialSession(ctx, dialFC, clientID, serverID.Public(), dialTier, nil)
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	got, err := ep.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "ts-sess-1", TurnNonce: "n1", Runtime: "hermes", CWD: ".", Payload: "ping", Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || got != "ts:ping" {
		t.Fatalf("got=%q err=%v", got, err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("server: %v", err)
	}
}

func TestTailscaleTSNetBuildTagBehavior(t *testing.T) {
	if tsnetAvailable() {
		return
	}
	_, _, err := DialTransport(context.Background(), TransportSpec{
		Driver: "tailscale",
		Mode:   "tsnet",
		Addr:   "peer-a:8653",
	}, DialContext{})
	if !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("expected ErrInvalidTransport in notsnet build, got %v", err)
	}
}
