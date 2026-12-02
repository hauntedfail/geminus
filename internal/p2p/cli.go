package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
)

// RunCLI executes the P2P Privacy CLI subcommands shared by `geminus p2p` and `geminised`.
func RunCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: p2p <keygen|owner-keygen|relay|node|dial> [flags]")
		return 2
	}
	var err error
	switch args[0] {
	case "keygen":
		err = runCLIKeygen(args[1:], stdout)
	case "owner-keygen":
		err = runCLIOwnerKeygen(args[1:], stdout)
	case "relay":
		err = runCLIRelay(ctx, args[1:], stdout)
	case "node":
		err = runCLINode(ctx, args[1:], stdout)
	case "dial":
		err = runCLIDial(ctx, args[1:], stdout)
	default:
		err = fmt.Errorf("unknown subcommand %q", args[0])
	}
	if err != nil {
		fmt.Fprintf(stderr, "p2p: %v\n", err)
		return 1
	}
	return 0
}

func runCLIKeygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	outPath := fs.String("out", "", "path to write 0600 private peer identity JSON")
	pubPath := fs.String("pub", "", "optional path to write public PeerPublic JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outPath == "" {
		return errors.New("--out is required")
	}
	id, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		return err
	}
	if err := p2pcrypto.SaveIdentity(*outPath, id); err != nil {
		return err
	}
	pubJSON, err := json.MarshalIndent(id.Public(), "", "  ")
	if err != nil {
		return err
	}
	if *pubPath != "" {
		if err := os.WriteFile(*pubPath, pubJSON, 0o644); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "%s\n", hex.EncodeToString(id.SignPub))
	return nil
}

func runCLIOwnerKeygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("owner-keygen", flag.ContinueOnError)
	outPath := fs.String("out", "", "path to write 0600 owner Ed25519 seed (hex)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outPath == "" {
		return errors.New("--out is required")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	seedHex := []byte(hex.EncodeToString(priv.Seed()) + "\n")
	defer p2pcrypto.Zeroize(seedHex)
	if err := os.WriteFile(*outPath, seedHex, 0o600); err != nil {
		return err
	}
	if err := os.Chmod(*outPath, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s\n", hex.EncodeToString(pub))
	return nil
}

func runCLIRelay(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("relay", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:8443", "listen host:port")
	path := fs.String("path", "/v1/events", "neutral WebSocket path")
	certFile := fs.String("tls-cert", "", "TLS certificate path (PEM)")
	keyFile := fs.String("tls-key", "", "TLS private key path (PEM)")
	allowHop := fs.Bool("allow-hop-forward", false, "allow 2-hop blind relay splicing")
	allowLoopbackHop := fs.Bool("allow-loopback-hop", false, "allow loopback/ws hop-2 targets (local testing only)")
	hopAllowlist := fs.String("hop-allowlist", "", "optional comma-separated list of allowed hop-2 host[:port] targets")
	if err := fs.Parse(args); err != nil {
		return err
	}

	relaySrv := NewBlindRelayServer(*path)
	relaySrv.AllowHopForward = *allowHop
	relaySrv.AllowLoopbackHop = *allowLoopbackHop
	if strings.TrimSpace(*hopAllowlist) != "" {
		for _, item := range strings.Split(*hopAllowlist, ",") {
			if s := strings.TrimSpace(item); s != "" {
				relaySrv.AllowedHopHosts = append(relaySrv.AllowedHopHosts, s)
			}
		}
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{
		Handler:           relaySrv,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if *certFile != "" || *keyFile != "" {
		cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
		if err != nil {
			_ = ln.Close()
			return err
		}
		httpSrv.TLSConfig = &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{cert},
		}
		ln = tls.NewListener(ln, httpSrv.TLSConfig)
	} else {
		host, _, _ := net.SplitHostPort(ln.Addr().String())
		if host != "127.0.0.1" && host != "::1" && host != "localhost" {
			_ = ln.Close()
			return errors.New("non-loopback relay requires --tls-cert and --tls-key")
		}
	}

	fmt.Fprintf(stdout, "READY %s\n", ln.Addr().String())
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()
	err = httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func loadCLIPeerPub(path string) (p2pcrypto.PeerPublic, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return p2pcrypto.PeerPublic{}, err
	}
	var pub p2pcrypto.PeerPublic
	if err := json.Unmarshal(raw, &pub); err != nil {
		return p2pcrypto.PeerPublic{}, err
	}
	if _, _, err := pub.Validate(); err != nil {
		return p2pcrypto.PeerPublic{}, err
	}
	return pub, nil
}

func parseCLISlotHex(s string) ([RelaySlotSize]byte, error) {
	var out [RelaySlotSize]byte
	b, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != RelaySlotSize {
		return out, ErrInvalidSlot
	}
	copy(out[:], b)
	return out, nil
}

func runCLINode(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("node", flag.ContinueOnError)
	idPath := fs.String("identity", "", "path to local 0600 peer identity JSON")
	peerPubPath := fs.String("peer-pub", "", "path to allowlisted client PeerPublic JSON")
	ownerPubHex := fs.String("owner-pub", "", "owner Ed25519 public key (hex)")
	udpListen := fs.String("udp-listen", "", "direct UDP listen addr (e.g. 127.0.0.1:0)")
	tcpListen := fs.String("tcp-listen", "", "Tier 2 local hidden-service TCP stream listen addr (e.g. 127.0.0.1:0)")
	relayURL := fs.String("relay", "", "blind WSS relay URL")
	slotInHex := fs.String("slot-in", "", "32-byte hex receive slot for relay mode")
	slotOutHex := fs.String("slot-out", "", "32-byte hex send slot for relay mode")
	tierNum := fs.Int("tier", 1, "P-CERT privacy tier (1 or 2)")
	storeDir := fs.String("store-dir", "", "optional encrypted local store dir")
	echoCmd := fs.String("exec", "", "optional command to run per prompt (default: synthetic stream)")
	emitCover := fs.Bool("cover", false, "emit constant-cadence cover ticks during turns")
	if err := fs.Parse(args); err != nil {
		return err
	}

	localID, err := p2pcrypto.LoadIdentity(*idPath)
	if err != nil {
		return err
	}
	clientPub, err := loadCLIPeerPub(*peerPubPath)
	if err != nil {
		return err
	}
	ownerPubBytes, err := hex.DecodeString(strings.TrimSpace(*ownerPubHex))
	if err != nil || len(ownerPubBytes) != ed25519.PublicKeySize {
		return errors.New("invalid --owner-pub hex")
	}

	var store *p2pwire.LocalStore
	if *storeDir != "" {
		// F4: Domain-separated HKDF-SHA256 symmetric key (never reuse raw Ed25519 seed directly).
		storeKey, err := hkdf.Key(sha256.New, localID.SignPriv.Seed(), nil, "p2p-local-store-v1", 32)
		if err != nil {
			return err
		}
		defer p2pcrypto.Zeroize(storeKey)
		store, err = p2pwire.OpenLocalStore(*storeDir, storeKey)
		if err != nil {
			return err
		}
	}

	tier := p2pwire.ModeP2PPrivacyTier1
	if *tierNum == 2 {
		tier = p2pwire.ModeP2PPrivacyTier2
	}

	var bearer FrameConn
	if *udpListen != "" {
		intro, err := p2pcrypto.PairStaticIntroSecret(localID, clientPub)
		if err != nil {
			return err
		}
		udpEP, err := NewUDPPeerEndpoint(*udpListen, "", "client", intro)
		if err != nil {
			return err
		}
		defer func() { _ = udpEP.Close() }()
		fmt.Fprintf(stdout, "READY UDP %s\n", udpEP.LocalAddr().String())
		bearer = udpEP
	} else if *tcpListen != "" {
		ln, err := net.Listen("tcp", *tcpListen)
		if err != nil {
			return err
		}
		defer func() { _ = ln.Close() }()
		fmt.Fprintf(stdout, "READY TCP %s\n", ln.Addr().String())
		rawConn, err := ln.Accept()
		if err != nil {
			return err
		}
		defer func() { _ = rawConn.Close() }()
		bearer = WrapStreamFrameConn(rawConn)
	} else if *relayURL != "" {
		slotIn, err := parseCLISlotHex(*slotInHex)
		if err != nil {
			return err
		}
		slotOut, err := parseCLISlotHex(*slotOutHex)
		if err != nil {
			return err
		}
		rc, err := DialRelay1Hop(*relayURL, nil, slotOut, slotIn)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		fmt.Fprintf(stdout, "READY RELAY\n")
		bearer = rc
	} else {
		return errors.New("specify --udp-listen, --tcp-listen, or --relay")
	}

	ep, err := AcceptSession(ctx, bearer, localID, []p2pcrypto.PeerPublic{clientPub}, tier, store)
	if err != nil {
		return err
	}
	return ep.ServeOneTurn(ctx, []ed25519.PublicKey{ownerPubBytes}, p2pcrypto.DefaultCoalesceWindow, *emitCover, func(ctx context.Context, p p2pwire.PromptEnvelope, emit func(string)) (string, error) {
		if *echoCmd != "" {
			cmd := exec.CommandContext(ctx, "/bin/sh", "-c", *echoCmd)
			cmd.Stdin = strings.NewReader(p.Payload)
			out, err := cmd.CombinedOutput()
			emit(string(out))
			return string(out), err
		}
		chunks := []string{"ACK:", p.SessionID, ":", p.Payload}
		var full strings.Builder
		for _, ch := range chunks {
			emit(ch)
			full.WriteString(ch)
			time.Sleep(15 * time.Millisecond)
		}
		return full.String(), nil
	})
}

func runCLIDial(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("dial", flag.ContinueOnError)
	idPath := fs.String("identity", "", "path to local 0600 peer identity JSON")
	peerPubPath := fs.String("peer-pub", "", "path to target PeerPublic JSON")
	ownerKeyPath := fs.String("owner-key", "", "path to 0600 owner Ed25519 seed file")
	udpAddr := fs.String("udp", "", "direct UDP target host:port")
	relayURL := fs.String("relay", "", "1-hop blind WSS relay URL")
	hop1URL := fs.String("hop1", "", "2-hop blind relay hop 1 URL")
	hop2URL := fs.String("hop2", "", "2-hop blind relay hop 2 URL")
	slotInHex := fs.String("slot-in", "", "32-byte hex receive slot")
	slotOutHex := fs.String("slot-out", "", "32-byte hex send slot")
	torProxy := fs.String("tor-socks5", "", "Tier 2 Tor SOCKS5 proxy addr")
	onionAddr := fs.String("onion", "", "Tier 2 Tor v3 .onion:port target")
	sessionID := fs.String("session", "p2p-sess-1", "session id")
	promptText := fs.String("prompt", "", "owner prompt text")
	if err := fs.Parse(args); err != nil {
		return err
	}

	localID, err := p2pcrypto.LoadIdentity(*idPath)
	if err != nil {
		return err
	}
	peerPub, err := loadCLIPeerPub(*peerPubPath)
	if err != nil {
		return err
	}
	info, err := os.Stat(*ownerKeyPath)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return p2pcrypto.ErrInsecureFileMode
	}
	seedRaw, err := os.ReadFile(*ownerKeyPath)
	if err != nil {
		return err
	}
	defer p2pcrypto.Zeroize(seedRaw)
	seedBytes, err := hex.DecodeString(strings.TrimSpace(string(seedRaw)))
	if err != nil || len(seedBytes) != ed25519.SeedSize {
		return errors.New("invalid owner Ed25519 seed")
	}
	ownerPriv := ed25519.NewKeyFromSeed(seedBytes)
	p2pcrypto.Zeroize(seedBytes)

	tier := p2pwire.ModeP2PPrivacyTier1
	var bearer FrameConn
	switch {
	case *udpAddr != "":
		intro, err := p2pcrypto.PairStaticIntroSecret(localID, peerPub)
		if err != nil {
			return err
		}
		udpEP, err := NewUDPPeerEndpoint("127.0.0.1:0", *udpAddr, "peer", intro)
		if err != nil {
			return err
		}
		defer func() { _ = udpEP.Close() }()
		bearer = udpEP
	case *hop1URL != "" && *hop2URL != "":
		slotIn, err := parseCLISlotHex(*slotInHex)
		if err != nil {
			return err
		}
		slotOut, err := parseCLISlotHex(*slotOutHex)
		if err != nil {
			return err
		}
		rc, err := DialRelay2Hop(*hop1URL, *hop2URL, nil, slotOut, slotIn)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		bearer = rc
	case *relayURL != "":
		slotIn, err := parseCLISlotHex(*slotInHex)
		if err != nil {
			return err
		}
		slotOut, err := parseCLISlotHex(*slotOutHex)
		if err != nil {
			return err
		}
		rc, err := DialRelay1Hop(*relayURL, nil, slotOut, slotIn)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		bearer = rc
	case *torProxy != "" && *onionAddr != "":
		tier = p2pwire.ModeP2PPrivacyTier2
		tc, err := DialSOCKS5(ctx, *torProxy, *onionAddr)
		if err != nil {
			return err
		}
		defer func() { _ = tc.Close() }()
		bearer = tc
	default:
		return errors.New("specify --udp, --relay, --hop1/--hop2, or --tor-socks5/--onion")
	}

	ep, err := DialSession(ctx, bearer, localID, peerPub, tier, nil)
	if err != nil {
		return err
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	reply, err := ep.SendPromptAndRecv(ctx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: *sessionID,
		TurnNonce: hex.EncodeToString(nonce[:]),
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   *promptText,
		Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, reply)
	return nil
}
