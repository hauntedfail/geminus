package chat

import (
	"fmt"
	"io"
	"strings"

	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

func isValidP2PMode(mode string) bool {
	switch mode {
	case "", "auto", "read-only", "accept-edits", "bypass", "manual":
		return true
	default:
		return false
	}
}

func p2pPromptLabel(cfg p2pConfig, tierLabel string) string {
	parts := make([]string, 0, 3)
	if cfg.peerName != "" {
		parts = append(parts, cfg.peerName)
	}
	if cfg.runtime != "" {
		parts = append(parts, cfg.runtime)
	}
	parts = append(parts, tierLabel)
	return strings.Join(parts, "/")
}

func formatP2PTuningSummary(cfg p2pConfig) string {
	mode := cfg.mode
	if mode == "" {
		mode = "auto"
	}
	model := cfg.model
	if model == "" {
		model = "default"
	}
	effort := cfg.effort
	if effort == "" {
		effort = "default"
	}
	return fmt.Sprintf("mode=%s model=%s effort=%s", mode, model, effort)
}

func buildP2PPromptEnvelope(cfg p2pConfig, sessionID, turnNonce, payload string, ts int64) p2pwire.PromptEnvelope {
	return p2pwire.PromptEnvelope{
		SessionID: sessionID,
		TurnNonce: turnNonce,
		Runtime:   cfg.runtime,
		CWD:       cfg.cwd,
		Tuning: p2pwire.Tuning{
			Model:  cfg.model,
			Effort: cfg.effort,
			Mode:   cfg.mode,
		},
		Payload:   payload,
		Timestamp: ts,
	}
}

// handleP2PSessionTuningCommand handles /runtime, /model, /effort, /mode, and /cwd
// in interactive P2P sessions. Returns handled=true if line matched one of these commands.
func handleP2PSessionTuningCommand(line string, cfg *p2pConfig, out, errw io.Writer) bool {
	cmd, arg, _ := strings.Cut(line, " ")
	arg = strings.TrimSpace(arg)
	switch cmd {
	case "/runtime", "/harness":
		if arg == "" {
			fmt.Fprintf(out, "p2p runtime: %s (change with: /runtime hermes|claude|codex)\n", cfg.runtime)
			return true
		}
		if strings.ContainsAny(arg, " \t/\\") {
			fmt.Fprintln(errw, "geminus: p2p: invalid runtime name")
			return true
		}
		cfg.runtime = strings.ToLower(arg)
		fmt.Fprintf(out, "p2p runtime set: %s\n", cfg.runtime)
		return true
	case "/model":
		if arg == "" {
			cur := cfg.model
			if cur == "" {
				cur = "default"
			}
			fmt.Fprintf(out, "p2p model: %s (set with: /model NAME or /model reset)\n", cur)
			return true
		}
		if strings.EqualFold(arg, "reset") || strings.EqualFold(arg, "default") || strings.EqualFold(arg, "none") {
			cfg.model = ""
			fmt.Fprintln(out, "p2p model reset to default")
			return true
		}
		cfg.model = arg
		fmt.Fprintf(out, "p2p model set: %s\n", cfg.model)
		return true
	case "/effort":
		if arg == "" {
			cur := cfg.effort
			if cur == "" {
				cur = "default"
			}
			fmt.Fprintf(out, "p2p effort: %s (set with: /effort low|medium|high|max|reset)\n", cur)
			return true
		}
		if strings.EqualFold(arg, "reset") || strings.EqualFold(arg, "default") || strings.EqualFold(arg, "none") {
			cfg.effort = ""
			fmt.Fprintln(out, "p2p effort reset to default")
			return true
		}
		cfg.effort = strings.ToLower(arg)
		fmt.Fprintf(out, "p2p effort set: %s\n", cfg.effort)
		return true
	case "/mode":
		if arg == "" {
			cur := cfg.mode
			if cur == "" {
				cur = "auto"
			}
			fmt.Fprintf(out, "p2p mode: %s (choices: auto, read-only, accept-edits, bypass, manual)\n", cur)
			return true
		}
		next := strings.ToLower(arg)
		if !isValidP2PMode(next) {
			fmt.Fprintln(errw, "geminus: p2p: invalid mode (choose: auto, read-only, accept-edits, bypass, manual)")
			return true
		}
		if next == "auto" {
			cfg.mode = ""
		} else {
			cfg.mode = next
		}
		fmt.Fprintf(out, "p2p mode set: %s\n", next)
		return true
	case "/cwd":
		if arg == "" {
			fmt.Fprintf(out, "p2p cwd: %s\n", cfg.cwd)
			return true
		}
		cfg.cwd = arg
		fmt.Fprintf(out, "p2p cwd set: %s\n", cfg.cwd)
		return true
	default:
		return false
	}
}
