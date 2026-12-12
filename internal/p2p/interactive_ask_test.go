package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

// TestP2PInteractiveAskAndAnswerOverBlindRelayWithRealPythonBridge proves the
// complete encrypted P2P bidirectional question/permission loop end-to-end:
//
//	Go client (SignPrompt / SendPromptAndRecvInteractive / SignAnswer)
//	  <-> Noise_IK(X25519+ML-KEM-768) + Double Ratchet over blind WS relay
//	  <-> serveSharedBearerSessionsInteractive (AnswerEnvelope demux + VerifyAnswerForTarget)
//	  <-> bridgeWorkerPool.ExecuteInteractive
//	  <-> real Python p2p_bridge.serve_stdio (p2p_wire.verify_prompt_for_target + verify_answer_for_target)
func TestP2PInteractiveAskAndAnswerOverBlindRelayWithRealPythonBridge(t *testing.T) {
	pyBin, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not available")
	}

	clientID, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	serverID, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	pluginDir := filepath.Join(repoRoot, "plugin")
	wrapperPath := filepath.Join(t.TempDir(), "interactive_bridge.py")
	wrapper := `import json, sys
sys.path.insert(0, ` + jsonStringLiteral(pluginDir) + `)
from geminish import p2p_bridge

def runner(req, emit, ask):
    emit("preparing...")
    perm = ask({
        "request_id": "req-perm-1",
        "kind": "permission",
        "tool": "Bash",
        "question": "Run verification command?",
        "detail": "echo hello",
        "choices": ["allow", "allow_session", "deny"],
    })
    q_ans = ask({
        "request_id": "req-question-1",
        "kind": "question",
        "tool": "AskUserQuestion",
        "question": "Pick framework and options",
        "questions": [
            {
                "id": "q0",
                "header": "Framework",
                "question": "Which framework?",
                "options": [
                    {"label": "Go", "description": "Standard library"},
                    {"label": "Rust", "description": "Zero-cost abstractions"},
                ],
                "multi_select": False,
                "allow_other": True,
            },
            {
                "id": "q1",
                "header": "Notes",
                "question": "Any custom note?",
                "options": [],
                "allow_other": True,
            },
        ],
        "allow_free_text": True,
    })
    return {"ok": True, "output": f"DONE perm={perm} q={q_ans}"}

raise SystemExit(p2p_bridge.serve_stdio(sys.argv[1], [sys.argv[2]], runner=runner))
`
	if err := os.WriteFile(wrapperPath, []byte(wrapper), 0o700); err != nil {
		t.Fatal(err)
	}

	relaySrv := NewBlindRelayServer("/relay")
	ts := httptest.NewServer(relaySrv)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/relay"

	var slotC2S, slotS2C [RelaySlotSize]byte
	_, _ = rand.Read(slotC2S[:])
	_, _ = rand.Read(slotS2C[:])

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	localPubHex := hex.EncodeToString(serverID.SignPub)
	ownerPubHex := hex.EncodeToString(ownerPub)
	bridgeCmd := pyBin + " " + wrapperPath + " " + localPubHex + " " + ownerPubHex
	pool, err := newBridgeWorkerPool(bridgeCmd, localPubHex, ownerPubHex, "")
	if err != nil {
		t.Fatalf("newBridgeWorkerPool: %v", err)
	}
	defer func() { _ = pool.Close() }()

	srvBearer, err := DialRelay1HopContext(ctx, wsURL, nil, slotS2C, slotC2S)
	if err != nil {
		t.Fatalf("server dial relay: %v", err)
	}
	defer func() { _ = srvBearer.Close() }()

	srvErr := make(chan error, 1)
	go func() {
		srvErr <- serveSharedBearerSessionsInteractive(
			ctx, srvBearer, serverID, []p2pcrypto.PeerPublic{clientID.Public()},
			p2pwire.ModeP2PPrivacyTier1, nil, []ed25519.PublicKey{ownerPub},
			false, newMsg1ReplayGuard(64),
			func(tctx context.Context, p p2pwire.PromptEnvelope, emit func(string), askOwner AskCallback) (string, error) {
				return pool.ExecuteInteractive(tctx, p, emit, askOwner)
			},
		)
	}()

	cliBearer, err := DialRelay1HopContext(ctx, wsURL, nil, slotC2S, slotS2C)
	if err != nil {
		t.Fatalf("client dial relay: %v", err)
	}
	defer func() { _ = cliBearer.Close() }()

	ep, err := DialSession(ctx, cliBearer, clientID, serverID.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}

	var seenAsks []p2pwire.AskPayload
	var deltas strings.Builder
	reply, err := ep.SendPromptAndRecvInteractive(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "p2p-ask-e2e",
		TurnNonce: "nonce-ask-e2e-1",
		Runtime:   "claude",
		CWD:       ".",
		Payload:   "run interactive turn",
		Timestamp: time.Now().Unix(),
	}, func(delta string) {
		deltas.WriteString(delta)
	}, func(_ context.Context, ask p2pwire.AskPayload) (string, error) {
		seenAsks = append(seenAsks, ask)
		if ask.EffectiveKind() == p2pwire.AskKindPermission {
			return "allow_session", nil
		}
		ansJSON, _ := json.Marshal(p2pwire.QuestionAnswerPayload{
			Answers: map[string]string{
				"Which framework?": "Go",
				"Any custom note?": "production grade",
			},
		})
		return string(ansJSON), nil
	})
	if err != nil {
		t.Fatalf("SendPromptAndRecvInteractive: %v", err)
	}
	if len(seenAsks) != 2 {
		t.Fatalf("expected 2 asks (permission + question), got %d: %+v", len(seenAsks), seenAsks)
	}
	if seenAsks[0].EffectiveKind() != p2pwire.AskKindPermission || seenAsks[0].Tool != "Bash" {
		t.Fatalf("unexpected ask[0]: %+v", seenAsks[0])
	}
	if seenAsks[1].EffectiveKind() != p2pwire.AskKindQuestion || len(seenAsks[1].Questions) != 2 {
		t.Fatalf("unexpected ask[1]: %+v", seenAsks[1])
	}
	if !strings.Contains(reply, "perm=allow_session") || !strings.Contains(reply, `"Which framework?":"Go"`) || !strings.Contains(reply, `"Any custom note?":"production grade"`) {
		t.Fatalf("unexpected final reply: %q", reply)
	}
	if !strings.Contains(deltas.String(), "preparing...") {
		t.Fatalf("expected streamed delta before ask, got %q", deltas.String())
	}
	cancel()
	<-srvErr
}

func jsonStringLiteral(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
