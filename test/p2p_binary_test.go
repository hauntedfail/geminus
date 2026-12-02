package e2e

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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

	// Verify 0600 permissions on all generated private key files (IF-8).
	for _, p := range []string{ownerKey, clientKey, peerKey} {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("key %s mode = %o, want 0600", p, info.Mode().Perm())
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
