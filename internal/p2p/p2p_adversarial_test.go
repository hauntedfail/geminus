package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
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
