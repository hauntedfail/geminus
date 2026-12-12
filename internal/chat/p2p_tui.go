package chat

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"strings"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2p"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
	"github.com/SIDECHANNEL1/geminus/internal/version"
)

type p2pLiveAskReply struct {
	decision string
	err      error
}

// p2pLiveTurnEvent carries live streaming updates, mid-turn interactive asks,
// and completion from an in-flight P2P turn goroutine back onto the single-threaded TUI event loop.
type p2pLiveTurnEvent struct {
	turnID   uint64
	delta    string
	status   string
	ask      *p2pwire.AskPayload
	askReply chan p2pLiveAskReply
	done     bool
	output   string
	err      error
}

// startP2PLive opens the exact same full-screen alternate-screen console used
// by geminus's standard chat interface. Returns ok=false on piped/dumb/tiny
// streams so line mode and automated tests stay untouched.
func startP2PLive(
	parent context.Context,
	in io.Reader,
	out io.Writer,
	clawd bool,
) (lv *live, printer *Printer, lines <-chan string, cancelCtx context.Context, stop func(), ok bool) {
	inFile, isIn := in.(*os.File)
	outFile, isOut := out.(*os.File)
	if !isIn || !isOut || !isTerminal(inFile) || !isTerminal(outFile) || os.Getenv("TERM") == "dumb" {
		return nil, nil, nil, parent, func() {}, false
	}
	cols, rows := termSize(outFile)
	if cols < 30 || rows < 8 {
		return nil, nil, nil, parent, func() {}, false
	}
	restore, err := rawMode(inFile, outFile)
	if err != nil {
		return nil, nil, nil, parent, func() {}, false
	}
	color := os.Getenv("NO_COLOR") == ""
	ctx, cancel := context.WithCancel(parent)
	screen, mascot := opening(os.Getenv, color, time.Now(), rand.Uint32())
	if clawd {
		screen = nil
	}
	lv = newLiveWith(outFile, cols, rows, palette{On: color}, time.Now, screen, clawd)
	lv.banner = mascot
	lv.size = func() (int, int) { return termSize(outFile) }
	printer = newPrinter(lv, color)
	lineCh := make(chan string, 256)
	done := make(chan struct{})

	go func() {
		ticker := time.NewTicker(frameEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				lv.tick()
			case <-done:
				return
			}
		}
	}()
	if screen != nil {
		go func() {
			ticker := time.NewTicker(splashEvery)
			defer ticker.Stop()
			for {
				select {
				case <-ticker.C:
					if !lv.splashTick() {
						return
					}
				case <-done:
					return
				}
			}
		}()
	}
	ir := newInputReader(inFile)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		defer close(lineCh)
		var parser keyParser
		buf := make([]byte, 4096)
		for {
			select {
			case <-done:
				return
			default:
			}
			n, rerr := ir.Read(buf)
			select {
			case <-done:
				return
			default:
			}
			if n > 0 && lv.feed(parser.Feed(buf[:n]), lineCh) {
				cancel()
				return
			}
			if rerr != nil {
				return
			}
		}
	}()

	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		close(done)
		ir.Close()
		select {
		case <-readerDone:
		case <-time.After(250 * time.Millisecond):
		}
		lv.close()
		restore()
		cancel()
	}
	return lv, printer, lineCh, ctx, stop, true
}

// runP2PLive runs an interactive P2P session inside geminus's real full-screen
// TUI (alt-screen viewport, mascot/Clawd banner, Helix/standard prompt box,
// Markdown streaming, spinner, and interactive select menus).
// Returns (exitCode, switchPeer, true) when handled on a terminal, or
// (0, "", false) if stdin/stdout cannot host the full-screen console.
func runP2PLive(
	ctx context.Context,
	conn *p2pConnector,
	ownerPriv ed25519.PrivateKey,
	cfg p2pConfig,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ota p2pOTA,
	in io.Reader,
	out, errw io.Writer,
) (int, string, bool) {
	lv, pr, lines, runCtx, stop, ok := startP2PLive(ctx, in, out, cfg.clawd)
	if !ok {
		return 0, "", false
	}
	defer stop()
	restoreTSLog := p2p.SetTSNetUserLogSink(func(msg string) {
		pr.line(pr.dim("tsnet: " + sanitize(msg)))
	})
	defer restoreTSLog()
	return runP2PLiveLoop(runCtx, conn, ownerPriv, cfg, tier, store, ota, lv, pr, lines)
}

func runP2PLiveLoop(runCtx context.Context, conn *p2pConnector, ownerPriv ed25519.PrivateKey,
	cfg p2pConfig, tier p2pwire.TransportMode, store *p2pwire.LocalStore, ota p2pOTA,
	lv *live, pr *Printer, lines <-chan string,
) (int, string, bool) {
	ep := conn.Endpoint()
	fp := ep.RemotePub.Fingerprint()
	peerShort := hex.EncodeToString(fp[:8])
	tierLabel := p2pTierLabel(tier)
	sessionID := "p2p-" + randomP2PHex(8)
	ownerPub := ownerPriv.Public().(ed25519.PublicKey)
	proof := ep.SecurityProof(ownerPub)
	turnTimeout := cfg.turnTimeout
	if turnTimeout <= 0 {
		turnTimeout = p2pDefaultTurnTimeout
	}

	peerLabel := cfg.peerName
	if peerLabel == "" {
		peerLabel = peerShort
	}

	if lv.banner != nil {
		lv.mu.Lock()
		lv.banner.lines = []string{
			pr.bold("geminus") + pr.dim(" "+version.Version),
			pr.dim("P2P " + tierLabel + " · " + ep.Bearer.Kind() + " · honcho=bypassed"),
		}
		lv.draw()
		lv.mu.Unlock()
	} else if cfg.clawd {
		pr.line(pr.bold(clawdAppName) + pr.dim(" "+clawdDisplayVersion))
	} else {
		pr.line(pr.accent("◆ geminus") + pr.dim(" "+version.Version+" · P2P "+tierLabel+" · honcho=bypassed"))
	}
	if !cfg.clawd {
		pr.line(pr.dim(fmt.Sprintf("◆ P2P verified (%s) · %s · peer %s · honcho=bypassed · fail-closed",
			tierLabel, proof.CipherSuite, peerShort)))
	}

	turns := 0
	var activeTurn uint64
	var activeStart time.Time
	var activeCancel context.CancelFunc
	var activeMD *mdState
	var activeStreamed strings.Builder
	var queued []string
	var lastSeen = time.Now()
	newerVer := ""
	lastNotified := ""
	turnEvents := make(chan p2pLiveTurnEvent, 64)

	syncView := func() {
		waiting := 0
		running := false
		if activeTurn != 0 {
			waiting = 1 + len(queued)
			running = true
		}
		lv.set(view{
			persona:    peerLabel,
			local:      false,
			harness:    cfg.runtime,
			reported:   true,
			seen:       lastSeen,
			cwd:        oneLine(cfg.cwd),
			session:    oneLine(sessionID),
			model:      oneLine(cfg.model),
			effort:     oneLine(cfg.effort),
			mode:       oneLine(cfg.mode),
			waiting:    waiting,
			running:    running,
			since:      activeStart,
			slow:       slowAfter,
			update:     newerVer,
			postHuman:  cfg.postHuman,
			clawd:      cfg.clawd,
			uiSet:      true,
			showNode:   true,
			showModel:  true,
			showEffort: true,
			showMode:   true,
		})
	}

	echoUserLine := func(text string) {
		isCmd := isGeminusCommand(text) || text == "/reconnect" || text == "/transport" || text == "/transports" || strings.HasPrefix(text, "/transport ") || strings.HasPrefix(text, "/transports ")
		if !isCmd {
			prompt := text
			if strings.HasPrefix(prompt, "//") {
				prompt = prompt[1:]
			}
			lv.setPrompt(prompt)
		}
		pr.line("")
		if cfg.clawd {
			for i, ln := range strings.Split(text, "\n") {
				mark := "  "
				if i == 0 {
					mark = pr.bold("❯") + " "
				}
				pr.line(mark + sanitize(ln))
			}
			return
		}
		if !isCmd {
			pr.line(pr.dim("── ") + pr.accent("you") + pr.dim(" ────────────────────────────"))
		}
		for i, ln := range strings.Split(text, "\n") {
			mark := pr.dim("│ ")
			if i == 0 {
				mark = pr.accent("❯ ")
			}
			pr.line(mark + pr.bold(sanitize(ln)))
		}
	}

	startTurn := func(promptText string) {
		activeTurn++
		tid := activeTurn
		activeStart = time.Now()
		activeMD = &mdState{}
		activeStreamed.Reset()
		turnNonce := randomP2PHex(16)
		prompt := buildP2PPromptEnvelope(cfg, sessionID, turnNonce, promptText, time.Now().Unix())
		tctx, tcancel := context.WithTimeout(runCtx, turnTimeout)
		activeCancel = tcancel
		syncView()

		go func(id uint64, c context.Context, cancel context.CancelFunc, env p2pwire.PromptEnvelope) {
			defer cancel()
			reply, err := conn.SendTurn(c, ownerPriv, env, func(delta string) {
				if delta == "" {
					return
				}
				select {
				case turnEvents <- p2pLiveTurnEvent{turnID: id, delta: delta}:
				case <-runCtx.Done():
				}
			}, func(askCtx context.Context, ask p2pwire.AskPayload) (string, error) {
				askCopy := ask
				replyCh := make(chan p2pLiveAskReply, 1)
				select {
				case turnEvents <- p2pLiveTurnEvent{turnID: id, ask: &askCopy, askReply: replyCh}:
				case <-askCtx.Done():
					return "deny", askCtx.Err()
				case <-runCtx.Done():
					return "deny", runCtx.Err()
				}
				select {
				case ans := <-replyCh:
					return ans.decision, ans.err
				case <-askCtx.Done():
					return "deny", askCtx.Err()
				case <-runCtx.Done():
					return "deny", runCtx.Err()
				}
			}, func(status string) {
				if status == "" {
					return
				}
				select {
				case turnEvents <- p2pLiveTurnEvent{turnID: id, status: status}:
				case <-runCtx.Done():
				}
			})
			select {
			case turnEvents <- p2pLiveTurnEvent{turnID: id, done: true, output: reply, err: err}:
			case <-runCtx.Done():
			}
		}(tid, tctx, tcancel, prompt)
	}

	renderChunk := func(chunk string, final bool) string {
		if activeMD == nil {
			activeMD = &mdState{}
		}
		activeMD.buf += chunk
		cut := len(activeMD.buf)
		if !final {
			if idx := strings.LastIndex(activeMD.buf, "\n"); idx >= 0 {
				cut = idx + 1
			} else {
				return ""
			}
		}
		ready := activeMD.buf[:cut]
		activeMD.buf = activeMD.buf[cut:]
		return renderAgentMarkdown(ready, &activeMD.fence, pr.bold, pr.dim)
	}

	var otaTicker *time.Ticker
	var otaTick <-chan time.Time
	disableP2POTA(tier, &ota, &otaTicker, &otaTick)
	otaCh := make(chan string, 1)
	var otaChecks p2pOTAChecks
	defer otaChecks.Stop()
	if ota != nil {
		otaChecks.Start(runCtx, ota, otaCh)
		otaTicker = time.NewTicker(updateCheckEvery)
		defer otaTicker.Stop()
		otaTick = otaTicker.C
	}

	syncView()

	for {
		select {
		case <-runCtx.Done():
			if activeCancel != nil {
				activeCancel()
			}
			return 0, "", true

		case v := <-otaCh:
			if ota == nil {
				continue
			}
			if strings.HasPrefix(v, "auto:") {
				ver := strings.TrimPrefix(v, "auto:")
				newerVer = ver
				lastNotified = ver
				pr.line(pr.accent("◆ ") + fmt.Sprintf("auto-updated to %s (takes effect on next restart)", ver))
			} else if v != "" && v != lastNotified {
				newerVer = v
				lastNotified = v
			}
			syncView()

		case <-otaTick:
			otaChecks.Start(runCtx, ota, otaCh)

		case ev := <-turnEvents:
			if ev.turnID != activeTurn {
				continue
			}
			lastSeen = time.Now()
			if ev.ask != nil {
				if tail := renderChunk("", true); tail != "" {
					pr.write(tail)
					if !strings.HasSuffix(tail, "\n") {
						pr.line("")
					}
				}
				decision, _ := promptAskInLive(runCtx, lv, pr, peerLabel, *ev.ask)
				if ev.askReply != nil {
					select {
					case ev.askReply <- p2pLiveAskReply{decision: decision}:
					default:
					}
				}
				syncView()
				continue
			}
			if ev.status != "" {
				pr.line(pr.accent("◆ ") + sanitize(ev.status))
				syncView()
				continue
			}
			if !ev.done {
				activeStreamed.WriteString(ev.delta)
				if rendered := renderChunk(ev.delta, false); rendered != "" {
					pr.write(rendered)
				}
				continue
			}
			if ev.err != nil {
				if tail := renderChunk("", true); tail != "" {
					pr.write(tail)
					if !strings.HasSuffix(tail, "\n") {
						pr.line("")
					}
				}
				if errors.Is(ev.err, context.DeadlineExceeded) {
					pr.line(pr.fail(fmt.Sprintf("✗ p2p turn timed out after %s: %v", turnTimeout, ev.err)))
				} else {
					pr.line(pr.fail("✗ p2p: " + sanitize(ev.err.Error())))
				}
			} else {
				remaining := ""
				if activeStreamed.Len() == 0 && ev.output != "" {
					remaining = ev.output
				}
				if rendered := renderChunk(remaining, true); rendered != "" {
					pr.write(rendered)
					if !strings.HasSuffix(rendered, "\n") {
						pr.line("")
					}
				}
				turns++
			}
			activeTurn = 0
			activeCancel = nil
			activeMD = nil
			if len(queued) > 0 {
				next := queued[0]
				queued = queued[1:]
				startTurn(next)
			}
			syncView()

		case rawLine, ok := <-lines:
			if !ok {
				if activeCancel != nil {
					activeCancel()
				}
				return 0, "", true
			}
			line := strings.TrimSpace(rawLine)
			if line == "" || line == cancelled {
				continue
			}
			if line == "/quit" || line == "/exit" {
				if activeCancel != nil {
					activeCancel()
				}
				return 0, "", true
			}
			echoUserLine(line)

			if activeTurn != 0 && (line == "/reconnect" || strings.HasPrefix(line, "/reconnect ")) {
				pr.line(pr.fail("✗ finish or cancel the active turn before reconnecting"))
				continue
			}
			switchPeer, switchTransport, handled := handleP2PLiveCommand(
				runCtx, lv, pr, conn, ownerPub, &cfg, tierLabel, peerShort,
				&sessionID, store, ota, turnTimeout, turns, line,
			)
			if switchPeer != "" {
				if activeCancel != nil {
					activeCancel()
				}
				return 0, switchPeer, true
			}
			if switchTransport != "" {
				if activeTurn != 0 {
					pr.line(pr.fail("✗ finish or cancel the active turn before switching transport"))
					syncView()
					continue
				}
				newEP, serr := switchP2PSessionTransport(runCtx, conn, &cfg, switchTransport, &ota, &otaTicker, &otaTick, &otaChecks)
				if serr != nil {
					pr.line(pr.fail("✗ transport switch failed: " + sanitize(serr.Error())))
					syncView()
					continue
				}
				ep = newEP
				tier = conn.Tier()
				if ota == nil {
					newerVer = ""
				}
				tierLabel = p2pTierLabel(tier)
				pr.line(pr.accent("◆ ") + fmt.Sprintf("transport switched -> %s (%s · %s · session %s preserved)", cfg.transportName, tierLabel, ep.Bearer.Kind(), sessionID))
				pr.line(ep.SecurityProof(ownerPub).FormatBanner())
				syncView()
				continue
			}
			if handled {
				syncView()
				continue
			}

			promptText := line
			if strings.HasPrefix(promptText, "//") {
				promptText = promptText[1:]
			}
			if activeTurn != 0 {
				queued = append(queued, promptText)
				pr.line(pr.dim("queued (waiting for current turn to finish)"))
				syncView()
			} else {
				startTurn(promptText)
			}
		}
	}
}
