package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

// RunCLI executes the P2P Privacy CLI subcommands shared by `geminus p2p` and `geminised`.
func RunCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: p2p <keygen|owner-keygen|relay|node|dial|verify> [flags]")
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
	case "verify":
		err = RunSelfVerify(ctx, stdout)
	default:
		err = fmt.Errorf("unknown subcommand %q", args[0])
	}
	if err != nil {
		fmt.Fprintf(stderr, "p2p: %v\n", err)
		return 1
	}
	return 0
}

var defaultStreamIdleTimeout = 5 * time.Minute

func serveEndpointTurns(
	ctx context.Context,
	ep *Endpoint,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	serveLoop bool,
	idleTimeout time.Duration,
	turnTimeout time.Duration,
	onTurnTimeout func(),
	handler InteractiveTurnHandler,
) error {
	for {
		dec, err := ep.RecvEncryptedWithIdleTimeout(ctx, idleTimeout)
		if err != nil {
			if serveLoop && ctx.Err() != nil {
				return nil
			}
			return err
		}
		turnCtx := ctx
		var turnCancel context.CancelFunc
		var stopTurn func() bool
		if turnTimeout > 0 {
			turnCtx, turnCancel = context.WithTimeout(ctx, turnTimeout)
			if onTurnTimeout != nil {
				stopTurn = context.AfterFunc(turnCtx, onTurnTimeout)
			}
		}
		err = ep.serveDecodedTurnInteractive(turnCtx, dec, ownerPubs, p2pcrypto.DefaultCoalesceWindow, emitCover, nil, handler)
		if stopTurn != nil {
			stopTurn()
		}
		if turnCancel != nil {
			turnCancel()
		}
		if !serveLoop {
			return err
		}
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}
}

func runCLINode(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("node", flag.ContinueOnError)
	idPath := fs.String("identity", "", "path to local 0600 peer identity JSON")
	peerPubPath := fs.String("peer-pub", "", "path to allowlisted client PeerPublic JSON")
	ownerPubHex := fs.String("owner-pub", "", "owner Ed25519 public key (hex)")
	udpListen := fs.String("udp-listen", "", "direct UDP listen addr (e.g. 127.0.0.1:0)")
	tcpListen := fs.String("tcp-listen", "", "Tier 2 local hidden-service TCP stream listen addr (e.g. 127.0.0.1:0)")
	relayURL := fs.String("relay", "", "blind WSS relay URL")
	var listenSpecs multiStringFlag
	fs.Var(&listenSpecs, "listen", "repeatable pluggable transport listen spec (<driver>:k=v,... or JSON)")
	slotInHex := fs.String("slot-in", "", "32-byte hex receive slot for relay mode")
	slotOutHex := fs.String("slot-out", "", "32-byte hex send slot for relay mode")
	tierNum := fs.Int("tier", 1, "P-CERT privacy tier (1 or 2)")
	storeDir := fs.String("store-dir", "", "optional encrypted local store dir")
	echoCmd := fs.String("exec", "", "optional shell command to run per prompt (default: synthetic stream)")
	bridgeCmd := fs.String("bridge-cmd", "", "optional JSON-lines stdio bridge worker command (e.g. geminish p2p-exec)")
	emitCover := fs.Bool("cover", false, "emit constant-cadence cover ticks during turns")
	serveLoop := fs.Bool("serve", false, "keep accepting sequential turns/connections until stopped")
	connTimeout := fs.Duration("conn-timeout", 60*time.Second, "per-connection handshake deadline for stream/TCP node mode")
	turnTimeout := fs.Duration("turn-timeout", 0, "optional per-turn execution deadline for stream/TCP node mode (0 = unlimited)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *connTimeout <= 0 {
		return errors.New("--conn-timeout must be positive")
	}
	if *turnTimeout < 0 {
		return errors.New("--turn-timeout must be non-negative")
	}
	if *echoCmd != "" && *bridgeCmd != "" {
		return errors.New("--exec and --bridge-cmd are mutually exclusive")
	}
	var tier p2pwire.TransportMode
	var normalizedTCP string
	var parsedListeners []TransportSpec
	if len(listenSpecs) > 0 {
		if *udpListen != "" || *tcpListen != "" || *relayURL != "" {
			return errors.New("cannot combine --listen with legacy --udp-listen/--tcp-listen/--relay flags")
		}
		switch *tierNum {
		case 1:
			tier = p2pwire.ModeP2PPrivacyTier1
		case 2:
			tier = p2pwire.ModeP2PPrivacyTier2
		default:
			return fmt.Errorf("invalid --tier %d: must be 1 or 2", *tierNum)
		}
		for _, raw := range listenSpecs {
			spec, perr := ParseListenSpec(raw)
			if perr != nil {
				return perr
			}
			parsedListeners = append(parsedListeners, spec)
		}
	} else {
		var verr error
		tier, normalizedTCP, verr = validateNodeTierAndBearer(*tierNum, *udpListen, *tcpListen, *relayURL)
		if verr != nil {
			return verr
		}
	}

	localID, err := p2pcrypto.LoadIdentity(*idPath)
	if err != nil {
		return err
	}
	clientPub, err := LoadPeerPublic(*peerPubPath)
	if err != nil {
		return err
	}
	ownerPubBytes, err := hex.DecodeString(strings.TrimSpace(*ownerPubHex))
	if err != nil || len(ownerPubBytes) != ed25519.PublicKeySize {
		return errors.New("invalid --owner-pub hex")
	}

	var store *p2pwire.LocalStore
	if *storeDir != "" {
		store, err = OpenDerivedLocalStore(*storeDir, localID)
		if err != nil {
			return err
		}
	}

	var worker *bridgeWorkerPool
	if *bridgeCmd != "" {
		worker, err = newBridgeWorkerPool(*bridgeCmd, hex.EncodeToString(localID.SignPub), hex.EncodeToString(ownerPubBytes), *storeDir)
		if err != nil {
			return err
		}
		defer func() { _ = worker.Close() }()
	}

	handler := func(tctx context.Context, p p2pwire.PromptEnvelope, emit func(string), askOwner AskCallback) (string, error) {
		if worker != nil {
			return worker.ExecuteInteractive(tctx, p, emit, askOwner)
		}
		if *echoCmd != "" {
			cmd := exec.CommandContext(tctx, "/bin/sh", "-c", *echoCmd)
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
	}

	ownerPubs := []ed25519.PublicKey{ownerPubBytes}
	allowedPeers := []p2pcrypto.PeerPublic{clientPub}

	if len(parsedListeners) > 0 {
		return serveMultiListenersWithTimeouts(ctx, parsedListeners, localID, allowedPeers, tier, store, ownerPubs, *emitCover, *connTimeout, defaultStreamIdleTimeout, *turnTimeout, handler, stdout)
	}
	if *tcpListen != "" {
		return runCLITCPNodeWithTimeouts(ctx, normalizedTCP, localID, allowedPeers, tier, store, ownerPubs, *emitCover, *serveLoop, *connTimeout, defaultStreamIdleTimeout, *turnTimeout, handler, stdout)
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
		if *serveLoop {
			return serveSharedBearerSessionsInteractive(ctx, udpEP, localID, allowedPeers, tier, store, ownerPubs, *emitCover, newMsg1ReplayGuard(msg1ReplayCapacity), handler)
		}
		bearer = udpEP
	} else {
		slotIn, err := ParseSlotHex(*slotInHex)
		if err != nil {
			return err
		}
		slotOut, err := ParseSlotHex(*slotOutHex)
		if err != nil {
			return err
		}
		if *serveLoop {
			return runCLIRelayServeNodeInteractive(ctx, *relayURL, slotOut, slotIn, localID, allowedPeers, tier, store, ownerPubs, *emitCover, handler, stdout)
		}
		rc, err := DialRelay1HopContext(ctx, *relayURL, nil, slotOut, slotIn)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		fmt.Fprintf(stdout, "READY RELAY\n")
		bearer = rc
	}

	ep, err := AcceptSession(ctx, bearer, localID, allowedPeers, tier, store)
	if err != nil {
		return err
	}
	return serveEndpointTurns(ctx, ep, ownerPubs, *emitCover, *serveLoop, 0, 0, nil, handler)
}

func runCLITCPNode(
	ctx context.Context,
	tcpListen string,
	localID *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	serveLoop bool,
	connTimeout time.Duration,
	handler InteractiveTurnHandler,
	stdout io.Writer,
) error {
	return runCLITCPNodeWithTimeouts(ctx, tcpListen, localID, allowedPeers, tier, store, ownerPubs, emitCover, serveLoop, connTimeout, defaultStreamIdleTimeout, 0, handler, stdout)
}

func runCLITCPNodeWithTimeouts(
	ctx context.Context,
	tcpListen string,
	localID *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	serveLoop bool,
	connTimeout time.Duration,
	idleTimeout time.Duration,
	turnTimeout time.Duration,
	handler InteractiveTurnHandler,
	stdout io.Writer,
) error {
	ln, err := net.Listen("tcp", tcpListen)
	if err != nil {
		return err
	}
	defer func() { _ = ln.Close() }()
	// Verify the actual OS-bound socket address is loopback for Tier 2 (#11).
	if tier == p2pwire.ModeP2PPrivacyTier2 {
		if err := verifyLoopbackListener(ln); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "READY TCP %s\n", ln.Addr().String())

	handleConn := func(rawConn net.Conn, loop bool) error {
		defer func() { _ = rawConn.Close() }()
		// Interrupt blocked handshake/turn reads promptly on service ctx cancel (#17).
		stopConn := context.AfterFunc(ctx, func() { _ = rawConn.Close() })
		defer stopConn()

		hsCtx, hsCancel := context.WithTimeout(ctx, connTimeout)
		stopHS := context.AfterFunc(hsCtx, func() { _ = rawConn.Close() })
		ep, err := AcceptSession(hsCtx, WrapStreamFrameConn(rawConn), localID, allowedPeers, tier, store)
		stopHS()
		hsCancel()
		if err != nil {
			return err
		}
		effectiveIdle := time.Duration(0)
		if loop {
			effectiveIdle = idleTimeout
		}
		return serveEndpointTurns(ctx, ep, ownerPubs, emitCover, loop, effectiveIdle, turnTimeout, func() { _ = rawConn.Close() }, handler)
	}

	if !serveLoop {
		stopAccept := context.AfterFunc(ctx, func() { _ = ln.Close() })
		rawConn, err := ln.Accept()
		stopAccept()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return err
		}
		return handleConn(rawConn, false)
	}

	stopAccept := context.AfterFunc(ctx, func() { _ = ln.Close() })
	defer stopAccept()
	const maxConcurrentTCPConns = 32
	sem := make(chan struct{}, maxConcurrentTCPConns)
	var wg sync.WaitGroup
	defer wg.Wait()
	for {
		rawConn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		select {
		case sem <- struct{}{}:
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				defer func() { <-sem }()
				_ = handleConn(c, true)
			}(rawConn)
		default:
			// Shed excess connections cleanly under load rather than exhausting FDs.
			_ = rawConn.Close()
		}
		if ctx.Err() != nil {
			return nil
		}
	}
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
	timeout := fs.Duration("timeout", 60*time.Second, "deadline bounding handshake and turn completion")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *timeout <= 0 {
		return errors.New("--timeout must be positive")
	}
	bearerKind, err := validateDialBearerFlags(*udpAddr, *relayURL, *hop1URL, *hop2URL, *torProxy, *onionAddr)
	if err != nil {
		return err
	}

	localID, err := p2pcrypto.LoadIdentity(*idPath)
	if err != nil {
		return err
	}
	peerPub, err := LoadPeerPublic(*peerPubPath)
	if err != nil {
		return err
	}
	ownerPriv, err := LoadOwnerPrivateKey(*ownerKeyPath)
	if err != nil {
		return err
	}

	dialCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()

	tier := p2pwire.ModeP2PPrivacyTier1
	var bearer FrameConn
	switch bearerKind {
	case "udp":
		intro, err := p2pcrypto.PairStaticIntroSecret(localID, peerPub)
		if err != nil {
			return err
		}
		bindAddr := ":0"
		if host, _, splitErr := net.SplitHostPort(*udpAddr); splitErr == nil && IsLoopbackHost(host) {
			if host == "::1" {
				bindAddr = "[::1]:0"
			} else {
				bindAddr = "127.0.0.1:0"
			}
		}
		udpEP, err := NewUDPPeerEndpoint(bindAddr, *udpAddr, "peer", intro)
		if err != nil {
			return err
		}
		defer func() { _ = udpEP.Close() }()
		bearer = udpEP
	case "relay2":
		slotIn, err := ParseSlotHex(*slotInHex)
		if err != nil {
			return err
		}
		slotOut, err := ParseSlotHex(*slotOutHex)
		if err != nil {
			return err
		}
		rc, err := DialRelay2HopContext(dialCtx, *hop1URL, *hop2URL, nil, slotOut, slotIn)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		bearer = rc
	case "relay1":
		slotIn, err := ParseSlotHex(*slotInHex)
		if err != nil {
			return err
		}
		slotOut, err := ParseSlotHex(*slotOutHex)
		if err != nil {
			return err
		}
		rc, err := DialRelay1HopContext(dialCtx, *relayURL, nil, slotOut, slotIn)
		if err != nil {
			return err
		}
		defer func() { _ = rc.Close() }()
		bearer = rc
	case "tor":
		tier = p2pwire.ModeP2PPrivacyTier2
		tc, err := DialSOCKS5(dialCtx, *torProxy, *onionAddr)
		if err != nil {
			return err
		}
		defer func() { _ = tc.Close() }()
		bearer = tc
	default:
		return errors.New("specify --udp, --relay, --hop1/--hop2, or --tor-socks5/--onion")
	}

	ep, err := DialSession(dialCtx, bearer, localID, peerPub, tier, nil)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(dialCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("handshake timed out after %s: %w", *timeout, err)
		}
		return err
	}
	var nonce [16]byte
	_, _ = rand.Read(nonce[:])
	reply, err := ep.SendPromptAndRecv(dialCtx, ownerPriv, p2pwire.PromptEnvelope{
		SessionID: *sessionID,
		TurnNonce: hex.EncodeToString(nonce[:]),
		Runtime:   "hermes",
		CWD:       ".",
		Payload:   *promptText,
		Timestamp: time.Now().Unix(),
	}, nil)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(dialCtx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("turn timed out after %s: %w", *timeout, err)
		}
		return err
	}
	fmt.Fprintln(stdout, reply)
	return nil
}
