package chat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"sort"
	"strings"

	"github.com/SIDECHANNEL1/geminus/internal/p2p"
	"github.com/SIDECHANNEL1/geminus/internal/profile"
	"github.com/SIDECHANNEL1/geminus/internal/updates"
	"github.com/SIDECHANNEL1/geminus/internal/version"
)

const legacyHonchoDeprecationNotice = "⚠ [DEPRECATED] legacy Honcho transport is deprecated in v0.8.0-beta and scheduled for EOL in the next major release (v1.0.0). Default transport is P2P."

// defaultP2POTA implements p2pOTA for default P2P sessions (Tier 1) while
// keeping p2p_session.go free of internal/updates and net/http imports.
type defaultP2POTA struct {
	client *updates.Client
	exe    string
}

func newDefaultP2POTA() p2pOTA {
	client, err := newStandaloneUpdateClient(os.Getenv)
	if err != nil {
		return nil
	}
	exe, _ := updates.Executable()
	if exe != "" {
		updates.Sweep(exe)
	}
	return &defaultP2POTA{client: client, exe: exe}
}

func (o *defaultP2POTA) app(ctx context.Context) *App {
	return &App{
		ctx:     ctx,
		Updates: o.client,
		Exe:     o.exe,
	}
}

func (o *defaultP2POTA) Summary() string {
	a := o.app(context.Background())
	pin := a.pinnedVersion()
	if pin == "" {
		pin = "none"
	}
	auto := "off"
	if a.autoUpdateEnabled() {
		auto = "on"
	}
	return fmt.Sprintf("enabled (channel=%s pin=%s auto=%s)", a.activeChannel(), pin, auto)
}

func (o *defaultP2POTA) CheckNewer(ctx context.Context) (string, bool) {
	a := o.app(ctx)
	if a.pinnedVersion() != "" {
		return "", false
	}
	checkCtx, cancel := context.WithTimeout(ctx, noticeLimit)
	defer cancel()
	m, err := o.client.LatestForChannel(checkCtx, a.activeChannel())
	if err != nil || !updates.Newer(version.Version, m.Version) {
		return "", false
	}
	return m.Version, a.autoUpdateEnabled()
}

func (o *defaultP2POTA) RunCommand(ctx context.Context, arg string) (string, bool, error) {
	a := o.app(ctx)
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return a.updateWithPolicy(false)
	}
	sub, rest, _ := strings.Cut(arg, " ")
	sub, rest = strings.ToLower(strings.TrimSpace(sub)), strings.TrimSpace(rest)
	switch sub {
	case "status":
		return a.updateStatusLine(), false, nil
	case "versions", "list":
		return a.formatVersionsCatalog()
	case "channel":
		if rest == "" {
			return fmt.Sprintf("channel=%s (switch with: /update channel latest|beta)", a.activeChannel()), false, nil
		}
		return a.runUpdateRequest(updateRequest{channel: rest})
	case "pin":
		if rest == "" {
			return fmt.Sprintf("pin=%s (set with: /update pin X.Y.Z[-beta.N])", emptyAsNone(a.pinnedVersion())), false, nil
		}
		return a.runUpdateRequest(updateRequest{pin: rest})
	case "unpin":
		return a.runUpdateRequest(updateRequest{unpin: true})
	case "auto", "auto_update":
		if rest == "" {
			state := "off"
			if a.autoUpdateEnabled() {
				state = "on"
			}
			return fmt.Sprintf("auto_update: %s (%s)", state, a.autoUpdateSource()), false, nil
		}
		cfg := a.localConfig()
		if strings.EqualFold(rest, "default") || strings.EqualFold(rest, "none") {
			cfg.AutoUpdate = nil
		} else {
			on, err := parseBoolToggle(rest)
			if err != nil {
				return "", false, errors.New("usage: /update auto on|off")
			}
			cfg.AutoUpdate = &on
		}
		if err := a.setLocalConfig(cfg); err != nil {
			return "", false, err
		}
		state := "off"
		if a.autoUpdateEnabled() {
			state = "on"
		}
		return fmt.Sprintf("auto_update: %s (saved locally)", state), false, nil
	default:
		return "", false, errors.New("usage: /update [status|channel latest|beta|pin VERSION|unpin|versions|auto on|off]")
	}
}

// runDefaultP2PSession executes a single default-P2P session for targetName
// (which must have a local P2P route). When the user switches peers via
// /persona, nextPeer is returned non-empty so the caller's unified router can
// connect to the new peer over P2P or fall back cleanly to legacy Honcho.
func runDefaultP2PSession(
	ctx context.Context,
	req request,
	cfg profile.LocalConfig,
	home string,
	targetName string,
	harnessOverride string,
	cwdOverride string,
	in io.Reader,
	sharedLines <-chan string,
	out, errw io.Writer,
) (code int, nextPeer string) {
	peer, ok := cfg.ResolveP2PPeerIn(targetName, home)
	if !ok {
		return 1, ""
	}
	knownPeers := cfg.ListP2PPeers(home)
	sort.Strings(knownPeers)

	saveUI := func(postHuman, clawd *bool) error {
		cur, lerr := profile.LoadLocalConfig()
		if lerr != nil {
			return lerr
		}
		if postHuman != nil {
			v := *postHuman
			cur.PostHuman = &v
		}
		if clawd != nil {
			v := *clawd
			cur.Clawd = &v
		}
		return profile.SaveLocalConfig(cur)
	}

	postHuman := cfg.PostHuman != nil && *cfg.PostHuman
	clawdOn := cfg.Clawd != nil && *cfg.Clawd
	if req.clawd {
		clawdOn = true
	} else if req.noClawd {
		clawdOn = false
	} else if raw := strings.TrimSpace(os.Getenv(clawdEnv)); raw != "" {
		if b, berr := parseBoolToggle(raw); berr == nil {
			clawdOn = b
		}
	}

	activeTransport, activeSpec, allTransports, terr := resolvePeerTransports(peer, req.transport)
	if terr != nil {
		fmt.Fprintf(errw, "geminus: p2p: %v\n", terr)
		return 1, ""
	}
	isTier2 := peer.Tier == 2 || peer.TorSOCKS5 != "" || peer.Onion != "" || (activeSpec != nil && (activeSpec.Tier == 2 || activeSpec.NormalizedDriver() == "tor"))
	var listPeersFn func(context.Context) []peerEntry
	if !isTier2 {
		listPeersFn = func(lctx context.Context) []peerEntry {
			curCfg, lerr := profile.LoadLocalConfig()
			if lerr != nil {
				curCfg = cfg
			}
			peers, _, _ := discoverUnifiedPeers(lctx, curCfg, home, true)
			return peers
		}
	}

	p2pCfg := p2pConfig{
		enabled:         true,
		peerName:        targetName,
		tier:            peer.Tier,
		identity:        peer.Identity,
		peerPub:         peer.PeerPub,
		ownerKey:        peer.OwnerKey,
		udpAddr:         peer.UDP,
		relayURL:        peer.Relay,
		hop1URL:         peer.Hop1,
		hop2URL:         peer.Hop2,
		slotIn:          peer.SlotIn,
		slotOut:         peer.SlotOut,
		torSOCKS5:       peer.TorSOCKS5,
		onionAddr:       peer.Onion,
		transportName:   activeTransport,
		transportSpec:   activeSpec,
		transports:      allTransports,
		storeDir:        peer.StoreDir,
		runtime:         peer.Runtime,
		cwd:             peer.CWD,
		model:           peer.Model,
		effort:          peer.Effort,
		mode:            peer.Mode,
		postHuman:       postHuman,
		clawd:           clawdOn,
		knownPeers:      knownPeers,
		listPeers:       listPeersFn,
		allowLegacyHint: !isTier2,
		saveUI:          saveUI,
		timeout:         p2pDefaultTimeout,
		turnTimeout:     p2pDefaultTurnTimeout,
		sharedLines:     sharedLines,
	}
	if peer.Cover != nil {
		p2pCfg.cover = *peer.Cover
	}
	if harnessOverride != "" {
		p2pCfg.runtime = harnessOverride
	}
	if p2pCfg.runtime == "" {
		p2pCfg.runtime = "hermes"
	}
	if cwdOverride != "" {
		p2pCfg.cwd = cwdOverride
	}
	if p2pCfg.cwd == "" {
		p2pCfg.cwd = "."
	}

	// Default P2P Tier 1 keeps OTA enabled unless --no-ota is passed;
	// Tier 2 (Tor) strictly disables OTA to preserve P-CERT Tier 2 isolation.
	var ota p2pOTA
	if !req.noOTA && !isTier2 {
		ota = newDefaultP2POTA()
	}
	return runP2PWithConfig(ctx, p2pCfg, ota, in, out, errw)
}

// runVerifyCommand runs `geminus verify`: proves the compiled P2P stack out of
// the box and prints local P2P route & OTA channel/pin readiness.
func runVerifyCommand(ctx context.Context, out, errw io.Writer) int {
	if err := p2p.RunSelfVerify(ctx, out); err != nil {
		fmt.Fprintf(errw, "geminus: verify: %v\n", sanitize(err.Error()))
		return 1
	}
	cfg, _ := profile.LoadLocalConfig()
	home, _ := profile.HermesHome()
	peers := cfg.ListP2PPeers(home)
	sort.Strings(peers)
	ch := cfg.Channel
	if ch == "" {
		if updates.IsBetaRelease(version.Version) {
			ch = updates.ChannelBeta
		} else {
			ch = updates.ChannelLatest
		}
	}
	pin := emptyAsNone(cfg.PinnedVersion)
	fmt.Fprintf(out, "Default transport: P2P (legacy Honcho deprecated; EOL in v1.0.0)\n")
	fmt.Fprintf(out, "Runtime:           %s (%s/%s)\n", version.Version, runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(out, "OTA config:        channel=%s pin=%s\n", ch, pin)
	if len(peers) == 0 {
		fmt.Fprintf(out, "Configured P2P peers: (none; add peers in %s/geminus.json or %s/p2p/routes/<peer>.json)\n", home, home)
	} else {
		fmt.Fprintf(out, "Configured P2P peers (%d): %s\n", len(peers), strings.Join(peers, ", "))
	}
	return 0
}
