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

func listenTailscaleTSNet(ctx context.Context, spec TransportSpec) (Listener, error) {
	srv := newTailscaleServer(spec, "geminised-node")
	if _, err := srv.Up(ctx); err != nil {
		_ = srv.Close()
		return nil, err
	}
	_, port, err := net.SplitHostPort(strings.TrimSpace(spec.Addr))
	if err != nil {
		_ = srv.Close()
		return nil, err
	}
	ln, err := srv.Listen("tcp", ":"+port)
	if err != nil {
		_ = srv.Close()
		return nil, err
	}
	return &tsnetStreamListener{
		netStreamListener: newNetStreamListener(ln, "tailscale-tsnet"),
		srv:               srv,
	}, nil
}
