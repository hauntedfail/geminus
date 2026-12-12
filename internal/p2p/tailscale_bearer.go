package p2p

import (
	"context"
	"fmt"
	"net"
	"os"
	"strings"

	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

const (
	tailscaleModeTSNet  = "tsnet"
	tailscaleModeSystem = "system"
	defaultTSAuthKeyEnv = "TS_AUTHKEY"
)

func init() {
	if err := RegisterTransport(tailscaleDriver{}); err != nil {
		panic(err)
	}
}

func resolveTailscaleMode(spec TransportSpec) string {
	m := strings.ToLower(strings.TrimSpace(spec.Mode))
	if m == "" {
		return tailscaleModeTSNet
	}
	return m
}

func resolveTailscaleAuthKey(spec TransportSpec) string {
	envName := strings.TrimSpace(spec.AuthKeyEnv)
	if envName == "" {
		envName = defaultTSAuthKeyEnv
	}
	return strings.TrimSpace(os.Getenv(envName))
}

type tailscaleDriver struct{}

func (tailscaleDriver) Name() string                { return "tailscale" }
func (tailscaleDriver) Tier() p2pwire.TransportMode { return p2pwire.ModeP2PPrivacyTier1 }

func (tailscaleDriver) Validate(spec TransportSpec, _ bool) error {
	mode := resolveTailscaleMode(spec)
	switch mode {
	case tailscaleModeTSNet, tailscaleModeSystem:
	default:
		return fmt.Errorf("%w: invalid tailscale mode %q (must be tsnet or system)", ErrInvalidTransport, spec.Mode)
	}
	addr := strings.TrimSpace(spec.Addr)
	if addr == "" {
		return fmt.Errorf("%w: tailscale requires addr (host:port or :port)", ErrInvalidTransport)
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return fmt.Errorf("%w: invalid tailscale addr %q: %v", ErrInvalidTransport, addr, err)
	}
	return nil
}

func (tailscaleDriver) Dial(ctx context.Context, spec TransportSpec, _ DialContext) (FrameConn, error) {
	switch resolveTailscaleMode(spec) {
	case tailscaleModeSystem:
		d := &net.Dialer{Timeout: wsDialTimeout}
		conn, err := d.DialContext(ctx, "tcp", strings.TrimSpace(spec.Addr))
		if err != nil {
			return nil, err
		}
		return WrapNamedStreamFrameConn(conn, "tailscale-system"), nil
	case tailscaleModeTSNet:
		return dialTailscaleTSNet(ctx, spec)
	default:
		return nil, fmt.Errorf("%w: unsupported tailscale mode %q", ErrInvalidTransport, spec.Mode)
	}
}

func (tailscaleDriver) Listen(ctx context.Context, spec TransportSpec, _ ListenContext) (Listener, error) {
	switch resolveTailscaleMode(spec) {
	case tailscaleModeSystem:
		ln, err := net.Listen("tcp", strings.TrimSpace(spec.Addr))
		if err != nil {
			return nil, err
		}
		return newNetStreamListener(ln, "tailscale-system"), nil
	case tailscaleModeTSNet:
		return listenTailscaleTSNet(ctx, spec)
	default:
		return nil, fmt.Errorf("%w: unsupported tailscale mode %q", ErrInvalidTransport, spec.Mode)
	}
}
