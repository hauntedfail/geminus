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

	"github.com/hauntedfail/geminus/internal/p2pcrypto"
	"github.com/hauntedfail/geminus/internal/p2pwire"
)

// IsLoopbackHost reports whether host is explicitly 127.0.0.1, ::1, or localhost.
func IsLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	return h == "127.0.0.1" || h == "::1" || strings.EqualFold(h, "localhost")
}

func sameFilePath(a, b string) (bool, error) {
	absA, err := filepath.Abs(a)
	if err != nil {
		return false, err
	}
	absB, err := filepath.Abs(b)
	if err != nil {
		return false, err
	}
	if realA, err := filepath.EvalSymlinks(absA); err == nil {
		absA = realA
	} else if dirA, err := filepath.EvalSymlinks(filepath.Dir(absA)); err == nil {
		absA = filepath.Join(dirA, filepath.Base(absA))
	}
	if realB, err := filepath.EvalSymlinks(absB); err == nil {
		absB = realB
	} else if dirB, err := filepath.EvalSymlinks(filepath.Dir(absB)); err == nil {
		absB = filepath.Join(dirB, filepath.Base(absB))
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

// writePrivateFileAtomic writes secret material to an exclusive 0600 temp file
// in the destination directory and installs it atomically via os.Rename (#21).
func writePrivateFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, p2pcrypto.IdentityDirMode); err != nil {
		return fmt.Errorf("create private key dir: %w", err)
	}
	f, err := os.CreateTemp(dir, ".p2p-owner-*.tmp")
	if err != nil {
		return fmt.Errorf("create private temp file: %w", err)
	}
	tmp := f.Name()
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()
	if err := f.Chmod(p2pcrypto.IdentityFileMode); err != nil {
		_ = f.Close()
		return fmt.Errorf("chmod private temp file: %w", err)
	}
	_, writeErr := f.Write(data)
	closeErr := f.Close()
	if writeErr != nil {
		return fmt.Errorf("write private temp file: %w", writeErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close private temp file: %w", closeErr)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("install private key file: %w", err)
	}
	renamed = true
	return nil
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

// LoadOwnerPrivateKey loads a 0600 hex-encoded Ed25519 owner seed file.
func LoadOwnerPrivateKey(path string) (ed25519.PrivateKey, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return nil, p2pcrypto.ErrInsecureFileMode
	}
	seedRaw, err := os.ReadFile(path)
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

func validateNodeTierAndBearer(tierNum int, udpListen, tcpListen, relayURL string) (p2pwire.TransportMode, error) {
	var tier p2pwire.TransportMode
	switch tierNum {
	case 1:
		tier = p2pwire.ModeP2PPrivacyTier1
	case 2:
		tier = p2pwire.ModeP2PPrivacyTier2
	default:
		return 0, fmt.Errorf("invalid --tier %d: must be 1 or 2", tierNum)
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
		return 0, errors.New("specify --udp-listen, --tcp-listen, or --relay")
	}
	if selected > 1 {
		return 0, errors.New("specify only one of --udp-listen, --tcp-listen, or --relay")
	}

	if tier == p2pwire.ModeP2PPrivacyTier2 {
		if udpListen != "" {
			return 0, errors.New("--tier 2 forbids --udp-listen (direct UDP exposes peer IP; use loopback --tcp-listen behind a Tor v3 onion service)")
		}
		if relayURL != "" {
			return 0, errors.New("--tier 2 forbids direct --relay (use loopback --tcp-listen behind a Tor v3 onion service)")
		}
		host, _, err := net.SplitHostPort(tcpListen)
		if err != nil || !IsLoopbackHost(host) {
			return 0, fmt.Errorf("--tier 2 requires loopback --tcp-listen host (127.0.0.1, ::1, or localhost), got %q", tcpListen)
		}
	}
	return tier, nil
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
	if err := p2pcrypto.SaveIdentity(*outPath, id); err != nil {
		return err
	}
	pubJSON, err := json.MarshalIndent(id.Public(), "", "  ")
	if err != nil {
		return err
	}
	if *pubPath != "" {
		if err := os.WriteFile(*pubPath, pubJSON, 0o644); err != nil {
			return err
		}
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
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()
	err = httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
