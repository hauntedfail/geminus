package e2e

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func buildGeminised(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "geminised")
	cmd := exec.Command("go", "build", "-o", bin, "../cmd/geminised")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build geminised failed: %v\n%s", err, out)
	}
	return bin
}

func randomSlotHex(t *testing.T) string {
	t.Helper()
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b[:])
}

func TestCompiledGeminisedDirectUDPAndTwoHopRelay(t *testing.T) {
	bin := buildGeminised(t)
	tmp := t.TempDir()

	ownerKey := filepath.Join(tmp, "owner.key")
	ownerPubOut, err := exec.Command(bin, "owner-keygen", "--out", ownerKey).CombinedOutput()
	if err != nil {
		t.Fatalf("owner-keygen: %v\n%s", err, ownerPubOut)
	}
	ownerPub := strings.TrimSpace(string(ownerPubOut))

	clientKey := filepath.Join(tmp, "client.key")
	clientPub := filepath.Join(tmp, "client.pub.json")
	if out, err := exec.Command(bin, "keygen", "--out", clientKey, "--pub", clientPub).CombinedOutput(); err != nil {
		t.Fatalf("keygen client: %v\n%s", err, out)
	}

	peerKey := filepath.Join(tmp, "peer.key")
	peerPub := filepath.Join(tmp, "peer.pub.json")
	if out, err := exec.Command(bin, "keygen", "--out", peerKey, "--pub", peerPub).CombinedOutput(); err != nil {
		t.Fatalf("keygen peer: %v\n%s", err, out)
	}

	// Verify 0600 permissions on all generated private key files on POSIX (IF-8 / #07).
	if runtime.GOOS != "windows" {
		for _, p := range []string{ownerKey, clientKey, peerKey} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("key %s mode = %o, want 0600", p, info.Mode().Perm())
			}
		}
	}

	// 1. Direct UDP P2P binary test + unauthenticated probe Silent Drop check.
	storeDir := filepath.Join(tmp, "store")
	nodeCmd := exec.Command(bin, "node",
		"--identity", peerKey,
		"--peer-pub", clientPub,
		"--owner-pub", ownerPub,
		"--udp-listen", "127.0.0.1:0",
		"--store-dir", storeDir,
		"--cover",
	)
	nodeStdout, err := nodeCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := nodeCmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nodeCmd.Process.Kill(); _ = nodeCmd.Wait() }()

	readyLine, err := bufio.NewReader(nodeStdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read node ready: %v", err)
	}
	fields := strings.Fields(readyLine)
	if len(fields) != 3 || fields[0] != "READY" || fields[1] != "UDP" {
		t.Fatalf("unexpected node ready line: %q", readyLine)
	}
	udpAddr := fields[2]

	// Probe the real compiled UDP binary with random garbage -> must return 0 bytes.
	raddr, err := net.ResolveUDPAddr("udp", udpAddr)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = pc.Close() }()
	for i := 0; i < 100; i++ {
		garbage := make([]byte, 48)
		_, _ = rand.Read(garbage)
		_, _ = pc.Write(garbage)
	}
	_ = pc.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	var rb [64]byte
	if n, err := pc.Read(rb[:]); err == nil && n > 0 {
		t.Fatalf("compiled geminised UDP node replied %d bytes to unauthenticated probe", n)
	}

	dialOut, err := exec.Command(bin, "dial",
		"--identity", clientKey,
		"--peer-pub", peerPub,
		"--owner-key", ownerKey,
		"--udp", udpAddr,
		"--session", "bin-udp-1",
		"--prompt", "LIVE_UDP_BINARY_CHECK",
	).CombinedOutput()
	if err != nil {
		t.Fatalf("geminised dial udp failed: %v\n%s", err, dialOut)
	}
	if !strings.Contains(string(dialOut), "ACK:bin-udp-1:LIVE_UDP_BINARY_CHECK") {
		t.Fatalf("unexpected udp dial output: %q", string(dialOut))
	}
	if err := nodeCmd.Wait(); err != nil {
		t.Fatalf("udp node exited with error: %v", err)
	}

	// 2. Real 2-Hop Blind Relay binary test.
	hop2Cmd := exec.Command(bin, "relay", "--listen", "127.0.0.1:0", "--path", "/v1/events")
	hop2Stdout, _ := hop2Cmd.StdoutPipe()
	if err := hop2Cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hop2Cmd.Process.Kill(); _ = hop2Cmd.Wait() }()
	hop2Ready, err := bufio.NewReader(hop2Stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	hop2Addr := strings.Fields(hop2Ready)[1]

	hop1Cmd := exec.Command(bin, "relay", "--listen", "127.0.0.1:0", "--path", "/v1/events", "--allow-hop-forward", "--allow-loopback-hop")
	hop1Stdout, _ := hop1Cmd.StdoutPipe()
	if err := hop1Cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hop1Cmd.Process.Kill(); _ = hop1Cmd.Wait() }()
	hop1Ready, err := bufio.NewReader(hop1Stdout).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	hop1Addr := strings.Fields(hop1Ready)[1]

	slotC2P := randomSlotHex(t)
	slotP2C := randomSlotHex(t)

	relayNode := exec.Command(bin, "node",
		"--identity", peerKey,
		"--peer-pub", clientPub,
		"--owner-pub", ownerPub,
		"--relay", "ws://"+hop2Addr+"/v1/events",
		"--slot-in", slotC2P,
		"--slot-out", slotP2C,
	)
	rnOut, _ := relayNode.StdoutPipe()
	if err := relayNode.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relayNode.Process.Kill(); _ = relayNode.Wait() }()
	if _, err := bufio.NewReader(rnOut).ReadString('\n'); err != nil {
		t.Fatal(err)
	}

	dial2Out, err := exec.Command(bin, "dial",
		"--identity", clientKey,
		"--peer-pub", peerPub,
		"--owner-key", ownerKey,
		"--hop1", "ws://"+hop1Addr+"/v1/events",
		"--hop2", "ws://"+hop2Addr+"/v1/events",
		"--slot-in", slotP2C,
		"--slot-out", slotC2P,
		"--session", "bin-2hop-1",
		"--prompt", "LIVE_TWO_HOP_BINARY_CHECK",
	).CombinedOutput()
	if err != nil {
		t.Fatalf("geminised dial 2-hop failed: %v\n%s", err, dial2Out)
	}
	if !strings.Contains(string(dial2Out), "ACK:bin-2hop-1:LIVE_TWO_HOP_BINARY_CHECK") {
		t.Fatalf("unexpected 2-hop dial output: %q", string(dial2Out))
	}
	if err := relayNode.Wait(); err != nil {
		t.Fatalf("2-hop node exited with error: %v", err)
	}
}

func TestCompiledGeminisedBridgeCmdAndTier2Guardrails(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	bin := buildGeminised(t)
	tmp := t.TempDir()

	ownerKey := filepath.Join(tmp, "owner.key")
	ownerPubOut, err := exec.Command(bin, "owner-keygen", "--out", ownerKey).CombinedOutput()
	if err != nil {
		t.Fatalf("owner-keygen: %v\n%s", err, ownerPubOut)
	}
	ownerPub := strings.TrimSpace(string(ownerPubOut))

	clientKey := filepath.Join(tmp, "client.key")
	clientPub := filepath.Join(tmp, "client.pub.json")
	if out, err := exec.Command(bin, "keygen", "--out", clientKey, "--pub", clientPub).CombinedOutput(); err != nil {
		t.Fatalf("keygen client: %v\n%s", err, out)
	}

	peerKey := filepath.Join(tmp, "peer.key")
	peerPub := filepath.Join(tmp, "peer.pub.json")
	peerPubHexOut, err := exec.Command(bin, "keygen", "--out", peerKey, "--pub", peerPub).CombinedOutput()
	if err != nil {
		t.Fatalf("keygen peer: %v\n%s", err, peerPubHexOut)
	}
	peerPubHex := strings.TrimSpace(string(peerPubHexOut))

	// A1 / #22: compiled geminised MUST reject --tier 2 --udp-listen with non-zero exit code.
	for _, tc := range []struct {
		name string
		args []string
	}{
		{
			name: "tier2-udp-listen",
			args: []string{"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub, "--tier", "2", "--udp-listen", "127.0.0.1:0"},
		},
		{
			name: "tier3-invalid",
			args: []string{"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub, "--tier", "3", "--udp-listen", "127.0.0.1:0"},
		},
		{
			name: "tier2-nonloopback-tcp",
			args: []string{"node", "--identity", peerKey, "--peer-pub", clientPub, "--owner-pub", ownerPub, "--tier", "2", "--tcp-listen", "0.0.0.0:0"},
		},
	} {
		out, err := exec.Command(bin, tc.args...).CombinedOutput()
		if err == nil {
			t.Fatalf("%s: expected non-zero exit, got success: %s", tc.name, out)
		}
	}

	// End-to-end Go -> Python test invoking plugin/geminish/p2p_bridge.serve_stdio.
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	wrapperPath := filepath.Join(tmp, "p2p_bridge_wrapper.py")
	wrapperSrc := strings.Join([]string{
		"import argparse, sys",
		"sys.path.insert(0, " + `"` + filepath.ToSlash(repoRoot) + `"` + ")",
		"from plugin.geminish import p2p_bridge",
		"def runner(req, emit):",
		"    emit('PY_VERIFIED:')",
		"    emit(req['session_id'] + ':')",
		"    emit(req['payload'])",
		"    return {'ok': True, 'exit_code': 0, 'output': 'PY_VERIFIED:' + req['session_id'] + ':' + req['payload']}",
		"p = argparse.ArgumentParser()",
		"p.add_argument('--local-peer-pub', required=True)",
		"p.add_argument('--owner-pub', action='append', required=True, dest='owner_pubs')",
		"a = p.parse_args()",
		"raise SystemExit(p2p_bridge.serve_stdio(a.local_peer_pub, a.owner_pubs, runner=runner))",
		"",
	}, "\n")
	if err := os.WriteFile(wrapperPath, []byte(wrapperSrc), 0o700); err != nil {
		t.Fatal(err)
	}

	bridgeCmdStr := "python3 " + wrapperPath + " --local-peer-pub " + peerPubHex + " --owner-pub " + ownerPub
	nodeCmd := exec.Command(bin, "node",
		"--identity", peerKey,
		"--peer-pub", clientPub,
		"--owner-pub", ownerPub,
		"--udp-listen", "127.0.0.1:0",
		"--bridge-cmd", bridgeCmdStr,
	)
	nodeStdout, err := nodeCmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var nodeStderr strings.Builder
	nodeCmd.Stderr = &nodeStderr
	if err := nodeCmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = nodeCmd.Process.Kill(); _ = nodeCmd.Wait() }()

	readyLine, err := bufio.NewReader(nodeStdout).ReadString('\n')
	if err != nil {
		t.Fatalf("read bridge node READY: %v (stderr: %s)", err, nodeStderr.String())
	}
	fields := strings.Fields(readyLine)
	if len(fields) != 3 || fields[0] != "READY" || fields[1] != "UDP" {
		t.Fatalf("unexpected bridge node READY line: %q", readyLine)
	}
	udpAddr := fields[2]

	dialOut, err := exec.Command(bin, "dial",
		"--identity", clientKey,
		"--peer-pub", peerPub,
		"--owner-key", ownerKey,
		"--udp", udpAddr,
		"--session", "go-py-e2e",
		"--prompt", "VERIFIED_OWNER_TO_PYTHON",
		"--timeout", "15s",
	).CombinedOutput()
	if err != nil {
		t.Fatalf("geminised dial bridge node failed: %v\noutput=%s\nnodeStderr=%s", err, dialOut, nodeStderr.String())
	}
	if !strings.Contains(string(dialOut), "PY_VERIFIED:go-py-e2e:VERIFIED_OWNER_TO_PYTHON") {
		t.Fatalf("unexpected Go->Python bridge reply: %q", string(dialOut))
	}
	if err := nodeCmd.Wait(); err != nil {
		t.Fatalf("bridge node exited with error: %v (stderr: %s)", err, nodeStderr.String())
	}

	// #28: Exercise automatic --local-peer-pub, --owner-pub, and --replay-state
	// injection end-to-end through compiled `geminised node --bridge-cmd` invoking
	// the real `plugin/geminish/cli.py p2p-exec` WITHOUT manually supplying key flags.
	cliPy := filepath.Join(repoRoot, "plugin", "geminish", "cli.py")
	if runtime.GOOS != "windows" {
		fakeBinDir := filepath.Join(tmp, "fake-bin")
		if err := os.MkdirAll(fakeBinDir, 0o700); err != nil {
			t.Fatal(err)
		}
		stubHermes := filepath.Join(fakeBinDir, "hermes")
		stubScript := "#!/bin/sh\nif [ \"$1\" = \"--help\" ]; then\n  echo 'usage: hermes-stub'\n  exit 0\nfi\necho 'AUTO_WIRED_P2P_EXEC_OK'\n"
		if err := os.WriteFile(stubHermes, []byte(stubScript), 0o700); err != nil {
			t.Fatal(err)
		}
		autoStoreDir := filepath.Join(tmp, "auto-wire-store")
		autoCmdStr := "python3 " + cliPy + " p2p-exec"
		autoNode := exec.Command(bin, "node",
			"--identity", peerKey,
			"--peer-pub", clientPub,
			"--owner-pub", ownerPub,
			"--udp-listen", "127.0.0.1:0",
			"--store-dir", autoStoreDir,
			"--bridge-cmd", autoCmdStr,
		)
		autoNode.Env = append(
			os.Environ(),
			"SHELL=/usr/bin/false",
			"PATH="+fakeBinDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		)
		autoStdout, err := autoNode.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var autoStderr strings.Builder
		autoNode.Stderr = &autoStderr
		if err := autoNode.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = autoNode.Process.Kill(); _ = autoNode.Wait() }()

		autoReady, err := bufio.NewReader(autoStdout).ReadString('\n')
		if err != nil {
			t.Fatalf("#28: read auto-wired node READY: %v (stderr: %s)", err, autoStderr.String())
		}
		autoFields := strings.Fields(autoReady)
		if len(autoFields) != 3 || autoFields[0] != "READY" || autoFields[1] != "UDP" {
			t.Fatalf("#28: unexpected auto-wired node READY line: %q", autoReady)
		}
		autoDialOut, err := exec.Command(bin, "dial",
			"--identity", clientKey,
			"--peer-pub", peerPub,
			"--owner-key", ownerKey,
			"--udp", autoFields[2],
			"--session", "auto-wire-e2e",
			"--prompt", "VERIFY_AUTO_FLAG_INJECTION",
			"--timeout", "15s",
		).CombinedOutput()
		if err != nil {
			t.Fatalf("#28: geminised dial against auto-wired p2p-exec node failed: %v\noutput=%s\nnodeStderr=%s", err, autoDialOut, autoStderr.String())
		}
		if !strings.Contains(string(autoDialOut), "AUTO_WIRED_P2P_EXEC_OK") {
			t.Fatalf("#28: expected AUTO_WIRED_P2P_EXEC_OK from auto-wired p2p-exec node, got %q", string(autoDialOut))
		}
		if err := autoNode.Wait(); err != nil {
			t.Fatalf("#28: auto-wired bridge node exited with error: %v (stderr: %s)", err, autoStderr.String())
		}
		// Verify #19 auto-wired --replay-state file was populated in --store-dir.
		replayRaw, err := os.ReadFile(filepath.Join(autoStoreDir, "bridge-replay.jsonl"))
		if err != nil || len(strings.TrimSpace(string(replayRaw))) == 0 {
			t.Fatalf("#19/#28: expected populated bridge-replay.jsonl in storeDir, err=%v content=%q", err, string(replayRaw))
		}
	}

	// Direct fail-closed verification smoke check on cli.py p2p-exec.
	cliCheck := exec.Command("python3", cliPy, "p2p-exec", "--local-peer-pub", peerPubHex, "--owner-pub", ownerPub)
	cliCheck.Stdin = strings.NewReader("{}\n")
	cliOut, err := cliCheck.CombinedOutput()
	if err != nil {
		t.Fatalf("cli.py p2p-exec smoke failed: %v\n%s", err, cliOut)
	}
	if !strings.Contains(string(cliOut), `"verification failed:`) {
		t.Fatalf("expected fail-closed verification error from cli.py p2p-exec, got %q", string(cliOut))
	}
}
