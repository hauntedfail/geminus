package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2p"
	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

// e2eMockNostrRelay implements a lightweight NIP-01 ephemeral WebSocket relay
// for cross-package transport switching tests.
type e2eMockNostrRelay struct {
	mu   sync.Mutex
	subs map[*e2eWSConn]map[string]string
}

type e2eWSConn struct {
	conn io.ReadWriteCloser
	br   *bufio.Reader
	wmu  sync.Mutex
}

func (c *e2eWSConn) writeText(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var hdr [10]byte
	hdr[0] = 0x81
	n := 2
	switch {
	case len(b) <= 125:
		hdr[1] = byte(len(b))
	case len(b) <= 65535:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(b)))
		n = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(len(b)))
		n = 10
	}
	if _, err := c.conn.Write(hdr[:n]); err != nil {
		return err
	}
	_, err := c.conn.Write(b)
	return err
}

func (c *e2eWSConn) readText() ([]byte, error) {
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		op := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		plen := uint64(hdr[1] & 0x7f)
		switch plen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = binary.BigEndian.Uint64(ext[:])
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return nil, err
			}
		}
		data := make([]byte, plen)
		if _, err := io.ReadFull(c.br, data); err != nil {
			return nil, err
		}
		if masked {
			for i := range data {
				data[i] ^= mask[i&3]
			}
		}
		if op == 0x8 {
			return nil, io.EOF
		}
		if op == 0x1 {
			return data, nil
		}
	}
}

func (m *e2eMockNostrRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "no hijack", http.StatusInternalServerError)
		return
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	h := sha1.New()
	h.Write([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(h.Sum(nil))
	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n")
	_ = rw.Flush()

	ws := &e2eWSConn{conn: conn, br: rw.Reader}
	defer func() {
		m.mu.Lock()
		delete(m.subs, ws)
		m.mu.Unlock()
		_ = conn.Close()
	}()
	for {
		raw, err := ws.readText()
		if err != nil {
			return
		}
		var arr []json.RawMessage
		if err := json.Unmarshal(raw, &arr); err != nil || len(arr) < 2 {
			continue
		}
		var typ string
		_ = json.Unmarshal(arr[0], &typ)
		switch typ {
		case "REQ":
			if len(arr) < 3 {
				continue
			}
			var sid string
			var f struct {
				P []string `json:"#p"`
			}
			_ = json.Unmarshal(arr[1], &sid)
			_ = json.Unmarshal(arr[2], &f)
			if len(f.P) > 0 {
				m.mu.Lock()
				if m.subs[ws] == nil {
					m.subs[ws] = make(map[string]string)
				}
				m.subs[ws][sid] = f.P[0]
				m.mu.Unlock()
			}
			eose, _ := json.Marshal([]any{"EOSE", sid})
			_ = ws.writeText(eose)
		case "EVENT":
			var ev struct {
				ID   string     `json:"id"`
				Tags [][]string `json:"tags"`
			}
			_ = json.Unmarshal(arr[1], &ev)
			okMsg, _ := json.Marshal([]any{"OK", ev.ID, true, ""})
			_ = ws.writeText(okMsg)
			var pTag string
			for _, tag := range ev.Tags {
				if len(tag) >= 2 && tag[0] == "p" {
					pTag = tag[1]
					break
				}
			}
			m.mu.Lock()
			type dst struct {
				ws  *e2eWSConn
				sid string
			}
			var targets []dst
			for cws, sm := range m.subs {
				for sid, want := range sm {
					if want == pTag {
						targets = append(targets, dst{ws: cws, sid: sid})
					}
				}
			}
			m.mu.Unlock()
			for _, d := range targets {
				out, _ := json.Marshal([]any{"EVENT", d.sid, arr[1]})
				_ = d.ws.writeText(out)
			}
		}
	}
}

type e2eReadyWriter struct {
	mu sync.Mutex
	ch chan string
}

func (w *e2eReadyWriter) Write(p []byte) (int, error) {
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

func TestP2PTransportSwitchAcrossRelayNostrTailscale(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	blindSrv := p2p.NewBlindRelayServer("/v1/events")
	blindTS := httptest.NewServer(http.HandlerFunc(blindSrv.ServeHTTP))
	defer blindTS.Close()
	relayWS := "ws" + strings.TrimPrefix(blindTS.URL, "http") + "/v1/events"

	nostrTS := httptest.NewServer(&e2eMockNostrRelay{subs: make(map[*e2eWSConn]map[string]string)})
	defer nostrTS.Close()
	nostrWS := "ws" + strings.TrimPrefix(nostrTS.URL, "http")

	slotA := hex.EncodeToString(bytes.Repeat([]byte{0x51}, p2p.RelaySlotSize))
	slotB := hex.EncodeToString(bytes.Repeat([]byte{0x62}, p2p.RelaySlotSize))

	serverID, _ := p2pcrypto.GenerateIdentity()
	clientID, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	transcript := map[string][]string{}
	handler := func(_ context.Context, p p2pwire.PromptEnvelope, emit func(string), _ p2p.AskCallback) (string, error) {
		mu.Lock()
		transcript[p.SessionID] = append(transcript[p.SessionID], p.Payload)
		out := strings.Join(transcript[p.SessionID], "|")
		mu.Unlock()
		emit(out)
		return out, nil
	}

	readyCh := make(chan string, 6)
	nodeCtx, nodeCancel := context.WithCancel(ctx)
	nodeErr := make(chan error, 1)
	go func() {
		defer close(nodeErr)
		nodeErr <- p2p.ServeMultiListeners(
			nodeCtx,
			[]p2p.TransportSpec{
				{Driver: "relay", URL: relayWS, SlotIn: slotA, SlotOut: slotB},
				{Driver: "nostr", Relays: []string{nostrWS}, SlotIn: slotA, SlotOut: slotB},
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
			&e2eReadyWriter{ch: readyCh},
		)
	}()
	defer func() {
		nodeCancel()
		<-nodeErr
	}()

	var tsAddr string
	for i := 0; i < 3; i++ {
		select {
		case line := <-readyCh:
			if strings.HasPrefix(line, "READY TAILSCALE-SYSTEM ") {
				tsAddr = strings.TrimSpace(strings.TrimPrefix(line, "READY TAILSCALE-SYSTEM "))
			}
		case err := <-nodeErr:
			t.Fatalf("node exited early: %v", err)
		case <-ctx.Done():
			t.Fatal("timed out waiting for 3 READY lines")
		}
	}
	if tsAddr == "" {
		t.Fatal("missing READY TAILSCALE-SYSTEM address")
	}

	steps := []struct {
		spec       p2p.TransportSpec
		wantBearer string
		payload    string
		wantReply  string
		nonce      string
	}{
		{
			spec:       p2p.TransportSpec{Driver: "relay", URL: relayWS, SlotIn: slotB, SlotOut: slotA},
			wantBearer: "ws-relay-1hop",
			payload:    "turn1-relay",
			wantReply:  "turn1-relay",
			nonce:      "n1",
		},
		{
			spec:       p2p.TransportSpec{Driver: "nostr", Relays: []string{nostrWS}, SlotIn: slotB, SlotOut: slotA},
			wantBearer: "nostr-ephemeral",
			payload:    "turn2-nostr",
			wantReply:  "turn1-relay|turn2-nostr",
			nonce:      "n2",
		},
		{
			spec:       p2p.TransportSpec{Driver: "tailscale", Mode: "system", Addr: tsAddr},
			wantBearer: "tailscale-system",
			payload:    "turn3-tailscale",
			wantReply:  "turn1-relay|turn2-nostr|turn3-tailscale",
			nonce:      "n3",
		},
	}

	sessionID := "e2e-shared-session"
	seenHashes := map[string]bool{}
	for _, st := range steps {
		fc, tier, err := p2p.DialTransport(ctx, st.spec, p2p.DialContext{LocalID: clientID, RemotePub: serverID.Public()})
		if err != nil {
			t.Fatalf("DialTransport %s: %v", st.spec.Driver, err)
		}
		ep, err := p2p.DialSession(ctx, fc, clientID, serverID.Public(), tier, nil)
		if err != nil {
			_ = fc.Close()
			t.Fatalf("DialSession %s: %v", st.spec.Driver, err)
		}
		proof := ep.SecurityProof(ownerPub)
		if proof.Bearer != st.wantBearer || !proof.FailClosed || !proof.HonchoBypass {
			_ = fc.Close()
			t.Fatalf("unexpected proof for %s: %+v", st.spec.Driver, proof)
		}
		if seenHashes[proof.SessionHash] {
			_ = fc.Close()
			t.Fatalf("expected fresh Noise_IK transcript hash on transport switch (%s)", st.spec.Driver)
		}
		seenHashes[proof.SessionHash] = true

		got, err := ep.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
			SessionID: sessionID,
			TurnNonce: st.nonce,
			Runtime:   "hermes",
			CWD:       ".",
			Payload:   st.payload,
			Timestamp: time.Now().Unix(),
		}, nil)
		_ = fc.Close()
		if err != nil || got != st.wantReply {
			t.Fatalf("%s turn got=%q want=%q err=%v", st.spec.Driver, got, st.wantReply, err)
		}
	}
}
