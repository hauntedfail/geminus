package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

// IsLoopbackHost reports whether host is explicitly 127.0.0.1, ::1, or localhost.
func IsLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	return h == "127.0.0.1" || h == "::1" || strings.EqualFold(h, "localhost")
}

func resolvePathForCollision(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if realP, err := filepath.EvalSymlinks(abs); err == nil {
		return realP, nil
	}
	// Resolve dangling symlinks so a symlink pointing to a not-yet-created file
	// is still detected as colliding with that target (#15).
	if info, err := os.Lstat(abs); err == nil && info.Mode()&os.ModeSymlink != 0 {
		if target, rerr := os.Readlink(abs); rerr == nil {
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(abs), target)
			}
			target = filepath.Clean(target)
			if realT, eerr := filepath.EvalSymlinks(target); eerr == nil {
				return realT, nil
			}
			if dirT, eerr := filepath.EvalSymlinks(filepath.Dir(target)); eerr == nil {
				return filepath.Join(dirT, filepath.Base(target)), nil
			}
			return target, nil
		}
	}
	if dir, err := filepath.EvalSymlinks(filepath.Dir(abs)); err == nil {
		return filepath.Join(dir, filepath.Base(abs)), nil
	}
	return abs, nil
}

func sameFilePath(a, b string) (bool, error) {
	absA, err := resolvePathForCollision(a)
	if err != nil {
		return false, err
	}
	absB, err := resolvePathForCollision(b)
	if err != nil {
		return false, err
	}
	if absA == absB {
		return true, nil
	}
	infoA, errA := os.Stat(absA)
	infoB, errB := os.Stat(absB)
	if errA == nil && errB == nil && os.SameFile(infoA, infoB) {
		return true, nil
	}
	if (runtime.GOOS == "windows" || runtime.GOOS == "darwin") && strings.EqualFold(absA, absB) {
		return true, nil
	}
	return false, nil
}

// writePrivateFileAtomic delegates to p2pcrypto.WritePrivateFileAtomic so owner
// seeds receive handle-based 0600 protection on Unix and a creation-time
// protected owner-only DACL on Windows (#16).
func writePrivateFileAtomic(path string, data []byte) error {
	return p2pcrypto.WritePrivateFileAtomic(path, data)
}

// LoadPeerPublic reads and validates a pinned PeerPublic JSON bundle.
func LoadPeerPublic(path string) (p2pcrypto.PeerPublic, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return p2pcrypto.PeerPublic{}, err
	}
	var pub p2pcrypto.PeerPublic
	if err := json.Unmarshal(raw, &pub); err != nil {
		return p2pcrypto.PeerPublic{}, err
	}
	if _, _, err := pub.Validate(); err != nil {
		return p2pcrypto.PeerPublic{}, err
	}
	return pub, nil
}

// LoadOwnerPrivateKey loads an owner-only hex-encoded Ed25519 owner seed file
// through p2pcrypto.ReadPrivateFileChecked (Unix uid+0600 and Windows owner-only
// DACL checked on the open file handle) (#16).
func LoadOwnerPrivateKey(path string) (ed25519.PrivateKey, error) {
	seedRaw, err := p2pcrypto.ReadPrivateFileChecked(path)
	if err != nil {
		return nil, err
	}
	defer p2pcrypto.Zeroize(seedRaw)
	seedBytes, err := hex.DecodeString(strings.TrimSpace(string(seedRaw)))
	if err != nil || len(seedBytes) != ed25519.SeedSize {
		return nil, errors.New("invalid owner Ed25519 seed")
	}
	defer p2pcrypto.Zeroize(seedBytes)
	return ed25519.NewKeyFromSeed(seedBytes), nil
}

// ParseSlotHex decodes a 32-byte hex relay slot identifier.
func ParseSlotHex(s string) ([RelaySlotSize]byte, error) {
	var out [RelaySlotSize]byte
	b, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil || len(b) != RelaySlotSize {
		return out, ErrInvalidSlot
	}
	copy(out[:], b)
	return out, nil
}

// OpenDerivedLocalStore opens an encrypted LocalStore keyed via HKDF-SHA256
// domain-separated from localID's signing seed (never reusing raw Ed25519 seed).
func OpenDerivedLocalStore(dir string, localID *p2pcrypto.PeerIdentity) (*p2pwire.LocalStore, error) {
	if localID == nil {
		return nil, p2pcrypto.ErrInvalidIdentity
	}
	storeKey, err := hkdf.Key(sha256.New, localID.SignPriv.Seed(), nil, "p2p-local-store-v1", 32)
	if err != nil {
		return nil, err
	}
	defer p2pcrypto.Zeroize(storeKey)
	return p2pwire.OpenLocalStore(dir, storeKey)
}

func normalizeTier2TCPListen(tcpListen string) (string, error) {
	host, port, err := net.SplitHostPort(strings.TrimSpace(tcpListen))
	if err != nil || host == "" || port == "" {
		return "", fmt.Errorf("--tier 2 requires literal loopback --tcp-listen host (127.0.0.1 or ::1), got %q", tcpListen)
	}
	h := strings.TrimSpace(host)
	// Normalize localhost to literal 127.0.0.1 so net.Listen never depends on
	// local /etc/hosts or DNS name resolution (#11).
	if strings.EqualFold(h, "localhost") {
		return net.JoinHostPort("127.0.0.1", port), nil
	}
	ip := net.ParseIP(h)
	if ip == nil || !ip.IsLoopback() {
		return "", fmt.Errorf("--tier 2 requires literal loopback --tcp-listen host (127.0.0.1 or ::1), got %q", tcpListen)
	}
	return net.JoinHostPort(ip.String(), port), nil
}

func verifyLoopbackListener(ln net.Listener) error {
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok || tcpAddr.IP == nil || !tcpAddr.IP.IsLoopback() {
		return fmt.Errorf("--tier 2 bound non-loopback address %q", ln.Addr().String())
	}
	return nil
}

func validateNodeTierAndBearer(tierNum int, udpListen, tcpListen, relayURL string) (p2pwire.TransportMode, string, error) {
	var tier p2pwire.TransportMode
	switch tierNum {
	case 1:
		tier = p2pwire.ModeP2PPrivacyTier1
	case 2:
		tier = p2pwire.ModeP2PPrivacyTier2
	default:
		return 0, "", fmt.Errorf("invalid --tier %d: must be 1 or 2", tierNum)
	}

	selected := 0
	if udpListen != "" {
		selected++
	}
	if tcpListen != "" {
		selected++
	}
	if relayURL != "" {
		selected++
	}
	if selected == 0 {
		return 0, "", errors.New("specify --udp-listen, --tcp-listen, or --relay")
	}
	if selected > 1 {
		return 0, "", errors.New("specify only one of --udp-listen, --tcp-listen, or --relay")
	}

	normalizedTCP := tcpListen
	if tier == p2pwire.ModeP2PPrivacyTier2 {
		if udpListen != "" {
			return 0, "", errors.New("--tier 2 forbids --udp-listen (direct UDP exposes peer IP; use loopback --tcp-listen behind a Tor v3 onion service)")
		}
		if relayURL != "" {
			return 0, "", errors.New("--tier 2 forbids direct --relay (use loopback --tcp-listen behind a Tor v3 onion service)")
		}
		var err error
		normalizedTCP, err = normalizeTier2TCPListen(tcpListen)
		if err != nil {
			return 0, "", err
		}
	}
	return tier, normalizedTCP, nil
}

func validateDialBearerFlags(udpAddr, relayURL, hop1URL, hop2URL, torProxy, onionAddr string) (string, error) {
	hasUDP := udpAddr != ""
	hasRelay1 := relayURL != ""
	hasRelay2 := hop1URL != "" || hop2URL != ""
	hasTor := torProxy != "" || onionAddr != ""

	if hasRelay2 && (hop1URL == "" || hop2URL == "") {
		return "", errors.New("--hop1 and --hop2 must both be set for 2-hop relay")
	}
	if hasTor && (torProxy == "" || onionAddr == "") {
		return "", errors.New("--tor-socks5 and --onion must both be set for Tier 2 Tor mode")
	}

	selected := 0
	kind := ""
	if hasUDP {
		selected++
		kind = "udp"
	}
	if hasRelay1 {
		selected++
		kind = "relay1"
	}
	if hasRelay2 {
		selected++
		kind = "relay2"
	}
	if hasTor {
		selected++
		kind = "tor"
	}
	if selected == 0 {
		return "", errors.New("specify --udp, --relay, --hop1/--hop2, or --tor-socks5/--onion")
	}
	if selected > 1 {
		return "", errors.New("conflicting bearer flags: specify only one of --udp, --relay, --hop1/--hop2, or --tor-socks5/--onion")
	}
	if kind == "tor" {
		if err := ValidateOnionTarget(onionAddr); err != nil {
			return "", fmt.Errorf("invalid --onion: %w", err)
		}
	}
	return kind, nil
}

func stagePublicBundleTemp(pubPath string, pubJSON []byte) (string, error) {
	if info, err := os.Lstat(pubPath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("--pub must not be a symlink")
		}
		if info.IsDir() {
			return "", errors.New("--pub must not be a directory")
		}
	}
	f, err := os.CreateTemp(filepath.Dir(pubPath), ".p2p-pub-*.tmp")
	if err != nil {
		return "", fmt.Errorf("stage --pub file: %w", err)
	}
	tmp := f.Name()
	cleanup := func() {
		_ = f.Close()
		_ = os.Remove(tmp)
	}
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o644); err != nil {
			cleanup()
			return "", fmt.Errorf("chmod staged --pub file: %w", err)
		}
	}
	if _, err := f.Write(pubJSON); err != nil {
		cleanup()
		return "", fmt.Errorf("write staged --pub file: %w", err)
	}
	if err := f.Sync(); err != nil {
		cleanup()
		return "", fmt.Errorf("sync staged --pub file: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("close staged --pub file: %w", err)
	}
	return tmp, nil
}

func runCLIKeygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	outPath := fs.String("out", "", "path to write 0600 private peer identity JSON")
	pubPath := fs.String("pub", "", "optional path to write public PeerPublic JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outPath == "" {
		return errors.New("--out is required")
	}
	if *pubPath != "" {
		if info, err := os.Lstat(*pubPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return errors.New("--pub must not be a symlink")
			}
			if info.IsDir() {
				return errors.New("--pub must not be a directory")
			}
		}
		same, err := sameFilePath(*outPath, *pubPath)
		if err != nil {
			return err
		}
		if same {
			return errors.New("--out and --pub must refer to distinct files")
		}
	}
	id, err := p2pcrypto.GenerateIdentity()
	if err != nil {
		return err
	}
	pubJSON, err := json.MarshalIndent(id.Public(), "", "  ")
	if err != nil {
		return err
	}

	// Stage --pub in its target directory BEFORE replacing --out so a bad --pub
	// path or symlink can never corrupt or orphan the private identity (#10, #15).
	var pubTmp string
	pubRenamed := false
	if *pubPath != "" {
		pubTmp, err = stagePublicBundleTemp(*pubPath, pubJSON)
		if err != nil {
			return err
		}
		defer func() {
			if !pubRenamed && pubTmp != "" {
				_ = os.Remove(pubTmp)
			}
		}()
	}

	if err := p2pcrypto.SaveIdentity(*outPath, id); err != nil {
		return err
	}
	if *pubPath != "" {
		if info, err := os.Lstat(*pubPath); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return errors.New("--pub must not be a symlink")
		}
		if err := os.Rename(pubTmp, *pubPath); err != nil {
			return fmt.Errorf("install --pub file: %w", err)
		}
		pubRenamed = true
	}
	fmt.Fprintf(stdout, "%s\n", hex.EncodeToString(id.SignPub))
	return nil
}

func runCLIOwnerKeygen(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("owner-keygen", flag.ContinueOnError)
	outPath := fs.String("out", "", "path to write 0600 owner Ed25519 seed (hex)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *outPath == "" {
		return errors.New("--out is required")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	seedHex := []byte(hex.EncodeToString(priv.Seed()) + "\n")
	defer p2pcrypto.Zeroize(seedHex)
	if err := writePrivateFileAtomic(*outPath, seedHex); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s\n", hex.EncodeToString(pub))
	return nil
}

func runCLIRelay(ctx context.Context, args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("relay", flag.ContinueOnError)
	listen := fs.String("listen", "127.0.0.1:8443", "listen host:port")
	path := fs.String("path", "/v1/events", "neutral WebSocket path")
	certFile := fs.String("tls-cert", "", "TLS certificate path (PEM)")
	keyFile := fs.String("tls-key", "", "TLS private key path (PEM)")
	allowHop := fs.Bool("allow-hop-forward", false, "allow 2-hop blind relay splicing")
	allowLoopbackHop := fs.Bool("allow-loopback-hop", false, "allow loopback/ws hop-2 targets (local testing only)")
	hopAllowlist := fs.String("hop-allowlist", "", "optional comma-separated list of allowed hop-2 host[:port] targets")
	if err := fs.Parse(args); err != nil {
		return err
	}

	relaySrv := NewBlindRelayServer(*path)
	relaySrv.AllowHopForward = *allowHop
	relaySrv.AllowLoopbackHop = *allowLoopbackHop
	if strings.TrimSpace(*hopAllowlist) != "" {
		for _, item := range strings.Split(*hopAllowlist, ",") {
			if s := strings.TrimSpace(item); s != "" {
				relaySrv.AllowedHopHosts = append(relaySrv.AllowedHopHosts, s)
			}
		}
	}

	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	httpSrv := &http.Server{
		Handler:           relaySrv,
		ReadHeaderTimeout: 10 * time.Second,
	}
	if *certFile != "" || *keyFile != "" {
		cert, err := tls.LoadX509KeyPair(*certFile, *keyFile)
		if err != nil {
			_ = ln.Close()
			return err
		}
		httpSrv.TLSConfig = &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{cert},
		}
		ln = tls.NewListener(ln, httpSrv.TLSConfig)
	} else {
		host, _, _ := net.SplitHostPort(ln.Addr().String())
		if !IsLoopbackHost(host) {
			_ = ln.Close()
			return errors.New("non-loopback relay requires --tls-cert and --tls-key")
		}
	}

	fmt.Fprintf(stdout, "READY %s\n", ln.Addr().String())
	sweepStop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-sweepStop:
				return
			case <-ticker.C:
				relaySrv.SweepExpired()
			}
		}
	}()
	defer close(sweepStop)

	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
		relaySrv.CloseAll()
	}()
	err = httpSrv.Serve(ln)
	relaySrv.CloseAll()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
