package p2p

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

func TestNostrDialSessionRetriesUntilPeerSubscribes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	a, b := makeTestSlotPair(0xc1, 0xc2)
	server, _ := p2pcrypto.GenerateIdentity()
	client, _ := p2pcrypto.GenerateIdentity()
	type publishedMsg struct {
		relayIdx  int
		raw       []byte
		forwarded int
	}
	published := make(chan publishedMsg, 64)
	var servers []*httptest.Server
	var urls []string
	for idx, delay := range []time.Duration{40 * time.Millisecond, 300 * time.Millisecond} {
		relayIdx := idx
		delay := delay
		r := newMockNostrRelay()
		r.onREQ = func(_ *wsConn, _ string, pTag string, _ int) bool {
			if pTag == nostrSlotTag(a) {
				time.Sleep(delay)
			}
			return true
		}
		r.afterEVENT = func(_ *wsConn, ev nostrEvent, _ int, forwarded int) {
			if nostrEventHasPTag(ev.Tags, nostrSlotTag(a)) {
				raw, err := base64.StdEncoding.DecodeString(ev.Content)
				if err == nil && len(raw) >= nostrChunkHeaderBytes {
					select {
					case published <- publishedMsg{
						relayIdx:  relayIdx,
						raw:       append([]byte(nil), raw[nostrChunkHeaderBytes:]...),
						forwarded: forwarded,
					}:
					default:
					}
				}
			}
		}
		srv := httptest.NewServer(r)
		servers = append(servers, srv)
		urls = append(urls, wsURLFromServer(srv))
	}
	defer func() {
		for _, srv := range servers {
			srv.Close()
		}
	}()
	fc, err := DialNostrRelays(ctx, urls, nil, a, b)
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()
	// Ensure both relay links have completed initial subscription setup before
	// publishing msg1 so slow CI scheduling does not skip a sibling relay.
	waitDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(waitDeadline) {
		if fc.links[0].currentWS() != nil && fc.links[1].currentWS() != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if fc.links[0].currentWS() == nil || fc.links[1].currentWS() == nil {
		t.Fatal("initiator did not connect to both relays")
	}
	type dialResult struct {
		ep  *Endpoint
		err error
	}
	result := make(chan dialResult, 1)
	go func() {
		ep, err := DialSession(ctx, fc, client, server.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
		result <- dialResult{ep, err}
	}()
	// Wait until BOTH relays have fully processed and dropped the initial
	// ephemeral msg1 (forwarded == 0) before the peer subscribes.
	var first []byte
	seenRelay := [2]bool{}
	for !(seenRelay[0] && seenRelay[1]) {
		select {
		case ev := <-published:
			if ev.forwarded != 0 {
				t.Fatalf("unexpected subscriber before peer subscribed (forwarded=%d)", ev.forwarded)
			}
			if first == nil {
				first = ev.raw
			} else if !bytes.Equal(first, ev.raw) {
				t.Fatal("different msg1 across relays")
			}
			seenRelay[ev.relayIdx] = true
		case <-ctx.Done():
			t.Fatal("initial msg1 not published to both relays")
		}
	}
	peer, err := DialNostrRelays(ctx, urls, nil, b, a)
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	epServer, err := AcceptSession(ctx, peer, server, []p2pcrypto.PeerPublic{client.Public()}, p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatal(err)
	}
	var epClient *Endpoint
	select {
	case r := <-result:
		if r.err != nil {
			t.Fatal(r.err)
		}
		epClient = r.ep
	case <-ctx.Done():
		t.Fatal("retry did not recover handshake")
	}
	deliveredRetry := false
	for !deliveredRetry {
		select {
		case ev := <-published:
			if !bytes.Equal(first, ev.raw) {
				t.Fatal("retry changed Noise msg1")
			}
			if ev.forwarded > 0 {
				deliveredRetry = true
			}
		case <-ctx.Done():
			t.Fatal("missing msg1 retry")
		}
	}
	if err := epClient.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindData, []byte("after-stagger")); err != nil {
		t.Fatal(err)
	}
	got, err := epServer.RecvEncrypted(ctx)
	if err != nil || string(got.Payload) != "after-stagger" {
		t.Fatalf("session after retry: %v %v", got, err)
	}
}

func TestNostrDialSessionRetryDeadlineFailsClosed(t *testing.T) {
	relay := newMockNostrRelay()
	var mu sync.Mutex
	var first []byte
	var changed bool
	relay.onEVENT = func(_ *wsConn, ev nostrEvent, _ int) (bool, bool) {
		raw, _ := base64.StdEncoding.DecodeString(ev.Content)
		mu.Lock()
		if len(raw) >= nostrChunkHeaderBytes {
			if first == nil {
				first = append([]byte(nil), raw[nostrChunkHeaderBytes:]...)
			} else if !bytes.Equal(first, raw[nostrChunkHeaderBytes:]) {
				changed = true
			}
		}
		mu.Unlock()
		return true, false
	}
	srv := httptest.NewServer(relay)
	defer srv.Close()
	a, b := makeTestSlotPair(0xd1, 0xd2)
	fc, err := DialNostrRelays(context.Background(), []string{wsURLFromServer(srv)}, nil, a, b)
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()
	server, _ := p2pcrypto.GenerateIdentity()
	client, _ := p2pcrypto.GenerateIdentity()
	ctx, cancel := context.WithTimeout(context.Background(), 2*msg1RetryInterval+200*time.Millisecond)
	defer cancel()
	ep, err := DialSession(ctx, fc, client, server.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if ep != nil || !errors.Is(err, p2pwire.ErrFailClosed) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline must fail closed: ep=%v err=%v", ep, err)
	}
	mu.Lock()
	wasChanged := changed
	mu.Unlock()
	if wasChanged || relay.getSeenCount() < 3 {
		t.Fatalf("missing identical retries: changed=%v sends=%d", wasChanged, relay.getSeenCount())
	}
	before := relay.getSeenCount()
	time.Sleep(msg1RetryInterval + 50*time.Millisecond)
	if relay.getSeenCount() != before {
		t.Fatal("retry continued after deadline")
	}
}

func TestNostrReadinessGraceHonorsCallerDeadline(t *testing.T) {
	withNostrTimings(t, time.Second, time.Second, time.Second, time.Second)
	healthy, hung := newMockNostrRelay(), newMockNostrRelay()
	hung.onREQ = func(*wsConn, string, string, int) bool { return false }
	s1, s2 := httptest.NewServer(healthy), httptest.NewServer(hung)
	defer s1.Close()
	defer s2.Close()
	a, b := makeTestSlotPair(0xe1, 0xe2)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	fc, err := DialNostrRelays(ctx, []string{wsURLFromServer(s1), wsURLFromServer(s2)}, nil, a, b)
	if fc != nil {
		defer fc.Close()
		t.Fatal("dial returned a connection after caller deadline")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline not preserved: %v", err)
	}
}

func TestNostrPublishCancellationStopsPendingWorkers(t *testing.T) {
	r := newMockNostrRelay()
	received := make(chan struct{}, 1)
	r.onEVENT = func(*wsConn, nostrEvent, int) (bool, bool) {
		received <- struct{}{}
		return false, false
	}
	srv := httptest.NewServer(r)
	defer srv.Close()
	a, b := makeTestSlotPair(0xe3, 0xe4)
	fc, err := DialNostrRelays(context.Background(), []string{wsURLFromServer(srv)}, nil, a, b)
	if err != nil {
		t.Fatal(err)
	}
	defer fc.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- fc.SendFrame(ctx, []byte("cancel-before-ack")) }()
	select {
	case <-received:
	case <-time.After(time.Second):
		t.Fatal("event not received")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancellation not preserved: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("publish did not return on cancellation")
	}
	joined := make(chan struct{})
	go func() { fc.pubWG.Wait(); close(joined) }()
	select {
	case <-joined:
	case <-time.After(time.Second):
		t.Fatal("pending publisher ignored cancellation")
	}
	link := fc.links[0]
	link.mu.Lock()
	pending := len(link.pendingOK)
	link.mu.Unlock()
	if pending != 0 {
		t.Fatalf("pending OK waiter leaked: %d", pending)
	}
}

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

// mockNostrRelay is a strict NIP-01 ephemeral relay verifying BIP-340 event IDs
// & signatures and emitting NIP-01 EOSE and OK acknowledgements.
type mockNostrRelay struct {
	mu       sync.Mutex
	conns    map[*wsConn]struct{}
	subs     map[*wsConn]map[string]string // ws -> subID -> pTag
	closed   bool
	seen     int
	reqCount int

	onREQ      func(ws *wsConn, subID, pTag string, reqNum int) (sendEOSE bool)
	onEVENT    func(ws *wsConn, ev nostrEvent, eventNum int) (sendDefaultOK bool, forward bool)
	afterEVENT func(ws *wsConn, ev nostrEvent, eventNum int, forwarded int)
}

func newMockNostrRelay() *mockNostrRelay {
	return &mockNostrRelay{
		conns: make(map[*wsConn]struct{}),
		subs:  make(map[*wsConn]map[string]string),
	}
}

func (m *mockNostrRelay) closeAllConns() {
	m.mu.Lock()
	m.closed = true
	active := make([]*wsConn, 0, len(m.conns))
	for ws := range m.conns {
		active = append(active, ws)
	}
	m.mu.Unlock()
	for _, ws := range active {
		_ = ws.Close()
	}
}

func (m *mockNostrRelay) hasSubscriber(pTag string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, subMap := range m.subs {
		for _, wantTag := range subMap {
			if wantTag == pTag {
				return true
			}
		}
	}
	return false
}

func (m *mockNostrRelay) getReqCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reqCount
}

func (m *mockNostrRelay) getSeenCount() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seen
}

func (m *mockNostrRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		http.Error(w, "relay closed", http.StatusServiceUnavailable)
		return
	}
	m.mu.Unlock()
	ws, err := upgradeWS(w, r)
	if err != nil {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		_ = ws.Close()
		return
	}
	m.conns[ws] = struct{}{}
	m.mu.Unlock()
	defer func() {
		m.mu.Lock()
		delete(m.conns, ws)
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
			var pTag string
			if len(filter.P) > 0 {
				pTag = filter.P[0]
			}
			m.mu.Lock()
			m.reqCount++
			reqNum := m.reqCount
			if pTag != "" {
				if m.subs[ws] == nil {
					m.subs[ws] = make(map[string]string)
				}
				m.subs[ws][subID] = pTag
			}
			hook := m.onREQ
			m.mu.Unlock()
			sendEOSE := true
			if hook != nil {
				sendEOSE = hook(ws, subID, pTag, reqNum)
			}
			if sendEOSE {
				eose, _ := json.Marshal([]any{"EOSE", subID})
				_ = ws.WriteText(eose)
			}
		case "EVENT":
			var ev nostrEvent
			if err := json.Unmarshal(arr[1], &ev); err != nil {
				continue
			}
			if err := nostrVerifyEvent(ev); err != nil {
				rej, _ := json.Marshal([]any{"OK", ev.ID, false, "invalid: " + err.Error()})
				_ = ws.WriteText(rej)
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
			evNum := m.seen
			hook := m.onEVENT
			afterHook := m.afterEVENT
			m.mu.Unlock()

			sendDefaultOK := true
			forward := true
			if hook != nil {
				sendDefaultOK, forward = hook(ws, ev, evNum)
			}
			if sendDefaultOK {
				okMsg, _ := json.Marshal([]any{"OK", ev.ID, true, ""})
				_ = ws.WriteText(okMsg)
			}
			if !forward {
				if afterHook != nil {
					afterHook(ws, ev, evNum, 0)
				}
				continue
			}
			m.mu.Lock()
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
			if afterHook != nil {
				afterHook(ws, ev, evNum, len(targets))
			}
		}
	}
}

func TestNostrMultiRelayPQSessionFailoverAndChunking(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	relay1 := newMockNostrRelay()
	relay2 := newMockNostrRelay()
	r1 := httptest.NewServer(relay1)
	r2 := httptest.NewServer(relay2)
	defer func() {
		relay1.closeAllConns()
		r1.Close()
	}()
	defer func() {
		relay2.closeAllConns()
		r2.Close()
	}()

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

	serverFCCh := make(chan *NostrFrameConn, 1)
	srvErr := make(chan error, 1)
	go func() {
		fc, err := ln.Accept(ctx)
		if err != nil {
			srvErr <- err
			return
		}
		if nfc, ok := fc.(*NostrFrameConn); ok {
			serverFCCh <- nfc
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
	clientNostr, ok := dialFC.(*NostrFrameConn)
	if !ok {
		t.Fatalf("expected *NostrFrameConn, got %T", dialFC)
	}
	serverNostr := <-serverFCCh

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

	// Kill relay 1 mid-session (closing all hijacked WebSockets too) and wait
	// until both client and server observe relay 1 disconnect before Turn 2.
	relay1.closeAllConns()
	r1.Close()
	disconnectDL := time.Now().Add(2 * time.Second)
	for time.Now().Before(disconnectDL) {
		if clientNostr.links[0].currentWS() == nil && serverNostr.links[0].currentWS() == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if clientNostr.links[0].currentWS() != nil || serverNostr.links[0].currentWS() != nil {
		t.Fatalf("relay 1 disconnect not observed (clientWS=%v serverWS=%v)",
			clientNostr.links[0].currentWS() != nil, serverNostr.links[0].currentWS() != nil)
	}
	r1Before := relay1.getSeenCount()
	r2Before := relay2.getSeenCount()

	got2, err := ep.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "nostr-s1", TurnNonce: "n2", Runtime: "hermes", CWD: ".", Payload: "after-failover", Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || got2 != "echo:after-failover" {
		t.Fatalf("turn2 after failover: got=%q err=%v", got2, err)
	}
	if relay1.getSeenCount() != r1Before {
		t.Fatalf("closed relay 1 saw new events during failover turn: before=%d after=%d", r1Before, relay1.getSeenCount())
	}
	if relay2.getSeenCount() <= r2Before {
		t.Fatalf("relay 2 did not carry failover turn: before=%d after=%d", r2Before, relay2.getSeenCount())
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("server error: %v", err)
	}
}

func withNostrTimings(t *testing.T, setup, write, ok, grace time.Duration) {
	t.Helper()
	origSetup, origWrite, origOK, origGrace := nostrSetupTimeout, nostrWriteTimeout, nostrOKTimeout, nostrReadyGrace
	if setup >= 0 {
		nostrSetupTimeout = setup
	}
	if write >= 0 {
		nostrWriteTimeout = write
	}
	if ok >= 0 {
		nostrOKTimeout = ok
	}
	if grace >= 0 {
		nostrReadyGrace = grace
	}
	t.Cleanup(func() {
		nostrSetupTimeout = origSetup
		nostrWriteTimeout = origWrite
		nostrOKTimeout = origOK
		nostrReadyGrace = origGrace
	})
}

func wsURLFromServer(srv *httptest.Server) string {
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func makeTestPipeWS(t *testing.T) (clientWS, serverWS *wsConn) {
	t.Helper()
	cConn, sConn := net.Pipe()
	t.Cleanup(func() {
		_ = cConn.Close()
		_ = sConn.Close()
	})
	return newWSConn(cConn, bufio.NewReader(cConn), true), newWSConn(sConn, bufio.NewReader(sConn), false)
}

func makeTestSlotPair(a, b byte) (slotA, slotB [RelaySlotSize]byte) {
	for i := range slotA {
		slotA[i] = a
		slotB[i] = b
	}
	return slotA, slotB
}

// TestNostrClearWSIfDoesNotCloseNewWS covers 3a: pointer-conditional clearWSIf
// guarantees a stale write failure on ws1 never clears or closes a newly
// installed ws2.
func TestNostrClearWSIfDoesNotCloseNewWS(t *testing.T) {
	link := newNostrRelayLink("ws://127.0.0.1:0/test")
	ws1, _ := makeTestPipeWS(t)
	ws2, peer2 := makeTestPipeWS(t)

	link.setWS(ws1)

	// Start a publish on ws1; the unbuffered net.Pipe has no reader so WriteTextContext blocks.
	writeErrCh := make(chan error, 1)
	go func() {
		writeErrCh <- link.publishEvent(context.Background(), "ev-stale", []byte(`["EVENT",{}]`), 2*time.Second, 2*time.Second)
	}()

	// Wait until the stale publish registers its waiter on ws1.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		link.mu.Lock()
		_, registered := link.pendingOK["ev-stale"]
		link.mu.Unlock()
		if registered {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Swap in ws2 (this closes ws1 and forces the stale write to fail and call clearWSIf(ws1)).
	link.setWS(ws2)

	select {
	case err := <-writeErrCh:
		if err == nil {
			t.Fatal("expected stale publish on replaced ws1 to fail")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for stale publish on ws1 to fail")
	}

	// Direct clearWSIf(ws1) must also be a no-op now that ws2 is installed.
	if link.clearWSIf(ws1) {
		t.Fatal("clearWSIf(ws1) unexpectedly returned true when ws2 is active")
	}
	if got := link.currentWS(); got != ws2 {
		t.Fatalf("expected active ws to remain ws2, got %v", got)
	}

	// Verify ws2 is still open and fully usable for a new publish + OK.
	peerDone := make(chan error, 1)
	go func() {
		raw, err := peer2.ReadText()
		if err != nil {
			peerDone <- err
			return
		}
		if !bytes.Contains(raw, []byte("ev-fresh")) {
			peerDone <- errors.New("unexpected payload on ws2")
			return
		}
		link.resolveOK(ws2, "ev-fresh", true, "")
		peerDone <- nil
	}()
	if err := link.publishEvent(context.Background(), "ev-fresh", []byte(`["EVENT",{"id":"ev-fresh"}]`), time.Second, time.Second); err != nil {
		t.Fatalf("publish on ws2 failed after stale ws1 error: %v", err)
	}
	if err := <-peerDone; err != nil {
		t.Fatalf("peer2 read failed: %v", err)
	}

	// Matching clearWSIf(ws2) clears and closes ws2.
	if !link.clearWSIf(ws2) {
		t.Fatal("clearWSIf(ws2) expected true when ws2 is active")
	}
	if got := link.currentWS(); got != nil {
		t.Fatalf("expected active ws to be nil after clearWSIf(ws2), got %v", got)
	}
}

// TestNostrEOSESetupAndClosedReconnect covers 3b: bounded setup waiting for a
// matching EOSE, ignoring non-matching EOSE/CLOSED, fast failure on matching
// CLOSED during setup, and reconnect on matching CLOSED after setup.
func TestNostrEOSESetupAndClosedReconnect(t *testing.T) {
	slotA, slotB := makeTestSlotPair(0x11, 0x22)

	t.Run("wrong_eose_times_out", func(t *testing.T) {
		withNostrTimings(t, 120*time.Millisecond, time.Second, time.Second, 50*time.Millisecond)
		relay := newMockNostrRelay()
		relay.onREQ = func(ws *wsConn, _ string, _ string, _ int) bool {
			wrong, _ := json.Marshal([]any{"EOSE", "wrong-sub"})
			_ = ws.WriteText(wrong)
			return false
		}
		srv := httptest.NewServer(relay)
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		start := time.Now()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(srv)}, nil, slotA, slotB)
		if err == nil {
			_ = conn.Close()
			t.Fatal("expected DialNostrRelays to fail when relay never sends matching EOSE")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected DeadlineExceeded in error chain, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("EOSE setup timeout was not bounded: took %v", elapsed)
		}
	})

	t.Run("waits_for_matching_eose", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, time.Second, 50*time.Millisecond)
		relay := newMockNostrRelay()
		relay.onREQ = func(ws *wsConn, subID string, _ string, _ int) bool {
			wrong, _ := json.Marshal([]any{"EOSE", "other-sub"})
			_ = ws.WriteText(wrong)
			time.Sleep(60 * time.Millisecond)
			match, _ := json.Marshal([]any{"EOSE", subID})
			_ = ws.WriteText(match)
			return false
		}
		srv := httptest.NewServer(relay)
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		start := time.Now()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(srv)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays failed: %v", err)
		}
		defer conn.Close()
		if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
			t.Fatalf("DialNostrRelays returned too early (%v), did not wait for matching EOSE", elapsed)
		}
	})

	t.Run("matching_closed_fails_setup_fast", func(t *testing.T) {
		withNostrTimings(t, 3*time.Second, time.Second, time.Second, 50*time.Millisecond)
		relay := newMockNostrRelay()
		relay.onREQ = func(ws *wsConn, subID string, _ string, _ int) bool {
			closedMsg, _ := json.Marshal([]any{"CLOSED", subID, "rate-limited"})
			_ = ws.WriteText(closedMsg)
			return false
		}
		srv := httptest.NewServer(relay)
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		start := time.Now()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(srv)}, nil, slotA, slotB)
		if err == nil {
			_ = conn.Close()
			t.Fatal("expected DialNostrRelays to fail on matching CLOSED during setup")
		}
		if !errors.Is(err, ErrBearerFailed) {
			t.Fatalf("expected ErrBearerFailed, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("matching CLOSED during setup should fail fast, took %v", elapsed)
		}
	})

	t.Run("non_matching_closed_ignored_matching_closed_reconnects", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, time.Second, 50*time.Millisecond)
		relay := newMockNostrRelay()
		var firstWS *wsConn
		var firstSubID string
		var firstMu sync.Mutex
		reconnected := make(chan struct{}, 1)

		relay.onREQ = func(ws *wsConn, subID string, _ string, reqNum int) bool {
			if reqNum == 1 {
				firstMu.Lock()
				firstWS = ws
				firstSubID = subID
				firstMu.Unlock()
			} else if reqNum == 2 {
				select {
				case reconnected <- struct{}{}:
				default:
				}
			}
			return true
		}
		srv := httptest.NewServer(relay)
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		// Loopback conn (sendSlot == recvSlot) so SendFrame loops back through the relay.
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(srv)}, nil, slotA, slotA)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		firstMu.Lock()
		ws1, sid := firstWS, firstSubID
		firstMu.Unlock()

		// Non-matching CLOSED must be ignored (no reconnect, frame flows).
		nonMatch, _ := json.Marshal([]any{"CLOSED", "unrelated-sub", "ignore"})
		_ = ws1.WriteText(nonMatch)
		time.Sleep(30 * time.Millisecond)
		if got := relay.getReqCount(); got != 1 {
			t.Fatalf("non-matching CLOSED triggered reconnect: reqCount=%d", got)
		}
		if err := conn.SendFrame(ctx, []byte("before-closed")); err != nil {
			t.Fatalf("SendFrame before closed: %v", err)
		}
		got, err := conn.RecvFrame(ctx)
		if err != nil || string(got) != "before-closed" {
			t.Fatalf("RecvFrame before closed: got=%q err=%v", got, err)
		}

		// Matching CLOSED must tear down and reconnect.
		oldClientWS := conn.links[0].currentWS()
		matchClosed, _ := json.Marshal([]any{"CLOSED", sid, "subscription evicted"})
		_ = ws1.WriteText(matchClosed)

		select {
		case <-reconnected:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for reconnect after matching CLOSED (reqCount=%d)", relay.getReqCount())
		}

		// Wait for the replacement socket to finish EOSE and install before sending.
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			if cur := conn.links[0].currentWS(); cur != nil && cur != oldClientWS {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := conn.SendFrame(ctx, []byte("after-closed-reconnect")); err != nil {
			t.Fatalf("SendFrame after reconnect: %v", err)
		}
		got2, err := conn.RecvFrame(ctx)
		if err != nil || string(got2) != "after-closed-reconnect" {
			t.Fatalf("RecvFrame after reconnect: got=%q err=%v", got2, err)
		}
	})
}

// TestNostrValidateBeforeDedup covers 3c: base64/chunk header, #p tag, event ID,
// and BIP-340 signature are all verified strictly before markEventSeen so forged
// events sharing a legitimate event ID can never poison dedupSet.
func TestNostrValidateBeforeDedup(t *testing.T) {
	slotA, slotB := makeTestSlotPair(0x33, 0x44)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := &NostrFrameConn{
		sendTag:    nostrSlotTag(slotA),
		recvTag:    nostrSlotTag(slotB),
		ctx:        runCtx,
		cancel:     cancel,
		inFrames:   make(chan []byte, nostrInQueueCap),
		dedupSet:   make(map[string]struct{}, nostrDedupCap),
		dedupOrder: make([]string, 0, nostrDedupCap),
		reassembly: make(map[uint32]*nostrReassembly),
	}

	payload := []byte("authentic-nostr-frame")
	chunkBuf := make([]byte, nostrChunkHeaderBytes+len(payload))
	binary.BigEndian.PutUint32(chunkBuf[0:4], 42)
	binary.BigEndian.PutUint16(chunkBuf[4:6], 0)
	binary.BigEndian.PutUint16(chunkBuf[6:8], 1)
	copy(chunkBuf[8:], payload)

	tags := [][]string{{"p", c.recvTag}}
	validEv, err := nostrSignEphemeralEvent(NostrEphemeralKind, tags, base64.StdEncoding.EncodeToString(chunkBuf), time.Now().Unix())
	if err != nil {
		t.Fatalf("sign valid event: %v", err)
	}

	// 1. Same ID as validEv, invalid base64 content.
	badB64SameID := validEv
	badB64SameID.Content = "!!!not-base64!!!"
	c.handleIncomingEvent(badB64SameID)

	// 2. Same ID as validEv, valid base64 with tampered payload (event ID mismatch).
	tamperedBuf := append([]byte(nil), chunkBuf...)
	tamperedBuf[len(tamperedBuf)-1] ^= 0x01
	badIDSameID := validEv
	badIDSameID.Content = base64.StdEncoding.EncodeToString(tamperedBuf)
	c.handleIncomingEvent(badIDSameID)

	// 3. Same ID and content as validEv, corrupted BIP-340 signature.
	badSigSameID := validEv
	sigBytes, _ := hex.DecodeString(validEv.Sig)
	sigBytes[0] ^= 0xff
	badSigSameID.Sig = hex.EncodeToString(sigBytes)
	c.handleIncomingEvent(badSigSameID)

	// 4. Fresh valid event ID + valid base64 + bad BIP-340 signature.
	freshBadSig, err := nostrSignEphemeralEvent(NostrEphemeralKind, tags, base64.StdEncoding.EncodeToString(chunkBuf), time.Now().Unix()+1)
	if err != nil {
		t.Fatal(err)
	}
	freshSigRaw, _ := hex.DecodeString(freshBadSig.Sig)
	freshSigRaw[63] ^= 0x01
	freshBadSig.Sig = hex.EncodeToString(freshSigRaw)
	c.handleIncomingEvent(freshBadSig)

	// 5. Validly signed event whose content is invalid base64.
	signedBadB64, err := nostrSignEphemeralEvent(NostrEphemeralKind, tags, "%%%invalid%%%", time.Now().Unix()+2)
	if err != nil {
		t.Fatal(err)
	}
	c.handleIncomingEvent(signedBadB64)

	// 6. Validly signed event with wrong #p tag.
	wrongTagEv, err := nostrSignEphemeralEvent(NostrEphemeralKind, [][]string{{"p", c.sendTag}}, base64.StdEncoding.EncodeToString(chunkBuf), time.Now().Unix()+3)
	if err != nil {
		t.Fatal(err)
	}
	c.handleIncomingEvent(wrongTagEv)

	// None of the invalid events may enter inFrames or dedupSet.
	if len(c.inFrames) != 0 {
		t.Fatalf("expected 0 enqueued frames after invalid events, got %d", len(c.inFrames))
	}
	c.mu.Lock()
	dedupCount := len(c.dedupSet)
	c.mu.Unlock()
	if dedupCount != 0 {
		t.Fatalf("invalid events poisoned dedupSet: len=%d", dedupCount)
	}

	// Now deliver the authentic validEv — it MUST succeed.
	c.handleIncomingEvent(validEv)
	ctx, recvCancel := context.WithTimeout(context.Background(), time.Second)
	defer recvCancel()
	got, err := c.RecvFrame(ctx)
	if err != nil {
		t.Fatalf("RecvFrame failed for valid event after forged attempts: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload mismatch: got=%q want=%q", got, payload)
	}

	// Delivering the same validEv a second time MUST be deduplicated.
	c.handleIncomingEvent(validEv)
	if len(c.inFrames) != 0 {
		t.Fatalf("duplicate valid event was not deduplicated: inFrames=%d", len(c.inFrames))
	}
}

// TestNostrRequireMatchingOKPerChunk covers 3d: every published chunk requires
// a matching NIP-01 OK true from at least one relay (OK false, wrong event ID,
// or all-relay timeout fail closed).
func TestNostrRequireMatchingOKPerChunk(t *testing.T) {
	slotA, slotB := makeTestSlotPair(0x55, 0x66)

	t.Run("ok_false_fails", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, time.Second, 50*time.Millisecond)
		relay := newMockNostrRelay()
		relay.onEVENT = func(ws *wsConn, ev nostrEvent, _ int) (bool, bool) {
			rej, _ := json.Marshal([]any{"OK", ev.ID, false, "policy-rejected"})
			_ = ws.WriteText(rej)
			return false, false
		}
		srv := httptest.NewServer(relay)
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(srv)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		err = conn.SendFrame(ctx, []byte("rejected-frame"))
		if err == nil {
			t.Fatal("expected SendFrame to fail on OK false")
		}
		if !errors.Is(err, ErrBearerFailed) {
			t.Fatalf("expected ErrBearerFailed, got %v", err)
		}
	})

	t.Run("wrong_event_id_ok_times_out", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, 120*time.Millisecond, 50*time.Millisecond)
		relay := newMockNostrRelay()
		relay.onEVENT = func(ws *wsConn, _ nostrEvent, _ int) (bool, bool) {
			wrongOK, _ := json.Marshal([]any{"OK", strings.Repeat("0", 64), true, ""})
			_ = ws.WriteText(wrongOK)
			return false, false
		}
		srv := httptest.NewServer(relay)
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(srv)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		err = conn.SendFrame(ctx, []byte("mismatched-ok-id"))
		if err == nil {
			t.Fatal("expected SendFrame to fail when OK event ID does not match")
		}
		if !errors.Is(err, ErrBearerFailed) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected ErrBearerFailed + DeadlineExceeded, got %v", err)
		}
	})

	t.Run("multi_chunk_second_chunk_rejected_fails", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, time.Second, 50*time.Millisecond)
		relay := newMockNostrRelay()
		relay.onEVENT = func(ws *wsConn, ev nostrEvent, eventNum int) (bool, bool) {
			if eventNum == 1 {
				return true, true
			}
			rej, _ := json.Marshal([]any{"OK", ev.ID, false, "chunk2-rejected"})
			_ = ws.WriteText(rej)
			return false, false
		}
		srv := httptest.NewServer(relay)
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(srv)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		twoChunkFrame := bytes.Repeat([]byte("A"), nostrChunkRawBytes+128)
		err = conn.SendFrame(ctx, twoChunkFrame)
		if err == nil {
			t.Fatal("expected SendFrame to fail when second chunk receives OK false")
		}
		if !errors.Is(err, ErrBearerFailed) {
			t.Fatalf("expected ErrBearerFailed, got %v", err)
		}
		if got := relay.getSeenCount(); got != 2 {
			t.Fatalf("expected relay to see both chunks before rejecting chunk 2, saw %d", got)
		}
	})

	t.Run("all_relays_timeout_no_ok_fails", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, 120*time.Millisecond, 50*time.Millisecond)
		r1 := newMockNostrRelay()
		r2 := newMockNostrRelay()
		r1.onEVENT = func(_ *wsConn, _ nostrEvent, _ int) (bool, bool) { return false, false }
		r2.onEVENT = func(_ *wsConn, _ nostrEvent, _ int) (bool, bool) { return false, false }
		s1 := httptest.NewServer(r1)
		s2 := httptest.NewServer(r2)
		defer s1.Close()
		defer s2.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(s1), wsURLFromServer(s2)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		start := time.Now()
		err = conn.SendFrame(context.Background(), []byte("silent-relays"))
		if err == nil {
			t.Fatal("expected SendFrame to fail when all relays time out on OK")
		}
		if !errors.Is(err, ErrBearerFailed) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected ErrBearerFailed + DeadlineExceeded, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("OK timeout was not bounded: took %v", elapsed)
		}
	})

	t.Run("one_rejects_other_accepts_succeeds", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, time.Second, 150*time.Millisecond)
		r1 := newMockNostrRelay()
		r2 := newMockNostrRelay()
		r1.onEVENT = func(ws *wsConn, ev nostrEvent, _ int) (bool, bool) {
			rej, _ := json.Marshal([]any{"OK", ev.ID, false, "denied"})
			_ = ws.WriteText(rej)
			return false, false
		}
		s1 := httptest.NewServer(r1)
		s2 := httptest.NewServer(r2)
		defer s1.Close()
		defer s2.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(s1), wsURLFromServer(s2)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		if err := conn.SendFrame(ctx, []byte("partial-accept")); err != nil {
			t.Fatalf("expected SendFrame to succeed when sibling relay returns OK true, got %v", err)
		}
	})
}

// TestNostrPublishBoundedAndReturnsEarly covers 3e: bounded per-relay write and
// ACK timeouts, early return as soon as any relay accepts without waiting for
// slow/stalled relays, and preserving healthy siblings if caller cancels ctx.
func TestNostrPublishBoundedAndReturnsEarly(t *testing.T) {
	slotA, slotB := makeTestSlotPair(0x77, 0x88)

	t.Run("early_return_ignores_slow_ack_relay", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, time.Second, 150*time.Millisecond)
		fast := newMockNostrRelay()
		slow := newMockNostrRelay()
		slow.onEVENT = func(ws *wsConn, ev nostrEvent, _ int) (bool, bool) {
			time.Sleep(1500 * time.Millisecond)
			okMsg, _ := json.Marshal([]any{"OK", ev.ID, true, ""})
			_ = ws.WriteText(okMsg)
			return false, false
		}
		sFast := httptest.NewServer(fast)
		sSlow := httptest.NewServer(slow)
		defer sFast.Close()
		defer sSlow.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(sFast), wsURLFromServer(sSlow)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		start := time.Now()
		if err := conn.SendFrame(ctx, []byte("fast-path")); err != nil {
			t.Fatalf("SendFrame failed: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
			t.Fatalf("SendFrame waited for slow relay: elapsed=%v", elapsed)
		}
	})

	t.Run("early_return_ignores_stalled_write_and_bounds_write_timeout", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, 500*time.Millisecond, 500*time.Millisecond, 50*time.Millisecond)
		fastRelay := newMockNostrRelay()
		sFast := httptest.NewServer(fastRelay)
		defer sFast.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(sFast)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		// Append a stalled link backed by an unread net.Pipe() so WriteTextContext blocks.
		stalledWS, _ := makeTestPipeWS(t)
		stalledLink := newNostrRelayLink("ws://127.0.0.1:0/stalled")
		stalledLink.setWS(stalledWS)
		conn.links = append(conn.links, stalledLink)

		start := time.Now()
		if err := conn.SendFrame(ctx, []byte("fast-over-stalled-write")); err != nil {
			t.Fatalf("SendFrame failed with healthy sibling: %v", err)
		}
		if elapsed := time.Since(start); elapsed > 250*time.Millisecond {
			t.Fatalf("SendFrame waited for stalled write relay: elapsed=%v", elapsed)
		}

		// Now test a connection with ONLY a stalled write relay and background ctx.
		nostrWriteTimeout = 120 * time.Millisecond
		onlyStalledWS, _ := makeTestPipeWS(t)
		onlyStalledLink := newNostrRelayLink("ws://127.0.0.1:0/only-stalled")
		onlyStalledLink.setWS(onlyStalledWS)
		runCtx, runCancel := context.WithCancel(context.Background())
		stalledConn := &NostrFrameConn{
			links:      []*nostrRelayLink{onlyStalledLink},
			sendTag:    nostrSlotTag(slotA),
			recvTag:    nostrSlotTag(slotB),
			ctx:        runCtx,
			cancel:     runCancel,
			inFrames:   make(chan []byte, 4),
			dedupSet:   make(map[string]struct{}),
			reassembly: make(map[uint32]*nostrReassembly),
		}
		defer stalledConn.Close()

		start = time.Now()
		err = stalledConn.SendFrame(context.Background(), []byte("must-bound-write"))
		if err == nil {
			t.Fatal("expected stalled-only SendFrame to fail at nostrWriteTimeout")
		}
		if !errors.Is(err, ErrBearerFailed) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected ErrBearerFailed + DeadlineExceeded, got %v", err)
		}
		if elapsed := time.Since(start); elapsed > 600*time.Millisecond {
			t.Fatalf("stalled write timeout not bounded: elapsed=%v", elapsed)
		}
	})

	t.Run("early_return_caller_cancel_preserves_sibling_relay", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, time.Second, 150*time.Millisecond)
		fast := newMockNostrRelay()
		sibling := newMockNostrRelay()
		var siblingOKSent atomic.Bool
		sibling.onEVENT = func(ws *wsConn, ev nostrEvent, _ int) (bool, bool) {
			time.Sleep(50 * time.Millisecond)
			okMsg, _ := json.Marshal([]any{"OK", ev.ID, true, ""})
			if err := ws.WriteText(okMsg); err == nil {
				siblingOKSent.Store(true)
			}
			return false, false
		}
		sFast := httptest.NewServer(fast)
		sSib := httptest.NewServer(sibling)
		defer sFast.Close()
		defer sSib.Close()

		dialCtx, dialCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer dialCancel()
		conn, err := DialNostrRelays(dialCtx, []string{wsURLFromServer(sFast), wsURLFromServer(sSib)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		sendCtx, sendCancel := context.WithTimeout(context.Background(), 2*time.Second)
		if err := conn.SendFrame(sendCtx, []byte("early-cancel-check")); err != nil {
			sendCancel()
			t.Fatalf("SendFrame: %v", err)
		}
		// Immediately cancel caller ctx (standard Go defer cancel() pattern).
		sendCancel()

		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) && !siblingOKSent.Load() {
			time.Sleep(10 * time.Millisecond)
		}
		if !siblingOKSent.Load() {
			t.Fatal("sibling relay did not finish receiving/ACKing event")
		}
		if conn.links[1].currentWS() == nil {
			t.Fatal("cancelling caller ctx after early return closed healthy sibling relay socket")
		}
	})
}

// TestNostrReadinessGraceConnectsSiblingRelays covers 3f (Nostr portion):
// DialNostrRelays waits a short readiness grace after the first relay's EOSE
// so slower healthy sibling relays connect before returning, without hanging
// on dead/unresponsive relays.
func TestNostrReadinessGraceConnectsSiblingRelays(t *testing.T) {
	slotA, slotB := makeTestSlotPair(0x99, 0xaa)

	t.Run("grace_waits_for_slower_sibling_eose", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, time.Second, 250*time.Millisecond)
		r1 := newMockNostrRelay()
		r2 := newMockNostrRelay()
		r2.onREQ = func(_ *wsConn, _ string, _ string, _ int) bool {
			time.Sleep(60 * time.Millisecond)
			return true
		}
		s1 := httptest.NewServer(r1)
		s2 := httptest.NewServer(r2)
		defer s1.Close()
		defer s2.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(s1), wsURLFromServer(s2)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		if conn.links[0].currentWS() == nil || conn.links[1].currentWS() == nil {
			t.Fatalf("expected both relays ready after readiness grace (r0=%v r1=%v)",
				conn.links[0].currentWS() != nil, conn.links[1].currentWS() != nil)
		}
	})

	t.Run("grace_bounds_hung_sibling_relay", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, time.Second, 100*time.Millisecond)
		healthy := newMockNostrRelay()
		hung := newMockNostrRelay()
		hung.onREQ = func(_ *wsConn, _ string, _ string, _ int) bool {
			return false // never sends EOSE
		}
		sHealthy := httptest.NewServer(healthy)
		sHung := httptest.NewServer(hung)
		defer sHealthy.Close()
		defer sHung.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		start := time.Now()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(sHealthy), wsURLFromServer(sHung)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		elapsed := time.Since(start)
		if elapsed < 80*time.Millisecond || elapsed > 500*time.Millisecond {
			t.Fatalf("expected dial to return near grace window (100ms), got %v", elapsed)
		}
		if conn.links[0].currentWS() == nil {
			t.Fatal("expected healthy relay to be connected")
		}
		if err := conn.SendFrame(ctx, []byte("healthy-works-while-sibling-hung")); err != nil {
			t.Fatalf("SendFrame over healthy relay failed: %v", err)
		}
	})
}

// TestNostrLostMsg2RecoversOnMsg1Retransmit verifies that when a relay accepts
// the responder's first msg2 (OK true) but drops delivery to the initiator,
// the responder's shared receive loop resends the exact cached msg2 upon msg1
// retransmission without creating a second session or resetting the active one.
func TestNostrLostMsg2RecoversOnMsg1Retransmit(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	slotA, slotB := makeTestSlotPair(0xe1, 0xe2)
	serverToClientTag := nostrSlotTag(slotB)

	var mu sync.Mutex
	var firstMsg2, secondMsg2 []byte
	var msg2Count int

	relay := newMockNostrRelay()
	relay.onEVENT = func(_ *wsConn, ev nostrEvent, _ int) (bool, bool) {
		if nostrEventHasPTag(ev.Tags, serverToClientTag) {
			raw, err := base64.StdEncoding.DecodeString(ev.Content)
			if err == nil && len(raw) >= nostrChunkHeaderBytes {
				payload := append([]byte(nil), raw[nostrChunkHeaderBytes:]...)
				mu.Lock()
				msg2Count++
				n := msg2Count
				if n == 1 {
					firstMsg2 = payload
				} else if n == 2 {
					secondMsg2 = payload
				}
				mu.Unlock()
				if n == 1 {
					// Relay accepts first msg2 with OK true but drops delivery.
					return true, false
				}
			}
		}
		return true, true
	}
	srv := httptest.NewServer(relay)
	defer func() {
		relay.closeAllConns()
		srv.Close()
	}()
	relayURL := wsURLFromServer(srv)

	serverID, _ := p2pcrypto.GenerateIdentity()
	clientID, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	serverFC, err := DialNostrRelays(ctx, []string{relayURL}, nil, slotB, slotA)
	if err != nil {
		t.Fatalf("server DialNostrRelays: %v", err)
	}
	defer serverFC.Close()

	replay := newMsg1ReplayGuard(msg1ReplayCapacity)
	// Also pre-record an unrelated msg1 without a cached reply to verify
	// uncached duplicates stay silently dropped.
	uncachedMsg1 := []byte("rejected-or-uncached-msg1")
	if !replay.RecordIfNew(uncachedMsg1) {
		t.Fatal("expected uncached msg1 to record cleanly")
	}

	var handledTurns atomic.Int32
	serveCtx, serveCancel := context.WithCancel(ctx)
	defer serveCancel()
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveSharedBearerSessions(
			serveCtx,
			serverFC,
			serverID,
			[]p2pcrypto.PeerPublic{clientID.Public()},
			p2pwire.ModeP2PPrivacyTier1,
			nil,
			[]ed25519.PublicKey{ownerPub},
			false,
			replay,
			func(_ context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
				handledTurns.Add(1)
				reply := "echo:" + p.Payload
				emit(reply)
				return reply, nil
			},
		)
	}()

	clientFC, err := DialNostrRelays(ctx, []string{relayURL}, nil, slotA, slotB)
	if err != nil {
		t.Fatalf("client DialNostrRelays: %v", err)
	}
	defer clientFC.Close()

	// Sending the uncached duplicate msg1 must be dropped silently (no msg2 sent).
	if err := clientFC.SendFrame(ctx, uncachedMsg1); err != nil {
		t.Fatalf("send uncached duplicate msg1: %v", err)
	}
	time.Sleep(80 * time.Millisecond)
	mu.Lock()
	if msg2Count != 0 {
		mu.Unlock()
		t.Fatalf("expected uncached duplicate msg1 to emit 0 replies, got %d", msg2Count)
	}
	mu.Unlock()

	ep, err := DialSession(ctx, clientFC, clientID, serverID.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("DialSession did not recover after dropped first msg2: %v", err)
	}

	mu.Lock()
	gotFirst := append([]byte(nil), firstMsg2...)
	gotSecond := append([]byte(nil), secondMsg2...)
	mu.Unlock()
	if len(gotFirst) == 0 || !bytes.Equal(gotFirst, gotSecond) {
		t.Fatalf("expected exact cached msg2 resend (first=%dB second=%dB equal=%v)",
			len(gotFirst), len(gotSecond), bytes.Equal(gotFirst, gotSecond))
	}

	for i, text := range []string{"turn-one", "turn-two"} {
		got, err := ep.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
			SessionID: "nostr-lost-msg2",
			TurnNonce: strings.Repeat("n", i+1),
			Runtime:   "hermes",
			CWD:       ".",
			Payload:   text,
			Timestamp: time.Now().Unix(),
		}, nil)
		if err != nil {
			t.Fatalf("turn %d failed: %v", i+1, err)
		}
		if got != "echo:"+text {
			t.Fatalf("turn %d reply mismatch: got=%q want=%q", i+1, got, "echo:"+text)
		}
	}
	if handledTurns.Load() != 2 {
		t.Fatalf("expected 2 turns on the single session, got %d", handledTurns.Load())
	}

	serveCancel()
	_ = serverFC.Close()
	if err := <-serveErr; err != nil {
		t.Fatalf("serveSharedBearerSessions returned error: %v", err)
	}
}

// TestNostrDialSessionRecoversFromRelayOKFalseUntilPeerSubscribes verifies that
// SendFrame still fails on OK false while DialSession retries publishing the
// exact same msg1 until the peer subscribes and the relay accepts it.
func TestNostrDialSessionRecoversFromRelayOKFalseUntilPeerSubscribes(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	slotA, slotB := makeTestSlotPair(0xe3, 0xe4)
	clientToServerTag := nostrSlotTag(slotA)

	var mu sync.Mutex
	var rejectedMsg1 []byte
	var acceptedMsg1 []byte
	rejectedCh := make(chan struct{}, 8)

	relay := newMockNostrRelay()
	relay.onEVENT = func(ws *wsConn, ev nostrEvent, _ int) (bool, bool) {
		if nostrEventHasPTag(ev.Tags, clientToServerTag) {
			raw, err := base64.StdEncoding.DecodeString(ev.Content)
			var frame []byte
			if err == nil && len(raw) >= nostrChunkHeaderBytes {
				frame = append([]byte(nil), raw[nostrChunkHeaderBytes:]...)
			}
			if !relay.hasSubscriber(clientToServerTag) {
				mu.Lock()
				if rejectedMsg1 == nil {
					rejectedMsg1 = frame
				}
				mu.Unlock()
				rej, _ := json.Marshal([]any{"OK", ev.ID, false, "no active subscribers"})
				_ = ws.WriteText(rej)
				select {
				case rejectedCh <- struct{}{}:
				default:
				}
				return false, false
			}
			mu.Lock()
			if acceptedMsg1 == nil {
				acceptedMsg1 = frame
			}
			mu.Unlock()
		}
		return true, true
	}
	srv := httptest.NewServer(relay)
	defer func() {
		relay.closeAllConns()
		srv.Close()
	}()
	relayURL := wsURLFromServer(srv)

	serverID, _ := p2pcrypto.GenerateIdentity()
	clientID, _ := p2pcrypto.GenerateIdentity()

	clientFC, err := DialNostrRelays(ctx, []string{relayURL}, nil, slotA, slotB)
	if err != nil {
		t.Fatalf("client DialNostrRelays: %v", err)
	}
	defer clientFC.Close()

	// Verify SendFrame itself still strictly fails closed on OK false.
	if err := clientFC.SendFrame(ctx, []byte("probe-no-sub")); !errors.Is(err, ErrBearerFailed) {
		t.Fatalf("expected SendFrame to fail with ErrBearerFailed on OK false, got %v", err)
	}
	// Reset recorded rejectedMsg1 after the probe.
	mu.Lock()
	rejectedMsg1 = nil
	mu.Unlock()
	for len(rejectedCh) > 0 {
		<-rejectedCh
	}

	type dialRes struct {
		ep  *Endpoint
		err error
	}
	resCh := make(chan dialRes, 1)
	go func() {
		ep, err := DialSession(ctx, clientFC, clientID, serverID.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
		resCh <- dialRes{ep, err}
	}()

	// Wait until the relay has rejected the initial msg1 with OK false.
	select {
	case <-rejectedCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for initial msg1 OK false rejection")
	}

	// Now subscribe the responder and accept the retried handshake.
	serverFC, err := DialNostrRelays(ctx, []string{relayURL}, nil, slotB, slotA)
	if err != nil {
		t.Fatalf("server DialNostrRelays: %v", err)
	}
	defer serverFC.Close()

	epServer, err := AcceptSession(ctx, serverFC, serverID, []p2pcrypto.PeerPublic{clientID.Public()}, p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("AcceptSession: %v", err)
	}

	var epClient *Endpoint
	select {
	case r := <-resCh:
		if r.err != nil {
			t.Fatalf("DialSession failed to recover from OK false: %v", r.err)
		}
		epClient = r.ep
	case <-ctx.Done():
		t.Fatal("DialSession timed out waiting for retry after OK false")
	}

	mu.Lock()
	if len(rejectedMsg1) == 0 || !bytes.Equal(rejectedMsg1, acceptedMsg1) {
		mu.Unlock()
		t.Fatalf("expected identical msg1 across OK false retry (rejected=%dB accepted=%dB)", len(rejectedMsg1), len(acceptedMsg1))
	}
	mu.Unlock()

	if err := epClient.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindData, []byte("after-ok-false-recovery")); err != nil {
		t.Fatalf("SendEncrypted: %v", err)
	}
	got, err := epServer.RecvEncrypted(ctx)
	if err != nil || string(got.Payload) != "after-ok-false-recovery" {
		t.Fatalf("RecvEncrypted: got=%v err=%v", got, err)
	}

	// Permanent/closed bearer errors must still fail fast without waiting for retry.
	closedFC, err := DialNostrRelays(ctx, []string{relayURL}, nil, slotA, slotB)
	if err != nil {
		t.Fatalf("dial closedFC: %v", err)
	}
	_ = closedFC.Close()
	start := time.Now()
	if _, err := DialSession(ctx, closedFC, clientID, serverID.Public(), p2pwire.ModeP2PPrivacyTier1, nil); err == nil {
		t.Fatal("expected DialSession on closed bearer to fail")
	}
	if elapsed := time.Since(start); elapsed > 300*time.Millisecond {
		t.Fatalf("closed bearer DialSession did not fail fast: took %v", elapsed)
	}
}

// TestNostrDriverDialFailureReturnsNilFrameConn verifies that a failed
// nostrDriver.Dial returns a true nil FrameConn interface, not a typed nil.
func TestNostrDriverDialFailureReturnsNilFrameConn(t *testing.T) {
	withNostrTimings(t, 120*time.Millisecond, time.Second, time.Second, 50*time.Millisecond)
	relay := newMockNostrRelay()
	relay.onREQ = func(ws *wsConn, subID, _ string, _ int) bool {
		closedMsg, _ := json.Marshal([]any{"CLOSED", subID, "denied"})
		_ = ws.WriteText(closedMsg)
		return false
	}
	srv := httptest.NewServer(relay)
	defer func() {
		relay.closeAllConns()
		srv.Close()
	}()

	slotA := hex.EncodeToString(bytes.Repeat([]byte{0x12}, RelaySlotSize))
	slotB := hex.EncodeToString(bytes.Repeat([]byte{0x34}, RelaySlotSize))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := (nostrDriver{}).Dial(ctx, TransportSpec{
		Driver:  "nostr",
		Relays:  []string{wsURLFromServer(srv)},
		SlotIn:  slotA,
		SlotOut: slotB,
	}, DialContext{})
	if err == nil {
		if conn != nil {
			_ = conn.Close()
		}
		t.Fatal("expected nostrDriver.Dial to fail when relay closes subscription")
	}
	if conn != nil {
		t.Fatalf("expected nil FrameConn interface on failed Dial, got typed non-nil %T", conn)
	}
}

type observingNostrListener struct {
	Listener
	onAccept func(fc FrameConn, n int)
	count    atomic.Int32
}

func (l *observingNostrListener) Accept(ctx context.Context) (FrameConn, error) {
	fc, err := l.Listener.Accept(ctx)
	if err == nil && l.onAccept != nil {
		n := int(l.count.Add(1))
		l.onAccept(fc, n)
	}
	return fc, err
}

// TestNostrListenerAcceptsSecondSessionAfterFirstExits verifies that a Nostr
// listener dials a fresh NostrFrameConn on subsequent Accept calls so a shared
// listener loop serves a second session after the first bearer exits with error.
func TestNostrListenerAcceptsSecondSessionAfterFirstExits(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()

	relay := newMockNostrRelay()
	srv := httptest.NewServer(relay)
	defer func() {
		relay.closeAllConns()
		srv.Close()
	}()
	relayURL := wsURLFromServer(srv)

	slotA := hex.EncodeToString(bytes.Repeat([]byte{0x71}, RelaySlotSize))
	slotB := hex.EncodeToString(bytes.Repeat([]byte{0x72}, RelaySlotSize))

	serverID, _ := p2pcrypto.GenerateIdentity()
	clientID, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	rawLn, tier, err := ListenTransport(ctx, TransportSpec{
		Driver:  "nostr",
		Relays:  []string{relayURL},
		SlotIn:  slotA,
		SlotOut: slotB,
	}, ListenContext{LocalID: serverID, AllowedPeers: []p2pcrypto.PeerPublic{clientID.Public()}})
	if err != nil {
		t.Fatalf("ListenTransport nostr: %v", err)
	}
	defer rawLn.Close()

	firstFCCh := make(chan FrameConn, 1)
	secondFCCh := make(chan FrameConn, 1)
	obsLn := &observingNostrListener{
		Listener: rawLn,
		onAccept: func(fc FrameConn, n int) {
			if n == 1 {
				firstFCCh <- fc
			} else if n == 2 {
				secondFCCh <- fc
			}
		},
	}

	serveCtx, serveCancel := context.WithCancel(ctx)
	defer serveCancel()
	loopErr := make(chan error, 1)
	go func() {
		loopErr <- serveSharedListenerLoop(
			serveCtx,
			obsLn,
			serverID,
			[]p2pcrypto.PeerPublic{clientID.Public()},
			tier,
			nil,
			[]ed25519.PublicKey{ownerPub},
			false,
			newMsg1ReplayGuard(msg1ReplayCapacity),
			func(_ context.Context, p p2pwire.PromptEnvelope, emit func(string), _ AskCallback) (string, error) {
				reply := "echo:" + p.Payload
				emit(reply)
				return reply, nil
			},
		)
	}()

	var firstServerFC FrameConn
	select {
	case firstServerFC = <-firstFCCh:
	case <-ctx.Done():
		t.Fatal("timed out waiting for first listener Accept")
	}

	// Session 1 succeeds over the initially accepted NostrFrameConn.
	dial1, dialTier, err := DialTransport(ctx, TransportSpec{
		Driver:  "nostr",
		Relays:  []string{relayURL},
		SlotIn:  slotB,
		SlotOut: slotA,
	}, DialContext{LocalID: clientID, RemotePub: serverID.Public()})
	if err != nil {
		t.Fatalf("dial session 1: %v", err)
	}
	ep1, err := DialSession(ctx, dial1, clientID, serverID.Public(), dialTier, nil)
	if err != nil {
		_ = dial1.Close()
		t.Fatalf("DialSession 1: %v", err)
	}
	got1, err := ep1.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "nostr-ln-s1", TurnNonce: "n1", Runtime: "hermes", CWD: ".", Payload: "first-session", Timestamp: time.Now().Unix(),
	}, nil)
	_ = dial1.Close()
	if err != nil || got1 != "echo:first-session" {
		t.Fatalf("session 1 turn failed: got=%q err=%v", got1, err)
	}

	// Force the first server bearer to exit with an error so serveSharedListenerLoop
	// must re-accept a fresh NostrFrameConn from nostrSharedListener.
	_ = firstServerFC.Close()

	var secondServerFC FrameConn
	select {
	case secondServerFC = <-secondFCCh:
	case <-ctx.Done():
		t.Fatal("nostrSharedListener did not accept a second bearer after first exited")
	}
	if secondServerFC == firstServerFC {
		t.Fatal("expected second Accept to return a fresh NostrFrameConn instance")
	}

	// Session 2 must succeed over the newly accepted NostrFrameConn.
	dial2, dialTier2, err := DialTransport(ctx, TransportSpec{
		Driver:  "nostr",
		Relays:  []string{relayURL},
		SlotIn:  slotB,
		SlotOut: slotA,
	}, DialContext{LocalID: clientID, RemotePub: serverID.Public()})
	if err != nil {
		t.Fatalf("dial session 2: %v", err)
	}
	defer dial2.Close()
	ep2, err := DialSession(ctx, dial2, clientID, serverID.Public(), dialTier2, nil)
	if err != nil {
		t.Fatalf("DialSession 2: %v", err)
	}
	got2, err := ep2.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "nostr-ln-s2", TurnNonce: "n2", Runtime: "hermes", CWD: ".", Payload: "second-session", Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || got2 != "echo:second-session" {
		t.Fatalf("session 2 turn failed: got=%q err=%v", got2, err)
	}

	serveCancel()
	_ = rawLn.Close()
	if err := <-loopErr; err != nil {
		t.Fatalf("serveSharedListenerLoop returned error: %v", err)
	}
	if _, err := rawLn.Accept(context.Background()); !errors.Is(err, ErrClosed) {
		t.Fatalf("expected ErrClosed on Accept after Close, got %v", err)
	}
}

// TestNostrErrorsRedactRelayCredentials verifies that userinfo, query tokens,
// and fragments embedded in relay URLs never leak in publish, setup, validation,
// or listener Addr diagnostics.
func TestNostrErrorsRedactRelayCredentials(t *testing.T) {
	withNostrTimings(t, 2*time.Second, time.Second, time.Second, 50*time.Millisecond)
	secrets := []string{"alice", "supersecret", "secret123", "fragsecret"}
	assertNoLeak := func(t *testing.T, label, text string) {
		t.Helper()
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Fatalf("%s leaked credential %q in %q", label, s, text)
			}
		}
	}

	t.Run("publish_reject_redacts_credentials", func(t *testing.T) {
		relay := newMockNostrRelay()
		relay.onEVENT = func(ws *wsConn, ev nostrEvent, _ int) (bool, bool) {
			rej, _ := json.Marshal([]any{"OK", ev.ID, false, "policy-rejected"})
			_ = ws.WriteText(rej)
			return false, false
		}
		srv := httptest.NewServer(relay)
		defer func() {
			relay.closeAllConns()
			srv.Close()
		}()

		host := strings.TrimPrefix(srv.URL, "http://")
		credURL := "ws://alice:supersecret@" + host + "/nostr?token=secret123#fragsecret"
		slotA, slotB := makeTestSlotPair(0x81, 0x82)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, err := DialNostrRelays(ctx, []string{credURL}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		err = conn.SendFrame(ctx, []byte("secret-check"))
		if err == nil {
			t.Fatal("expected SendFrame error on OK false")
		}
		assertNoLeak(t, "SendFrame error", err.Error())
		if !strings.Contains(err.Error(), host) {
			t.Fatalf("expected host %q preserved in redacted error, got %q", host, err.Error())
		}
	})

	t.Run("setup_closed_and_validation_redact_credentials", func(t *testing.T) {
		relay := newMockNostrRelay()
		relay.onREQ = func(ws *wsConn, subID, _ string, _ int) bool {
			closedMsg, _ := json.Marshal([]any{"CLOSED", subID, "auth-required"})
			_ = ws.WriteText(closedMsg)
			return false
		}
		srv := httptest.NewServer(relay)
		defer func() {
			relay.closeAllConns()
			srv.Close()
		}()

		host := strings.TrimPrefix(srv.URL, "http://")
		credURL := "ws://alice:supersecret@" + host + "/nostr?token=secret123#fragsecret"
		slotA, slotB := makeTestSlotPair(0x83, 0x84)

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, err := DialNostrRelays(ctx, []string{credURL}, nil, slotA, slotB)
		if err == nil {
			t.Fatal("expected DialNostrRelays error on CLOSED")
		}
		assertNoLeak(t, "DialNostrRelays setup error", err.Error())

		_, badErr := normalizeNostrRelays([]string{"http://alice:supersecret@relay.example.com/ws?token=secret123#fragsecret"})
		if badErr == nil {
			t.Fatal("expected normalizeNostrRelays error for http:// scheme")
		}
		assertNoLeak(t, "normalizeNostrRelays error", badErr.Error())
	})
}

// TestNostrMalformedOKIgnoredBeforeValidOK verifies that malformed NIP-01 OK
// frames (null/non-bool acceptance, missing reason, null/non-string reason)
// are rejected by parseNostrOK and do not prematurely resolve a pending waiter
// before a valid OK arrives.
func TestNostrMalformedOKIgnoredBeforeValidOK(t *testing.T) {
	cases := []struct {
		name         string
		raw          string
		wantOK       bool
		wantAccepted bool
		wantReason   string
	}{
		{name: "null_bool", raw: `["OK","ev1",null,""]`, wantOK: false},
		{name: "string_bool", raw: `["OK","ev1","true",""]`, wantOK: false},
		{name: "number_bool", raw: `["OK","ev1",1,""]`, wantOK: false},
		{name: "missing_reason", raw: `["OK","ev1",true]`, wantOK: false},
		{name: "null_reason", raw: `["OK","ev1",true,null]`, wantOK: false},
		{name: "number_reason", raw: `["OK","ev1",false,123]`, wantOK: false},
		{name: "empty_event_id", raw: `["OK","",true,""]`, wantOK: false},
		{name: "valid_false_with_reason", raw: `["OK","ev1",false,"rate-limited"]`, wantOK: true, wantAccepted: false, wantReason: "rate-limited"},
		{name: "valid_true_empty_reason", raw: `["OK","ev1",true,""]`, wantOK: true, wantAccepted: true, wantReason: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			typ, msg, ok := parseNostrWireMessage([]byte(tc.raw))
			if !ok || typ != "OK" {
				t.Fatalf("parseNostrWireMessage(%s): typ=%q ok=%v", tc.raw, typ, ok)
			}
			_, accepted, reason, parsed := parseNostrOK(msg)
			if parsed != tc.wantOK {
				t.Fatalf("parseNostrOK(%s): got ok=%v want %v", tc.raw, parsed, tc.wantOK)
			}
			if tc.wantOK && (accepted != tc.wantAccepted || reason != tc.wantReason) {
				t.Fatalf("parseNostrOK(%s): got accepted=%v reason=%q want accepted=%v reason=%q",
					tc.raw, accepted, reason, tc.wantAccepted, tc.wantReason)
			}
		})
	}

	t.Run("relay_malformed_ok_followed_by_valid_ok", func(t *testing.T) {
		withNostrTimings(t, 2*time.Second, time.Second, time.Second, 50*time.Millisecond)
		relay := newMockNostrRelay()
		relay.onEVENT = func(ws *wsConn, ev nostrEvent, _ int) (bool, bool) {
			// Emit malformed OK frames first; none may resolve the pending waiter.
			malformed := []string{
				`["OK","` + ev.ID + `",null,""]`,
				`["OK","` + ev.ID + `",false]`,
				`["OK","` + ev.ID + `",false,null]`,
				`["OK","` + ev.ID + `",false,42]`,
			}
			for _, m := range malformed {
				_ = ws.WriteText([]byte(m))
			}
			valid, _ := json.Marshal([]any{"OK", ev.ID, true, ""})
			_ = ws.WriteText(valid)
			return false, false
		}
		srv := httptest.NewServer(relay)
		defer func() {
			relay.closeAllConns()
			srv.Close()
		}()

		slotA, slotB := makeTestSlotPair(0x85, 0x86)
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		conn, err := DialNostrRelays(ctx, []string{wsURLFromServer(srv)}, nil, slotA, slotB)
		if err != nil {
			t.Fatalf("DialNostrRelays: %v", err)
		}
		defer conn.Close()

		if err := conn.SendFrame(ctx, []byte("must-ignore-malformed-ok")); err != nil {
			t.Fatalf("SendFrame failed after malformed OKs preceding valid OK: %v", err)
		}
	})
}

// TestNostrReassemblyMaxChunksBoundary verifies that total == maxNostrChunks
// (128) is accepted and reassembled, while total == maxNostrChunks + 1 is
// rejected before signature verification, dedup recording, or map allocation.
func TestNostrReassemblyMaxChunksBoundary(t *testing.T) {
	if maxNostrChunks != 128 {
		t.Fatalf("expected maxNostrChunks == 128, got %d", maxNostrChunks)
	}

	slotA, slotB := makeTestSlotPair(0x87, 0x88)
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &NostrFrameConn{
		sendTag:    nostrSlotTag(slotA),
		recvTag:    nostrSlotTag(slotB),
		ctx:        runCtx,
		cancel:     cancel,
		inFrames:   make(chan []byte, nostrInQueueCap),
		dedupSet:   make(map[string]struct{}, nostrDedupCap),
		dedupOrder: make([]string, 0, nostrDedupCap),
		reassembly: make(map[uint32]*nostrReassembly),
	}
	tags := [][]string{{"p", c.recvTag}}
	now := time.Now().Unix()

	makeChunkEvent := func(msgID uint32, idx, total uint16, chunk []byte) nostrEvent {
		t.Helper()
		buf := make([]byte, nostrChunkHeaderBytes+len(chunk))
		binary.BigEndian.PutUint32(buf[0:4], msgID)
		binary.BigEndian.PutUint16(buf[4:6], idx)
		binary.BigEndian.PutUint16(buf[6:8], total)
		copy(buf[8:], chunk)
		ev, err := nostrSignEphemeralEvent(NostrEphemeralKind, tags, base64.StdEncoding.EncodeToString(buf), now)
		if err != nil {
			t.Fatalf("sign chunk event: %v", err)
		}
		return ev
	}

	// 1. total == maxNostrChunks + 1 must be rejected without allocating or recording.
	tooManyEv := makeChunkEvent(9001, 0, uint16(maxNostrChunks+1), []byte("over-limit"))
	c.handleIncomingEvent(tooManyEv)

	c.mu.Lock()
	dedupAfterReject := len(c.dedupSet)
	reasmAfterReject := len(c.reassembly)
	c.mu.Unlock()
	if dedupAfterReject != 0 || reasmAfterReject != 0 || len(c.inFrames) != 0 {
		t.Fatalf("total=maxNostrChunks+1 mutated state: dedup=%d reassembly=%d inFrames=%d",
			dedupAfterReject, reasmAfterReject, len(c.inFrames))
	}

	// 2. total == maxNostrChunks (128 full 8 KiB chunks = exact MaxWireFrameBytes) must succeed.
	fullPayload := make([]byte, MaxWireFrameBytes)
	for i := range fullPayload {
		fullPayload[i] = byte(i % 251)
	}
	for idx := 0; idx < maxNostrChunks; idx++ {
		start := idx * nostrChunkRawBytes
		end := start + nostrChunkRawBytes
		ev := makeChunkEvent(9002, uint16(idx), uint16(maxNostrChunks), fullPayload[start:end])
		c.handleIncomingEvent(ev)
	}

	recvCtx, recvCancel := context.WithTimeout(context.Background(), time.Second)
	defer recvCancel()
	got, err := c.RecvFrame(recvCtx)
	if err != nil {
		t.Fatalf("RecvFrame failed for maxNostrChunks (%d) boundary: %v", maxNostrChunks, err)
	}
	if !bytes.Equal(got, fullPayload) {
		t.Fatalf("reassembled 128-chunk frame mismatch: got len=%d want len=%d", len(got), len(fullPayload))
	}
	c.mu.Lock()
	remainingReasm := len(c.reassembly)
	c.mu.Unlock()
	if remainingReasm != 0 {
		t.Fatalf("expected reassembly map cleaned up after completion, got %d entries", remainingReasm)
	}
}
