package chat

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hauntedfail/geminus/internal/p2p"
	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
)

const (
	p2pDefaultTimeout     = 60 * time.Second
	p2pDefaultTurnTimeout = 30 * time.Minute
	p2pCoverInterval      = 500 * time.Millisecond
)

type p2pConfig struct {
	enabled         bool
	peerName        string
	tier            int
	identity        string
	peerPub         string
	ownerKey        string
	udpAddr         string
	relayURL        string
	hop1URL         string
	hop2URL         string
	slotIn          string
	slotOut         string
	torSOCKS5       string
	onionAddr       string
	transportName   string
	transportSpec   *p2p.TransportSpec
	transports      map[string]p2p.TransportSpec
	storeDir        string
	cover           bool
	runtime         string
	cwd             string
	model           string
	effort          string
	mode            string
	postHuman       bool
	clawd           bool
	knownPeers      []string
	listPeers       func(context.Context) []peerEntry
	allowLegacyHint bool
	saveUI          func(postHuman, clawd *bool) error
	timeout         time.Duration
	turnTimeout     time.Duration
	sharedLines     <-chan string
}

// p2pOTA is an optional callback bridge supplied only in default Tier 1 P2P
// sessions. Explicit `--p2p` privacy mode and Tier 2 Tor always pass nil so
// zero OTA or HTTP calls occur (IF-5 / IF-9).
type p2pOTA interface {
	Summary() string
	CheckNewer(ctx context.Context) (version string, auto bool)
	RunCommand(ctx context.Context, arg string) (output string, installed bool, err error)
}

type p2pStoredReply struct {
	Kind      string `json:"kind"`
	SessionID string `json:"session_id"`
	TurnNonce string `json:"turn_nonce"`
	Text      string `json:"text"`
	Timestamp int64  `json:"ts"`
}

// hasP2PFlag reports whether args enables fail-closed P2P Privacy chat mode.
func hasP2PFlag(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == "--p2p" || arg == "-p2p" || arg == "--p2p=true" || arg == "-p2p=true" {
			return true
		}
	}
	return false
}

func parseP2PConfig(args []string, errw io.Writer) (p2pConfig, error) {
	var cfg p2pConfig
	fs := flag.NewFlagSet("geminus --p2p", flag.ContinueOnError)
	fs.SetOutput(errw)
	fs.BoolVar(&cfg.enabled, "p2p", false, "enable fail-closed P2P Privacy mode (zero Honcho, zero OTA)")
	fs.IntVar(&cfg.tier, "p2p-tier", 1, "P-CERT privacy tier (1 or 2)")
	fs.StringVar(&cfg.identity, "p2p-identity", "", "path to local 0600 peer identity JSON")
	fs.StringVar(&cfg.peerPub, "p2p-peer-pub", "", "path to target peer PeerPublic JSON")
	fs.StringVar(&cfg.ownerKey, "p2p-owner-key", "", "path to 0600 owner Ed25519 seed file")
	fs.StringVar(&cfg.udpAddr, "p2p-udp", "", "Tier 1 direct UDP target host:port")
	fs.StringVar(&cfg.relayURL, "p2p-relay", "", "Tier 1 1-hop blind WSS relay URL")
	fs.StringVar(&cfg.hop1URL, "p2p-hop1", "", "Tier 1 2-hop blind relay hop 1 URL")
	fs.StringVar(&cfg.hop2URL, "p2p-hop2", "", "Tier 1 2-hop blind relay hop 2 URL")
	fs.StringVar(&cfg.slotIn, "p2p-slot-in", "", "32-byte hex receive slot for relay mode")
	fs.StringVar(&cfg.slotOut, "p2p-slot-out", "", "32-byte hex send slot for relay mode")
	fs.StringVar(&cfg.torSOCKS5, "p2p-tor-socks5", "", "Tier 2 Tor SOCKS5 proxy addr")
	fs.StringVar(&cfg.onionAddr, "p2p-onion", "", "Tier 2 Tor v3 .onion:port target")
	fs.StringVar(&cfg.storeDir, "p2p-store", "", "optional HKDF-encrypted local store directory")
	fs.BoolVar(&cfg.cover, "p2p-cover", false, "emit periodic encrypted cover ticks")
	fs.StringVar(&cfg.runtime, "p2p-runtime", "hermes", "remote agent runtime name")
	fs.StringVar(&cfg.cwd, "p2p-cwd", ".", "remote working directory")
	fs.StringVar(&cfg.model, "p2p-model", "", "remote agent model override")
	fs.StringVar(&cfg.effort, "p2p-effort", "", "remote agent reasoning effort override")
	fs.StringVar(&cfg.mode, "p2p-mode", "", "remote agent permission mode (auto|read-only|accept-edits|bypass|manual)")
	fs.DurationVar(&cfg.timeout, "p2p-timeout", p2pDefaultTimeout, "per-handshake deadline")
	fs.DurationVar(&cfg.turnTimeout, "p2p-turn-timeout", 0, "per-turn deadline (defaults to 30m, or --p2p-timeout when explicitly passed)")
	if err := fs.Parse(args); err != nil {
		return cfg, err
	}
	if fs.NArg() > 0 {
		return cfg, fmt.Errorf("unexpected positional arguments in --p2p mode: %s", strings.Join(fs.Args(), " "))
	}
	if cfg.turnTimeout == 0 {
		explicitTimeout := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "p2p-timeout" {
				explicitTimeout = true
			}
		})
		if explicitTimeout {
			cfg.turnTimeout = cfg.timeout
		} else {
			cfg.turnTimeout = p2pDefaultTurnTimeout
		}
	}
	return cfg, nil
}

func validateP2PConfig(cfg p2pConfig) (p2pwire.TransportMode, error) {
	if cfg.timeout <= 0 {
		return 0, errors.New("--p2p-timeout must be positive")
	}
	if cfg.turnTimeout < 0 {
		return 0, errors.New("--p2p-turn-timeout must be positive")
	}
	if !isValidP2PMode(strings.ToLower(strings.TrimSpace(cfg.mode))) {
		return 0, fmt.Errorf("invalid --p2p-mode %q: must be auto, read-only, accept-edits, bypass, or manual", cfg.mode)
	}
	switch cfg.tier {
	case 0, 1, 2:
	default:
		return 0, fmt.Errorf("invalid --p2p-tier %d: must be 1 or 2", cfg.tier)
	}
	_, tier, err := resolveP2PConfigSpec(cfg)
	if err != nil {
		return 0, err
	}
	if cfg.identity == "" || cfg.peerPub == "" || cfg.ownerKey == "" {
		return 0, errors.New("--p2p-identity, --p2p-peer-pub, and --p2p-owner-key are required")
	}
	return tier, nil
}

func randomP2PHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func p2pTierLabel(mode p2pwire.TransportMode) string {
	if mode == p2pwire.ModeP2PPrivacyTier2 {
		return "tier2"
	}
	return "tier1"
}

// runP2PChat runs geminus in fail-closed interactive P2P Privacy mode.
// It NEVER loads Honcho profiles, NEVER initializes honcho.Client, NEVER runs
// auto-updates/OTA, and NEVER makes third-party network calls (IF-5 / IF-9).
func runP2PChat(ctx context.Context, args []string, in io.Reader, out, errw io.Writer) int {
	cfg, err := parseP2PConfig(args, errw)
	if err != nil {
		return 2
	}
	code, _ := runP2PWithConfig(ctx, cfg, nil, in, out, errw)
	return code
}

func runP2PWithConfig(ctx context.Context, cfg p2pConfig, ota p2pOTA, in io.Reader, out, errw io.Writer) (int, string) {
	runCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	tier, err := validateP2PConfig(cfg)
	if err != nil {
		fmt.Fprintf(errw, "geminus: p2p: %v\n", err)
		return 1, ""
	}
	if tier == p2pwire.ModeP2PPrivacyTier2 {
		// Tier 2 (Tor) strictly forbids OTA / clearnet calls (IF-5 / IF-9).
		ota = nil
	}

	localID, err := p2pcrypto.LoadIdentity(cfg.identity)
	if err != nil {
		fmt.Fprintf(errw, "geminus: p2p: load identity: %v\n", err)
		return 1, ""
	}
	peerPub, err := p2p.LoadPeerPublic(cfg.peerPub)
	if err != nil {
		fmt.Fprintf(errw, "geminus: p2p: load peer pub: %v\n", err)
		return 1, ""
	}
	ownerPriv, err := p2p.LoadOwnerPrivateKey(cfg.ownerKey)
	if err != nil {
		fmt.Fprintf(errw, "geminus: p2p: load owner key: %v\n", err)
		return 1, ""
	}
	defer p2pcrypto.Zeroize(ownerPriv)

	var store *p2pwire.LocalStore
	if cfg.storeDir != "" {
		store, err = p2p.OpenDerivedLocalStore(cfg.storeDir, localID)
		if err != nil {
			fmt.Fprintf(errw, "geminus: p2p: open store: %v\n", err)
			return 1, ""
		}
	}

	hsCtx, hsCancel := context.WithTimeout(runCtx, cfg.timeout)
	bearer, err := dialP2PBearer(hsCtx, cfg, localID, peerPub)
	if err != nil {
		hsCancel()
		if cfg.allowLegacyHint && cfg.peerName != "" {
			fmt.Fprintf(errw, "geminus: p2p: dial bearer: %v (fail-closed; retry or run: geminus --legacy-honcho %s)\n", err, sanitize(cfg.peerName))
		} else {
			fmt.Fprintf(errw, "geminus: p2p: dial bearer: %v\n", err)
		}
		return 1, ""
	}
	activeEP := &epHolder{}
	defer func() {
		if activeEP.ep != nil && activeEP.ep.Bearer != nil {
			_ = activeEP.ep.Bearer.Close()
		} else {
			_ = bearer.Close()
		}
	}()

	ep, err := p2p.DialSession(hsCtx, bearer, localID, peerPub, tier, store)
	hsCancel()
	if err != nil {
		hint := ""
		if cfg.allowLegacyHint && cfg.peerName != "" {
			hint = fmt.Sprintf(" (fail-closed; retry or run: geminus --legacy-honcho %s)", sanitize(cfg.peerName))
		}
		if errors.Is(err, context.DeadlineExceeded) {
			fmt.Fprintf(errw, "geminus: p2p: handshake timed out after %s: %v%s\n", cfg.timeout, err, hint)
		} else {
			fmt.Fprintf(errw, "geminus: p2p: handshake failed: %v%s\n", err, hint)
		}
		return 1, ""
	}

	activeEP.ep = ep
	var coverWg sync.WaitGroup
	coverCtx, coverCancel := context.WithCancel(runCtx)
	if cfg.cover {
		coverWg.Add(1)
		go func() {
			defer coverWg.Done()
			ticker := time.NewTicker(p2pCoverInterval)
			defer ticker.Stop()
			for {
				select {
				case <-coverCtx.Done():
					return
				case <-ticker.C:
					tickCtx, tickCancel := context.WithTimeout(coverCtx, cfg.timeout)
					curEP := activeEP.current()
					if curEP == nil {
						tickCancel()
						return
					}
					err := curEP.SendEncrypted(tickCtx, p2pwire.StreamInteractive, p2pcrypto.FrameKindCover, nil)
					tickCancel()
					if err != nil {
						return
					}
				}
			}
		}()
	}
	defer func() {
		coverCancel()
		coverWg.Wait()
	}()

	if code, nextPeer, usedLive := runP2PLive(runCtx, activeEP, localID, peerPub, ownerPriv, cfg, tier, store, ota, in, out, errw); usedLive {
		return code, nextPeer
	}
	return runP2PLoop(runCtx, activeEP, localID, peerPub, ownerPriv, cfg, tier, store, ota, in, out, errw)
}

type epHolder struct {
	mu sync.RWMutex
	ep *p2p.Endpoint
}

func (h *epHolder) current() *p2p.Endpoint {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.ep
}

func (h *epHolder) set(ep *p2p.Endpoint) {
	h.mu.Lock()
	h.ep = ep
	h.mu.Unlock()
}

func runP2PLoop(
	ctx context.Context,
	holder *epHolder,
	localID *p2pcrypto.PeerIdentity,
	peerPub p2pcrypto.PeerPublic,
	ownerPriv ed25519.PrivateKey,
	cfg p2pConfig,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ota p2pOTA,
	in io.Reader,
	out, errw io.Writer,
) (int, string) {
	ep := holder.current()
	fp := ep.RemotePub.Fingerprint()
	peerShort := hex.EncodeToString(fp[:8])
	tierLabel := p2pTierLabel(tier)
	sessionID := "p2p-" + randomP2PHex(8)
	turns := 0
	ownerPub := ownerPriv.Public().(ed25519.PublicKey)
	proof := ep.SecurityProof(ownerPub)

	fmt.Fprintf(out, "geminus p2p connected (%s · %s · peer %s · session %s)\n", tierLabel, ep.Bearer.Kind(), peerShort, sessionID)
	fmt.Fprintln(out, proof.FormatBanner())

	var otaTicker *time.Ticker
	var otaTick <-chan time.Time
	lastNotified := ""
	if ota != nil {
		if newer, auto := ota.CheckNewer(ctx); newer != "" {
			lastNotified = newer
			if auto {
				if said, installed, err := ota.RunCommand(ctx, ""); err == nil && installed {
					fmt.Fprintf(out, "◆ auto-updated: %s (takes effect on next restart)\n", said)
				}
			} else {
				fmt.Fprintf(out, "◆ update available: %s (run /update)\n", newer)
			}
		}
		otaTicker = time.NewTicker(updateCheckEvery)
		defer otaTicker.Stop()
		otaTick = otaTicker.C
	}

	lines := cfg.sharedLines
	if lines == nil {
		lines = readLines(in)
	}
	interactive := isTerminal(in)
	turnTimeout := cfg.turnTimeout
	if turnTimeout <= 0 {
		turnTimeout = p2pDefaultTurnTimeout
	}
	for {
		if interactive {
			fmt.Fprintf(out, "p2p[%s] ❯ ", p2pPromptLabel(cfg, tierLabel))
		}
		var rawLine string
		var ok bool
		select {
		case <-ctx.Done():
			if interactive {
				fmt.Fprintln(out)
			}
			return 0, ""
		case <-otaTick:
			if ota != nil {
				if newer, auto := ota.CheckNewer(ctx); newer != "" && newer != lastNotified {
					lastNotified = newer
					if auto {
						if said, installed, err := ota.RunCommand(ctx, ""); err == nil && installed {
							fmt.Fprintf(out, "\n◆ auto-updated: %s (takes effect on next restart)\n", said)
						}
					} else {
						fmt.Fprintf(out, "\n◆ update available: %s (run /update)\n", newer)
					}
				}
			}
			continue
		case rawLine, ok = <-lines:
			if !ok {
				return 0, ""
			}
		}

		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		switch {
		case line == "/quit" || line == "/exit":
			fmt.Fprintln(out, "p2p session closed")
			return 0, ""
		case line == "/persona" || line == "/personas" || strings.HasPrefix(line, "/persona ") || strings.HasPrefix(line, "/personas "):
			if nextPeer, handled := handleP2PLinePersona(ctx, line, cfg, out); handled {
				if nextPeer != "" {
					return 0, nextPeer
				}
				continue
			}
		case line == "/proof":
			fmt.Fprintln(out, ep.SecurityProof(ownerPub).FormatDetailed())
			continue
		case line == "/status":
			storeState := "off"
			if store != nil {
				storeState = "encrypted (" + cfg.storeDir + ")"
			}
			otaState := "disabled"
			if ota != nil {
				otaState = ota.Summary()
			}
			fmt.Fprintf(out,
				"p2p status: mode=%s bearer=%s peer=%s session=%s runtime=%s %s cwd=%s turn_timeout=%s turns=%d cover=%t store=%s honcho=disabled ota=%s\n",
				tierLabel, ep.Bearer.Kind(), peerShort, sessionID, cfg.runtime, formatP2PTuningSummary(cfg), cfg.cwd, turnTimeout, turns, cfg.cover, storeState, otaState,
			)
			continue
		case line == "/update" || strings.HasPrefix(line, "/update "):
			if ota == nil {
				fmt.Fprintln(out, "p2p ota: disabled in strict privacy mode (use `geminus update` outside --p2p)")
				continue
			}
			arg := strings.TrimSpace(strings.TrimPrefix(line, "/update"))
			said, installed, err := ota.RunCommand(ctx, arg)
			if err != nil {
				fmt.Fprintf(errw, "geminus: update: %v\n", err)
				continue
			}
			fmt.Fprintln(out, "◆ "+said)
			if installed {
				fmt.Fprintln(out, "The new program runs the next time geminus starts.")
			}
			continue
		case line == "/help":
			fmt.Fprintln(out, "p2p commands: /persona [NAME], /transport [name], /proof, /status, /runtime [name], /model [name|reset], /effort [level|reset], /mode [auto|read-only|accept-edits|bypass|manual], /cwd [path], /update [status|channel|pin|unpin|versions|auto], /new [session-id], /quit, /help")
			continue
		case line == "/transport" || strings.HasPrefix(line, "/transport "):
			arg := strings.TrimSpace(strings.TrimPrefix(line, "/transport"))
			if arg == "" {
				names := sortedTransportNames(cfg.transports)
				fmt.Fprintf(out, "p2p transport: active=%s (%s) available=[%s]\n", cfg.transportName, ep.Bearer.Kind(), strings.Join(names, ", "))
				continue
			}
			newEP, newTier, serr := switchP2PTransport(ctx, ep, &cfg, arg, localID, peerPub, store)
			if serr != nil {
				fmt.Fprintf(errw, "geminus: p2p: transport switch failed: %v\n", serr)
				continue
			}
			ep = newEP
			holder.set(ep)
			tier = newTier
			tierLabel = p2pTierLabel(tier)
			fmt.Fprintf(out, "p2p transport switched: %s (%s · %s · session %s preserved)\n", cfg.transportName, tierLabel, ep.Bearer.Kind(), sessionID)
			fmt.Fprintln(out, ep.SecurityProof(ownerPub).FormatBanner())
			continue
		case line == "/new" || strings.HasPrefix(line, "/new "):
			arg := strings.TrimSpace(strings.TrimPrefix(line, "/new"))
			if arg == "" {
				sessionID = "p2p-" + randomP2PHex(8)
			} else if strings.ContainsAny(arg, `/\.. `) {
				fmt.Fprintln(errw, "geminus: p2p: invalid session id")
				continue
			} else {
				sessionID = arg
			}
			fmt.Fprintf(out, "new p2p session: %s\n", sessionID)
			continue
		}
		if handleP2PSessionTuningCommand(line, &cfg, out, errw) {
			continue
		}

		turnNonce := randomP2PHex(16)
		prompt := buildP2PPromptEnvelope(cfg, sessionID, turnNonce, line, time.Now().Unix())

		turnCtx, turnCancel := context.WithTimeout(ctx, turnTimeout)
		var streamed strings.Builder
		peerLabel := cfg.peerName
		if peerLabel == "" {
			peerLabel = peerShort
		}
		reply, err := ep.SendPromptAndRecvInteractive(turnCtx, ownerPriv, prompt, func(delta string) {
			streamed.WriteString(delta)
			fmt.Fprint(out, delta)
		}, func(askCtx context.Context, ask p2pwire.AskPayload) (string, error) {
			if streamed.Len() > 0 && !strings.HasSuffix(streamed.String(), "\n") {
				fmt.Fprintln(out)
			}
			decision, _ := promptAskInLineMode(askCtx, lines, out, peerLabel, ask)
			return decision, nil
		})
		turnCancel()
		if err != nil {
			if streamed.Len() > 0 && !strings.HasSuffix(streamed.String(), "\n") {
				fmt.Fprintln(out)
			}
			if errors.Is(err, context.DeadlineExceeded) {
				fmt.Fprintf(errw, "geminus: p2p: turn timed out after %s: %v\n", turnTimeout, err)
			} else {
				fmt.Fprintf(errw, "geminus: p2p: %v\n", err)
			}
			if errors.Is(err, p2pwire.ErrFailClosed) || ctx.Err() != nil {
				return 1, ""
			}
			continue
		}

		if streamed.Len() == 0 {
			fmt.Fprintln(out, reply)
		} else if streamed.String() == reply {
			if !strings.HasSuffix(reply, "\n") {
				fmt.Fprintln(out)
			}
		} else {
			if !strings.HasSuffix(streamed.String(), "\n") {
				fmt.Fprintln(out)
			}
			fmt.Fprintln(out, reply)
		}

		turns++
		if store != nil {
			if signed, sErr := p2pwire.SignPrompt(ownerPriv, ep.RemotePub.SignPub, prompt); sErr == nil {
				if aErr := store.Append(sessionID, signed); aErr != nil {
					fmt.Fprintf(errw, "geminus: p2p: store prompt: %v\n", aErr)
				}
			}
			if aErr := store.Append(sessionID, p2pStoredReply{
				Kind:      "output",
				SessionID: sessionID,
				TurnNonce: turnNonce,
				Text:      reply,
				Timestamp: time.Now().Unix(),
			}); aErr != nil {
				fmt.Fprintf(errw, "geminus: p2p: store reply: %v\n", aErr)
			}
		}
	}
}
