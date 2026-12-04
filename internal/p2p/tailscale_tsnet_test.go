//go:build !notsnet

package p2p

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"testing"
)

func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	orig := os.Stderr
	os.Stderr = w
	defer func() {
		os.Stderr = orig
		_ = w.Close()
		_ = r.Close()
	}()

	fn()

	if err := w.Close(); err != nil {
		t.Fatalf("close stderr pipe writer: %v", err)
	}
	os.Stderr = orig
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read captured stderr: %v", err)
	}
	return string(out)
}

func TestNewTailscaleServerUserLogfEmitsAuthMessagesToStderr(t *testing.T) {
	t.Setenv("TS_AUTHKEY", "")
	freshDir := t.TempDir()

	srv := newTailscaleServer(TransportSpec{
		Driver:   "tailscale",
		Mode:     "tsnet",
		Addr:     "peer-a:8653",
		StateDir: freshDir,
	}, "geminus-client")

	if srv.AuthKey != "" {
		t.Fatalf("expected empty AuthKey on no-auth-key config, got %q", srv.AuthKey)
	}
	if srv.Dir != freshDir {
		t.Fatalf("expected fresh state dir %q, got %q", freshDir, srv.Dir)
	}
	if srv.UserLogf == nil {
		t.Fatal("expected non-nil UserLogf")
	}

	got := captureStderr(t, func() {
		srv.UserLogf("To start this tsnet server, restart with TS_AUTHKEY set, or go to: %s", "https://login.tailscale.com/a/test123")
		srv.UserLogf("AuthLoop: state is NeedsLogin\n")
		if srv.Logf != nil {
			srv.Logf("verbose backend debug %d", 42)
		}
	})

	if !strings.Contains(got, "To start this tsnet server, restart with TS_AUTHKEY set, or go to: https://login.tailscale.com/a/test123\n") {
		t.Fatalf("stderr missing interactive auth message: %q", got)
	}
	if !strings.Contains(got, "AuthLoop: state is NeedsLogin\n") {
		t.Fatalf("stderr missing NeedsLogin message: %q", got)
	}
	if strings.Contains(got, "NeedsLogin\n\n") {
		t.Fatalf("stderr duplicated trailing newline: %q", got)
	}
	if strings.Contains(got, "verbose backend debug") {
		t.Fatalf("verbose backend Logf unexpectedly emitted to stderr: %q", got)
	}
}

func TestNewTailscaleServerUserLogfWithAuthKeyEmitsToStderr(t *testing.T) {
	t.Setenv("TEST_GEMINUS_TSNET_KEY", "tskey-auth-example")
	freshDir := t.TempDir()

	srv := newTailscaleServer(TransportSpec{
		Driver:     "tailscale",
		Mode:       "tsnet",
		Addr:       "peer-a:8653",
		StateDir:   freshDir,
		AuthKeyEnv: "TEST_GEMINUS_TSNET_KEY",
	}, "geminised-node")

	if srv.AuthKey != "tskey-auth-example" {
		t.Fatalf("expected AuthKey from env, got %q", srv.AuthKey)
	}
	if srv.UserLogf == nil {
		t.Fatal("expected non-nil UserLogf")
	}

	got := captureStderr(t, func() {
		srv.UserLogf("auth key expired; visit %s", "https://login.tailscale.com/a/reauth")
	})

	if !strings.Contains(got, "https://login.tailscale.com/a/reauth") {
		t.Fatalf("stderr missing auth message when AuthKey set: %q", got)
	}
}

type fakeTSNetTCPListener struct {
	gotNetwork string
	gotAddr    string
}

func (f *fakeTSNetTCPListener) Listen(network, addr string) (net.Listener, error) {
	f.gotNetwork = network
	f.gotAddr = addr
	return nil, nil
}

func TestResolveTSNetListenAddr(t *testing.T) {
	valid := []struct {
		name string
		in   string
		want string
	}{
		{name: "port_only", in: ":4433", want: ":4433"},
		{name: "port_only_trimmed", in: " :8653 ", want: ":8653"},
		{name: "ipv4_literal", in: "100.64.0.1:4433", want: "100.64.0.1:4433"},
		{name: "ipv6_literal", in: "[fd7a:115c:a1e0::1]:4433", want: "[fd7a:115c:a1e0::1]:4433"},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveTSNetListenAddr(tc.in)
			if err != nil {
				t.Fatalf("resolveTSNetListenAddr(%q) error = %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("resolveTSNetListenAddr(%q) = %q, want %q", tc.in, got, tc.want)
			}
			fake := &fakeTSNetTCPListener{}
			if _, err := listenTSNetOnServer(fake, tc.in); err != nil {
				t.Fatalf("listenTSNetOnServer(%q) error = %v", tc.in, err)
			}
			if fake.gotNetwork != "tcp" || fake.gotAddr != tc.want {
				t.Fatalf("Listen called with (%q, %q), want (\"tcp\", %q)", fake.gotNetwork, fake.gotAddr, tc.want)
			}
		})
	}

	invalid := []struct {
		name string
		in   string
	}{
		{name: "ts_hostname", in: "peer-a.ts.net:4433"},
		{name: "localhost_name", in: "localhost:4433"},
		{name: "missing_port", in: "100.64.0.1"},
		{name: "empty_port_only", in: ":"},
		{name: "empty_port_with_ip", in: "100.64.0.1:"},
		{name: "empty", in: ""},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := resolveTSNetListenAddr(tc.in); !errors.Is(err, ErrInvalidTransport) {
				t.Fatalf("resolveTSNetListenAddr(%q) = (%q, %v), want ErrInvalidTransport", tc.in, got, err)
			}
		})
	}
}

func TestListenTailscaleTSNetRejectsNonIPHostname(t *testing.T) {
	ctx := context.Background()
	_, err := listenTailscaleTSNet(ctx, TransportSpec{
		Driver:   "tailscale",
		Mode:     "tsnet",
		Addr:     "peer-a.ts.net:4433",
		StateDir: t.TempDir(),
	})
	if !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("expected ErrInvalidTransport for non-IP tsnet bind host, got %v", err)
	}
}
