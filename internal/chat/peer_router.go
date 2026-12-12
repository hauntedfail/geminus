package chat

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/honcho"
	"github.com/SIDECHANNEL1/geminus/internal/profile"
	"github.com/SIDECHANNEL1/geminus/internal/version"
	"github.com/SIDECHANNEL1/geminus/internal/wire"
)

const unifiedDiscoveryTimeout = 5 * time.Second

// peerEntry describes a peer discovered across local P2P routes and/or Honcho.
type peerEntry struct {
	Name      string
	HasP2P    bool
	InHoncho  bool
	Local     bool
	Reported  bool
	Harnesses []wire.Harness
	Seen      time.Time
	Home      string
}

func isLegacyTransport(transport string) bool {
	t := strings.ToLower(strings.TrimSpace(transport))
	return t == "legacy-honcho" || t == "honcho"
}

// discoverUnifiedPeers returns the merged sorted list of peers from local P2P
// routes and (when includeHoncho is true and Honcho is configured/reachable)
// the Honcho workspace directory. It never fails if Honcho is absent or
// temporarily unreachable while local P2P peers exist.
func discoverUnifiedPeers(
	ctx context.Context,
	cfg profile.LocalConfig,
	home string,
	includeHoncho bool,
) (peers []peerEntry, honchoDefault string, workspace string) {
	byName := map[string]*peerEntry{}
	for _, name := range cfg.ListP2PPeers(home) {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		byName[name] = &peerEntry{Name: name, HasP2P: true}
	}

	if includeHoncho {
		if prof, err := profile.Load(); err == nil {
			workspace = prof.Workspace
			client, cerr := honcho.New(prof.BaseURL, prof.Workspace, prof.APIKey)
			if cerr == nil && prof.E2EEURL != "" {
				client, cerr = client.WithE2EE(prof.E2EEURL, prof.Secret)
			}
			if cerr == nil {
				dctx, cancel := context.WithTimeout(ctx, unifiedDiscoveryTimeout)
				hPeers, perr := client.Peers(dctx)
				cancel()
				if perr == nil {
					hAuth := wire.HumanAuth{
						Secret:         prof.Secret,
						Priv:           prof.HumanKey,
						Pub:            prof.HumanPubKey,
						Pubs:           prof.HumanPubKeys,
						RequireEd25519: prof.RequireEd25519,
					}
					for _, peer := range hPeers {
						if peer.ID == prof.Human {
							defs, _, _ := wire.OpenDefaultsWith(hAuth, prof.Human, peer.Metadata[wire.DefaultsKey])
							honchoDefault = strings.TrimSpace(defs.Persona)
							continue
						}
						if !prof.IsAgent(peer.ID) {
							continue
						}
						entry := byName[peer.ID]
						if entry == nil {
							entry = &peerEntry{Name: peer.ID}
							byName[peer.ID] = entry
						}
						entry.InHoncho = true
						entry.Local = peer.ID == prof.Local
						if card, ok := wire.ParseNodeCard(prof.Secret, peer.ID, peer.Metadata[wire.NodeKey]); ok {
							entry.Reported = true
							entry.Harnesses = card.Harnesses
							entry.Seen = time.Unix(card.TS, 0)
							entry.Home = card.CWD
						}
					}
				}
			}
		}
	}

	peers = make([]peerEntry, 0, len(byName))
	for _, e := range byName {
		peers = append(peers, *e)
	}
	sort.Slice(peers, func(i, j int) bool { return peers[i].Name < peers[j].Name })
	return peers, honchoDefault, workspace
}

func peerEntryDesc(e peerEntry, now time.Time) string {
	badge := "[Honcho]"
	if e.HasP2P {
		badge = "[P2P]"
	}
	if !e.InHoncho {
		return fmt.Sprintf("%-13s  P2P peer  %s", "REMOTE", badge)
	}
	loc := "REMOTE"
	if e.Local {
		loc = "THIS COMPUTER"
	}
	if !e.Reported {
		return fmt.Sprintf("%-13s  no bridge has reported from this computer  %s", loc, badge)
	}
	ids := make([]string, len(e.Harnesses))
	for i, h := range e.Harnesses {
		ids[i] = h.ID
	}
	hList := strings.Join(ids, " ")
	if hList == "" {
		hList = "no agent program found"
	}
	return fmt.Sprintf("%-13s  %s  (bridge seen %s)  %s", loc, hList, since(now.Sub(e.Seen)), badge)
}

func peerMenuItems(peers []peerEntry, current string, now time.Time) []menuItem {
	items := make([]menuItem, 0, len(peers))
	for _, e := range peers {
		items = append(items, menuItem{
			value:   e.Name,
			label:   e.Name,
			desc:    peerEntryDesc(e, now),
			current: e.Name == current,
		})
	}
	return items
}

func peerOptions(peers []peerEntry, now time.Time) []option {
	opts := make([]option, 0, len(peers))
	for _, e := range peers {
		opts = append(opts, option{key: e.Name, text: peerEntryDesc(e, now)})
	}
	return opts
}

func runUnifiedPersonaList(ctx context.Context, out, errw io.Writer) int {
	cfg, _ := profile.LoadLocalConfig()
	home, _ := profile.HermesHome()
	peers, _, ws := discoverUnifiedPeers(ctx, cfg, home, true)
	pr := newPrinter(out, isTerminal(out) && os.Getenv("NO_COLOR") == "")
	if len(peers) == 0 {
		fmt.Fprintln(errw, "geminus: no personas found (configure P2P peers in geminus.json or Honcho in honcho.json)")
		return 1
	}
	title := "Personas"
	if ws != "" {
		title = "Personas (P2P + Honcho workspace " + oneLine(ws) + ")"
	} else {
		title = "Personas (P2P)"
	}
	pr.line(pr.bold(title))
	pr.showOptions(peerOptions(peers, time.Now()))
	return 0
}

// pickUnifiedPeer prompts the user to select a peer from the unified P2P +
// Honcho peer list. On a terminal it opens geminus's full-screen select menu
// and cleanly releases the terminal (including its cancellable input reader)
// before returning. In line/piped mode it reads from sharedLines so subsequent
// lines stay intact for the chosen session.
func pickUnifiedPeer(
	ctx context.Context,
	peers []peerEntry,
	workspace string,
	cfg profile.LocalConfig,
	req request,
	in io.Reader,
	sharedLines <-chan string,
	out io.Writer,
) (string, bool) {
	if len(peers) == 0 {
		return "", false
	}
	now := time.Now()
	clawdOn := cfg.Clawd != nil && *cfg.Clawd
	if req.clawd {
		clawdOn = true
	} else if req.noClawd {
		clawdOn = false
	} else if raw := strings.TrimSpace(os.Getenv(clawdEnv)); raw != "" {
		if b, err := parseBoolToggle(raw); err == nil {
			clawdOn = b
		}
	}

	if lv, pr, _, runCtx, stop, ok := startP2PLive(ctx, in, out, clawdOn); ok {
		defer stop()
		subtitle := "P2P and legacy Honcho peers"
		if workspace != "" {
			subtitle = "P2P + Honcho workspace " + oneLine(workspace)
		}
		if lv.banner != nil {
			lv.mu.Lock()
			lv.banner.lines = []string{
				pr.bold("geminus") + pr.dim(" "+version.Version),
				pr.dim(subtitle),
			}
			lv.draw()
			lv.mu.Unlock()
		}
		picked, chosen := lv.selectOption(runCtx, menuConfig{
			title:             "Select peer",
			subtitle:          subtitle,
			searchPlaceholder: "Type to filter peers…",
			items:             peerMenuItems(peers, "", now),
		})
		if !chosen || strings.TrimSpace(picked) == "" {
			return "", false
		}
		return strings.TrimSpace(picked), true
	}

	// Non-TTY / piped line mode.
	pr := newPrinter(out, isTerminal(out) && os.Getenv("NO_COLOR") == "")
	title := "Personas"
	if workspace != "" {
		title = "Personas (P2P + Honcho workspace " + oneLine(workspace) + ")"
	}
	opts := peerOptions(peers, now)
	pr.line(pr.bold(title))
	pr.showOptions(opts)
	lines := sharedLines
	if lines == nil {
		lines = readLines(in)
	}
	echo := !isTerminal(in)
	for {
		pr.write("persona ❯ ")
		select {
		case <-ctx.Done():
			pr.line("")
			return "", false
		case raw, ok := <-lines:
			if !ok {
				pr.line("")
				return "", false
			}
			if echo {
				pr.write(raw + "\n")
			}
			typed := strings.TrimSpace(raw)
			if typed == "/quit" || typed == "/exit" {
				return "", false
			}
			if picked := match(opts, typed); picked != "" {
				return picked, true
			}
			if typed != "" {
				pr.line(pr.fail(fmt.Sprintf("✗ no persona %q here; type a number or a name from the list", typed)))
			}
		}
	}
}

func handleP2PLinePersona(ctx context.Context, line string, cfg p2pConfig, out io.Writer) (nextPeer string, handled bool) {
	_, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	if arg != "" {
		if arg == cfg.peerName {
			fmt.Fprintf(out, "already connected to %s\n", arg)
			return "", true
		}
		return arg, true
	}
	if cfg.listPeers != nil {
		peers := cfg.listPeers(ctx)
		now := time.Now()
		for i, p := range peers {
			mark := ""
			if p.Name == cfg.peerName {
				mark = " (current)"
			}
			fmt.Fprintf(out, "  %d  %-10s  %s%s\n", i+1, p.Name, peerEntryDesc(p, now), mark)
		}
		return "", true
	}
	if len(cfg.knownPeers) > 0 {
		for i, p := range cfg.knownPeers {
			mark := ""
			if p == cfg.peerName {
				mark = " (current)"
			}
			fmt.Fprintf(out, "  %d  %s%s\n", i+1, p, mark)
		}
		return "", true
	}
	fmt.Fprintf(out, "current peer: %s\n", cfg.peerName)
	return "", true
}

// runUnifiedSession coordinates normal geminus invocations across both P2P and
// legacy Honcho transports so every peer is reachable at startup and via
// /persona without breaking backward compatibility.
func runUnifiedSession(ctx context.Context, req request, in io.Reader, out, errw io.Writer) int {
	var sharedLines <-chan string
	if !isTerminal(in) {
		sharedLines = readLines(in)
	}

	targetName := strings.TrimSpace(req.persona)
	harnessOverride := req.harness
	cwdOverride := req.cwd
	resumeID := req.resume
	resumeLatest := req.latest

	for {
		cfg, _ := profile.LoadLocalConfig()
		home, _ := profile.HermesHome()
		useLegacyOnly := req.legacyHoncho || isLegacyTransport(cfg.Transport)

		if targetName == "" && resumeID == "" && !resumeLatest && !useLegacyOnly {
			if explicit := cfg.ExplicitDefaultP2PPeer(); explicit != "" {
				if _, ok := cfg.ResolveP2PPeerIn(explicit, home); ok {
					targetName = explicit
				}
			}
		}

		if targetName == "" && resumeID == "" && !resumeLatest && !useLegacyOnly {
			peers, honchoDefault, ws := discoverUnifiedPeers(ctx, cfg, home, true)
			switch {
			case honchoDefault != "":
				targetName = honchoDefault
			case len(peers) == 1:
				targetName = peers[0].Name
			case len(peers) > 1:
				picked, ok := pickUnifiedPeer(ctx, peers, ws, cfg, req, in, sharedLines, out)
				if !ok {
					return 0
				}
				targetName = picked
			}
		}

		if !useLegacyOnly && resumeID == "" && !resumeLatest && targetName != "" {
			if _, ok := cfg.ResolveP2PPeerIn(targetName, home); ok {
				code, nextPeer := runDefaultP2PSession(
					ctx, req, cfg, home, targetName, harnessOverride, cwdOverride,
					in, sharedLines, out, errw,
				)
				if nextPeer == "" {
					return code
				}
				targetName = nextPeer
				harnessOverride = ""
				cwdOverride = ""
				resumeID = ""
				resumeLatest = false
				continue
			}
		}

		honchoReq := req
		honchoReq.persona = targetName
		honchoReq.harness = harnessOverride
		honchoReq.cwd = cwdOverride
		honchoReq.resume = resumeID
		honchoReq.latest = resumeLatest
		code, nextPeer := runHonchoSession(ctx, honchoReq, !useLegacyOnly, in, sharedLines, out, errw)
		if nextPeer == "" {
			return code
		}
		targetName = nextPeer
		harnessOverride = ""
		cwdOverride = ""
		resumeID = ""
		resumeLatest = false
	}
}

func (a *App) hasP2PRoute(name string) bool {
	if !a.allowP2PSwitch {
		return false
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	cfg := a.localConfig()
	if isLegacyTransport(cfg.Transport) {
		return false
	}
	home, _ := profile.HermesHome()
	_, ok := cfg.ResolveP2PPeerIn(name, home)
	return ok
}

func (a *App) p2pPeerSet() map[string]bool {
	if !a.allowP2PSwitch {
		return nil
	}
	cfg := a.localConfig()
	if isLegacyTransport(cfg.Transport) {
		return nil
	}
	home, _ := profile.HermesHome()
	names := cfg.ListP2PPeers(home)
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}

