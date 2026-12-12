package p2p

import (
	"context"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

func TestDefaultRegistryBuiltinsRegistered(t *testing.T) {
	got := RegisteredTransports()
	for _, want := range []string{"relay", "relay2", "tor", "udp"} {
		if _, ok := LookupTransport(want); !ok {
			t.Fatalf("expected built-in driver %q in %v", want, got)
		}
	}
}

func TestRegistryFailClosedErrors(t *testing.T) {
	ctx := context.Background()
	if _, _, err := DialTransport(ctx, TransportSpec{Driver: "nonexistent"}, DialContext{}); !errors.Is(err, ErrUnknownTransport) {
		t.Fatalf("expected ErrUnknownTransport, got %v", err)
	}
	if _, _, err := DialTransport(ctx, TransportSpec{Driver: "udp", Tier: 2, Addr: "127.0.0.1:9999"}, DialContext{}); !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("expected tier 2 rejection for udp, got %v", err)
	}
	if _, _, err := ListenTransport(ctx, TransportSpec{Driver: "tor", Addr: "0.0.0.0:9000"}, ListenContext{}); !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("expected non-loopback tor listen rejection, got %v", err)
	}
}

func TestRegistryUDPRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	clientID, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	serverID, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	ln, tier, err := ListenTransport(ctx, TransportSpec{Driver: "udp", Addr: "127.0.0.1:0"}, ListenContext{
		LocalID:      serverID,
		AllowedPeers: []p2pcrypto.PeerPublic{clientID.Public()},
	})
	if err != nil {
		t.Fatalf("listen udp: %v", err)
	}
	defer ln.Close()
	if tier != p2pwire.ModeP2PPrivacyTier1 || !ln.IsShared() {
		t.Fatalf("unexpected tier=%v shared=%v", tier, ln.IsShared())
	}

	srvErr := make(chan error, 1)
	go func() {
		fc, err := ln.Accept(ctx)
		if err != nil {
			srvErr <- err
			return
		}
		ep, err := AcceptSession(ctx, fc, serverID, []p2pcrypto.PeerPublic{clientID.Public()}, tier, nil)
		if err != nil {
			srvErr <- err
			return
		}
		dec, err := ep.RecvEncrypted(ctx)
		if err != nil {
			srvErr <- err
			return
		}
		srvErr <- ep.SendEncrypted(ctx, dec.StreamClass, p2pcrypto.FrameKindData, append([]byte("pong:"), dec.Payload...))
	}()

	dialFC, dialTier, err := DialTransport(ctx, TransportSpec{Driver: "udp", Addr: ln.Addr()}, DialContext{
		LocalID:   clientID,
		RemotePub: serverID.Public(),
	})
	if err != nil {
		t.Fatalf("dial udp: %v", err)
	}
	defer dialFC.Close()

	ep, err := DialSession(ctx, dialFC, clientID, serverID.Public(), dialTier, nil)
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	if err := ep.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindData, []byte("hello")); err != nil {
		t.Fatalf("SendEncrypted: %v", err)
	}
	dec, err := ep.RecvEncrypted(ctx)
	if err != nil {
		t.Fatalf("RecvEncrypted: %v", err)
	}
	if string(dec.Payload) != "pong:hello" {
		t.Fatalf("got %q, want pong:hello", dec.Payload)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("server error: %v", err)
	}
}

func TestRegistryRelayRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	relaySrv := NewBlindRelayServer("/v1/events")
	ts := httptest.NewServer(http.HandlerFunc(relaySrv.ServeHTTP))
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/events"

	slotA := hex.EncodeToString(make([]byte, RelaySlotSize))
	slotBBytes := make([]byte, RelaySlotSize)
	slotBBytes[0] = 1
	slotB := hex.EncodeToString(slotBBytes)

	clientID, _ := p2pcrypto.GenerateIdentity()
	serverID, _ := p2pcrypto.GenerateIdentity()

	ln, tier, err := ListenTransport(ctx, TransportSpec{
		Driver:  "relay",
		URL:     wsURL,
		SlotIn:  slotA,
		SlotOut: slotB,
	}, ListenContext{LocalID: serverID, AllowedPeers: []p2pcrypto.PeerPublic{clientID.Public()}})
	if err != nil {
		t.Fatalf("listen relay: %v", err)
	}
	defer ln.Close()

	srvErr := make(chan error, 1)
	go func() {
		fc, err := ln.Accept(ctx)
		if err != nil {
			srvErr <- err
			return
		}
		defer fc.Close()
		if !bearerToleratesStaleFrames(fc) {
			srvErr <- errors.New("relay bearer must implement StaleFrameTolerant")
			return
		}
		ep, err := AcceptSession(ctx, fc, serverID, []p2pcrypto.PeerPublic{clientID.Public()}, tier, nil)
		if err != nil {
			srvErr <- err
			return
		}
		dec, err := ep.RecvEncrypted(ctx)
		if err != nil {
			srvErr <- err
			return
		}
		srvErr <- ep.SendEncrypted(ctx, dec.StreamClass, p2pcrypto.FrameKindData, dec.Payload)
	}()

	dialFC, dialTier, err := DialTransport(ctx, TransportSpec{
		Driver:  "relay",
		URL:     wsURL,
		SlotIn:  slotB,
		SlotOut: slotA,
	}, DialContext{LocalID: clientID, RemotePub: serverID.Public()})
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer dialFC.Close()

	ep, err := DialSession(ctx, dialFC, clientID, serverID.Public(), dialTier, nil)
	if err != nil {
		t.Fatalf("DialSession relay: %v", err)
	}
	if err := ep.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindData, []byte("relay-ok")); err != nil {
		t.Fatalf("send: %v", err)
	}
	dec, err := ep.RecvEncrypted(ctx)
	if err != nil {
		t.Fatalf("recv: %v", err)
	}
	if string(dec.Payload) != "relay-ok" {
		t.Fatalf("got %q", dec.Payload)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("server: %v", err)
	}
}
