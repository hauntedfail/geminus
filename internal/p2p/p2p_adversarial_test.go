package p2p

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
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

func genOwnerKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func makeLoopbackTLSServer(t *testing.T, handler http.Handler) (*httptest.Server, *tls.Config) {
	t.Helper()
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	srv := httptest.NewUnstartedServer(handler)
	srv.TLS = &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{cert},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)

	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)
	return srv, &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool}
}

func TestDirectUDPAndSilentDrop1000Probes(t *testing.T) {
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
	introPeer, err := p2pcrypto.PairStaticIntroSecret(idPeer, idClient.Public())
	if err != nil {
		t.Fatal(err)
	}
	if intro != introPeer {
		t.Fatalf("pairwise intro secret mismatch")
	}

	udpPeer, err := NewUDPPeerEndpoint("127.0.0.1:0", "", "client", introPeer)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpPeer.Close() }()

	// IF-4 Active Probing Test: 1,000 unauthenticated random UDP datagrams MUST receive 0 bytes.
	probeConn, err := net.DialUDP("udp", nil, udpPeer.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = probeConn.Close() }()
	for i := 0; i < 1000; i++ {
		pkt := make([]byte, 64)
		_, _ = rand.Read(pkt)
		if _, err := probeConn.Write(pkt); err != nil {
			t.Fatal(err)
		}
	}
	_ = probeConn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
	replyBuf := make([]byte, 64)
	if n, err := probeConn.Read(replyBuf); err == nil && n > 0 {
		t.Fatalf("IF-4 violation: UDP listener returned %d bytes to unauthenticated probe", n)
	}
	if udpPeer.SilentDrops() == 0 {
		t.Fatalf("expected silent drops counter > 0")
	}

	// Now run genuine direct UDP P2P turn with coalesced token streaming + encrypted LocalStore.
	udpClient, err := NewUDPPeerEndpoint("127.0.0.1:0", udpPeer.LocalAddr().String(), "peer-a", intro)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = udpClient.Close() }()

	storeKey := make([]byte, 32)
	_, _ = rand.Read(storeKey)
	store, err := p2pwire.OpenLocalStore(t.TempDir(), storeKey)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var peerErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		ep, err := AcceptSession(ctx, udpPeer, idPeer, []p2pcrypto.PeerPublic{idClient.Public()}, p2pwire.ModeP2PPrivacyTier1, store)
		if err != nil {
			peerErr = err
			return
		}
		peerErr = ep.ServeOneTurn(ctx, []ed25519.PublicKey{ownerPub}, 50*time.Millisecond, true, func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
			emit("P2P_")
			time.Sleep(10 * time.Millisecond)
			emit("STREAM_")
			time.Sleep(60 * time.Millisecond)
			emit("OK")
			return "P2P_STREAM_OK", nil
		})
	}()

	epClient, err := DialSession(ctx, udpClient, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("DialSession UDP: %v", err)
	}
	var streamed strings.Builder
	finalText, err := epClient.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "udp-sess-1",
		TurnNonce: "udp-nonce-1",
		Runtime:   "hermes",
		CWD:       "/tmp",
		Payload:   "DIRECT_UDP_SECRET_PROMPT",
		Timestamp: time.Now().Unix(),
	}, func(d string) {
		streamed.WriteString(d)
	})
	wg.Wait()
	if err != nil || peerErr != nil {
		t.Fatalf("UDP turn failed: client=%v peer=%v", err, peerErr)
	}
	if finalText != "P2P_STREAM_OK" || streamed.String() != "P2P_STREAM_OK" {
		t.Fatalf("unexpected output: final=%q streamed=%q", finalText, streamed.String())
	}
}

func TestTwoHopBlindRelayA3InspectionAndUnlinkability(t *testing.T) {
	ownerPub, ownerPriv := genOwnerKey(t)
	idClient, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idPeer, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var hop1SeenAddrs, hop2SeenAddrs []string
	var relaySeenPayloads [][]byte

	hop2Srv := NewBlindRelayServer("/v1/events")
	hop2Srv.Observer = func(remoteAddr string, op byte, slot [RelaySlotSize]byte, payload []byte) {
		mu.Lock()
		hop2SeenAddrs = append(hop2SeenAddrs, remoteAddr)
		if len(payload) > 0 {
			relaySeenPayloads = append(relaySeenPayloads, append([]byte(nil), payload...))
		}
		mu.Unlock()
	}
	tlsHop2, tlsCfg2 := makeLoopbackTLSServer(t, hop2Srv)

	hop1Srv := NewBlindRelayServer("/v1/events")
	hop1Srv.AllowHopForward = true
	hop1Srv.AllowLoopbackHop = true
	hop1Srv.HopTLSConfig = tlsCfg2
	hop1Srv.Observer = func(remoteAddr string, op byte, slot [RelaySlotSize]byte, payload []byte) {
		mu.Lock()
		hop1SeenAddrs = append(hop1SeenAddrs, remoteAddr)
		mu.Unlock()
	}
	tlsHop1, tlsCfg1 := makeLoopbackTLSServer(t, hop1Srv)

	// IF-3 HTTP Probe Audit: 100 unauthenticated HTTP probes receive plain 404 with zero custom headers.
	httpClient := &http.Client{Transport: &http.Transport{TLSClientConfig: tlsCfg2}}
	for i := 0; i < 100; i++ {
		resp, err := httpClient.Get(tlsHop2.URL + "/v1/events")
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("HTTP probe #%d expected 404, got %d", i, resp.StatusCode)
		}
		for k := range resp.Header {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "gemin") {
				t.Fatalf("IF-3 violation: custom header leaked: %s", k)
			}
		}
	}

	var slotC2P, slotP2C [RelaySlotSize]byte
	_, _ = rand.Read(slotC2P[:])
	_, _ = rand.Read(slotP2C[:])

	hop1WSURL := strings.Replace(tlsHop1.URL, "https://", "wss://", 1) + "/v1/events"
	hop2WSURL := strings.Replace(tlsHop2.URL, "https://", "wss://", 1) + "/v1/events"

	// Peer connects directly to Hop 2; Client connects through Hop 1 -> Hop 2 (2-hop chaining).
	connPeer, err := DialRelay1Hop(hop2WSURL, tlsCfg2, slotP2C, slotC2P)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connPeer.Close() }()

	connClient, err := DialRelay2Hop(hop1WSURL, hop2WSURL, tlsCfg1, slotC2P, slotP2C)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = connClient.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	secretPrompt := "SECRET_TWO_HOP_PROMPT_999"
	secretReply := "SECRET_TWO_HOP_REPLY_777"

	var wg sync.WaitGroup
	var peerErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		ep, err := AcceptSession(ctx, connPeer, idPeer, []p2pcrypto.PeerPublic{idClient.Public()}, p2pwire.ModeP2PPrivacyTier1, nil)
		if err != nil {
			peerErr = err
			return
		}
		peerErr = ep.ServeOneTurn(ctx, []ed25519.PublicKey{ownerPub}, 50*time.Millisecond, false, func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
			emit(secretReply)
			return secretReply, nil
		})
	}()

	epClient, err := DialSession(ctx, connClient, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
	if err != nil {
		t.Fatalf("DialSession 2-hop: %v", err)
	}
	got, err := epClient.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "twohop-1",
		TurnNonce: "twohop-n1",
		Runtime:   "hermes",
		CWD:       "/repo",
		Payload:   secretPrompt,
		Timestamp: time.Now().Unix(),
	}, nil)
	wg.Wait()
	if err != nil || peerErr != nil {
		t.Fatalf("2-hop turn failed: client=%v peer=%v", err, peerErr)
	}
	if got != secretReply {
		t.Fatalf("got %q, want %q", got, secretReply)
	}

	// A3 Malicious Relay Audit:
	// 1. Every relayed frame MUST be strictly bucket-padded (IF-6).
	// 2. Zero plaintext secret, peer pubkey, or "geminus"/"geminise" wire strings observed (IF-2/IF-3).
	// 3. Hop 1 never saw Peer's connection; Hop 2 never saw Client's original TCP port.
	mu.Lock()
	defer mu.Unlock()
	if len(relaySeenPayloads) < 4 {
		t.Fatalf("expected relayed frames >= 4, got %d", len(relaySeenPayloads))
	}
	forbidden := [][]byte{
		[]byte(secretPrompt),
		[]byte(secretReply),
		[]byte("geminus"),
		[]byte("geminise"),
		[]byte("X-Geminise"),
		idClient.SignPub,
		idPeer.SignPub,
	}
	for i, p := range relaySeenPayloads {
		if !p2pcrypto.IsValidBucket(len(p)) {
			t.Fatalf("IF-6 violation: relayed frame #%d has non-bucket size %d", i, len(p))
		}
		for _, tok := range forbidden {
			if bytes.Contains(bytes.ToLower(p), bytes.ToLower(tok)) {
				t.Fatalf("A3/IF-3 violation: relay observed forbidden bytes %q in frame #%d", tok, i)
			}
		}
	}
	if len(hop1SeenAddrs) == 0 || len(hop2SeenAddrs) < 2 {
		t.Fatalf("2-hop routing trace incomplete: hop1=%v hop2=%v", hop1SeenAddrs, hop2SeenAddrs)
	}
	for _, a2 := range hop2SeenAddrs {
		if a2 == hop1SeenAddrs[0] {
			t.Fatalf("2-hop unlinkability violation: hop2 saw exact client source socket %s", a2)
		}
	}

	// A3 Malicious Relay Injection & Replay Test:
	// Inject a forged random 256-byte frame into an active session -> 100% rejected.
	forged := make([]byte, p2pcrypto.BucketSmall)
	_, _ = rand.Read(forged)
	if _, err := epClient.Session.Open(forged); err == nil {
		t.Fatalf("A3 violation: relay-injected forged frame accepted")
	}
	// Replay an earlier captured relayed frame -> 100% rejected.
	if _, err := epClient.Session.Open(relaySeenPayloads[len(relaySeenPayloads)-1]); err == nil {
		t.Fatalf("A3 violation: relay-replayed frame accepted")
	}
}

func TestTier2SOCKS5RemoteDNSOnlyAndEndToEnd(t *testing.T) {
	ownerPub, ownerPriv := genOwnerKey(t)
	idClient, _ := p2pcrypto.GenerateIdentity()
	idPeer, _ := p2pcrypto.GenerateIdentity()

	// Hidden service local TCP listener (simulates Tor HiddenServicePort target).
	hsLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hsLn.Close() }()

	// Minimal local SOCKS5 proxy verifying ATYP==0x03 (remote .onion resolution, zero local DNS).
	socksLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = socksLn.Close() }()

	var sawOnionDomain string
	var sawATYP byte
	go func() {
		c, err := socksLn.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		var g [3]byte
		_, _ = io.ReadFull(c, g[:])
		_, _ = c.Write([]byte{0x05, 0x00})
		var h [5]byte
		_, _ = io.ReadFull(c, h[:])
		sawATYP = h[3]
		dom := make([]byte, h[4])
		_, _ = io.ReadFull(c, dom)
		sawOnionDomain = string(dom)
		var port [2]byte
		_, _ = io.ReadFull(c, port[:])
		_ = binary.BigEndian.Uint16(port[:])

		up, err := net.Dial("tcp", hsLn.Addr().String())
		if err != nil {
			return
		}
		defer func() { _ = up.Close() }()
		_, _ = c.Write([]byte{0x05, 0x00, 0x00, 0x01, 127, 0, 0, 1, 0, 0})
		go func() { _, _ = io.Copy(up, c) }()
		_, _ = io.Copy(c, up)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	var peerErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		rawConn, err := hsLn.Accept()
		if err != nil {
			peerErr = err
			return
		}
		defer func() { _ = rawConn.Close() }()
		ep, err := AcceptSession(ctx, WrapStreamFrameConn(rawConn), idPeer, []p2pcrypto.PeerPublic{idClient.Public()}, p2pwire.ModeP2PPrivacyTier2, nil)
		if err != nil {
			peerErr = err
			return
		}
		peerErr = ep.ServeOneTurn(ctx, []ed25519.PublicKey{ownerPub}, 50*time.Millisecond, false, func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
			return "TIER2_ONION_OK", nil
		})
	}()

	fakeOnion := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa.onion:443"
	connClient, err := DialSOCKS5(ctx, socksLn.Addr().String(), fakeOnion)
	if err != nil {
		t.Fatalf("DialSOCKS5: %v", err)
	}
	defer func() { _ = connClient.Close() }()

	epClient, err := DialSession(ctx, connClient, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier2, nil)
	if err != nil {
		t.Fatalf("DialSession Tier2: %v", err)
	}
	got, err := epClient.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: "tor-1",
		TurnNonce: "tor-n1",
		Payload:   "HELLO_ONION",
		Timestamp: time.Now().Unix(),
	}, nil)
	wg.Wait()
	if err != nil || peerErr != nil {
		t.Fatalf("Tier 2 turn failed: client=%v peer=%v", err, peerErr)
	}
	if got != "TIER2_ONION_OK" {
		t.Fatalf("got %q, want TIER2_ONION_OK", got)
	}
	if sawATYP != socks5AtypDomain || !strings.HasSuffix(sawOnionDomain, ".onion") {
		t.Fatalf("SOCKS5 did not use remote ATYP=0x03 .onion resolution: atyp=%x dom=%q", sawATYP, sawOnionDomain)
	}
}

func TestRelayHopForwardSSRFBlockedByDefault(t *testing.T) {
	srv := NewBlindRelayServer("/v1/events")
	srv.AllowHopForward = true
	// Default: AllowLoopbackHop == false, AllowedHopHosts empty.
	blocked := []string{
		"ws://127.0.0.1:8080/v1/events",
		"wss://127.0.0.1:8443/v1/events",
		"wss://localhost:8443/v1/events",
		"wss://[::1]:8443/v1/events",
		"wss://10.0.0.5:8443/v1/events",
		"wss://172.16.0.10:8443/v1/events",
		"wss://192.168.1.1:8443/v1/events",
		"wss://169.254.169.254/latest/meta-data",
		"wss://100.64.0.1:8443/v1/events",
		"wss://[fc00::1]:8443/v1/events",
		"http://1.1.1.1/v1/events",
	}
	for _, u := range blocked {
		if err := srv.ValidateHopTarget(u); err == nil {
			t.Fatalf("F3 SSRF violation: ValidateHopTarget(%q) unexpectedly allowed", u)
		}
	}
	// Public wss:// IP allowed when no allowlist restricts it.
	if err := srv.ValidateHopTarget("wss://1.1.1.1:443/v1/events"); err != nil {
		t.Fatalf("valid public wss:// target unexpectedly rejected: %v", err)
	}
	// Explicit allowlist rejects unlisted public host.
	srv.AllowedHopHosts = []string{"9.9.9.9:443"}
	if err := srv.ValidateHopTarget("wss://1.1.1.1:443/v1/events"); err == nil {
		t.Fatalf("unlisted public host unexpectedly passed AllowedHopHosts")
	}
	if err := srv.ValidateHopTarget("wss://9.9.9.9:443/v1/events"); err != nil {
		t.Fatalf("allowlisted public host unexpectedly rejected: %v", err)
	}
}

func TestUDPSequentialDialersDisjointIntroTags(t *testing.T) {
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

	// Real UDP forwarding proxy that captures outer 16-byte BTP tags per dialer port.
	proxyAddr, err := net.ResolveUDPAddr("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxyConn, err := net.ListenUDP("udp", proxyAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxyConn.Close() }()

	peerAddr := udpPeer.LocalAddr().(*net.UDPAddr)
	var mu sync.Mutex
	tagsByPort := make(map[int][]p2pcrypto.DemuxTag)
	var lastClient *net.UDPAddr
	go func() {
		buf := make([]byte, 2048)
		for {
			n, src, rerr := proxyConn.ReadFromUDP(buf)
			if rerr != nil {
				return
			}
			if src.Port == peerAddr.Port && src.IP.Equal(peerAddr.IP) {
				mu.Lock()
				dst := lastClient
				mu.Unlock()
				if dst != nil {
					_, _ = proxyConn.WriteToUDP(buf[:n], dst)
				}
				continue
			}
			mu.Lock()
			c := *src
			lastClient = &c
			if n >= p2pcrypto.DemuxTagSize {
				var tag p2pcrypto.DemuxTag
				copy(tag[:], buf[:p2pcrypto.DemuxTagSize])
				tagsByPort[src.Port] = append(tagsByPort[src.Port], tag)
			}
			mu.Unlock()
			_, _ = proxyConn.WriteToUDP(buf[:n], peerAddr)
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	peerErrCh := make(chan error, 2)
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 2; i++ {
			ep, err := AcceptSession(ctx, udpPeer, idPeer, []p2pcrypto.PeerPublic{idClient.Public()}, p2pwire.ModeP2PPrivacyTier1, nil)
			if err != nil {
				peerErrCh <- err
				return
			}
			err = ep.ServeOneTurn(ctx, []ed25519.PublicKey{ownerPub}, 20*time.Millisecond, false, func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
				return "OK:" + p.Payload, nil
			})
			if err != nil {
				peerErrCh <- err
				return
			}
		}
	}()

	dialPorts := make([]int, 2)
	for i, msg := range []string{"DIALER_ONE", "DIALER_TWO"} {
		udpClient, err := NewUDPPeerEndpoint("127.0.0.1:0", proxyConn.LocalAddr().String(), "peer", intro)
		if err != nil {
			t.Fatal(err)
		}
		dialPorts[i] = udpClient.LocalAddr().(*net.UDPAddr).Port
		epClient, err := DialSession(ctx, udpClient, idClient, idPeer.Public(), p2pwire.ModeP2PPrivacyTier1, nil)
		if err != nil {
			_ = udpClient.Close()
			t.Fatalf("dialer %d DialSession failed: %v", i+1, err)
		}
		got, err := epClient.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
			SessionID: "seq-udp",
			TurnNonce: msg,
			Runtime:   "hermes",
			CWD:       ".",
			Payload:   msg,
			Timestamp: time.Now().Unix(),
		}, nil)
		_ = udpClient.Close()
		if err != nil {
			t.Fatalf("dialer %d turn failed: %v", i+1, err)
		}
		if got != "OK:"+msg {
			t.Fatalf("dialer %d got %q, want %q", i+1, got, "OK:"+msg)
		}
	}
	wg.Wait()
	close(peerErrCh)
	for err := range peerErrCh {
		t.Fatalf("responder error: %v", err)
	}

	mu.Lock()
	tags1 := append([]p2pcrypto.DemuxTag(nil), tagsByPort[dialPorts[0]]...)
	tags2 := append([]p2pcrypto.DemuxTag(nil), tagsByPort[dialPorts[1]]...)
	mu.Unlock()
	if len(tags1) == 0 || len(tags2) == 0 {
		t.Fatalf("expected outer BTP tags from both dialers: d1=%d d2=%d", len(tags1), len(tags2))
	}
	seen1 := make(map[p2pcrypto.DemuxTag]struct{}, len(tags1))
	for _, tg := range tags1 {
		seen1[tg] = struct{}{}
	}
	for _, tg := range tags2 {
		if _, dup := seen1[tg]; dup {
			t.Fatalf("#06 violation: sequential dialers reused outer BTP tag %x in same epoch", tg)
		}
	}
	epNow := p2pcrypto.CurrentDemuxEpoch(time.Now())
	slot0Tag, err := p2pcrypto.DeriveHandshakeDemuxTag(intro, p2pcrypto.DirHandshakeInitToResp, epNow, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, used := seen1[slot0Tag]; used {
		t.Fatalf("#06 violation: dialer 1 started at static slot-0 tag")
	}
	for _, tg := range tags2 {
		if tg == slot0Tag {
			t.Fatalf("#06 violation: dialer 2 started at static slot-0 tag")
		}
	}
}

func TestRelayReservedCIDRsAndDNSRebindingPinnedDial(t *testing.T) {
	srv := NewBlindRelayServer("/v1/events")
	srv.AllowHopForward = true
	reserved := []string{
		"wss://0.0.0.0:443/v1/events",
		"wss://0.1.2.3:443/v1/events",
		"wss://198.18.0.1:443/v1/events",
		"wss://198.19.255.254:443/v1/events",
		"wss://240.0.0.1:443/v1/events",
		"wss://255.255.255.255:443/v1/events",
		"wss://[::ffff:127.0.0.1]:443/v1/events",
		"wss://[::ffff:10.0.0.1]:443/v1/events",
		"wss://[::ffff:0.0.0.1]:443/v1/events",
		"wss://[::ffff:198.18.0.1]:443/v1/events",
		"wss://[::ffff:240.0.0.1]:443/v1/events",
		"wss://[::]:443/v1/events",
		"wss://[fe80::1]:443/v1/events",
		"wss://[ff02::1]:443/v1/events",
	}
	for _, u := range reserved {
		if err := srv.ValidateHopTarget(u); err == nil {
			t.Fatalf("A2 violation: ValidateHopTarget(%q) unexpectedly allowed reserved CIDR", u)
		}
	}

	// Mixed public + private DNS answer must be rejected.
	srv.lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("1.1.1.1"), net.ParseIP("10.0.0.1")}, nil
	}
	if err := srv.ValidateHopTarget("wss://mixed.example:443/v1/events"); err == nil {
		t.Fatalf("mixed public+private DNS answer unexpectedly allowed")
	}

	// #14 DNS-rebinding TOCTOU test: hop-2 cert matches DNS name "hop2.rebind.test" only.
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{"hop2.rebind.test"},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatal(err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	pool := x509.NewCertPool()
	parsed, _ := x509.ParseCertificate(der)
	pool.AddCert(parsed)
	hop2TLS := &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool}

	var seenHost, seenSNI string
	var hdrMu sync.Mutex
	hop2Relay := NewBlindRelayServer("/v1/events")
	hop2Srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hdrMu.Lock()
		seenHost = r.Host
		if r.TLS != nil {
			seenSNI = r.TLS.ServerName
		}
		hdrMu.Unlock()
		hop2Relay.ServeHTTP(w, r)
	}))
	hop2Srv.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}}
	hop2Srv.StartTLS()
	defer hop2Srv.Close()

	_, hop2Port, err := net.SplitHostPort(strings.TrimPrefix(hop2Srv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}

	var lookupCalls atomic.Int32
	hop1Relay := NewBlindRelayServer("/v1/events")
	hop1Relay.AllowHopForward = true
	hop1Relay.AllowLoopbackHop = true
	hop1Relay.HopTLSConfig = hop2TLS
	hop1Relay.lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		n := lookupCalls.Add(1)
		if n == 1 {
			return []net.IP{net.ParseIP("127.0.0.1")}, nil
		}
		// Any second lookup would represent a DNS rebind TOCTOU vulnerability.
		return []net.IP{net.ParseIP("169.254.169.254")}, nil
	}
	tlsHop1, tlsCfg1 := makeLoopbackTLSServer(t, hop1Relay)

	var slotA, slotB [RelaySlotSize]byte
	_, _ = rand.Read(slotA[:])
	_, _ = rand.Read(slotB[:])
	hop1URL := strings.Replace(tlsHop1.URL, "https://", "wss://", 1) + "/v1/events"
	hop2PinnedURL := "wss://hop2.rebind.test:" + hop2Port + "/v1/events"

	// Connect peer directly via pinned IP TLS config so we can exchange a frame.
	directHop2TLS := hop2TLS.Clone()
	directHop2TLS.ServerName = "hop2.rebind.test"
	peerConn, err := DialRelay1Hop(strings.Replace(hop2Srv.URL, "https://", "wss://", 1)+"/v1/events", directHop2TLS, slotB, slotA)
	if err != nil {
		t.Fatalf("peer DialRelay1Hop: %v", err)
	}
	defer func() { _ = peerConn.Close() }()

	clientConn, err := DialRelay2Hop(hop1URL, hop2PinnedURL, tlsCfg1, slotA, slotB)
	if err != nil {
		t.Fatalf("DialRelay2Hop pinned: %v", err)
	}
	defer func() { _ = clientConn.Close() }()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := clientConn.SendFrame(ctx, []byte("PINNED_OK")); err != nil {
		t.Fatalf("SendFrame through pinned hop: %v", err)
	}
	got, err := peerConn.RecvFrame(ctx)
	if err != nil || string(got) != "PINNED_OK" {
		t.Fatalf("RecvFrame through pinned hop: got=%q err=%v", got, err)
	}
	if lookupCalls.Load() != 1 {
		t.Fatalf("#14 violation: DNS lookup called %d times, want strictly 1 (pinned IP dial)", lookupCalls.Load())
	}
	hdrMu.Lock()
	defer hdrMu.Unlock()
	if seenSNI != "hop2.rebind.test" {
		t.Fatalf("#14 violation: TLS ServerName = %q, want hop2.rebind.test", seenSNI)
	}
	if seenHost != "hop2.rebind.test:"+hop2Port {
		t.Fatalf("#14 violation: HTTP Host = %q, want hop2.rebind.test:%s", seenHost, hop2Port)
	}
}

func TestRelaySendFrameContextCancellation(t *testing.T) {
	c1, c2 := net.Pipe()
	defer func() { _ = c2.Close() }()
	rc := &RelayFrameConn{
		ws:   &wsConn{conn: c1, br: bufio.NewReader(c1), client: true},
		kind: "ws-relay-1hop",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := rc.SendFrame(ctx, bytes.Repeat([]byte("A"), 256))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("#15 violation: expected DeadlineExceeded on stalled SendFrame, got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("#15 violation: SendFrame cancellation took too long: %v", time.Since(start))
	}
	if err := rc.SendFrame(context.Background(), []byte("AFTER_CANCEL")); !errors.Is(err, ErrClosed) {
		t.Fatalf("#15 violation: cancelled relay stream must be closed, got %v", err)
	}
}

func TestRelayCapsIdleExpiryAndSlotLifecycle(t *testing.T) {
	now := time.Now()
	var clockMu sync.Mutex
	srv := NewBlindRelayServer("/v1/events")
	srv.MaxSlots = 2
	srv.MaxTotalPendingBytes = 100
	srv.MaxSlotPendingFrames = 4
	srv.IdleSlotTTL = 500 * time.Millisecond
	srv.nowFn = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}

	var s1, s2, s3 [RelaySlotSize]byte
	s1[0], s2[0], s3[0] = 1, 2, 3

	if !srv.publish(s1, make([]byte, 40)) {
		t.Fatalf("publish s1 failed")
	}
	if !srv.publish(s2, make([]byte, 40)) {
		t.Fatalf("publish s2 failed")
	}
	// #16 slot cap: 3rd distinct slot rejected.
	if srv.publish(s3, make([]byte, 10)) {
		t.Fatalf("#16 violation: 3rd slot exceeded MaxSlots=2")
	}
	// #16 pending bytes cap: 40+40+30 > 100 rejected.
	if srv.publish(s1, make([]byte, 30)) {
		t.Fatalf("#16 violation: total pending bytes exceeded MaxTotalPendingBytes=100")
	}
	slots, bytesPending := srv.Stats()
	if slots != 2 || bytesPending != 80 {
		t.Fatalf("unexpected stats: slots=%d pendingBytes=%d", slots, bytesPending)
	}

	// Advance clock past IdleSlotTTL and expire idle unsubscribed slots.
	clockMu.Lock()
	now = now.Add(time.Second)
	clockMu.Unlock()
	if evicted := srv.SweepExpired(); evicted != 2 {
		t.Fatalf("#16 violation: expected 2 expired idle slots, got %d", evicted)
	}
	slots, bytesPending = srv.Stats()
	if slots != 0 || bytesPending != 0 {
		t.Fatalf("expected 0 slots/bytes after expiry, got slots=%d bytes=%d", slots, bytesPending)
	}

	// #13 concurrent unsubscribe + publish must never lose a frame to a detached slotChannel.
	srv2 := NewBlindRelayServer("/v1/events")
	var slot [RelaySlotSize]byte
	slot[0] = 0x42
	for iter := 0; iter < 40; iter++ {
		c1s, c1c := net.Pipe()
		ws1 := &wsConn{conn: c1s, br: bufio.NewReader(c1s), client: false}
		if !srv2.subscribe(slot, ws1) {
			t.Fatal("subscribe ws1 failed")
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			srv2.unsubscribe(slot, ws1)
		}()
		go func() {
			defer wg.Done()
			srv2.publish(slot, []byte("MSG"))
		}()
		// Drain ws1 if it received MSG before unsubscribe.
		gotOn1 := make(chan bool, 1)
		go func() {
			_ = c1c.SetReadDeadline(time.Now().Add(40 * time.Millisecond))
			cws1 := &wsConn{conn: c1c, br: bufio.NewReader(c1c), client: true}
			_, err := cws1.ReadBinary()
			gotOn1 <- (err == nil)
		}()
		wg.Wait()
		deliveredTo1 := <-gotOn1
		_ = c1s.Close()
		_ = c1c.Close()

		if !deliveredTo1 {
			c2s, c2c := net.Pipe()
			ws2 := &wsConn{conn: c2s, br: bufio.NewReader(c2s), client: false}
			if !srv2.subscribe(slot, ws2) {
				t.Fatal("subscribe ws2 failed")
			}
			_ = c2c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
			cws2 := &wsConn{conn: c2c, br: bufio.NewReader(c2c), client: true}
			got, err := cws2.ReadBinary()
			srv2.unsubscribe(slot, ws2)
			_ = c2s.Close()
			_ = c2c.Close()
			if err != nil || string(got) != "MSG" {
				t.Fatalf("#13 violation at iter %d: published frame dropped on detached slot: got=%q err=%v", iter, got, err)
			}
		}
	}
}

type slowWriteConn struct {
	net.Conn
	delay time.Duration
}

func (s slowWriteConn) Write(p []byte) (int, error) {
	time.Sleep(s.delay)
	return s.Conn.Write(p)
}

func TestRelayOrderedDrainPendingBeforeLive(t *testing.T) {
	srv := NewBlindRelayServer("/v1/events")
	var slot [RelaySlotSize]byte
	slot[0] = 0x77

	queued := []string{"Q0", "Q1", "Q2", "Q3", "Q4"}
	for _, q := range queued {
		if !srv.publish(slot, []byte(q)) {
			t.Fatalf("queue publish %s failed", q)
		}
	}

	serverSide, clientSide := net.Pipe()
	defer func() { _ = serverSide.Close(); _ = clientSide.Close() }()
	slowWS := &wsConn{conn: slowWriteConn{Conn: serverSide, delay: 4 * time.Millisecond}, br: bufio.NewReader(serverSide), client: false}
	clientWS := &wsConn{conn: clientSide, br: bufio.NewReader(clientSide), client: true}

	if !srv.subscribe(slot, slowWS) {
		t.Fatal("subscribe failed")
	}
	// Immediately publish live frames concurrently while Q0..Q4 are still draining.
	live := []string{"L0", "L1", "L2", "FINAL"}
	go func() {
		for _, l := range live {
			srv.publish(slot, []byte(l))
		}
	}()

	want := append(append([]string(nil), queued...), live...)
	for i, w := range want {
		_ = clientSide.SetReadDeadline(time.Now().Add(2 * time.Second))
		got, err := clientWS.ReadBinary()
		if err != nil {
			t.Fatalf("read #%d failed: %v", i, err)
		}
		if string(got) != w {
			t.Fatalf("#17 violation: frame #%d = %q, want %q (live frame overtook queued frame)", i, got, w)
		}
	}
	srv.unsubscribe(slot, slowWS)
}

func TestCLIGuardrailsFixes18To22(t *testing.T) {
	tmp := t.TempDir()

	// #18: keygen rejects --out and --pub referring to the same path.
	sameKey := filepath.Join(tmp, "same.key")
	var out, errb bytes.Buffer
	if code := RunCLI(context.Background(), []string{"keygen", "--out", sameKey, "--pub", sameKey}, &out, &errb); code == 0 {
		t.Fatalf("#18 violation: keygen accepted identical --out and --pub")
	}

	// #21: owner-keygen replaces an existing 0644 file atomically with a 0600 file.
	ownerKey := filepath.Join(tmp, "owner.key")
	if err := os.WriteFile(ownerKey, []byte("old-world-readable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errb.Reset()
	if code := RunCLI(context.Background(), []string{"owner-keygen", "--out", ownerKey}, &out, &errb); code != 0 {
		t.Fatalf("owner-keygen failed: %s", errb.String())
	}
	ownerPub := strings.TrimSpace(out.String())
	if runtime.GOOS != "windows" {
		info, err := os.Stat(ownerKey)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("#21 violation: owner key mode = %o, want 0600", info.Mode().Perm())
		}
	}
	if _, err := LoadOwnerPrivateKey(ownerKey); err != nil {
		t.Fatalf("#16/#07 violation: LoadOwnerPrivateKey rejected generated owner key: %v", err)
	}

	// Generate peer and client identities for #19, #20, #22 checks.
	peerKey := filepath.Join(tmp, "peer.key")
	peerPub := filepath.Join(tmp, "peer.pub.json")
	clientKey := filepath.Join(tmp, "client.key")
	clientPub := filepath.Join(tmp, "client.pub.json")
	if code := RunCLI(context.Background(), []string{"keygen", "--out", peerKey, "--pub", peerPub}, &bytes.Buffer{}, &errb); code != 0 {
		t.Fatalf("peer keygen: %s", errb.String())
	}
	if code := RunCLI(context.Background(), []string{"keygen", "--out", clientKey, "--pub", clientPub}, &bytes.Buffer{}, &errb); code != 0 {
		t.Fatalf("client keygen: %s", errb.String())
	}

	// #22 + A1: reject invalid --tier, --tier 2 + --udp-listen, and --tier 2 + non-loopback --tcp-listen.
	badCases := [][]string{
		{"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub, "--tier", "3", "--udp-listen", "127.0.0.1:0"},
		{"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub, "--tier", "2", "--udp-listen", "127.0.0.1:0"},
		{"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub, "--tier", "2", "--tcp-listen", "0.0.0.0:0"},
	}
	for _, args := range badCases {
		errb.Reset()
		if code := RunCLI(context.Background(), args, &bytes.Buffer{}, &errb); code == 0 {
			t.Fatalf("#22/A1 violation: node unexpectedly accepted args %v", args)
		}
	}

	// #19: cancelling CLI ctx unblocks ln.Accept() promptly on --tier 2 --tcp-listen 127.0.0.1:0.
	nodeCtx, nodeCancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan int, 1)
	go func() {
		done <- RunCLI(nodeCtx, []string{
			"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub,
			"--tier", "2", "--tcp-listen", "127.0.0.1:0",
		}, pw, &bytes.Buffer{})
		_ = pw.Close()
	}()
	readyLine, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil || !strings.HasPrefix(readyLine, "READY TCP 127.0.0.1:") {
		t.Fatalf("unexpected READY line: %q err=%v", readyLine, err)
	}
	nodeCancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("#19 violation: TCP node remained blocked in ln.Accept after ctx cancellation")
	}

	// #20: dial --timeout bounds stalled handshake and reports which stage timed out.
	blackhole, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 0})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blackhole.Close() }()
	errb.Reset()
	start := time.Now()
	code := RunCLI(context.Background(), []string{
		"dial", "--identity", clientKey, "--peer-pub", peerPub, "--owner-key", ownerKey,
		"--udp", blackhole.LocalAddr().String(), "--prompt", "TIMEOUT_TEST", "--timeout", "150ms",
	}, &bytes.Buffer{}, &errb)
	if code == 0 {
		t.Fatalf("#20 violation: dial to blackhole unexpectedly succeeded")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("#20 violation: dial timeout took too long: %v", time.Since(start))
	}
	if !strings.Contains(errb.String(), "handshake timed out") {
		t.Fatalf("#20 violation: expected handshake stage timeout message, got %q", errb.String())
	}

	// #20 turn-stage timeout: peer completes handshake then drops bad owner signature without replying.
	otherOwnerKey := filepath.Join(tmp, "other-owner.key")
	if code := RunCLI(context.Background(), []string{"owner-keygen", "--out", otherOwnerKey}, &bytes.Buffer{}, &errb); code != 0 {
		t.Fatalf("other owner-keygen failed")
	}
	pr2, pw2 := io.Pipe()
	turnNodeDone := make(chan int, 1)
	go func() {
		turnNodeDone <- RunCLI(context.Background(), []string{
			"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub,
			"--udp-listen", "127.0.0.1:0",
		}, pw2, &bytes.Buffer{})
		_ = pw2.Close()
	}()
	readyUDP, err := bufio.NewReader(pr2).ReadString('\n')
	if err != nil {
		t.Fatalf("read UDP READY: %v", err)
	}
	udpTarget := strings.Fields(readyUDP)[2]
	errb.Reset()
	code = RunCLI(context.Background(), []string{
		"dial", "--identity", clientKey, "--peer-pub", peerPub, "--owner-key", otherOwnerKey,
		"--udp", udpTarget, "--prompt", "BAD_SIG", "--timeout", "300ms",
	}, &bytes.Buffer{}, &errb)
	if code == 0 {
		t.Fatalf("#20 violation: dial with unauthorized owner key succeeded")
	}
	if !strings.Contains(errb.String(), "turn timed out") {
		t.Fatalf("#20 violation: expected turn stage timeout message, got %q", errb.String())
	}
	<-turnNodeDone

	// Tier 2 --serve on loopback --tcp-listen handles sequential turns/connections cleanly.
	serveCtx, serveCancel := context.WithCancel(context.Background())
	defer serveCancel()
	pr3, pw3 := io.Pipe()
	serveDone := make(chan int, 1)
	go func() {
		serveDone <- RunCLI(serveCtx, []string{
			"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub,
			"--tier", "2", "--tcp-listen", "127.0.0.1:0", "--serve",
		}, pw3, &bytes.Buffer{})
		_ = pw3.Close()
	}()
	readyTCP, err := bufio.NewReader(pr3).ReadString('\n')
	if err != nil {
		t.Fatalf("read serve TCP READY: %v", err)
	}
	tcpAddr := strings.Fields(readyTCP)[2]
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
	for i, msg := range []string{"SERVE_CONN_1", "SERVE_CONN_2"} {
		rawConn, err := net.DialTimeout("tcp", tcpAddr, time.Second)
		if err != nil {
			t.Fatalf("serve dial #%d: %v", i+1, err)
		}
		turnCtx, turnCancel := context.WithTimeout(context.Background(), 3*time.Second)
		ep, err := DialSession(turnCtx, WrapStreamFrameConn(rawConn), clientID, peerPubObj, p2pwire.ModeP2PPrivacyTier2, nil)
		if err != nil {
			turnCancel()
			_ = rawConn.Close()
			t.Fatalf("serve handshake #%d: %v", i+1, err)
		}
		reply, err := ep.SendPromptAndRecv(turnCtx, ownerPriv, p2pwire.PromptEnvelope{
			SessionID: "serve-t2",
			TurnNonce: msg,
			Runtime:   "hermes",
			CWD:       ".",
			Payload:   msg,
			Timestamp: time.Now().Unix(),
		}, nil)
		turnCancel()
		_ = rawConn.Close()
		if err != nil || reply != "ACK:serve-t2:"+msg {
			t.Fatalf("serve turn #%d: reply=%q err=%v", i+1, reply, err)
		}
	}
	serveCancel()
	select {
	case code := <-serveDone:
		if code != 0 {
			t.Fatalf("serve node exited %d on clean cancel", code)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("serve node did not exit promptly after cancel")
	}
}
