package chat

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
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

func TestP2PSessionTuningCommandsSignIntoPromptEnvelope(t *testing.T) {
	work := t.TempDir()
	clientID, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	peerID, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	clientKeyPath := filepath.Join(work, "client.key")
	peerPubPath := filepath.Join(work, "peer.pub.json")
	ownerSeedPath := filepath.Join(work, "owner.seed")
	if err := p2pcrypto.SaveIdentity(clientKeyPath, clientID); err != nil {
		t.Fatal(err)
	}
	pubRaw, _ := json.Marshal(peerID.Public())
	if err := os.WriteFile(peerPubPath, pubRaw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := p2pcrypto.WritePrivateFileAtomic(ownerSeedPath, []byte(hex.EncodeToString(ownerPriv.Seed())+"\n")); err != nil {
		t.Fatal(err)
	}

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

	var gotPrompt p2pwire.PromptEnvelope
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
		err = ep.ServeOneTurn(ctx, []ed25519.PublicKey{ownerPub}, 20*time.Millisecond, false, func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
			gotPrompt = p
			return "TUNED_OK", nil
		})
		if err != nil {
			peerErrCh <- err
		}
	}()

	stdin := strings.NewReader(strings.Join([]string{
		"/runtime claude",
		"/model claude-sonnet-4-6",
		"/effort high",
		"/mode accept-edits",
		"/cwd /repo/app",
		"/status",
		"run tests",
		"/quit",
		"",
	}, "\n"))
	var stdout, stderr bytes.Buffer
	code := Run(ctx, []string{
		"--p2p",
		"--p2p-identity", clientKeyPath,
		"--p2p-peer-pub", peerPubPath,
		"--p2p-owner-key", ownerSeedPath,
		"--p2p-udp", udpPeer.LocalAddr().String(),
		"--p2p-timeout", "5s",
	}, stdin, &stdout, &stderr)
	wg.Wait()
	close(peerErrCh)
	for perr := range peerErrCh {
		t.Fatalf("peer error: %v", perr)
	}
	if code != 0 {
		t.Fatalf("Run exit=%d stderr=%q stdout=%q", code, stderr.String(), stdout.String())
	}
	if gotPrompt.Runtime != "claude" || gotPrompt.CWD != "/repo/app" ||
		gotPrompt.Tuning.Model != "claude-sonnet-4-6" ||
		gotPrompt.Tuning.Effort != "high" ||
		gotPrompt.Tuning.Mode != "accept-edits" {
		t.Fatalf("unexpected signed PromptEnvelope: %+v", gotPrompt)
	}
}
