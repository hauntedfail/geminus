package chat

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/profile"
	"github.com/SIDECHANNEL1/geminus/internal/updates"
	"github.com/SIDECHANNEL1/geminus/internal/version"
)

// updateRequest describes options for `geminus update` and `geminus channel`.
type updateRequest struct {
	channel  string // "", "latest", or "beta"
	pin      string // exact version to pin
	unpin    bool
	versions bool
	status   bool
	noUpdate bool
}

// localConfig returns the cached or freshly loaded local geminus.json config.
func (a *App) localConfig() profile.LocalConfig {
	if a.localCfgLoaded {
		return a.localCfg
	}
	cfg, err := profile.LoadLocalConfig()
	if err == nil {
		a.localCfg = cfg
	}
	a.localCfgLoaded = true
	return a.localCfg
}

func (a *App) setLocalConfig(cfg profile.LocalConfig) error {
	if err := profile.SaveLocalConfig(cfg); err != nil {
		return err
	}
	a.localCfg = cfg
	a.localCfgLoaded = true
	return nil
}

// activeChannel returns the effective OTA release channel ("latest" or "beta").
func (a *App) activeChannel() string {
	cfg := a.localConfig()
	if ch, ok := updates.ParseChannel(cfg.Channel); ok {
		return ch
	}
	if updates.IsBetaRelease(version.Version) {
		return updates.ChannelBeta
	}
	return updates.ChannelLatest
}

// pinnedVersion returns the configured exact version pin, or "" when unpinned.
func (a *App) pinnedVersion() string {
	cfg := a.localConfig()
	v := strings.TrimSpace(cfg.PinnedVersion)
	if v != "" && updates.IsRelease(v) {
		return v
	}
	return ""
}

// updateStatusLine summarizes version, channel, pin, and auto-update settings.
func (a *App) updateStatusLine() string {
	pin := a.pinnedVersion()
	if pin == "" {
		pin = "none"
	}
	auto := "off"
	if a.autoUpdateEnabled() {
		auto = "on"
	}
	return fmt.Sprintf("version=%s channel=%s pin=%s auto_update=%s (%s)",
		version.Version, a.activeChannel(), pin, auto, a.autoUpdateSource())
}

// updateWithPolicy resolves the target release according to channel & pin and
// installs it when appropriate. allowSwitch permits downgrades (e.g., returning
// from beta to latest or pinning to an earlier version).
func (a *App) updateWithPolicy(allowSwitch bool) (said string, installed bool, err error) {
	if a.Updates == nil {
		return "", false, errors.New("this geminus has no update server to ask")
	}
	ctx, cancel := context.WithTimeout(a.ctx, updateLimit)
	defer cancel()

	own := version.Version
	ch := a.activeChannel()
	pin := a.pinnedVersion()

	var m updates.Manifest
	if pin != "" {
		m, err = a.Updates.Manifest(ctx, pin)
		if err != nil {
			return "", false, err
		}
		if own == m.Version {
			return fmt.Sprintf("pinned at %s (channel: %s; unpin with: geminus update --unpin)", own, ch), false, nil
		}
	} else {
		m, err = a.Updates.LatestForChannel(ctx, ch)
		if err != nil {
			return "", false, err
		}
		switch {
		case own == m.Version:
			if ch != updates.ChannelLatest {
				return fmt.Sprintf("already the latest on %s (%s)", ch, own), false, nil
			}
			return "already the latest (" + own + ")", false, nil
		case !allowSwitch && !updates.Newer(own, m.Version):
			return fmt.Sprintf("no release is newer than this build (%s); the latest is %s", own, m.Version), false, nil
		}
	}

	target := updates.Target(runtime.GOOS, runtime.GOARCH)
	if _, listed := m.Files[target]; !listed {
		return "", false, fmt.Errorf("release %s has no program for %s", m.Version, target)
	}
	if a.Exe == "" {
		return "", false, errors.New("geminus cannot tell where its own program is")
	}
	err = updates.Replace(a.Exe, runtime.GOOS, func(w io.Writer) error { return a.Updates.Fetch(ctx, m, target, w) })
	if err != nil {
		return "", false, err
	}
	suffix := ""
	switch {
	case pin != "":
		suffix = " (pinned)"
	case ch != updates.ChannelLatest || allowSwitch:
		suffix = fmt.Sprintf(" (channel: %s)", ch)
	}
	return fmt.Sprintf("geminus %s → %s%s", own, m.Version, suffix), true, nil
}

// runUpdateRequest executes CLI or slash update/channel/pin operations.
func (a *App) runUpdateRequest(ur updateRequest) (said string, installed bool, err error) {
	if ur.status {
		return a.updateStatusLine(), false, nil
	}
	if ur.versions {
		return a.formatVersionsCatalog()
	}
	allowSwitch := false
	if ur.channel != "" {
		ch, ok := updates.ParseChannel(ur.channel)
		if !ok {
			return "", false, fmt.Errorf("unknown channel %q (use latest or beta)", ur.channel)
		}
		cfg := a.localConfig()
		cfg.Channel = ch
		if err := a.setLocalConfig(cfg); err != nil {
			return "", false, fmt.Errorf("save channel: %w", err)
		}
		if ur.noUpdate {
			return fmt.Sprintf("channel set to %s (pin: %s)", ch, emptyAsNone(a.pinnedVersion())), false, nil
		}
		allowSwitch = true
	}
	if ur.unpin {
		cfg := a.localConfig()
		cfg.PinnedVersion = ""
		if err := a.setLocalConfig(cfg); err != nil {
			return "", false, fmt.Errorf("clear pin: %w", err)
		}
		if ur.noUpdate {
			return fmt.Sprintf("version pin cleared (channel: %s)", a.activeChannel()), false, nil
		}
		allowSwitch = true
	}
	if ur.pin != "" {
		v := strings.TrimPrefix(strings.TrimSpace(ur.pin), "v")
		if !updates.IsRelease(v) {
			return "", false, fmt.Errorf("%q is not a release version: use X.Y.Z or X.Y.Z-beta.N", ur.pin)
		}
		if a.Updates == nil {
			return "", false, errors.New("this geminus has no update server to ask")
		}
		ctx, cancel := context.WithTimeout(a.ctx, updateLimit)
		_, err := a.Updates.Manifest(ctx, v)
		cancel()
		if err != nil {
			return "", false, fmt.Errorf("verify version %s on update server: %w", v, err)
		}
		cfg := a.localConfig()
		cfg.PinnedVersion = v
		if err := a.setLocalConfig(cfg); err != nil {
			return "", false, fmt.Errorf("save version pin: %w", err)
		}
		if ur.noUpdate {
			return fmt.Sprintf("pinned to %s (channel: %s)", v, a.activeChannel()), false, nil
		}
		allowSwitch = true
	}
	return a.updateWithPolicy(allowSwitch)
}

func (a *App) formatVersionsCatalog() (string, bool, error) {
	if a.Updates == nil {
		return "", false, errors.New("this geminus has no update server to ask")
	}
	ctx, cancel := context.WithTimeout(a.ctx, updateLimit)
	defer cancel()
	cat, err := a.Updates.Versions(ctx)
	if err != nil {
		return "", false, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "OTA channels (current=%s active=%s pin=%s)\n", version.Version, a.activeChannel(), emptyAsNone(a.pinnedVersion()))
	fmt.Fprintf(&b, "  latest: %s\n", emptyAsNone(cat.Channels[updates.ChannelLatest]))
	fmt.Fprintf(&b, "  beta:   %s\n", emptyAsNone(cat.Channels[updates.ChannelBeta]))
	if len(cat.Versions) == 0 {
		b.WriteString("Published versions: (none)")
		return b.String(), false, nil
	}
	b.WriteString("Published versions:\n")
	pin := a.pinnedVersion()
	for _, v := range cat.Versions {
		var marks []string
		if v == version.Version {
			marks = append(marks, "current")
		}
		if v == pin {
			marks = append(marks, "pinned")
		}
		if v == cat.Channels[updates.ChannelLatest] {
			marks = append(marks, "latest")
		}
		if v == cat.Channels[updates.ChannelBeta] {
			marks = append(marks, "beta")
		}
		if len(marks) > 0 {
			fmt.Fprintf(&b, "  - %s (%s)\n", v, strings.Join(marks, ", "))
		} else {
			fmt.Fprintf(&b, "  - %s\n", v)
		}
	}
	return strings.TrimRight(b.String(), "\n"), false, nil
}

func emptyAsNone(s string) string {
	if strings.TrimSpace(s) == "" {
		return "none"
	}
	return s
}

// newStandaloneUpdateClient builds an updates.Client using only geminise.json's
// group secret (no Honcho profile required), enabling OTA in P2P-only environments.
func newStandaloneUpdateClient(getenv func(string) string) (*updates.Client, error) {
	secret, err := profile.LoadUpdateSecret()
	if err != nil {
		return nil, err
	}
	return &updates.Client{
		Base:   updates.Base(getenv),
		Secret: secret,
		Key:    updates.ReleaseKey(),
		Now:    time.Now,
		Agent:  "geminus/" + version.Version,
		HTTP: &http.Client{
			Timeout: updateLimit,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}, nil
}

// parseUpdateArgs parses flags after `geminus update`.
func parseUpdateArgs(args []string) (updateRequest, bool) {
	var ur updateRequest
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--status":
			ur.status = true
		case "--versions":
			ur.versions = true
		case "--unpin":
			ur.unpin = true
		case "--no-update":
			ur.noUpdate = true
		case "--channel":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return ur, false
			}
			i++
			ch, ok := updates.ParseChannel(args[i])
			if !ok {
				return ur, false
			}
			ur.channel = ch
		case "--pin":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return ur, false
			}
			i++
			ur.pin = args[i]
		default:
			return ur, false
		}
	}
	if ur.pin != "" && ur.unpin {
		return ur, false
	}
	if (ur.status || ur.versions) && (ur.channel != "" || ur.pin != "" || ur.unpin) {
		return ur, false
	}
	return ur, true
}

// parseChannelArgs parses arguments after `geminus channel`.
func parseChannelArgs(args []string) (updateRequest, bool) {
	if len(args) == 0 {
		return updateRequest{status: true}, true
	}
	var ur updateRequest
	switch strings.ToLower(args[0]) {
	case "status":
		if len(args) != 1 {
			return ur, false
		}
		ur.status = true
		return ur, true
	case "versions", "list":
		if len(args) != 1 {
			return ur, false
		}
		ur.versions = true
		return ur, true
	case "unpin":
		ur.unpin = true
		args = args[1:]
	case "pin":
		if len(args) < 2 || strings.HasPrefix(args[1], "-") {
			return ur, false
		}
		ur.pin = args[1]
		args = args[2:]
	default:
		ch, ok := updates.ParseChannel(args[0])
		if !ok {
			return ur, false
		}
		ur.channel = ch
		args = args[1:]
	}
	for _, extra := range args {
		if extra == "--no-update" {
			ur.noUpdate = true
		} else {
			return ur, false
		}
	}
	return ur, true
}
