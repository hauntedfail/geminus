//go:build !notsnet

package p2p

import (
	"io"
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
