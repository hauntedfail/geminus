package p2p

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

// TestKeygenSafePubStagingAndSymlinkRejection verifies #10 and #15:
// - a broken --pub parent directory never replaces an existing --out identity;
// - a dangling --pub symlink pointing to --out is rejected and never overwrites --out.
func TestKeygenSafePubStagingAndSymlinkRejection(t *testing.T) {
	tmp := t.TempDir()
	outPath := filepath.Join(tmp, "existing.key")
	origPubPath := filepath.Join(tmp, "existing.pub.json")

	var out, errb bytes.Buffer
	if code := RunCLI(context.Background(), []string{"keygen", "--out", outPath, "--pub", origPubPath}, &out, &errb); code != 0 {
		t.Fatalf("initial keygen failed: %s", errb.String())
	}
	origPubHex := strings.TrimSpace(out.String())
	origID, err := p2pcrypto.LoadIdentity(outPath)
	if err != nil {
		t.Fatalf("load initial identity: %v", err)
	}

	// #10: nonexistent --pub parent directory must fail BEFORE replacing --out.
	badPub := filepath.Join(tmp, "does-not-exist", "peer.pub.json")
	out.Reset()
	errb.Reset()
	if code := RunCLI(context.Background(), []string{"keygen", "--out", outPath, "--pub", badPub}, &out, &errb); code == 0 {
		t.Fatalf("#10 violation: keygen succeeded with nonexistent --pub parent dir")
	}
	afterID, err := p2pcrypto.LoadIdentity(outPath)
	if err != nil {
		t.Fatalf("#10 violation: existing identity corrupted after failed keygen: %v", err)
	}
	if hex.EncodeToString(afterID.SignPub) != origPubHex || !bytes.Equal(afterID.SignPub, origID.SignPub) {
		t.Fatalf("#10 violation: existing --out identity was replaced before --pub failed")
	}

	// #15: dangling --pub symlink targeting nonexistent --out must be rejected.
	newOut := filepath.Join(tmp, "fresh.key")
	danglingPub := filepath.Join(tmp, "dangling.pub.json")
	if err := os.Symlink(newOut, danglingPub); err != nil {
		if runtime.GOOS == "windows" {
			t.Skipf("symlink creation unavailable on Windows without privileges: %v", err)
		}
		t.Fatalf("create dangling symlink: %v", err)
	}
	out.Reset()
	errb.Reset()
	if code := RunCLI(context.Background(), []string{"keygen", "--out", newOut, "--pub", danglingPub}, &out, &errb); code == 0 {
		t.Fatalf("#15 violation: keygen accepted dangling --pub symlink pointing to --out")
	}
	if _, err := os.Lstat(newOut); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("#15 violation: --out file was created/touched despite dangling --pub symlink (err=%v)", err)
	}
}

type fakeNonLoopbackListener struct {
	addr net.Addr
}

func (f fakeNonLoopbackListener) Accept() (net.Conn, error) { return nil, ErrClosed }
func (f fakeNonLoopbackListener) Close() error              { return nil }
func (f fakeNonLoopbackListener) Addr() net.Addr            { return f.addr }

// TestTier2LoopbackEnforcementAndBoundAddress verifies #11.
func TestTier2LoopbackEnforcementAndBoundAddress(t *testing.T) {
	norm, err := normalizeTier2TCPListen("localhost:9001")
	if err != nil || norm != "127.0.0.1:9001" {
		t.Fatalf("#11 violation: expected localhost:9001 -> 127.0.0.1:9001, got %q err=%v", norm, err)
	}
	if norm, err := normalizeTier2TCPListen("[::1]:9001"); err != nil || norm != "[::1]:9001" {
		t.Fatalf("expected [::1]:9001 accepted, got %q err=%v", norm, err)
	}
	for _, bad := range []string{"0.0.0.0:9001", "[::]:9001", "192.0.2.5:9001", "peer.internal:9001", "not-a-hostport"} {
		if _, err := normalizeTier2TCPListen(bad); err == nil {
			t.Fatalf("#11 violation: normalizeTier2TCPListen unexpectedly accepted %q", bad)
		}
	}

	// verifyLoopbackListener rejects any listener whose bound address is non-loopback.
	badLn := fakeNonLoopbackListener{addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.55"), Port: 9001}}
	if err := verifyLoopbackListener(badLn); err == nil {
		t.Fatalf("#11 violation: verifyLoopbackListener accepted non-loopback bound address")
	}
	goodLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = goodLn.Close() }()
	if err := verifyLoopbackListener(goodLn); err != nil {
		t.Fatalf("verifyLoopbackListener rejected loopback listener: %v", err)
	}

	// End-to-end: --tier 2 --tcp-listen localhost:0 normalizes to 127.0.0.1 before net.Listen.
	tmp := t.TempDir()
	peerKey := filepath.Join(tmp, "peer.key")
	clientKey := filepath.Join(tmp, "client.key")
	clientPub := filepath.Join(tmp, "client.pub.json")
	ownerKey := filepath.Join(tmp, "owner.key")
	var ownerOut bytes.Buffer
	if code := RunCLI(context.Background(), []string{"owner-keygen", "--out", ownerKey}, &ownerOut, &bytes.Buffer{}); code != 0 {
		t.Fatal("owner-keygen failed")
	}
	if code := RunCLI(context.Background(), []string{"keygen", "--out", peerKey}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatal("peer keygen failed")
	}
	if code := RunCLI(context.Background(), []string{"keygen", "--out", clientKey, "--pub", clientPub}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatal("client keygen failed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- RunCLI(ctx, []string{
			"node", "--identity", peerKey, "--peer-pub", clientPub,
			"--owner-pub", strings.TrimSpace(ownerOut.String()),
			"--tier", "2", "--tcp-listen", "localhost:0",
		}, pw, &bytes.Buffer{})
		_ = pw.Close()
	}()
	readyLine, err := bufio.NewReader(pr).ReadString('\n')
	cancel()
	<-done
	if err != nil || !strings.HasPrefix(readyLine, "READY TCP 127.0.0.1:") {
		t.Fatalf("#11 violation: expected READY TCP 127.0.0.1:..., got %q err=%v", readyLine, err)
	}
}

// TestDialRejectsConflictingBearersAndNonOnionTargets verifies #08 and #22.
func TestDialRejectsConflictingBearersAndNonOnionTargets(t *testing.T) {
	validOnion := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.onion:443"
	cases := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{
			name:    "udp-and-tor-conflict",
			args:    []string{"dial", "--udp", "127.0.0.1:9999", "--tor-socks5", "127.0.0.1:9050", "--onion", validOnion},
			wantErr: "conflicting bearer flags",
		},
		{
			name:    "udp-and-relay-conflict",
			args:    []string{"dial", "--udp", "127.0.0.1:9999", "--relay", "ws://127.0.0.1:8080/v1/events"},
			wantErr: "conflicting bearer flags",
		},
		{
			name:    "relay-and-partial-hop1-conflict",
			args:    []string{"dial", "--relay", "ws://127.0.0.1:8080/v1/events", "--hop1", "ws://127.0.0.1:8081/v1/events"},
			wantErr: "--hop1 and --hop2 must both be set",
		},
		{
			name:    "relay-and-2hop-conflict",
			args:    []string{"dial", "--relay", "ws://127.0.0.1:8080/v1/events", "--hop1", "ws://127.0.0.1:8081/v1/events", "--hop2", "ws://127.0.0.1:8082/v1/events"},
			wantErr: "conflicting bearer flags",
		},
		{
			name:    "partial-hop2-only",
			args:    []string{"dial", "--hop2", "ws://127.0.0.1:8082/v1/events"},
			wantErr: "--hop1 and --hop2 must both be set",
		},
		{
			name:    "partial-tor-socks5-only",
			args:    []string{"dial", "--tor-socks5", "127.0.0.1:9050"},
			wantErr: "--tor-socks5 and --onion must both be set",
		},
		{
			name:    "partial-onion-only",
			args:    []string{"dial", "--onion", validOnion},
			wantErr: "--tor-socks5 and --onion must both be set",
		},
		{
			name:    "clearnet-onion-rejected",
			args:    []string{"dial", "--tor-socks5", "127.0.0.1:9050", "--onion", "example.com:443"},
			wantErr: ".onion",
		},
		{
			name:    "short-v2-onion-rejected",
			args:    []string{"dial", "--tor-socks5", "127.0.0.1:9050", "--onion", "shortonionhost16.onion:443"},
			wantErr: "56-char",
		},
		{
			name:    "invalid-base32-onion-rejected",
			args:    []string{"dial", "--tor-socks5", "127.0.0.1:9050", "--onion", strings.Repeat("1", 56) + ".onion:443"},
			wantErr: "invalid base32",
		},
	}

	for _, tc := range cases {
		var out, errb bytes.Buffer
		if code := RunCLI(context.Background(), tc.args, &out, &errb); code == 0 {
			t.Fatalf("#08/#22 violation (%s): dial unexpectedly succeeded", tc.name)
		}
		if !strings.Contains(errb.String(), tc.wantErr) {
			t.Fatalf("#08/#22 (%s): expected error containing %q, got %q", tc.name, tc.wantErr, errb.String())
		}
	}

	// DialSOCKS5 itself must reject clearnet hosts directly (#22).
	if _, err := DialSOCKS5(context.Background(), "127.0.0.1:9050", "example.com:443"); !errors.Is(err, ErrSOCKS5Target) {
		t.Fatalf("#22 violation: DialSOCKS5(example.com:443) = %v, want ErrSOCKS5Target", err)
	}
}

// TestUDPInvalidPacketDoesNotPoisonRemoteAddr verifies #12:
// crafted packets from a spoofed source port with a valid BTP tag but either an
// invalid outer header or invalid AEAD ciphertext must NOT overwrite remoteAddr.
func TestUDPInvalidPacketDoesNotPoisonRemoteAddr(t *testing.T) {
	ownerPub, ownerPriv := genOwnerKey(t)
	idClient, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idPeer, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	intro, err := p2pcrypto.PairStaticIntroSecret(idClient, idPeer.Public())
	if err != nil {
		t.Fatal(err)
	}

	udpPeer, err := NewUDPPeerEndpoint("127.0.0.1:0", "", "client", intro)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpPeer.Close() }()
	udpClient, err := NewUDPPeerEndpoint("127.0.0.1:0", udpPeer.LocalAddr().String(), "peer", intro)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpClient.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var epPeer *Endpoint
	acceptDone := make(chan error, 1)
	go func() {
		var aerr error
		epPeer, aerr = AcceptSession(ctx, udpPeer, idPeer, []p2pcrypto.PeerPublic{idClient.Public()}, p2pwire.ModeP2PPrivacyTier1, nil)
		acceptDone <- aerr
	}()
	epClient, err := DialSession(ctx, udpClient, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	if err := <-acceptDone; err != nil {
		t.Fatalf("AcceptSession: %v", err)
	}

	genuineClientAddr := udpClient.LocalAddr().(*net.UDPAddr)
	if cur := udpPeer.remoteAddr.Load(); cur == nil || !cur.IP.Equal(genuineClientAddr.IP) || cur.Port != genuineClientAddr.Port {
		t.Fatalf("expected peer remoteAddr=%v after handshake, got %v", genuineClientAddr, cur)
	}

	// Open a separate spoofed UDP socket on another ephemeral port.
	spoofConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = spoofConn.Close() }()
	peerAddr := udpPeer.LocalAddr().(*net.UDPAddr)

	// (a) Valid session BTP tag (slot 50) + invalid outer chunk header (total=0).
	epoch := p2pcrypto.CurrentDemuxEpoch(time.Now())
	badHdrTag, err := p2pcrypto.DeriveDemuxTag(epClient.DemuxRoot, 1, epoch, 50)
	if err != nil {
		t.Fatal(err)
	}
	badHdrPkt := make([]byte, udpOuterHdrSize+32)
	copy(badHdrPkt[:p2pcrypto.DemuxTagSize], badHdrTag[:])
	var badHdr [8]byte
	binary.BigEndian.PutUint32(badHdr[0:4], 999)
	binary.BigEndian.PutUint16(badHdr[4:6], 0)
	binary.BigEndian.PutUint16(badHdr[6:8], 0) // invalid total == 0
	maskHeader(badHdrTag[:], badHdr[:])
	copy(badHdrPkt[p2pcrypto.DemuxTagSize:udpOuterHdrSize], badHdr[:])

	dropsBefore := udpPeer.SilentDrops()
	if _, err := spoofConn.WriteToUDP(badHdrPkt, peerAddr); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(time.Second)
	for udpPeer.SilentDrops() == dropsBefore && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if udpPeer.SilentDrops() == dropsBefore {
		t.Fatalf("#12: invalid-header UDP datagram was not silently dropped")
	}
	if cur := udpPeer.remoteAddr.Load(); cur == nil || cur.Port != genuineClientAddr.Port {
		t.Fatalf("#12 violation: invalid-header packet from spoofed port %d poisoned remoteAddr to %v", spoofConn.LocalAddr().(*net.UDPAddr).Port, cur)
	}

	// (b) Valid session BTP tag (slot 51) + valid outer chunk header + bogus AEAD payload.
	badAuthTag, err := p2pcrypto.DeriveDemuxTag(epClient.DemuxRoot, 1, epoch, 51)
	if err != nil {
		t.Fatal(err)
	}
	badAuthPkt := make([]byte, udpOuterHdrSize+64)
	copy(badAuthPkt[:p2pcrypto.DemuxTagSize], badAuthTag[:])
	var goodHdr [8]byte
	binary.BigEndian.PutUint32(goodHdr[0:4], 1000)
	binary.BigEndian.PutUint16(goodHdr[4:6], 0)
	binary.BigEndian.PutUint16(goodHdr[6:8], 1)
	maskHeader(badAuthTag[:], goodHdr[:])
	copy(badAuthPkt[p2pcrypto.DemuxTagSize:udpOuterHdrSize], goodHdr[:])
	if _, err := spoofConn.WriteToUDP(badAuthPkt, peerAddr); err != nil {
		t.Fatal(err)
	}
	if _, err := epPeer.RecvEncrypted(ctx); err == nil {
		t.Fatalf("#12 violation: unauthenticated ciphertext unexpectedly passed RecvEncrypted")
	}
	if cur := udpPeer.remoteAddr.Load(); cur == nil || cur.Port != genuineClientAddr.Port {
		t.Fatalf("#12 violation: unauthenticated AEAD packet from spoofed port poisoned remoteAddr to %v", cur)
	}

	// Genuine turn still delivers reply to genuineClientAddr (not spoofConn).
	turnErr := make(chan error, 1)
	go func() {
		turnErr <- epPeer.ServeOneTurn(ctx, []ed25519.PublicKey{ownerPub}, 15*time.Millisecond, false, func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
			return "SAFE:" + p.Payload, nil
		})
	}()
	reply, err := epClient.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "udp-auth-addr",
		TurnNonce: "nonce-1",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "GENUINE",
		Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || reply != "SAFE:GENUINE" {
		t.Fatalf("#12 violation: genuine turn failed after spoof attempt: reply=%q err=%v", reply, err)
	}
	if err := <-turnErr; err != nil {
		t.Fatalf("ServeOneTurn: %v", err)
	}
}

type blockingWriteConn struct {
	net.Conn
	startedOnce sync.Once
	started     chan struct{}
	release     chan struct{}
}

func (b *blockingWriteConn) Write(p []byte) (int, error) {
	b.startedOnce.Do(func() { close(b.started) })
	<-b.release
	return b.Conn.Write(p)
}

type failWriteConn struct {
	net.Conn
}

func (f *failWriteConn) Write(p []byte) (int, error) {
	return 0, io.ErrClosedPipe
}

// TestRelayInFlightByteAccountingAndDisconnectPreservation verifies #09 and #13.
func TestRelayInFlightByteAccountingAndDisconnectPreservation(t *testing.T) {
	// #09: An in-flight 100-byte frame must stay charged against MaxTotalPendingBytes=100
	// until WriteBinary finishes so the relay never buffers 2x the configured cap.
	srv := NewBlindRelayServer("/v1/events")
	srv.MaxTotalPendingBytes = 100
	var slot [RelaySlotSize]byte
	slot[0] = 0x51

	sConn, cConn := net.Pipe()
	defer func() { _ = sConn.Close(); _ = cConn.Close() }()
	blocked := &blockingWriteConn{
		Conn:    sConn,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	wsSub := &wsConn{conn: blocked, br: bufio.NewReader(blocked), client: false}
	wsClient := &wsConn{conn: cConn, br: bufio.NewReader(cConn), client: true}

	if !srv.subscribe(slot, wsSub) {
		t.Fatal("subscribe failed")
	}
	payload100 := bytes.Repeat([]byte("A"), 100)
	if !srv.publish(slot, payload100) {
		t.Fatal("initial 100-byte publish failed")
	}

	// Wait deterministically until runSlotWriter is blocked inside WriteBinary.
	select {
	case <-blocked.started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slot writer to enter WriteBinary")
	}

	_, pendingBytes := srv.Stats()
	if pendingBytes != 100 {
		t.Fatalf("#09 violation: in-flight bytes dropped to %d while blocked on socket, want 100", pendingBytes)
	}
	if srv.publish(slot, []byte("X")) {
		t.Fatalf("#09 violation: publish accepted extra byte while 100-byte frame was still in flight")
	}

	// Unblock writer and drain frame on client side; bytes must return to 0.
	close(blocked.release)
	_ = cConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	got, err := wsClient.ReadBinary()
	if err != nil || !bytes.Equal(got, payload100) {
		t.Fatalf("ReadBinary failed: len=%d err=%v", len(got), err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, pb := srv.Stats()
		if pb == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if _, pb := srv.Stats(); pb != 0 {
		t.Fatalf("#09: expected 0 pending bytes after write completion, got %d", pb)
	}
	srv.unsubscribe(slot, wsSub)

	// #13: When a subscriber fails mid-write before delivery, the frame must be
	// restored to the front of slot.pending and delivered to a replacement subscriber.
	srv2 := NewBlindRelayServer("/v1/events")
	var slot2 [RelaySlotSize]byte
	slot2[0] = 0x52

	s1, c1 := net.Pipe()
	defer func() { _ = s1.Close(); _ = c1.Close() }()
	wsDead := &wsConn{conn: &failWriteConn{Conn: s1}, br: bufio.NewReader(s1), client: false}
	if !srv2.subscribe(slot2, wsDead) {
		t.Fatal("subscribe dead sub failed")
	}
	if !srv2.publish(slot2, []byte("PRESERVE_ON_DISCONNECT")) {
		t.Fatal("publish failed")
	}

	// Wait until the failed writer clears wsDead and leaves the frame queued.
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		srv2.mu.Lock()
		sc := srv2.slots[slot2]
		ready := sc != nil && len(sc.subs) == 0 && !sc.writerRunning && len(sc.pending) == 1
		srv2.mu.Unlock()
		if ready {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	s2, c2 := net.Pipe()
	defer func() { _ = s2.Close(); _ = c2.Close() }()
	wsReplacement := &wsConn{conn: s2, br: bufio.NewReader(s2), client: false}
	wsRepClient := &wsConn{conn: c2, br: bufio.NewReader(c2), client: true}
	if !srv2.subscribe(slot2, wsReplacement) {
		t.Fatal("subscribe replacement failed")
	}
	_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
	got2, err := wsRepClient.ReadBinary()
	if err != nil || string(got2) != "PRESERVE_ON_DISCONNECT" {
		t.Fatalf("#13 violation: replacement subscriber did not receive preserved frame: got=%q err=%v", got2, err)
	}
	srv2.unsubscribe(slot2, wsReplacement)
}

// TestDialWSContextBoundsTLSAndHTTPUpgradeWithoutDeadline verifies #14.
func TestDialWSContextBoundsTLSAndHTTPUpgradeWithoutDeadline(t *testing.T) {
	orig := wsSetupTimeout
	wsSetupTimeout = 150 * time.Millisecond
	t.Cleanup(func() { wsSetupTimeout = orig })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()

	var connsMu sync.Mutex
	var accepted []net.Conn
	defer func() {
		connsMu.Lock()
		for _, c := range accepted {
			_ = c.Close()
		}
		connsMu.Unlock()
	}()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			connsMu.Lock()
			accepted = append(accepted, c)
			connsMu.Unlock()
		}
	}()

	// Stalled TLS handshake with context.Background() (no caller deadline).
	start := time.Now()
	_, err = dialWSContext(context.Background(), "wss://"+ln.Addr().String()+"/v1/events", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("#14 violation: stalled TLS handshake returned %v, want context.DeadlineExceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("#14 violation: stalled TLS handshake took too long: %v", time.Since(start))
	}

	// Stalled HTTP WebSocket upgrade with context.Background() (no caller deadline).
	start = time.Now()
	_, err = dialWSContext(context.Background(), "ws://"+ln.Addr().String()+"/v1/events", nil, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("#14 violation: stalled WS HTTP upgrade returned %v, want context.DeadlineExceeded", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("#14 violation: stalled WS HTTP upgrade took too long: %v", time.Since(start))
	}
}

// TestServeTCPNodeEvictsStalledClientAndCancelsActiveConn verifies #17.
func TestServeTCPNodeEvictsStalledClientAndCancelsActiveConn(t *testing.T) {
	tmp := t.TempDir()
	ownerKey := filepath.Join(tmp, "owner.key")
	peerKey := filepath.Join(tmp, "peer.key")
	peerPub := filepath.Join(tmp, "peer.pub.json")
	clientKey := filepath.Join(tmp, "client.key")
	clientPub := filepath.Join(tmp, "client.pub.json")

	var ownerOut bytes.Buffer
	if code := RunCLI(context.Background(), []string{"owner-keygen", "--out", ownerKey}, &ownerOut, &bytes.Buffer{}); code != 0 {
		t.Fatal("owner-keygen failed")
	}
	ownerPub := strings.TrimSpace(ownerOut.String())
	if code := RunCLI(context.Background(), []string{"keygen", "--out", peerKey, "--pub", peerPub}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatal("peer keygen failed")
	}
	if code := RunCLI(context.Background(), []string{"keygen", "--out", clientKey, "--pub", clientPub}, &bytes.Buffer{}, &bytes.Buffer{}); code != 0 {
		t.Fatal("client keygen failed")
	}

	// (a) Stalled client connecting and sending nothing must be evicted after --conn-timeout
	// so a subsequent genuine client can connect and complete a turn.
	serveCtx, serveCancel := context.WithCancel(context.Background())
	defer serveCancel()
	pr, pw := io.Pipe()
	serveDone := make(chan int, 1)
	go func() {
		serveDone <- RunCLI(serveCtx, []string{
			"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub,
			"--tier", "2", "--tcp-listen", "127.0.0.1:0", "--serve", "--conn-timeout", "150ms",
		}, pw, &bytes.Buffer{})
		_ = pw.Close()
	}()
	readyLine, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatalf("read READY TCP: %v", err)
	}
	tcpAddr := strings.Fields(readyLine)[2]

	stalled, err := net.DialTimeout("tcp", tcpAddr, time.Second)
	if err != nil {
		t.Fatalf("dial stalled client: %v", err)
	}
	defer func() { _ = stalled.Close() }()

	// Immediately connect a genuine client; it must succeed once stalled is evicted.
	clientID, err := p2pcrypto.LoadIdentity(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	peerPubObj, err := LoadPeerPublic(peerPub)
	if err != nil {
		t.Fatal(err)
	}
	ownerPriv, err := LoadOwnerPrivateKey(ownerKey)
	if err != nil {
		t.Fatal(err)
	}

	realConn, err := net.DialTimeout("tcp", tcpAddr, time.Second)
	if err != nil {
		t.Fatalf("dial genuine client: %v", err)
	}
	defer func() { _ = realConn.Close() }()
	turnCtx, turnCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer turnCancel()
	ep, err := DialSession(turnCtx, WrapStreamFrameConn(realConn), clientID, peerPubObj, p2pwire.ModeP2PPrivacyTier2, nil)
	if err != nil {
		t.Fatalf("#17 violation: genuine client blocked behind stalled client: %v", err)
	}
	reply, err := ep.SendPromptAndRecv(turnCtx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "evict-stalled",
		TurnNonce: "turn-1",
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   "AFTER_STALL",
		Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil || reply != "ACK:evict-stalled:AFTER_STALL" {
		t.Fatalf("#17 violation: turn after stalled client failed: reply=%q err=%v", reply, err)
	}
	serveCancel()
	select {
	case code := <-serveDone:
		if code != 0 {
			t.Fatalf("serve node exited %d on cancel", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("#17 violation: serve node did not exit promptly")
	}

	// (b) Cancelling ctx while a stalled client is inside AcceptSession must unblock immediately.
	ctx2, cancel2 := context.WithCancel(context.Background())
	pr2, pw2 := io.Pipe()
	done2 := make(chan int, 1)
	go func() {
		done2 <- RunCLI(ctx2, []string{
			"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub,
			"--tier", "2", "--tcp-listen", "127.0.0.1:0", "--serve", "--conn-timeout", "30s",
		}, pw2, &bytes.Buffer{})
		_ = pw2.Close()
	}()
	readyLine2, err := bufio.NewReader(pr2).ReadString('\n')
	if err != nil {
		t.Fatalf("read READY TCP 2: %v", err)
	}
	tcpAddr2 := strings.Fields(readyLine2)[2]
	stalled2, err := net.DialTimeout("tcp", tcpAddr2, time.Second)
	if err != nil {
		t.Fatalf("dial stalled2: %v", err)
	}
	defer func() { _ = stalled2.Close() }()
	time.Sleep(40 * time.Millisecond)
	cancel2()
	select {
	case code := <-done2:
		if code != 0 {
			t.Fatalf("serve node 2 exited %d on cancel", code)
		}
	case <-time.After(1500 * time.Millisecond):
		t.Fatal("#17 violation: cancelling ctx did not unblock stalled client in AcceptSession")
	}
}

// TestBridgeWorkerReplayAcrossRestartsAndExplicitOverride verifies #19.
func TestBridgeWorkerReplayAcrossRestartsAndExplicitOverride(t *testing.T) {
	peerHex := strings.Repeat("aa", 32)
	ownerHex := strings.Repeat("bb", 32)
	storeDir := filepath.Join(t.TempDir(), "store")

	// Auto-wires --replay-state into storeDir when omitted.
	wAuto, err := newBridgeWorker("python3 cli.py p2p-exec", peerHex, ownerHex, storeDir)
	if err != nil {
		t.Fatalf("newBridgeWorker auto: %v", err)
	}
	defer func() { _ = wAuto.Close() }()
	joinedAuto := strings.Join(wAuto.argv, " ")
	wantReplay := filepath.Join(storeDir, "bridge-replay.jsonl")
	if !strings.Contains(joinedAuto, "--replay-state "+wantReplay) {
		t.Fatalf("#19 violation: expected auto --replay-state %q in argv %v", wantReplay, wAuto.argv)
	}

	// Preserves caller-supplied explicit --replay-state override without duplicating.
	wExplicit, err := newBridgeWorker("python3 cli.py p2p-exec --replay-state /custom/replay.jsonl", peerHex, ownerHex, storeDir)
	if err != nil {
		t.Fatalf("newBridgeWorker explicit: %v", err)
	}
	defer func() { _ = wExplicit.Close() }()
	replayFlags := 0
	for _, a := range wExplicit.argv {
		if a == "--replay-state" || strings.HasPrefix(a, "--replay-state=") {
			replayFlags++
		}
	}
	if replayFlags != 1 || !strings.Contains(strings.Join(wExplicit.argv, " "), "--replay-state /custom/replay.jsonl") {
		t.Fatalf("#19 violation: explicit --replay-state was not preserved cleanly: %v", wExplicit.argv)
	}

	// Live worker restart test: nonce seen before restart is still rejected after restart.
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	scriptPath := filepath.Join(t.TempDir(), "one_shot_worker.py")
	script := strings.Join([]string{
		"import json, sys",
		"line = sys.stdin.readline()",
		"if line:",
		"    req = json.loads(line)",
		"    print(json.dumps({'type': 'output', 'ok': True, 'exit_code': 0, 'output': 'OK:' + req['turn_nonce']}), flush=True)",
		"",
	}, "\n")
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	w, err := newBridgeWorker("python3 "+scriptPath, peerHex, ownerHex, "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out1, err := w.Execute(ctx, p2pwire.PromptEnvelope{
		TargetPeerPub: peerHex,
		SessionID:     "sess-replay",
		TurnNonce:     "nonce-1",
		Payload:       "first",
	}, nil)
	if err != nil || out1 != "OK:nonce-1" {
		t.Fatalf("turn 1 failed: out=%q err=%v", out1, err)
	}

	// Force worker subprocess restart mid-session.
	w.mu.Lock()
	w.stopLocked()
	w.mu.Unlock()

	// Fresh nonce works on respawned worker.
	out2, err := w.Execute(ctx, p2pwire.PromptEnvelope{
		TargetPeerPub: peerHex,
		SessionID:     "sess-replay",
		TurnNonce:     "nonce-2",
		Payload:       "second",
	}, nil)
	if err != nil || out2 != "OK:nonce-2" {
		t.Fatalf("turn 2 after restart failed: out=%q err=%v", out2, err)
	}

	// Replayed nonce-1 must be rejected even after worker restart.
	if _, err := w.Execute(ctx, p2pwire.PromptEnvelope{
		TargetPeerPub: peerHex,
		SessionID:     "sess-replay",
		TurnNonce:     "nonce-1",
		Payload:       "replay",
	}, nil); err == nil || !strings.Contains(err.Error(), "replay") {
		t.Fatalf("#19 violation: replayed turn_nonce after worker restart was not rejected: err=%v", err)
	}
}

// TestBridgeWorkerBoundedCleanupWithGrandchildHoldingStderr verifies #21.
func TestBridgeWorkerBoundedCleanupWithGrandchildHoldingStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process-group/setsid grandchild stderr test runs on Unix")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}

	// Worker forks a setsid-detached grandchild that inherits stderr and sleeps 15s,
	// writes a marker to stderr, and then hangs on "STALL" or replies cleanly on "HEALTHY".
	scriptPath := filepath.Join(t.TempDir(), "grandchild_stderr_worker.py")
	script := strings.Join([]string{
		"import json, os, subprocess, sys, time",
		"for line in sys.stdin:",
		"    req = json.loads(line)",
		"    if req.get('payload') == 'STALL':",
		"        subprocess.Popen([sys.executable, '-c', 'import time; time.sleep(5)'], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=sys.stderr, start_new_session=True)",
		"        sys.stderr.write('GRANDCHILD_STDERR_MARKER\\n')",
		"        sys.stderr.flush()",
		"        time.sleep(5)",
		"    else:",
		"        print(json.dumps({'type': 'output', 'ok': True, 'exit_code': 0, 'output': 'RECOVERED:' + req.get('payload', '')}), flush=True)",
		"",
	}, "\n")
	if err := os.WriteFile(scriptPath, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	w, err := newBridgeWorker("python3 "+scriptPath, strings.Repeat("aa", 32), strings.Repeat("bb", 32), "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = w.Close() }()

	stallCtx, stallCancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer stallCancel()
	start := time.Now()
	_, err = w.Execute(stallCtx, p2pwire.PromptEnvelope{
		SessionID: "stderr-test",
		TurnNonce: "stall-1",
		Payload:   "STALL",
	}, nil)
	elapsed := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("#21: expected context.DeadlineExceeded on stalled worker, got %v", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("#21 violation: cancellation blocked waiting on grandchild stderr for %v", elapsed)
	}

	// Verify w.mu was released and a subsequent healthy turn succeeds immediately.
	okCtx, okCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer okCancel()
	out, err := w.Execute(okCtx, p2pwire.PromptEnvelope{
		SessionID: "stderr-test",
		TurnNonce: "healthy-2",
		Payload:   "HEALTHY",
	}, nil)
	if err != nil || out != "RECOVERED:HEALTHY" {
		t.Fatalf("#21 violation: worker failed to recover after grandchild stderr cancel: out=%q err=%v", out, err)
	}
}
