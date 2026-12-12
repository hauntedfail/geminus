package chat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2p"
	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

func setupP2PTestKeys(t *testing.T) (dir string, clientID, peerID *p2pcrypto.PeerIdentity, ownerPub ed25519.PublicKey, clientKeyPath, peerPubPath, ownerKeyPath string) {
	t.Helper()
	dir = t.TempDir()
	var err error
	clientID, err = p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	peerID, err = p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	clientKeyPath = filepath.Join(dir, "client.key")
	if err := p2pcrypto.SaveIdentity(clientKeyPath, clientID); err != nil {
		t.Fatal(err)
	}
	peerPubPath = filepath.Join(dir, "peer.pub.json")
	pubBytes, err := json.Marshal(peerID.Public())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(peerPubPath, pubBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	ownerKeyPath = filepath.Join(dir, "owner.key")
	if err := p2pcrypto.WritePrivateFileAtomic(ownerKeyPath, []byte(hex.EncodeToString(ownerPriv.Seed())+"\n")); err != nil {
		t.Fatal(err)
	}
	return dir, clientID, peerID, ownerPub, clientKeyPath, peerPubPath, ownerKeyPath
}

func TestP2PChatInteractiveMultiTurnAndStore(t *testing.T) {
	// Ensure no Honcho profile or config exists in environment (zero Honcho dependency).
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HONCHO_API_KEY", "")

	dir, clientID, peerID, ownerPub, clientKeyPath, peerPubPath, ownerKeyPath := setupP2PTestKeys(t)
	storeDir := filepath.Join(dir, "p2p-store")

	intro, err := p2pcrypto.PairStaticIntroSecret(peerID, clientID.Public())
	if err != nil {
		t.Fatal(err)
	}
	udpPeer, err := p2p.NewUDPPeerEndpoint("127.0.0.1:0", "", "client", intro)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpPeer.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	peerErrCh := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ep, err := p2p.AcceptSession(ctx, udpPeer, peerID, []p2pcrypto.PeerPublic{clientID.Public()}, p2pwire.ModeP2PPrivacyTier1, nil)
		if err != nil {
			peerErrCh <- err
			return
		}
		for i := 0; i < 2; i++ {
			err = ep.ServeOneTurn(ctx, []ed25519.PublicKey{ownerPub}, 25*time.Millisecond, false, func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
				part1 := "REPLY[" + p.SessionID + "]:"
				part2 := p.Payload
				emit(part1)
				time.Sleep(10 * time.Millisecond)
				emit(part2)
				return part1 + part2, nil
			})
			if err != nil {
				peerErrCh <- err
				return
			}
		}
	}()

	stdin := strings.NewReader(strings.Join([]string{
		"/status",
		"FIRST_INTERACTIVE_PROMPT",
		"/new sess-two",
		"SECOND_INTERACTIVE_PROMPT",
		"/status",
		"/quit",
		"",
	}, "\n"))
	var stdout, stderr bytes.Buffer
	code := Run(ctx, []string{
		"--p2p",
		"--p2p-tier", "1",
		"--p2p-identity", clientKeyPath,
		"--p2p-peer-pub", peerPubPath,
		"--p2p-owner-key", ownerKeyPath,
		"--p2p-udp", udpPeer.LocalAddr().String(),
		"--p2p-store", storeDir,
		"--p2p-runtime", "hermes",
		"--p2p-cwd", "/repo",
		"--p2p-timeout", "5s",
	}, stdin, &stdout, &stderr)

	wg.Wait()
	close(peerErrCh)
	for perr := range peerErrCh {
		t.Fatalf("peer responder error: %v", perr)
	}
	if code != 0 {
		t.Fatalf("Run(--p2p) exited %d, stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}

	out := stdout.String()
	for _, want := range []string{
		"geminus p2p connected (tier1",
		"honcho=disabled",
		"turns=0",
		"FIRST_INTERACTIVE_PROMPT",
		"new p2p session: sess-two",
		"REPLY[sess-two]:SECOND_INTERACTIVE_PROMPT",
		"turns=2",
		"p2p session closed",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("expected %q in stdout, got:\n%s", want, out)
		}
	}

	// Verify HKDF-encrypted LocalStore persistence and zero plaintext on disk.
	rawEnc, err := os.ReadFile(filepath.Join(storeDir, "sess-two.enc.jsonl"))
	if err != nil {
		t.Fatalf("expected encrypted store file for sess-two: %v", err)
	}
	if bytes.Contains(rawEnc, []byte("SECOND_INTERACTIVE_PROMPT")) {
		t.Fatalf("IF-8 violation: plaintext prompt leaked into encrypted store")
	}
	store, err := p2p.OpenDerivedLocalStore(storeDir, clientID)
	if err != nil {
		t.Fatalf("OpenDerivedLocalStore: %v", err)
	}
	recs, err := store.ReadAll("sess-two")
	if err != nil || len(recs) != 2 {
		t.Fatalf("ReadAll(sess-two): len=%d err=%v", len(recs), err)
	}
	if !bytes.Contains(recs[0], []byte("SECOND_INTERACTIVE_PROMPT")) || !bytes.Contains(recs[1], []byte("REPLY[sess-two]:SECOND_INTERACTIVE_PROMPT")) {
		t.Fatalf("unexpected decrypted store records: %q / %q", recs[0], recs[1])
	}
}

func TestP2PChatTier2RejectsUDPAndInvalidTier(t *testing.T) {
	_, _, _, _, clientKeyPath, peerPubPath, ownerKeyPath := setupP2PTestKeys(t)

	for _, tc := range []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name: "tier2-udp-forbidden",
			args: []string{
				"--p2p", "--p2p-tier", "2",
				"--p2p-identity", clientKeyPath,
				"--p2p-peer-pub", peerPubPath,
				"--p2p-owner-key", ownerKeyPath,
				"--p2p-udp", "127.0.0.1:9999",
			},
			wantErr: "--p2p-tier 2 forbids --p2p-udp",
		},
		{
			name: "invalid-tier3",
			args: []string{
				"--p2p", "--p2p-tier", "3",
				"--p2p-identity", clientKeyPath,
				"--p2p-peer-pub", peerPubPath,
				"--p2p-owner-key", ownerKeyPath,
				"--p2p-udp", "127.0.0.1:9999",
			},
			wantErr: "invalid --p2p-tier 3",
		},
		{
			name: "tier2-clearnet-onion-rejected",
			args: []string{
				"--p2p", "--p2p-tier", "2",
				"--p2p-identity", clientKeyPath,
				"--p2p-peer-pub", peerPubPath,
				"--p2p-owner-key", ownerKeyPath,
				"--p2p-tor-socks5", "127.0.0.1:9050",
				"--p2p-onion", "example.com:443",
			},
			wantErr: ".onion",
		},
		{
			name: "tier2-v2-onion-rejected",
			args: []string{
				"--p2p", "--p2p-tier", "2",
				"--p2p-identity", clientKeyPath,
				"--p2p-peer-pub", peerPubPath,
				"--p2p-owner-key", ownerKeyPath,
				"--p2p-tor-socks5", "127.0.0.1:9050",
				"--p2p-onion", "shortonionhost16.onion:443",
			},
			wantErr: "56-char",
		},
		{
			name: "conflicting-udp-and-tor-rejected",
			args: []string{
				"--p2p",
				"--p2p-identity", clientKeyPath,
				"--p2p-peer-pub", peerPubPath,
				"--p2p-owner-key", ownerKeyPath,
				"--p2p-udp", "127.0.0.1:9999",
				"--p2p-tor-socks5", "127.0.0.1:9050",
				"--p2p-onion", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.onion:443",
			},
			wantErr: "only one P2P bearer",
		},
		{
			name: "conflicting-relay-and-partial-hop-rejected",
			args: []string{
				"--p2p",
				"--p2p-identity", clientKeyPath,
				"--p2p-peer-pub", peerPubPath,
				"--p2p-owner-key", ownerKeyPath,
				"--p2p-relay", "ws://127.0.0.1:8080/v1/events",
				"--p2p-hop1", "ws://127.0.0.1:8081/v1/events",
			},
			wantErr: "--p2p-hop1 and --p2p-hop2 must both be set",
		},
	} {
		var stdout, stderr bytes.Buffer
		code := Run(context.Background(), tc.args, strings.NewReader(""), &stdout, &stderr)
		if code == 0 {
			t.Fatalf("%s: expected non-zero exit code", tc.name)
		}
		if !strings.Contains(stderr.String(), tc.wantErr) {
			t.Fatalf("%s: expected %q in stderr, got %q", tc.name, tc.wantErr, stderr.String())
		}
	}
}

func TestP2PSessionZeroHonchoOrOTAImports(t *testing.T) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p2p_session.go", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatalf("parse p2p_session.go: %v", err)
	}
	forbidden := []string{
		"internal/honcho",
		"internal/updates",
		"internal/profile",
		"net/http",
	}
	for _, imp := range f.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		for _, bad := range forbidden {
			if strings.Contains(path, bad) {
				t.Fatalf("IF-5/IF-9 violation: p2p_session.go imports forbidden package %q", path)
			}
		}
	}
}
