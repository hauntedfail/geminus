package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
)

func mustHex32(t *testing.T, s string) [32]byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != 32 {
		t.Fatalf("bad hex32 %q: %v", s, err)
	}
	var out [32]byte
	copy(out[:], b)
	return out
}

// Official BIP-340 test vectors (vectors 0, 1, 2 from bitcoin/bips bip-0340/test-vectors.csv).
func TestNostrBIP340OfficialVectors(t *testing.T) {
	vectors := []struct {
		name string
		priv string
		pub  string
		aux  string
		msg  string
		sig  string
	}{
		{
			name: "vector0",
			priv: "0000000000000000000000000000000000000000000000000000000000000003",
			pub:  "F9308A019258C31049344F85F89D5229B531C845836F99B08601F113BCE036F9",
			aux:  "0000000000000000000000000000000000000000000000000000000000000000",
			msg:  "0000000000000000000000000000000000000000000000000000000000000000",
			sig:  "E907831F80848D1069A5371B402410364BDF1C5F8307B0084C55F1CE2DCA821525F66A4A85EA8B71E482A74F382D2CE5EBEEE8FDB2172F477DF4900D310536C0",
		},
		{
			name: "vector1",
			priv: "B7E151628AED2A6ABF7158809CF4F3C762E7160F38B4DA56A784D9045190CFEF",
			pub:  "DFF1D77F2A671C5F36183726DB2341BE58FEAE1DA2DECED843240F7B502BA659",
			aux:  "0000000000000000000000000000000000000000000000000000000000000001",
			msg:  "243F6A8885A308D313198A2E03707344A4093822299F31D0082EFA98EC4E6C89",
			sig:  "6896BD60EEAE296DB48A229FF71DFE071BDE413E6D43F917DC8DCF8C78DE33418906D11AC976ABCCB20B091292BFF4EA897EFCB639EA871CFA95F6DE339E4B0A",
		},
		{
			name: "vector2",
			priv: "C90FDAA22168C234C4C6628B80DC1CD129024E088A67CC74020BBEA63B14E5C9",
			pub:  "DD308AFEC5777E13121FA72B9CC1B7CC0139715309B086C960E18FD969774EB8",
			aux:  "C87AA53824B4D7AE2EB035A2B5BBBCCC080E76CDC6D1692C4B0B62D798E6D906",
			msg:  "7E2D58D8B3BCDF1ABADEC7829054F90DDA9805AAB56C77333024B9D0A508B75C",
			sig:  "5831AAEED7B44BB74E5EAB94BA9D4294C49BCF2A60728D8B4C200F50DD313C1BAB745879A5AD954A72C45A91C3A51D3C7ADEA98D82F8481E0E1E03674A6F3FB7",
		},
	}

	for _, tc := range vectors {
		t.Run(tc.name, func(t *testing.T) {
			priv := mustHex32(t, tc.priv)
			pub := mustHex32(t, tc.pub)
			aux := mustHex32(t, tc.aux)
			msg := mustHex32(t, tc.msg)
			sig, err := nostrSchnorrSign(priv, msg, aux)
			if err != nil {
				t.Fatalf("sign: %v", err)
			}
			gotHex := strings.ToUpper(hex.EncodeToString(sig[:]))
			if gotHex != tc.sig {
				t.Fatalf("sig mismatch:\n got: %s\nwant: %s", gotHex, tc.sig)
			}
			if !nostrSchnorrVerify(pub, msg, sig) {
				t.Fatal("verify failed on valid vector")
			}
			sig[0] ^= 0xff
			if nostrSchnorrVerify(pub, msg, sig) {
				t.Fatal("verify accepted tampered signature")
			}
		})
	}
}

// mockNostrRelay is a strict NIP-01 ephemeral relay verifying BIP-340 event IDs & signatures.
type mockNostrRelay struct {
	mu   sync.Mutex
	subs map[*wsConn]map[string]string // ws -> subID -> pTag
	seen int
}

func newMockNostrRelay() *mockNostrRelay {
	return &mockNostrRelay{subs: make(map[*wsConn]map[string]string)}
}

func (m *mockNostrRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ws, err := upgradeWS(w, r)
	if err != nil {
		return
	}
	defer func() {
		m.mu.Lock()
		delete(m.subs, ws)
		m.mu.Unlock()
		_ = ws.Close()
	}()
	for {
		raw, err := ws.ReadText()
		if err != nil {
			return
		}
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil || len(arr) < 2 {
			continue
		}
		var typ string
		if err := json.Unmarshal(arr[0], &typ); err != nil {
			continue
		}
		switch typ {
		case "REQ":
			if len(arr) < 3 {
				continue
			}
			var subID string
			var filter struct {
				P []string `json:"#p"`
			}
			_ = json.Unmarshal(arr[1], &subID)
			_ = json.Unmarshal(arr[2], &filter)
			if len(filter.P) > 0 {
				m.mu.Lock()
				if m.subs[ws] == nil {
					m.subs[ws] = make(map[string]string)
				}
				m.subs[ws][subID] = filter.P[0]
				m.mu.Unlock()
			}
			eose, _ := json.Marshal([]any{"EOSE", subID})
			_ = ws.WriteText(eose)
		case "EVENT":
			var ev nostrEvent
			if err := json.Unmarshal(arr[1], &ev); err != nil {
				continue
			}
			// Verify NIP-01 ID and BIP-340 signature strictly.
			idBytes, err := nostrComputeEventID(ev.PubKey, ev.CreatedAt, ev.Kind, ev.Tags, ev.Content)
			if err != nil || hex.EncodeToString(idBytes[:]) != ev.ID {
				continue
			}
			pubRaw, _ := hex.DecodeString(ev.PubKey)
			sigRaw, _ := hex.DecodeString(ev.Sig)
			if len(pubRaw) != 32 || len(sigRaw) != 64 {
				continue
			}
			var pub32 [32]byte
			var sig64 [64]byte
			copy(pub32[:], pubRaw)
			copy(sig64[:], sigRaw)
			if !nostrSchnorrVerify(pub32, idBytes, sig64) {
				continue
			}
			var pTag string
			for _, tag := range ev.Tags {
				if len(tag) >= 2 && tag[0] == "p" {
					pTag = tag[1]
					break
				}
			}
			m.mu.Lock()
			m.seen++
			type target struct {
				ws    *wsConn
				subID string
			}
			var targets []target
			for clientWS, subMap := range m.subs {
				for sid, wantTag := range subMap {
					if wantTag == pTag {
						targets = append(targets, target{ws: clientWS, subID: sid})
					}
				}
			}
			m.mu.Unlock()
			for _, tgt := range targets {
				out, _ := json.Marshal([]any{"EVENT", tgt.subID, ev})
				_ = tgt.ws.WriteText(out)
			}
		}
	}
}

func TestNostrMultiRelayPQSessionFailoverAndChunking(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	r1 := httptest.NewServer(newMockNostrRelay())
	r2 := httptest.NewServer(newMockNostrRelay())
	defer r1.Close()
	defer r2.Close()

	u1 := "ws" + strings.TrimPrefix(r1.URL, "http")
	u2 := "ws" + strings.TrimPrefix(r2.URL, "http")

	slotA := hex.EncodeToString(bytes.Repeat([]byte{0xaa}, RelaySlotSize))
	slotB := hex.EncodeToString(bytes.Repeat([]byte{0xbb}, RelaySlotSize))

	serverID, _ := p2pcrypto.GenerateIdentity()
	clientID, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	ln, tier, err := ListenTransport(ctx, TransportSpec{
		Driver:  "nostr",
		Relays:  []string{u1, u2},
		SlotIn:  slotA,
		SlotOut: slotB,
	}, ListenContext{LocalID: serverID, AllowedPeers: []p2pcrypto.PeerPublic{clientID.Public()}})
	if err != nil {
		t.Fatalf("listen nostr: %v", err)
	}
	defer ln.Close()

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
		handler := func(_ context.Context, p p2pwire.PromptEnvelope, emit func(string), _ AskCallback) (string, error) {
			reply := "echo:" + p.Payload
			emit(reply)
			return reply, nil
		}
		for i := 0; i < 2; i++ {
			if err := ep.ServeOneTurnInteractive(ctx, []ed25519.PublicKey{ownerPub}, p2pcrypto.DefaultCoalesceWindow, false, handler); err != nil {
				srvErr <- err
				return
			}
		}
		srvErr <- nil
	}()

	dialFC, dialTier, err := DialTransport(ctx, TransportSpec{
		Driver:  "nostr",
		Relays:  []string{u1, u2},
		SlotIn:  slotB,
		SlotOut: slotA,
	}, DialContext{LocalID: clientID, RemotePub: serverID.Public()})
	if err != nil {
		t.Fatalf("dial nostr: %v", err)
	}
	defer dialFC.Close()

	ep, err := DialSession(ctx, dialFC, clientID, serverID.Public(), dialTier, nil)
	if err != nil {
		t.Fatalf("DialSession nostr: %v", err)
	}

	// Turn 1: large payload > 32 KB exercising multi-chunk split/reassembly + dual-relay dedup
	bigPayload := strings.Repeat("nostr-chunk-data-", 2200) // ~37 KB
	got1, err := ep.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "nostr-s1", TurnNonce: "n1", Runtime: "hermes", CWD: ".", Payload: bigPayload, Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil {
		t.Fatalf("turn1 big payload: %v", err)
	}
	if got1 != "echo:"+bigPayload {
		t.Fatalf("turn1 mismatch len=%d want=%d", len(got1), len("echo:"+bigPayload))
	}

	// Kill relay 1 mid-session: Turn 2 must still succeed seamlessly over relay 2
	r1.Close()
	time.Sleep(50 * time.Millisecond)

	got2, err := ep.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "nostr-s1", TurnNonce: "n2", Runtime: "hermes", CWD: ".", Payload: "after-failover", Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || got2 != "echo:after-failover" {
		t.Fatalf("turn2 after failover: got=%q err=%v", got2, err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("server error: %v", err)
	}
}
