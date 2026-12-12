package p2p

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

func TestRelayRecvTimeoutPreservesHealthyConnection(t *testing.T) {
	_, _, wsURL := startTestRelay(t)
	slotA := mustRandomSlot(t)
	slotB := mustRandomSlot(t)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	client, err := DialRelay1HopContext(ctx, wsURL, nil, slotA, slotB)
	if err != nil {
		t.Fatalf("dial client: %v", err)
	}
	defer func() { _ = client.Close() }()

	peer, err := DialRelay1HopContext(ctx, wsURL, nil, slotB, slotA)
	if err != nil {
		t.Fatalf("dial peer: %v", err)
	}
	defer func() { _ = peer.Close() }()

	// A per-turn RecvFrame timeout must NOT close the healthy WebSocket.
	shortCtx, shortCancel := context.WithTimeout(ctx, 60*time.Millisecond)
	_, err = client.RecvFrame(shortCtx)
	shortCancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RecvFrame timeout err = %v, want context.DeadlineExceeded", err)
	}
	if client.IsClosed() {
		t.Fatalf("RelayFrameConn closed after RecvFrame context deadline")
	}

	// Verify Endpoint.RecvEncrypted preserves BOTH ErrFailClosed and DeadlineExceeded.
	idC, _ := p2pcrypto.GenerateIdentity()
	idP, _ := p2pcrypto.GenerateIdentity()
	epCh := make(chan *Endpoint, 1)
	go func() {
		ep, aerr := AcceptSession(ctx, peer, idP, []p2pcrypto.PeerPublic{idC.Public()}, p2pwire.ModeP2PPrivacyTier1, nil)
		if aerr == nil {
			epCh <- ep
		}
	}()
	clientEp, err := DialSession(ctx, client, idC, idP.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("DialSession after timeout failed: %v", err)
	}
	peerEp := <-epCh

	tctx, tcancel := context.WithTimeout(ctx, 60*time.Millisecond)
	_, err = clientEp.RecvEncrypted(tctx)
	tcancel()
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, p2pwire.ErrFailClosed) {
		t.Fatalf("RecvEncrypted timeout err = %v, want wrapped ErrFailClosed + DeadlineExceeded", err)
	}
	if client.IsClosed() {
		t.Fatalf("RelayFrameConn closed after Endpoint.RecvEncrypted timeout")
	}

	// The surviving socket must still carry subsequent encrypted traffic cleanly.
	want := []byte("STILL_ALIVE_AFTER_TIMEOUT")
	if err := peerEp.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindData, want); err != nil {
		t.Fatalf("peer SendEncrypted: %v", err)
	}
	got, err := clientEp.RecvEncrypted(ctx)
	if err != nil {
		t.Fatalf("client RecvEncrypted after prior timeout: %v", err)
	}
	if !bytes.Equal(got.Payload, want) {
		t.Fatalf("got payload %q, want %q", got.Payload, want)
	}
}

func TestRelayKeepaliveDetectsBlackholedPeer(t *testing.T) {
	origInterval := relayKeepaliveInterval
	origPong := relayPongTimeout
	relayKeepaliveInterval = 25 * time.Millisecond
	relayPongTimeout = 70 * time.Millisecond
	t.Cleanup(func() {
		relayKeepaliveInterval = origInterval
		relayPongTimeout = origPong
	})

	// Blackhole WS server: completes upgrade, drains nothing, never sends Pong.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	done := make(chan struct{})
	defer close(done)
	go func() {
		conn, aerr := ln.Accept()
		if aerr != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		br := bufio.NewReader(conn)
		req, rerr := http.ReadRequest(br)
		if rerr != nil {
			return
		}
		accept := computeWSAccept(req.Header.Get("Sec-WebSocket-Key"))
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		// Deliberately hang without replying to pings until test finishes.
		<-done
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	rc, err := DialRelay1HopContext(ctx, "ws://"+ln.Addr().String()+"/v1/events", nil, mustRandomSlot(t), mustRandomSlot(t))
	if err != nil {
		t.Fatalf("DialRelay1HopContext: %v", err)
	}
	defer func() { _ = rc.Close() }()

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if rc.IsClosed() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("keepaliveLoop failed to close zombie blackholed relay connection within 2s")
}

func TestRelaySlowSubscriberDoesNotBlockHealthySubscriber(t *testing.T) {
	relay := NewBlindRelayServer("/geminise/relay")
	relay.WriteTimeout = 120 * time.Millisecond
	srv := httptest.NewServer(relay)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/geminise/relay"

	slot := mustRandomSlot(t)
	other := mustRandomSlot(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Attach a healthy subscriber.
	healthy, err := DialRelay1HopContext(ctx, wsURL, nil, other, slot)
	if err != nil {
		t.Fatalf("dial healthy: %v", err)
	}
	defer func() { _ = healthy.Close() }()

	// Inject a stalled subscriber whose underlying net.Conn never accepts writes.
	stalledClient, stalledServer := net.Pipe()
	defer func() {
		_ = stalledClient.Close()
		_ = stalledServer.Close()
	}()
	stalledWS := newWSConn(stalledServer, bufio.NewReader(stalledServer), false)
	if !relay.subscribe(slot, stalledWS) {
		t.Fatalf("subscribe stalledWS failed")
	}

	// Publish a frame on the shared slot.
	pub, err := DialRelay1HopContext(ctx, wsURL, nil, slot, other)
	if err != nil {
		t.Fatalf("dial pub: %v", err)
	}
	defer func() { _ = pub.Close() }()

	start := time.Now()
	want := []byte("FAST_PATH_OK")
	if err := pub.SendFrame(ctx, want); err != nil {
		t.Fatalf("pub SendFrame: %v", err)
	}
	got, err := healthy.RecvFrame(ctx)
	if err != nil {
		t.Fatalf("healthy RecvFrame: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("healthy got %q, want %q", got, want)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("healthy subscriber was stalled for %v by slow subscriber", elapsed)
	}

	// Wait briefly for the stalled subscriber write timeout to evict it.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if relay.Metrics().EvictedSlowSubs >= 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected stalled subscriber eviction, metrics=%+v", relay.Metrics())
}

func TestRelayLoadCapsPerSlotFairnessAndCloseAll(t *testing.T) {
	relay := NewBlindRelayServer("/geminise/relay")
	relay.MaxConns = 2
	relay.MaxSubsPerConn = 2
	relay.MaxTotalPendingBytes = 1024
	relay.MaxSlotPendingBytes = 256
	srv := httptest.NewServer(relay)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/geminise/relay"

	// Non-WS probes must still return plain 404 (IF-3).
	resp, err := http.Get(srv.URL + "/geminise/relay")
	if err != nil {
		t.Fatalf("http probe: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("non-WS probe status = %d, want 404", resp.StatusCode)
	}

	// Per-slot fairness: flooding slotA cannot starve slotB.
	slotA := mustRandomSlot(t)
	slotB := mustRandomSlot(t)
	chunk := bytes.Repeat([]byte("a"), 200)
	if !relay.publish(slotA, chunk) {
		t.Fatalf("first publish to slotA should succeed")
	}
	if relay.publish(slotA, chunk) {
		t.Fatalf("second publish to slotA should be rejected by MaxSlotPendingBytes")
	}
	if !relay.publish(slotB, chunk) {
		t.Fatalf("slotB was starved by slotA saturation")
	}
	if relay.Metrics().DroppedFrames < 1 {
		t.Fatalf("expected DroppedFrames >= 1, got %+v", relay.Metrics())
	}

	// MaxConns enforcement + CloseAll graceful teardown.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c1, err := DialRelay1HopContext(ctx, wsURL, nil, mustRandomSlot(t), mustRandomSlot(t))
	if err != nil {
		t.Fatalf("dial c1: %v", err)
	}
	defer func() { _ = c1.Close() }()
	c2, err := DialRelay1HopContext(ctx, wsURL, nil, mustRandomSlot(t), mustRandomSlot(t))
	if err != nil {
		t.Fatalf("dial c2: %v", err)
	}
	defer func() { _ = c2.Close() }()

	// Wait for both connections to be registered.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && relay.Metrics().ActiveConns < 2 {
		time.Sleep(10 * time.Millisecond)
	}
	c3, err := DialRelay1HopContext(ctx, wsURL, nil, mustRandomSlot(t), mustRandomSlot(t))
	if err == nil {
		// Server closes c3 immediately after registerConn returns false.
		deadline = time.Now().Add(time.Second)
		for time.Now().Before(deadline) && !c3.IsClosed() {
			time.Sleep(10 * time.Millisecond)
		}
		_ = c3.Close()
	}
	if relay.Metrics().RejectedConns < 1 {
		t.Fatalf("expected RejectedConns >= 1, got %+v", relay.Metrics())
	}

	relay.CloseAll()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c1.IsClosed() && c2.IsClosed() && relay.Metrics().ActiveConns == 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("CloseAll did not cleanly terminate active sockets: c1=%v c2=%v metrics=%+v", c1.IsClosed(), c2.IsClosed(), relay.Metrics())
}

func TestTCPNodeServeHandlesConcurrentClients(t *testing.T) {
	idClient, _ := p2pcrypto.GenerateIdentity()
	idPeer, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, _ := ed25519.GenerateKey(rand.Reader)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var nodeOut syncBuffer
	nodeDone := make(chan error, 1)
	go func() {
		nodeDone <- runCLITCPNode(
			ctx, "127.0.0.1:0", idPeer, []p2pcrypto.PeerPublic{idClient.Public()},
			p2pwire.ModeP2PPrivacyTier2, nil, []ed25519.PublicKey{ownerPub},
			false, true, 5*time.Second,
			func(tctx context.Context, p p2pwire.PromptEnvelope, emit func(string), _ AskCallback) (string, error) {
				out := "TCP_CONCURRENT:" + p.Payload
				emit(out)
				return out, nil
			},
			&nodeOut,
		)
	}()

	var addr string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		out := nodeOut.String()
		if strings.HasPrefix(out, "READY TCP ") {
			addr = strings.TrimSpace(strings.TrimPrefix(strings.Split(out, "\n")[0], "READY TCP "))
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if addr == "" {
		t.Fatalf("TCP node did not print READY TCP: %q", nodeOut.String())
	}

	// Client #1 opens a raw TCP connection and stalls silently (no handshake).
	stalledConn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial stalled TCP client: %v", err)
	}
	defer func() { _ = stalledConn.Close() }()

	// Client #2 must still connect and complete a turn immediately in parallel!
	raw2, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial client #2: %v", err)
	}
	defer func() { _ = raw2.Close() }()

	ep2, err := DialSession(ctx, WrapStreamFrameConn(raw2), idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier2, nil)
	if err != nil {
		t.Fatalf("client #2 DialSession blocked by stalled client #1: %v", err)
	}
	got, err := ep2.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "tcp-s2",
		TurnNonce: "tcp-n2",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "UNBLOCKED",
		Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil {
		t.Fatalf("client #2 turn failed: %v", err)
	}
	if got != "TCP_CONCURRENT:UNBLOCKED" {
		t.Fatalf("got %q, want TCP_CONCURRENT:UNBLOCKED", got)
	}

	cancel()
	if err := <-nodeDone; err != nil {
		t.Fatalf("TCP node exit error: %v", err)
	}
}

func TestBridgeWorkerAutoRespawnsAfterIdleExitAndReplayGuardRaceFree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script fixture uses /bin/sh")
	}
	tmp := t.TempDir()
	script := filepath.Join(tmp, "oneshot-bridge.sh")
	// Reads ONE JSON line, prints an output event, then immediately exits
	// (simulating a worker crash/OOM while idle before the next turn).
	body := `#!/bin/sh
IFS= read -r line || exit 0
printf '{"type":"output","ok":true,"exit_code":0,"output":"RESPAWN_OK"}\n'
exit 0
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	peerPubHex := strings.Repeat("aa", 32)
	ownerPubHex := strings.Repeat("bb", 32)
	pool, err := newBridgeWorkerPool(script, peerPubHex, ownerPubHex, "")
	if err != nil {
		t.Fatalf("newBridgeWorkerPool: %v", err)
	}
	defer func() { _ = pool.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Turn 1 starts the worker, gets output, and the child exits right after.
	out1, err := pool.Execute(ctx, p2pwire.PromptEnvelope{
		SessionID: "sess-respawn",
		TurnNonce: "nonce-1",
		Payload:   "hello-1",
	}, nil)
	if err != nil || out1 != "RESPAWN_OK" {
		t.Fatalf("turn 1 = (%q, %v), want (RESPAWN_OK, nil)", out1, err)
	}
	// Give the exited child a brief moment to complete waitDone.
	time.Sleep(50 * time.Millisecond)

	// Turn 2 must detect the exited child, respawn it transparently, and succeed.
	out2, err := pool.Execute(ctx, p2pwire.PromptEnvelope{
		SessionID: "sess-respawn",
		TurnNonce: "nonce-2",
		Payload:   "hello-2",
	}, nil)
	if err != nil || out2 != "RESPAWN_OK" {
		t.Fatalf("turn 2 after idle crash = (%q, %v), want (RESPAWN_OK, nil)", out2, err)
	}

	// Concurrent replay-guard stress check (verified under -race).
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				if pool.sharedReplay.checkAndMark(peerPubHex, "race-sess", fmt.Sprintf("n-%d", j)) {
					accepted.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()
	if accepted.Load() != 20 {
		t.Fatalf("sharedReplay accepted %d unique nonces, want 20", accepted.Load())
	}
}

func TestUDPReassemblyBoundedUnderFlood(t *testing.T) {
	idC, _ := p2pcrypto.GenerateIdentity()
	idP, _ := p2pcrypto.GenerateIdentity()
	intro, err := p2pcrypto.PairStaticIntroSecret(idC, idP.Public())
	if err != nil {
		t.Fatal(err)
	}
	srv, err := NewUDPPeerEndpoint("127.0.0.1:0", "", "client", intro)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	rawConn, err := net.DialUDP("udp", nil, srv.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rawConn.Close() }()

	// Send 100 incomplete multi-chunk packets with valid BTP intro tags.
	ep := p2pcrypto.CurrentDemuxEpoch(time.Now())
	for msgID := uint32(1); msgID <= 100; msgID++ {
		tag, err := p2pcrypto.DeriveHandshakeDemuxTag(intro, p2pcrypto.DirHandshakeInitToResp, ep, msgID)
		if err != nil {
			t.Fatal(err)
		}
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], msgID)
		binary.BigEndian.PutUint16(hdr[4:6], 0) // chunk 0 of 2 (incomplete)
		binary.BigEndian.PutUint16(hdr[6:8], 2)
		maskHeader(tag[:], hdr[:])
		pkt := make([]byte, udpOuterHdrSize+32)
		copy(pkt[:p2pcrypto.DemuxTagSize], tag[:])
		copy(pkt[p2pcrypto.DemuxTagSize:udpOuterHdrSize], hdr[:])
		_, _ = rawConn.Write(pkt)
	}
	time.Sleep(100 * time.Millisecond)

	srv.mu.Lock()
	n := len(srv.reassembly)
	srv.mu.Unlock()
	if n > maxUDPReassemblyEntries {
		t.Fatalf("UDP reassembly map grew to %d entries, cap is %d", n, maxUDPReassemblyEntries)
	}
	_ = hex.EncodeToString(intro[:])
}

func TestStreamFrameConnDetectsIdleCloseAndPreservesConnOnRecvTimeout(t *testing.T) {
	c1, c2 := net.Pipe()
	defer func() {
		_ = c1.Close()
		_ = c2.Close()
	}()

	fc1 := WrapNamedStreamFrameConn(c1, "tailscale-system")
	fc2 := WrapNamedStreamFrameConn(c2, "tailscale-system")
	defer func() {
		_ = fc1.Close()
		_ = fc2.Close()
	}()

	shortCtx, shortCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, err := fc1.RecvFrame(shortCtx)
	shortCancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RecvFrame timeout err = %v, want context.DeadlineExceeded", err)
	}
	if fc1.IsClosed() {
		t.Fatal("SOCKS5FrameConn closed after RecvFrame timeout")
	}

	want := []byte("STREAM_ALIVE_AFTER_TIMEOUT")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := fc2.SendFrame(ctx, want); err != nil {
		t.Fatalf("fc2.SendFrame: %v", err)
	}
	got, err := fc1.RecvFrame(ctx)
	if err != nil {
		t.Fatalf("fc1.RecvFrame after timeout: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}

	// Closing peer side while idle must flip fc1.IsClosed() via background readLoop.
	_ = fc2.Close()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !fc1.IsClosed() {
		time.Sleep(10 * time.Millisecond)
	}
	if !fc1.IsClosed() {
		t.Fatal("expected fc1.IsClosed() to flip true promptly on peer EOF")
	}
}

func TestServeMultiListenersStreamSurvivesBeyondConnTimeout(t *testing.T) {
	idClient, _ := p2pcrypto.GenerateIdentity()
	idPeer, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const connTimeout = 150 * time.Millisecond
	var nodeOut syncBuffer
	nodeDone := make(chan error, 1)
	go func() {
		nodeDone <- ServeMultiListeners(
			ctx,
			[]TransportSpec{{Driver: "tailscale", Mode: "system", Addr: "127.0.0.1:0"}},
			idPeer, []p2pcrypto.PeerPublic{idClient.Public()},
			p2pwire.ModeP2PPrivacyTier1, nil, []ed25519.PublicKey{ownerPub},
			false, connTimeout,
			func(_ context.Context, p p2pwire.PromptEnvelope, emit func(string), _ AskCallback) (string, error) {
				// Simulate an agent turn taking longer than connTimeout.
				time.Sleep(260 * time.Millisecond)
				out := "LONG:" + p.Payload
				emit(out)
				return out, nil
			},
			&nodeOut,
		)
	}()

	var tsAddr string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(nodeOut.String(), "\n") {
			if strings.HasPrefix(line, "READY TAILSCALE-SYSTEM ") {
				tsAddr = strings.TrimSpace(strings.TrimPrefix(line, "READY TAILSCALE-SYSTEM "))
				break
			}
		}
		if tsAddr != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if tsAddr == "" {
		t.Fatalf("missing READY TAILSCALE-SYSTEM line: %q", nodeOut.String())
	}

	// Unauthenticated stalled client must still be evicted by connTimeout.
	stalled, err := net.DialTimeout("tcp", tsAddr, time.Second)
	if err != nil {
		t.Fatalf("dial stalled: %v", err)
	}
	defer func() { _ = stalled.Close() }()
	_ = stalled.SetReadDeadline(time.Now().Add(2 * time.Second))
	var probe [1]byte
	if _, rerr := stalled.Read(probe[:]); rerr == nil {
		t.Fatal("expected stalled unauthenticated connection to be closed by connTimeout")
	}

	// Authenticated client remains idle > connTimeout, runs a turn > connTimeout,
	// then runs a second turn on the exact same connection.
	fc, _, err := DialTransport(ctx, TransportSpec{Driver: "tailscale", Mode: "system", Addr: tsAddr}, DialContext{
		LocalID: idClient, RemotePub: idPeer.Public(),
	})
	if err != nil {
		t.Fatalf("dial transport: %v", err)
	}
	defer func() { _ = fc.Close() }()
	ep, err := DialSession(ctx, fc, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}

	time.Sleep(260 * time.Millisecond)
	got1, err := ep.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "long-turn-sess", TurnNonce: "t1", Runtime: "hermes", CWD: ".", Payload: "one", Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || got1 != "LONG:one" {
		t.Fatalf("turn 1 = (%q, %v), want LONG:one", got1, err)
	}
	got2, err := ep.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "long-turn-sess", TurnNonce: "t2", Runtime: "hermes", CWD: ".", Payload: "two", Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || got2 != "LONG:two" {
		t.Fatalf("turn 2 = (%q, %v), want LONG:two", got2, err)
	}

	cancel()
	if err := <-nodeDone; err != nil {
		t.Fatalf("ServeMultiListeners exit err = %v", err)
	}
}

func TestServeMultiListenersStreamIdleReapedUnlessKeepaliveReceived(t *testing.T) {
	origIdle := defaultStreamIdleTimeout
	defaultStreamIdleTimeout = 180 * time.Millisecond
	t.Cleanup(func() { defaultStreamIdleTimeout = origIdle })

	idClient, _ := p2pcrypto.GenerateIdentity()
	idPeer, _ := p2pcrypto.GenerateIdentity()
	ownerPub, ownerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var nodeOut syncBuffer
	nodeDone := make(chan error, 1)
	go func() {
		nodeDone <- ServeMultiListeners(
			ctx,
			[]TransportSpec{{Driver: "tailscale", Mode: "system", Addr: "127.0.0.1:0"}},
			idPeer, []p2pcrypto.PeerPublic{idClient.Public()},
			p2pwire.ModeP2PPrivacyTier1, nil, []ed25519.PublicKey{ownerPub},
			false, 500*time.Millisecond,
			func(_ context.Context, p p2pwire.PromptEnvelope, emit func(string), _ AskCallback) (string, error) {
				out := "KEEPALIVE_OK:" + p.Payload
				emit(out)
				return out, nil
			},
			&nodeOut,
		)
	}()

	var tsAddr string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(nodeOut.String(), "\n") {
			if strings.HasPrefix(line, "READY TAILSCALE-SYSTEM ") {
				tsAddr = strings.TrimSpace(strings.TrimPrefix(line, "READY TAILSCALE-SYSTEM "))
				break
			}
		}
		if tsAddr != "" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if tsAddr == "" {
		t.Fatalf("missing READY TAILSCALE-SYSTEM line: %q", nodeOut.String())
	}

	// Client A sends periodic cover keepalives past defaultStreamIdleTimeout.
	fcA, _, err := DialTransport(ctx, TransportSpec{Driver: "tailscale", Mode: "system", Addr: tsAddr}, DialContext{
		LocalID: idClient, RemotePub: idPeer.Public(),
	})
	if err != nil {
		t.Fatalf("dial A: %v", err)
	}
	defer func() { _ = fcA.Close() }()
	epA, err := DialSession(ctx, fcA, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("DialSession A: %v", err)
	}

	// Client B connects and goes completely silent.
	fcB, _, err := DialTransport(ctx, TransportSpec{Driver: "tailscale", Mode: "system", Addr: tsAddr}, DialContext{
		LocalID: idClient, RemotePub: idPeer.Public(),
	})
	if err != nil {
		t.Fatalf("dial B: %v", err)
	}
	defer func() { _ = fcB.Close() }()
	if _, err := DialSession(ctx, fcB, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil); err != nil {
		t.Fatalf("DialSession B: %v", err)
	}

	// Keep A alive with cover ticks for ~350ms (> 180ms idleTimeout).
	for i := 0; i < 7; i++ {
		time.Sleep(50 * time.Millisecond)
		if err := epA.SendEncrypted(ctx, p2pwire.StreamInteractive, p2pcrypto.FrameKindCover, nil); err != nil {
			t.Fatalf("cover tick %d failed: %v", i, err)
		}
	}

	// Silent client B must have been reaped by idleTimeout.
	reapDeadline := time.Now().Add(time.Second)
	for time.Now().Before(reapDeadline) && !IsBearerClosed(fcB) {
		time.Sleep(15 * time.Millisecond)
	}
	if !IsBearerClosed(fcB) {
		t.Fatal("expected silent stream client B to be closed by idleTimeout")
	}

	// Keepalive-maintained client A must still execute turns normally.
	got, err := epA.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "ka-sess", TurnNonce: "ka-1", Runtime: "hermes", CWD: ".", Payload: "ping", Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || got != "KEEPALIVE_OK:ping" {
		t.Fatalf("client A after keepalives = (%q, %v), want KEEPALIVE_OK:ping", got, err)
	}

	cancel()
	if err := <-nodeDone; err != nil {
		t.Fatalf("ServeMultiListeners exit err = %v", err)
	}
}
