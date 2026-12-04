//go:build !notsnet

package p2p

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"

	"tailscale.com/tsnet"
)

func tsnetAvailable() bool { return true }

func tsnetUserLogf(format string, args ...any) {
	if os.Stderr == nil {
		return
	}
	msg := fmt.Sprintf(format, args...)
	if msg == "" {
		return
	}
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	_, _ = fmt.Fprint(os.Stderr, "tsnet: "+msg)
}

// newTailscaleServer builds a tsnet.Server for a Tailscale transport spec.
// When spec.StateDir is empty, tsnet uses a process-wide default state directory,
// so multi-listener nodes with more than one tsnet listener must supply unique
// StateDir paths (enforced in ServeMultiListeners).
func newTailscaleServer(spec TransportSpec, defaultHostname string) *tsnet.Server {
	hostname := strings.TrimSpace(spec.Hostname)
	if hostname == "" {
		hostname = defaultHostname
	}
	return &tsnet.Server{
		Hostname:   hostname,
		Dir:        strings.TrimSpace(spec.StateDir),
		AuthKey:    resolveTailscaleAuthKey(spec),
		ControlURL: strings.TrimSpace(spec.ControlURL),
		Logf:       func(string, ...any) {},
		UserLogf:   tsnetUserLogf,
	}
}

type tsnetFrameConn struct {
	*SOCKS5FrameConn
	srv  *tsnet.Server
	once sync.Once
}

func (c *tsnetFrameConn) Close() error {
	var err error
	c.once.Do(func() {
		err = errors.Join(c.SOCKS5FrameConn.Close(), c.srv.Close())
	})
	return err
}

type tsnetStreamListener struct {
	*netStreamListener
	srv  *tsnet.Server
	once sync.Once
}

func (l *tsnetStreamListener) Close() error {
	var err error
	l.once.Do(func() {
		err = errors.Join(l.netStreamListener.Close(), l.srv.Close())
	})
	return err
}

func dialTailscaleTSNet(ctx context.Context, spec TransportSpec) (FrameConn, error) {
	srv := newTailscaleServer(spec, "geminus-client")
	if _, err := srv.Up(ctx); err != nil {
		_ = srv.Close()
		return nil, err
	}
	conn, err := srv.Dial(ctx, "tcp", strings.TrimSpace(spec.Addr))
	if err != nil {
		_ = srv.Close()
		return nil, err
	}
	return &tsnetFrameConn{
		SOCKS5FrameConn: WrapNamedStreamFrameConn(conn, "tailscale-tsnet"),
		srv:             srv,
	}, nil
}

type tsnetTCPListener interface {
	Listen(network, addr string) (net.Listener, error)
}

func resolveTSNetListenAddr(rawAddr string) (string, error) {
	addr := strings.TrimSpace(rawAddr)
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("%w: invalid tailscale tsnet listen addr %q: %v", ErrInvalidTransport, addr, err)
	}
	if strings.TrimSpace(port) == "" {
		return "", fmt.Errorf("%w: invalid tailscale tsnet listen addr %q: port is required", ErrInvalidTransport, addr)
	}
	if host == "" {
		return ":" + port, nil
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return "", fmt.Errorf("%w: tailscale tsnet listen addr %q only accepts port-only (:port) or IP-literal bind addresses (got non-IP host %q)", ErrInvalidTransport, addr, host)
	}
	return net.JoinHostPort(ip.String(), port), nil
}

func listenTSNetOnServer(srv tsnetTCPListener, rawAddr string) (net.Listener, error) {
	bindAddr, err := resolveTSNetListenAddr(rawAddr)
	if err != nil {
		return nil, err
	}
	return srv.Listen("tcp", bindAddr)
}

// listenTailscaleTSNet brings up an embedded tsnet server and listens on TCP.
// Bind address contract for spec.Addr:
//   - Port-only address (empty host, e.g. ":4433"): listens on ":"+port.
//   - IP-literal address (e.g. "100.64.0.1:4433" or "[fd7a:115c:a1e0::1]:4433"):
//     parsed via net.ParseIP and honored as net.JoinHostPort(ip.String(), port).
//   - Non-IP hostnames (e.g. "peer-a.ts.net:4433" or "localhost:4433"): rejected
//     with ErrInvalidTransport before starting tsnet.
func listenTailscaleTSNet(ctx context.Context, spec TransportSpec) (Listener, error) {
	if _, err := resolveTSNetListenAddr(spec.Addr); err != nil {
		return nil, err
	}
	srv := newTailscaleServer(spec, "geminised-node")
	if _, err := srv.Up(ctx); err != nil {
		_ = srv.Close()
		return nil, err
	}
	ln, err := listenTSNetOnServer(srv, spec.Addr)
	if err != nil {
		_ = srv.Close()
		return nil, err
	}
	return &tsnetStreamListener{
		netStreamListener: newNetStreamListener(ln, "tailscale-tsnet"),
		srv:               srv,
	}, nil
}
