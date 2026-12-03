package p2p

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
)

const (
	bridgeMaxLineBytes     = 4 << 20 // 4 MiB JSONL scanner cap
	bridgeMaxStderrBytes   = 8 << 10 // 8 KiB bounded stderr capture
	bridgeMaxReplayEntries = 10000
	bridgeStopTimeout      = 500 * time.Millisecond
	bridgeStderrDrainWait  = 100 * time.Millisecond
	bridgeCloseGrace       = 1 * time.Second
)

type bridgeReplayKey struct {
	targetPeer string
	sessionID  string
	turnNonce  string
}

type bridgeReplayGuard struct {
	max   int
	seen  map[bridgeReplayKey]struct{}
	order []bridgeReplayKey
}

func newBridgeReplayGuard(max int) *bridgeReplayGuard {
	if max < 1 {
		max = 1
	}
	return &bridgeReplayGuard{
		max:  max,
		seen: make(map[bridgeReplayKey]struct{}),
	}
}

func (g *bridgeReplayGuard) checkAndMark(targetPeer, sessionID, turnNonce string) bool {
	key := bridgeReplayKey{
		targetPeer: targetPeer,
		sessionID:  sessionID,
		turnNonce:  turnNonce,
	}
	if _, dup := g.seen[key]; dup {
		return false
	}
	g.seen[key] = struct{}{}
	g.order = append(g.order, key)
	if len(g.seen) > g.max {
		oldest := g.order[0]
		g.order = g.order[1:]
		delete(g.seen, oldest)
	}
	return true
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.max {
		rem := b.max - b.buf.Len()
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

// splitBridgeCmd parses a command string into argv without invoking a shell,
// supporting single quotes, double quotes, and backslash escapes.
func splitBridgeCmd(cmdline string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	hasToken := false

	for i := 0; i < len(cmdline); i++ {
		ch := cmdline[i]
		switch {
		case inSingle:
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
		case inDouble:
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' && i+1 < len(cmdline) && (cmdline[i+1] == '"' || cmdline[i+1] == '\\') {
				i++
				cur.WriteByte(cmdline[i])
			} else {
				cur.WriteByte(ch)
			}
		default:
			switch ch {
			case ' ', '\t', '\r', '\n':
				if hasToken {
					args = append(args, cur.String())
					cur.Reset()
					hasToken = false
				}
			case '\'':
				inSingle = true
				hasToken = true
			case '"':
				inDouble = true
				hasToken = true
			case '\\':
				if runtime.GOOS != "windows" && i+1 < len(cmdline) {
					i++
					cur.WriteByte(cmdline[i])
					hasToken = true
				} else {
					cur.WriteByte(ch)
					hasToken = true
				}
			default:
				cur.WriteByte(ch)
				hasToken = true
			}
		}
	}
	if inSingle || inDouble {
		return nil, errors.New("unterminated quote in --bridge-cmd")
	}
	if hasToken {
		args = append(args, cur.String())
	}
	if len(args) == 0 {
		return nil, errors.New("--bridge-cmd is empty")
	}
	return args, nil
}

// bridgeWorker manages a persistent JSON-lines stdio worker process (such as
// `python3 plugin/geminish/cli.py p2p-exec`) for `geminised node --bridge-cmd`.
type bridgeWorker struct {
	mu              sync.Mutex
	argv            []string
	localPeerPubHex string
	ownerPubHex     string
	replay          *bridgeReplayGuard
	ownedReplayDir  string

	cmd        *exec.Cmd
	stdin      io.WriteCloser
	stdoutR    *os.File
	stdoutOnce *sync.Once
	stderrR    *os.File
	stderrOnce *sync.Once
	stderrDone chan struct{}
	waitDone   chan error
	scanner    *bufio.Scanner
	stderr     *boundedBuffer
}

func validateBridgeHexPubKey(flagName, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	decoded, err := hex.DecodeString(trimmed)
	if err != nil || len(decoded) != ed25519.PublicKeySize {
		return "", fmt.Errorf("--bridge-cmd: %s must be a 64-char hex Ed25519 public key (got len=%d)", flagName, len(trimmed))
	}
	return strings.ToLower(trimmed), nil
}

func validateP2PExecFlagValues(argv []string, expectedLocalPubHex string) error {
	wantLocal := strings.ToLower(strings.TrimSpace(expectedLocalPubHex))
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		var flagName, val string
		switch {
		case arg == "--local-peer-pub" || arg == "--owner-pub":
			flagName = arg
			if i+1 >= len(argv) {
				return fmt.Errorf("--bridge-cmd: %s is missing a value", flagName)
			}
			val = argv[i+1]
			i++
		case strings.HasPrefix(arg, "--local-peer-pub="):
			flagName = "--local-peer-pub"
			val = strings.TrimPrefix(arg, "--local-peer-pub=")
		case strings.HasPrefix(arg, "--owner-pub="):
			flagName = "--owner-pub"
			val = strings.TrimPrefix(arg, "--owner-pub=")
		default:
			continue
		}
		norm, err := validateBridgeHexPubKey(flagName, val)
		if err != nil {
			return err
		}
		if flagName == "--local-peer-pub" && wantLocal != "" && norm != wantLocal {
			return fmt.Errorf("--bridge-cmd: --local-peer-pub does not match --identity signing public key")
		}
	}
	return nil
}

func newBridgeWorker(cmdline, localPeerPubHex, ownerPubHex, storeDir string) (*bridgeWorker, error) {
	argv, err := splitBridgeCmd(cmdline)
	if err != nil {
		return nil, err
	}
	if _, err := exec.LookPath(argv[0]); err != nil {
		return nil, fmt.Errorf("--bridge-cmd executable %q not found: %w", argv[0], err)
	}
	hasLocalPubFlag := false
	hasOwnerPubFlag := false
	hasReplayStateFlag := false
	isP2PExec := false
	for i, a := range argv {
		a = strings.ReplaceAll(a, "{local_peer_pub}", localPeerPubHex)
		a = strings.ReplaceAll(a, "{owner_pub}", ownerPubHex)
		argv[i] = a
		if a == "--local-peer-pub" || strings.HasPrefix(a, "--local-peer-pub=") {
			hasLocalPubFlag = true
		}
		if a == "--owner-pub" || strings.HasPrefix(a, "--owner-pub=") {
			hasOwnerPubFlag = true
		}
		if a == "--replay-state" || strings.HasPrefix(a, "--replay-state=") {
			hasReplayStateFlag = true
		}
		if a == "p2p-exec" || strings.HasSuffix(a, "p2p_bridge.py") {
			isP2PExec = true
		}
	}
	ownedReplayDir := ""
	if isP2PExec {
		if err := validateP2PExecFlagValues(argv, localPeerPubHex); err != nil {
			return nil, err
		}
		if !hasLocalPubFlag {
			argv = append(argv, "--local-peer-pub", localPeerPubHex)
		}
		if !hasOwnerPubFlag {
			argv = append(argv, "--owner-pub", ownerPubHex)
		}
		// Automatically wire a persistent --replay-state file across worker restarts
		// while preserving any caller-supplied --replay-state override (#19).
		if !hasReplayStateFlag {
			var replayPath string
			if strings.TrimSpace(storeDir) != "" {
				if err := os.MkdirAll(storeDir, p2pcrypto.IdentityDirMode); err != nil {
					return nil, fmt.Errorf("create bridge replay state dir: %w", err)
				}
				replayPath = filepath.Join(storeDir, "bridge-replay.jsonl")
			} else {
				dir, err := os.MkdirTemp("", "geminus-p2p-replay-*")
				if err != nil {
					return nil, fmt.Errorf("create bridge replay temp dir: %w", err)
				}
				if runtime.GOOS != "windows" {
					_ = os.Chmod(dir, p2pcrypto.IdentityDirMode)
				}
				ownedReplayDir = dir
				replayPath = filepath.Join(dir, "replay.jsonl")
			}
			argv = append(argv, "--replay-state", replayPath)
		}
	}
	return &bridgeWorker{
		argv:            argv,
		localPeerPubHex: localPeerPubHex,
		ownerPubHex:     ownerPubHex,
		replay:          newBridgeReplayGuard(bridgeMaxReplayEntries),
		ownedReplayDir:  ownedReplayDir,
	}, nil
}

func (w *bridgeWorker) ensureStartedLocked() error {
	if w.cmd != nil {
		return nil
	}
	cmd := exec.Command(w.argv[0], w.argv[1:]...)
	configureBridgeCmd(cmd)
	cmd.Env = append(
		os.Environ(),
		"GEMINUS_P2P_LOCAL_PEER_PUB="+w.localPeerPubHex,
		"GEMINUS_P2P_OWNER_PUB="+w.ownerPubHex,
		"PYTHONUNBUFFERED=1",
		"PYTHONUTF8=1",
		"PYTHONIOENCODING=utf-8",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("bridge stdin pipe: %w", err)
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("bridge stdout pipe: %w", err)
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		return fmt.Errorf("bridge stderr pipe: %w", err)
	}
	// Pass *os.File endpoints directly to cmd.Stdout and cmd.Stderr so cmd.Wait()
	// never blocks draining pipes inherited by detached grandchildren (#21).
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		return fmt.Errorf("start bridge worker %q: %w", w.argv[0], err)
	}
	_ = stdoutW.Close()
	_ = stderrW.Close()

	stderrBuf := &boundedBuffer{max: bridgeMaxStderrBytes}
	stderrOnce := &sync.Once{}
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		defer stderrOnce.Do(func() { _ = stderrR.Close() })
		_, _ = io.Copy(stderrBuf, stderrR)
	}()

	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	sc := bufio.NewScanner(stdoutR)
	sc.Buffer(make([]byte, 64<<10), bridgeMaxLineBytes)
	w.cmd = cmd
	w.stdin = stdin
	w.stdoutR = stdoutR
	w.stdoutOnce = &sync.Once{}
	w.stderrR = stderrR
	w.stderrOnce = stderrOnce
	w.stderrDone = stderrDone
	w.waitDone = waitDone
	w.scanner = sc
	w.stderr = stderrBuf
	return nil
}

func (w *bridgeWorker) stopLocked() {
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.stdoutOnce != nil && w.stdoutR != nil {
		w.stdoutOnce.Do(func() { _ = w.stdoutR.Close() })
	}
	w.stdoutR = nil
	w.stdoutOnce = nil
	if w.cmd != nil {
		killBridgeProcess(w.cmd)
		if w.waitDone != nil {
			select {
			case <-w.waitDone:
			case <-time.After(bridgeStopTimeout):
			}
			w.waitDone = nil
		}
		w.cmd = nil
	}
	if w.stderrDone != nil {
		select {
		case <-w.stderrDone:
		case <-time.After(bridgeStderrDrainWait):
			if w.stderrOnce != nil && w.stderrR != nil {
				w.stderrOnce.Do(func() { _ = w.stderrR.Close() })
			}
			select {
			case <-w.stderrDone:
			case <-time.After(bridgeStderrDrainWait):
			}
		}
		w.stderrDone = nil
	}
	if w.stderrOnce != nil && w.stderrR != nil {
		w.stderrOnce.Do(func() { _ = w.stderrR.Close() })
	}
	w.stderrR = nil
	w.stderrOnce = nil
	w.scanner = nil
}

// Execute sends one verified PromptEnvelope JSON line to the bridge worker,
// streams any delta events through emit, and returns the terminal output.
func (w *bridgeWorker) Execute(ctx context.Context, prompt p2pwire.PromptEnvelope, emit func(string)) (string, error) {
	return w.ExecuteInteractive(ctx, prompt, emit, nil)
}

// ExecuteInteractive sends one verified PromptEnvelope JSON line to the bridge
// worker, streams deltas through emit, forwards any mid-turn ask events to
// askOwner and writes the verified AnswerEnvelope back to bridge stdin.
func (w *bridgeWorker) ExecuteInteractive(ctx context.Context, prompt p2pwire.PromptEnvelope, emit func(string), askOwner AskCallback) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return "", err
	}
	if prompt.TurnNonce != "" {
		target := prompt.TargetPeerPub
		if target == "" {
			target = w.localPeerPubHex
		}
		if !w.replay.checkAndMark(target, prompt.SessionID, prompt.TurnNonce) {
			return "", errors.New("replay rejected: duplicate turn_nonce for session")
		}
	}

	if err := w.ensureStartedLocked(); err != nil {
		return "", err
	}
	cmd := w.cmd
	stdoutR := w.stdoutR
	stdoutOnce := w.stdoutOnce
	stderrBuf := w.stderr
	stopCancel := context.AfterFunc(ctx, func() {
		killBridgeProcess(cmd)
		if stdoutOnce != nil && stdoutR != nil {
			stdoutOnce.Do(func() { _ = stdoutR.Close() })
		}
	})
	defer stopCancel()

	raw, err := json.Marshal(prompt)
	if err != nil {
		return "", fmt.Errorf("marshal prompt for bridge: %w", err)
	}
	raw = append(raw, '\n')
	if _, err := w.stdin.Write(raw); err != nil {
		w.stopLocked()
		stderrMsg := stderrBuf.String()
		if stderrMsg != "" {
			return "", fmt.Errorf("write prompt to bridge: %w (stderr: %s)", err, stderrMsg)
		}
		return "", fmt.Errorf("write prompt to bridge: %w", err)
	}

	var streamed strings.Builder
	for w.scanner.Scan() {
		line := strings.TrimSpace(w.scanner.Text())
		if line == "" {
			continue
		}
		var evt bridgeEvent
		if err := json.Unmarshal([]byte(line), &evt); err != nil {
			w.stopLocked()
			return "", fmt.Errorf("invalid bridge JSONL event: %w", err)
		}
		switch evt.Type {
		case "delta":
			if evt.Text != "" {
				streamed.WriteString(evt.Text)
				if emit != nil {
					emit(evt.Text)
				}
			}
		case "ask":
			askPayload := p2pwire.AskPayload{
				RequestID:     evt.RequestID,
				Kind:          evt.Kind,
				Tool:          evt.Tool,
				Question:      evt.Question,
				Detail:        evt.Detail,
				Choices:       evt.Choices,
				Questions:     evt.Questions,
				AllowFreeText: evt.AllowFreeText,
				Deadline:      evt.Deadline,
			}
			var ansEnv p2pwire.AnswerEnvelope
			if askOwner != nil {
				var aerr error
				ansEnv, aerr = askOwner(ctx, askPayload)
				if aerr != nil {
					w.stopLocked()
					return streamed.String(), aerr
				}
			}
			ansMsg, merr := json.Marshal(map[string]any{
				"type":     "answer",
				"envelope": ansEnv,
			})
			if merr != nil {
				w.stopLocked()
				return streamed.String(), fmt.Errorf("marshal answer for bridge: %w", merr)
			}
			ansMsg = append(ansMsg, '\n')
			if _, werr := w.stdin.Write(ansMsg); werr != nil {
				w.stopLocked()
				return streamed.String(), fmt.Errorf("write answer to bridge: %w", werr)
			}
		case "output":
			outText := evt.Output
			if outText == "" {
				outText = streamed.String()
			}
			if !evt.OK || evt.Error != "" || evt.ExitCode != 0 {
				msg := strings.TrimSpace(evt.Error)
				if msg == "" {
					msg = fmt.Sprintf("bridge worker failed (exit_code=%d)", evt.ExitCode)
				}
				return outText, errors.New(msg)
			}
			return outText, nil
		}
	}

	scanErr := w.scanner.Err()
	w.stopLocked()
	stderrMsg := stderrBuf.String()
	if ctx.Err() != nil {
		return streamed.String(), ctx.Err()
	}
	if scanErr != nil {
		return streamed.String(), fmt.Errorf("read bridge stdout: %w", scanErr)
	}
	if stderrMsg != "" {
		return streamed.String(), fmt.Errorf("bridge worker exited without output (stderr: %s)", stderrMsg)
	}
	return streamed.String(), errors.New("bridge worker exited without terminal output event")
}

// Close shuts down the bridge worker cleanly.
func (w *bridgeWorker) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	var waitErr error
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.cmd != nil && w.waitDone != nil {
		select {
		case waitErr = <-w.waitDone:
			w.waitDone = nil
			w.cmd = nil
		case <-time.After(bridgeCloseGrace):
			w.stopLocked()
		}
	}
	if w.cmd != nil || w.stdoutR != nil || w.stderrR != nil || w.stderrDone != nil {
		w.stopLocked()
	}
	if w.ownedReplayDir != "" {
		_ = os.RemoveAll(w.ownedReplayDir)
		w.ownedReplayDir = ""
	}
	return waitErr
}
