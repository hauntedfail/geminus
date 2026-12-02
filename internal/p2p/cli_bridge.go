package p2p

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"

	"github.com/hauntedfail/geminus/internal/p2pwire"
)

const (
	bridgeMaxLineBytes   = 4 << 20 // 4 MiB JSONL scanner cap
	bridgeMaxStderrBytes = 8 << 10 // 8 KiB bounded stderr capture
)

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

type bridgeEvent struct {
	Type     string `json:"type"`
	Kind     string `json:"kind"`
	Text     string `json:"text"`
	Output   string `json:"output"`
	Error    string `json:"error"`
	OK       bool   `json:"ok"`
	ExitCode int    `json:"exit_code"`
}

// bridgeWorker manages a persistent JSON-lines stdio worker process (such as
// `python3 plugin/geminish/cli.py p2p-exec`) for `geminised node --bridge-cmd`.
type bridgeWorker struct {
	mu              sync.Mutex
	argv            []string
	localPeerPubHex string
	ownerPubHex     string

	cmd     *exec.Cmd
	stdin   io.WriteCloser
	scanner *bufio.Scanner
	stderr  *boundedBuffer
}

func newBridgeWorker(cmdline, localPeerPubHex, ownerPubHex string) (*bridgeWorker, error) {
	argv, err := splitBridgeCmd(cmdline)
	if err != nil {
		return nil, err
	}
	hasLocalPubFlag := false
	hasOwnerPubFlag := false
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
		if a == "p2p-exec" || strings.HasSuffix(a, "p2p_bridge.py") {
			isP2PExec = true
		}
	}
	if isP2PExec {
		if !hasLocalPubFlag {
			argv = append(argv, "--local-peer-pub", localPeerPubHex)
		}
		if !hasOwnerPubFlag {
			argv = append(argv, "--owner-pub", ownerPubHex)
		}
	}
	return &bridgeWorker{
		argv:            argv,
		localPeerPubHex: localPeerPubHex,
		ownerPubHex:     ownerPubHex,
	}, nil
}

func (w *bridgeWorker) ensureStartedLocked() error {
	if w.cmd != nil {
		return nil
	}
	cmd := exec.Command(w.argv[0], w.argv[1:]...)
	cmd.Env = append(
		os.Environ(),
		"GEMINUS_P2P_LOCAL_PEER_PUB="+w.localPeerPubHex,
		"GEMINUS_P2P_OWNER_PUB="+w.ownerPubHex,
		"PYTHONUNBUFFERED=1",
	)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("bridge stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return fmt.Errorf("bridge stdout pipe: %w", err)
	}
	stderrBuf := &boundedBuffer{max: bridgeMaxStderrBytes}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return fmt.Errorf("start bridge worker %q: %w", w.argv[0], err)
	}
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), bridgeMaxLineBytes)
	w.cmd = cmd
	w.stdin = stdin
	w.scanner = sc
	w.stderr = stderrBuf
	return nil
}

func (w *bridgeWorker) stopLocked() {
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.cmd != nil {
		if w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
		_ = w.cmd.Wait()
		w.cmd = nil
	}
	w.scanner = nil
}

// Execute sends one verified PromptEnvelope JSON line to the bridge worker,
// streams any delta events through emit, and returns the terminal output.
func (w *bridgeWorker) Execute(ctx context.Context, prompt p2pwire.PromptEnvelope, emit func(string)) (string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if err := w.ensureStartedLocked(); err != nil {
		return "", err
	}
	proc := w.cmd.Process
	stopCancel := context.AfterFunc(ctx, func() {
		if proc != nil {
			_ = proc.Kill()
		}
	})
	defer stopCancel()

	raw, err := json.Marshal(prompt)
	if err != nil {
		return "", fmt.Errorf("marshal prompt for bridge: %w", err)
	}
	raw = append(raw, '\n')
	if _, err := w.stdin.Write(raw); err != nil {
		stderrMsg := w.stderr.String()
		w.stopLocked()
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
	stderrMsg := w.stderr.String()
	w.stopLocked()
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
	if w.stdin != nil {
		_ = w.stdin.Close()
		w.stdin = nil
	}
	if w.cmd != nil {
		err := w.cmd.Wait()
		w.cmd = nil
		w.scanner = nil
		return err
	}
	return nil
}
