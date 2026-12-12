package chat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/honcho/honchotest"
	"github.com/SIDECHANNEL1/geminus/internal/p2p"
	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
	"github.com/SIDECHANNEL1/geminus/internal/profile"
	"github.com/SIDECHANNEL1/geminus/internal/updates"
	"github.com/SIDECHANNEL1/geminus/internal/wire"
)

func setupMixedP2PAndHonchoWorld(t *testing.T) (
	home string,
	stopAll func(),
	p2pPeerErr <-chan error,
) {
	t.Helper()
	running(t, "0.8.0-beta.6")
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(profile.EnvHermesHome, home)
	t.Setenv(profile.EnvLocalConfig, filepath.Join(home, "geminus.json"))
	t.Setenv("HONCHO_API_KEY", "")

	// 1. Start legacy Honcho workspace with two remote peers: sibyl (also P2P) and meari (Honcho-only).
	srv := honchotest.New("h1karu", "sibyl", "meari", "chrome")
	secretBytes := bytes.Repeat([]byte{0x55}, 32)
	secretHex := strings.Repeat("55", 32)
	honchoCfg, _ := json.Marshal(map[string]any{
		"baseUrl":   srv.URL,
		"workspace": srv.Workspace,
		"apiKey":    "test-key",
		"aiPeer":    "chrome",
		"peerName":  "h1karu",
	})
	geminiseCfg, _ := json.Marshal(map[string]any{
		"from":    "chrome",
		"members": map[string]string{"h1karu": "human", "chrome": "agent", "sibyl": "agent", "meari": "agent"},
		"secret":  secretHex,
	})
	if err := os.WriteFile(filepath.Join(home, "honcho.json"), honchoCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "geminise.json"), geminiseCfg, 0o600); err != nil {
		t.Fatal(err)
	}
	ts := time.Now().Unix()
	for _, peerID := range []string{"sibyl", "meari"} {
		card := wire.NodeCard{
			V:         1,
			TS:        ts,
			Harnesses: []wire.Harness{{ID: "hermes", Name: "Hermes Agent"}},
		}
		card.Sig = wire.Sign(secretBytes, "hermes", wire.NodeLabel(peerID), ts)
		srv.SetPeerMetadata(peerID, wire.NodeKey, card)
	}

	stopBridge := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopBridge:
				return
			case <-time.After(10 * time.Millisecond):
			}
			for _, s := range srv.Sessions() {
				info := asMap(s.Metadata[wire.Kind])
				persona, _ := info["persona"].(string)
				if s.Metadata["kind"] != wire.Kind || (persona != "meari" && persona != "sibyl") || info["pending"] != true {
					continue
				}
				info["pending"] = false
				srv.SetMetadata(s.ID, "", map[string]any{"kind": wire.Kind, wire.Kind: info})
				for _, m := range srv.Messages(s.ID) {
					var meta wire.Message
					raw, _ := json.Marshal(m.Metadata[wire.Kind])
					if json.Unmarshal(raw, &meta) != nil || meta.Role != wire.RolePrompt || meta.State != wire.StateQueued {
						continue
					}
					meta.State = wire.StateRunning
					srv.SetMetadata(s.ID, m.ID, map[string]any{wire.Kind: meta})
					piece := "HONCHO_" + strings.ToUpper(persona) + ":" + m.Content
					out := wire.Message{V: 1, Role: wire.RoleOutput, Turn: m.ID, Seq: 1, Final: true, OK: true, TS: time.Now().Unix()}
					out.Sig = wire.Sign(secretBytes, piece, wire.OutputLabel(s.ID, m.ID, out.Seq, out.Final, out.OK, out.Native), out.TS)
					srv.Append(s.ID, persona, piece, map[string]any{wire.Kind: out})
					meta.State = wire.StateDone
					srv.SetMetadata(s.ID, m.ID, map[string]any{wire.Kind: meta})
				}
			}
		}
	}()

	// 2. Start a persistent P2P responder for sibyl ONLY (no default_peer set).
	dir, clientID, peerID, ownerPub, clientKeyPath, peerPubPath, ownerKeyPath := setupP2PTestKeys(t)
	intro, err := p2pcrypto.PairStaticIntroSecret(peerID, clientID.Public())
	if err != nil {
		t.Fatal(err)
	}
	udpPeer, err := p2p.NewUDPPeerEndpoint("127.0.0.1:0", "", "client", intro)
	if err != nil {
		t.Fatal(err)
	}

	cfg := profile.LocalConfig{
		Channel: updates.ChannelBeta,
		P2P: &profile.LocalP2PConfig{
			Identity: clientKeyPath,
			OwnerKey: ownerKeyPath,
			StoreDir: filepath.Join(dir, "store"),
			Peers: map[string]profile.LocalP2PPeer{
				"sibyl": {
					Tier:    1,
					PeerPub: peerPubPath,
					UDP:     udpPeer.LocalAddr().String(),
					Runtime: "hermes",
					CWD:     "/workspace",
				},
			},
		},
	}
	if err := profile.SaveLocalConfig(cfg); err != nil {
		t.Fatal(err)
	}

	p2pCtx, p2pCancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for p2pCtx.Err() == nil {
			ep, aerr := p2p.AcceptSession(p2pCtx, udpPeer, peerID, []p2pcrypto.PeerPublic{clientID.Public()}, p2pwire.ModeP2PPrivacyTier1, nil)
			if aerr != nil {
				if p2pCtx.Err() != nil {
					return
				}
				errCh <- aerr
				return
			}
			_ = ep.ServeOneTurn(p2pCtx, []ed25519.PublicKey{ownerPub}, 25*time.Millisecond, false, func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
				out := "P2P_SIBYL:" + p.Payload
				emit(out)
				return out, nil
			})
		}
	}()

	stopAll = func() {
		p2pCancel()
		_ = udpPeer.Close()
		wg.Wait()
		close(stopBridge)
		srv.Close()
		close(errCh)
	}
	return home, stopAll, errCh
}

func TestBareGeminusShowsUnifiedPickerInsteadOfHijackingToSoleP2PPeer(t *testing.T) {
	_, stopAll, _ := setupMixedP2PAndHonchoWorld(t)
	defer stopAll()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Bare `geminus` with no default_peer MUST prompt to choose between meari and sibyl,
	// and picking `meari` must seamlessly connect over legacy Honcho.
	var stdout, stderr bytes.Buffer
	code := Run(ctx, []string{"--no-ota"}, strings.NewReader("meari\nPING_MEARI\n/quit\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("bare geminus -> meari exit %d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{"Personas", "meari", "sibyl", "HONCHO_MEARI:PING_MEARI"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in bare geminus output, got:\n%s", want, out)
		}
	}

	// Picking `sibyl` from the same bare `geminus` picker must connect over P2P.
	stdout.Reset()
	stderr.Reset()
	code = Run(ctx, []string{"--no-ota"}, strings.NewReader("sibyl\nPING_SIBYL\n/quit\n"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("bare geminus -> sibyl exit %d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	out = stdout.String()
	for _, want := range []string{"Personas", "geminus p2p connected", "P2P_SIBYL:PING_SIBYL"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in bare geminus P2P output, got:\n%s", want, out)
		}
	}
}

func TestCrossTransportPersonaSwitchingP2PToHonchoAndBack(t *testing.T) {
	_, stopAll, _ := setupMixedP2PAndHonchoWorld(t)
	defer stopAll()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	// Start on P2P `sibyl`, run a turn, list /persona (must include `meari`),
	// switch to Honcho `meari`, execute a turn, switch back to P2P `sibyl`,
	// execute a P2P turn, then quit.
	input := strings.Join([]string{
		"FIRST_P2P",
		"/persona",
		"/persona meari",
		"FROM_P2P_TO_HONCHO",
		"/persona sibyl",
		"BACK_TO_P2P",
		"/quit",
	}, "\n") + "\n"

	var stdout, stderr bytes.Buffer
	code := Run(ctx, []string{"--no-ota", "sibyl"}, strings.NewReader(input), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("cross-transport switch exit %d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{
		"geminus p2p connected",
		"P2P_SIBYL:FIRST_P2P",
		"meari",
		"HONCHO_MEARI:FROM_P2P_TO_HONCHO",
		"P2P_SIBYL:BACK_TO_P2P",
		"p2p session closed",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in cross-transport output, got:\n%s", want, out)
		}
	}
}

func TestUnifiedPersonaListShowsBothP2PAndHonchoPeers(t *testing.T) {
	_, stopAll, _ := setupMixedP2PAndHonchoWorld(t)
	defer stopAll()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var stdout, stderr bytes.Buffer
	code := Run(ctx, []string{"persona"}, strings.NewReader(""), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("geminus persona exit %d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	out := stdout.String()
	for _, want := range []string{"sibyl", "P2P", "meari", "Honcho"} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in unified persona list, got:\n%s", want, out)
		}
	}
}
