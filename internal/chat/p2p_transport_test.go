package chat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hauntedfail/geminus/internal/p2p"
	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
	"github.com/hauntedfail/geminus/internal/profile"
)

func TestParseArgsTransportFlag(t *testing.T) {
	r := parseArgs([]string{"peer-a", "--transport", "nostr"})
	if r.badUsage || r.persona != "peer-a" || r.transport != "nostr" || r.legacyHoncho {
		t.Fatalf("unexpected parseArgs: %+v", r)
	}
	r2 := parseArgs([]string{"peer-a", "--transport", "honcho"})
	if r2.badUsage || !r2.legacyHoncho {
		t.Fatalf("expected legacyHoncho=true for --transport honcho: %+v", r2)
	}
}

func TestInteractiveSlashTransportSwitchPreservesSessionID(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	relaySrv := p2p.NewBlindRelayServer("/v1/events")
	ts := httptest.NewServer(http.HandlerFunc(relaySrv.ServeHTTP))
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/v1/events"

	slotA := hex.EncodeToString(bytes.Repeat([]byte{0x31}, p2p.RelaySlotSize))
	slotB := hex.EncodeToString(bytes.Repeat([]byte{0x42}, p2p.RelaySlotSize))

	dir := t.TempDir()
	serverID, _ := p2pcrypto.GenerateIdentity()
	clientID, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	clientIDPath := filepath.Join(dir, "client.key.json")
	if err := p2pcrypto.SaveIdentity(clientIDPath, clientID); err != nil {
		t.Fatal(err)
	}
	serverPubPath := filepath.Join(dir, "server.pub.json")
	pubBytes, _ := json.Marshal(serverID.Public())
	if err := os.WriteFile(serverPubPath, pubBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	ownerKeyPath := filepath.Join(dir, "owner.key")
	if err := p2pcrypto.WritePrivateFileAtomic(ownerKeyPath, []byte(hex.EncodeToString(ownerPriv.Seed()))); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	seenBySession := map[string][]string{}
	handler := func(_ context.Context, p p2pwire.PromptEnvelope, emit func(string), _ p2p.AskCallback) (string, error) {
		mu.Lock()
		seenBySession[p.SessionID] = append(seenBySession[p.SessionID], p.Payload)
		out := strings.Join(seenBySession[p.SessionID], "+")
		mu.Unlock()
		emit(out)
		return out, nil
	}

	readyCh := make(chan string, 4)
	readyW := &testLineWriter{ch: readyCh}

	nodeCtx, nodeCancel := context.WithCancel(ctx)
	nodeErr := make(chan error, 1)
	go func() {
		nodeErr <- p2p.ServeMultiListeners(
			nodeCtx,
			[]p2p.TransportSpec{
				{Driver: "relay", URL: wsURL, SlotIn: slotA, SlotOut: slotB},
				{Driver: "tailscale", Mode: "system", Addr: "127.0.0.1:0"},
			},
			serverID,
			[]p2pcrypto.PeerPublic{clientID.Public()},
			p2pwire.ModeP2PPrivacyTier1,
			nil,
			[]ed25519.PublicKey{ownerPub},
			false,
			10*time.Second,
			handler,
			readyW,
		)
	}()
	defer func() {
		nodeCancel()
		<-nodeErr
	}()

	var tsAddr string
	for i := 0; i < 2; i++ {
		select {
		case line := <-readyCh:
			if strings.HasPrefix(line, "READY TAILSCALE-SYSTEM ") {
				tsAddr = strings.TrimSpace(strings.TrimPrefix(line, "READY TAILSCALE-SYSTEM "))
			}
		case err := <-nodeErr:
			t.Fatalf("node exited early: %v", err)
		case <-ctx.Done():
			t.Fatal("timeout waiting for READY")
		}
	}
	if tsAddr == "" {
		t.Fatal("missing tailscale-system ready addr")
	}

	peer := profile.LocalP2PPeer{
		Identity:         clientIDPath,
		PeerPub:          serverPubPath,
		OwnerKey:         ownerKeyPath,
		DefaultTransport: "relay",
		Transports: map[string]profile.TransportRouteConfig{
			"relay": {
				URL:     wsURL,
				SlotIn:  slotB,
				SlotOut: slotA,
			},
			"tailscale": {
				Mode: "system",
				Addr: tsAddr,
			},
		},
	}
	activeName, activeSpec, allSpecs, err := resolvePeerTransports(peer, "")
	if err != nil {
		t.Fatalf("resolvePeerTransports: %v", err)
	}

	cfg := p2pConfig{
		enabled:       true,
		peerName:      "peer-a",
		tier:          1,
		identity:      clientIDPath,
		peerPub:       serverPubPath,
		ownerKey:      ownerKeyPath,
		transportName: activeName,
		transportSpec: activeSpec,
		transports:    allSpecs,
		runtime:       "hermes",
		cwd:           ".",
		timeout:       10 * time.Second,
		turnTimeout:   10 * time.Second,
	}

	script := strings.Join([]string{
		"hello-via-relay",
		"/transport",
		"/transport unknown-proto",
		"/transport tailscale",
		"/proof",
		"hello-via-tailscale",
		"/quit",
	}, "\n") + "\n"

	var out, errw bytes.Buffer
	code, _ := runP2PWithConfig(ctx, cfg, nil, strings.NewReader(script), &out, &errw)
	if code != 0 {
		t.Fatalf("runP2PWithConfig code=%d stderr=%q stdout=%q", code, errw.String(), out.String())
	}
	gotOut := out.String()
	gotErr := errw.String()
	if !strings.Contains(gotErr, "transport switch failed") {
		t.Fatalf("expected error on unknown transport, stderr=%q", gotErr)
	}
	if !strings.Contains(gotOut, "p2p transport switched: tailscale (tier1 · tailscale-system") {
		t.Fatalf("expected transport switched notice in stdout=%q", gotOut)
	}
	if !strings.Contains(gotOut, "bearer:        tailscale-system") {
		t.Fatalf("expected /proof to report tailscale-system, stdout=%q", gotOut)
	}
	if !strings.Contains(gotOut, "hello-via-relay+hello-via-tailscale") {
		t.Fatalf("expected sessionID continuity across relay -> tailscale switch, stdout=%q", gotOut)
	}
}

type testLineWriter struct {
	mu sync.Mutex
	ch chan string
}

func (w *testLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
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
