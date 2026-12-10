//go:build !notsnet

package p2p

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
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

type fakeTSNetClientInstance struct {
	spec      TransportSpec
	ephemeral bool
	upErr     error
	upCalls   atomic.Int32
	dialCalls atomic.Int32
	closed    atomic.Bool
}

func (f *fakeTSNetClientInstance) Up(context.Context) error {
	f.upCalls.Add(1)
	return f.upErr
}

func (f *fakeTSNetClientInstance) Dial(context.Context, string, string) (net.Conn, error) {
	f.dialCalls.Add(1)
	c1, c2 := net.Pipe()
	_ = c2.Close()
	return c1, nil
}

func (f *fakeTSNetClientInstance) Close() error {
	f.closed.Store(true)
	return nil
}

func TestTSNetClientPoolReusesServerAcrossReconnectsAndClosesOnCleanup(t *testing.T) {
	_ = CloseTSNetClients()
	origFactory := newTSNetClientInstance
	t.Cleanup(func() {
		_ = CloseTSNetClients()
		newTSNetClientInstance = origFactory
	})

	var created []*fakeTSNetClientInstance
	newTSNetClientInstance = func(spec TransportSpec, defaultHostname string, ephemeral bool) tsnetClientInstance {
		inst := &fakeTSNetClientInstance{spec: spec, ephemeral: ephemeral}
		created = append(created, inst)
		return inst
	}

	stateDir := filepath.Join(t.TempDir(), "client-state")
	spec := TransportSpec{
		Driver:   "tailscale",
		Mode:     "tsnet",
		Hostname: "chrome-client",
		StateDir: stateDir,
		Addr:     "peer-a:8653",
	}

	ctx := context.Background()
	fc1, err := dialTailscaleTSNet(ctx, spec)
	if err != nil {
		t.Fatalf("first dial: %v", err)
	}
	if fc1.Kind() != "tailscale-tsnet" {
		t.Fatalf("fc1.Kind() = %q, want tailscale-tsnet", fc1.Kind())
	}
	_ = fc1.Close()

	if len(created) != 1 || created[0].closed.Load() {
		t.Fatalf("expected pooled tsnet instance to remain open after FrameConn.Close(), created=%d", len(created))
	}

	fc2, err := dialTailscaleTSNet(ctx, spec)
	if err != nil {
		t.Fatalf("second dial: %v", err)
	}
	_ = fc2.Close()

	if len(created) != 1 {
		t.Fatalf("expected 1 pooled tsnet instance across reconnects, got %d", len(created))
	}
	if created[0].upCalls.Load() != 1 {
		t.Fatalf("Up() called %d times, want 1", created[0].upCalls.Load())
	}
	if created[0].dialCalls.Load() != 2 {
		t.Fatalf("Dial() called %d times, want 2", created[0].dialCalls.Load())
	}

	if err := CloseTSNetClients(); err != nil {
		t.Fatalf("CloseTSNetClients: %v", err)
	}
	if !created[0].closed.Load() {
		t.Fatal("expected CloseTSNetClients to close pooled tsnet instance")
	}

	// Lock was released so another instance can acquire the same state_dir.
	fc3, err := dialTailscaleTSNet(ctx, spec)
	if err != nil {
		t.Fatalf("dial after CloseTSNetClients: %v", err)
	}
	_ = fc3.Close()
	if len(created) != 2 {
		t.Fatalf("expected fresh instance after CloseTSNetClients, got %d", len(created))
	}
}

func TestTSNetClientPoolEvictsEntryOnUpFailure(t *testing.T) {
	_ = CloseTSNetClients()
	origFactory := newTSNetClientInstance
	t.Cleanup(func() {
		_ = CloseTSNetClients()
		newTSNetClientInstance = origFactory
	})

	errBoom := errors.New("tsnet up failed")
	var attempt atomic.Int32
	var first, second *fakeTSNetClientInstance
	newTSNetClientInstance = func(spec TransportSpec, defaultHostname string, ephemeral bool) tsnetClientInstance {
		inst := &fakeTSNetClientInstance{spec: spec, ephemeral: ephemeral}
		if attempt.Add(1) == 1 {
			inst.upErr = errBoom
			first = inst
		} else {
			second = inst
		}
		return inst
	}

	spec := TransportSpec{
		Driver:   "tailscale",
		Mode:     "tsnet",
		Hostname: "retry-client",
		StateDir: filepath.Join(t.TempDir(), "state"),
		Addr:     "peer-a:8653",
	}

	ctx := context.Background()
	if _, err := dialTailscaleTSNet(ctx, spec); !errors.Is(err, errBoom) {
		t.Fatalf("first dial err = %v, want errBoom", err)
	}
	if first == nil || !first.closed.Load() {
		t.Fatal("expected failed Up instance to be closed and evicted")
	}

	fc, err := dialTailscaleTSNet(ctx, spec)
	if err != nil {
		t.Fatalf("second dial after evicted Up failure: %v", err)
	}
	_ = fc.Close()
	if second == nil || second.upCalls.Load() != 1 {
		t.Fatal("expected second dial to create and bring up a fresh instance")
	}
}

func TestTSNetStateDirLockConflictBehavior(t *testing.T) {
	_ = CloseTSNetClients()
	origFactory := newTSNetClientInstance
	t.Cleanup(func() {
		_ = CloseTSNetClients()
		newTSNetClientInstance = origFactory
	})

	stateDir := filepath.Join(t.TempDir(), "shared-state")
	lock, err := tryLockTSNetDir(stateDir)
	if err != nil {
		t.Fatalf("tryLockTSNetDir: %v", err)
	}
	defer func() { _ = lock.Release() }()

	// Listener must fail closed when state_dir is already locked.
	_, err = listenTailscaleTSNet(context.Background(), TransportSpec{
		Driver:   "tailscale",
		Mode:     "tsnet",
		Addr:     ":8653",
		StateDir: stateDir,
	})
	if !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("listener on locked state_dir err = %v, want ErrInvalidTransport", err)
	}

	// Client without auth key must fail closed with clear ErrInvalidTransport.
	t.Setenv("TEST_TSNET_CONFLICT_KEY", "")
	clientSpec := TransportSpec{
		Driver:     "tailscale",
		Mode:       "tsnet",
		Hostname:   "chrome",
		StateDir:   stateDir,
		AuthKeyEnv: "TEST_TSNET_CONFLICT_KEY",
		Addr:       "peer-a:8653",
	}
	if _, err := dialTailscaleTSNet(context.Background(), clientSpec); !errors.Is(err, ErrInvalidTransport) {
		t.Fatalf("client without auth key on locked state_dir err = %v, want ErrInvalidTransport", err)
	}

	// Client WITH auth key falls back to an isolated ephemeral temp dir and suffixed hostname.
	t.Setenv("TEST_TSNET_CONFLICT_KEY", "tskey-auth-ephemeral")
	var captured *fakeTSNetClientInstance
	newTSNetClientInstance = func(spec TransportSpec, defaultHostname string, ephemeral bool) tsnetClientInstance {
		inst := &fakeTSNetClientInstance{spec: spec, ephemeral: ephemeral}
		captured = inst
		return inst
	}

	fc, err := dialTailscaleTSNet(context.Background(), clientSpec)
	if err != nil {
		t.Fatalf("client with auth key on locked state_dir: %v", err)
	}
	_ = fc.Close()

	if captured == nil || !captured.ephemeral {
		t.Fatal("expected ephemeral fallback when state_dir is locked and auth key is set")
	}
	if captured.spec.StateDir == stateDir || captured.spec.StateDir == "" {
		t.Fatalf("expected isolated temp state_dir, got %q", captured.spec.StateDir)
	}
	if !strings.HasPrefix(captured.spec.Hostname, "chrome-") || captured.spec.Hostname == "chrome" {
		t.Fatalf("expected suffixed hostname starting with chrome-, got %q", captured.spec.Hostname)
	}
	if _, statErr := os.Stat(captured.spec.StateDir); statErr != nil {
		t.Fatalf("expected ephemeral dir %q to exist while pooled: %v", captured.spec.StateDir, statErr)
	}

	if err := CloseTSNetClients(); err != nil {
		t.Fatalf("CloseTSNetClients: %v", err)
	}
	if _, statErr := os.Stat(captured.spec.StateDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected ephemeral dir %q to be removed on cleanup, statErr=%v", captured.spec.StateDir, statErr)
	}
}

func TestSetTSNetUserLogSinkRoutesAndRestores(t *testing.T) {
	var routed []string
	restore := SetTSNetUserLogSink(func(msg string) {
		routed = append(routed, msg)
	})

	stderrOut := captureStderr(t, func() {
		tsnetUserLogf("Visit https://login.tailscale.com/a/xyz\n")
	})
	if stderrOut != "" {
		t.Fatalf("expected empty stderr while sink active, got %q", stderrOut)
	}
	if len(routed) != 1 || routed[0] != "Visit https://login.tailscale.com/a/xyz" {
		t.Fatalf("routed = %#v", routed)
	}

	restore()
	stderrRestored := captureStderr(t, func() {
		tsnetUserLogf("Restored stderr message")
	})
	if !strings.Contains(stderrRestored, "tsnet: Restored stderr message\n") {
		t.Fatalf("expected stderr after restore, got %q", stderrRestored)
	}
}
