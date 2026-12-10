//go:build !notsnet

package p2p

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"tailscale.com/tsnet"
)

var (
	errTSNetDirLocked = errors.New("p2p: tailscale tsnet state directory is locked")

	tsnetUserLogMu   sync.RWMutex
	tsnetUserLogSink func(string)

	tsnetLockMu     sync.Mutex
	lockedTSNetDirs = make(map[string]struct{})
)

func tsnetAvailable() bool { return true }

// SetTSNetUserLogSink routes tsnet user-facing messages (such as interactive
// login URLs) to fn instead of os.Stderr while active, returning a restore func.
func SetTSNetUserLogSink(fn func(string)) func() {
	tsnetUserLogMu.Lock()
	prev := tsnetUserLogSink
	tsnetUserLogSink = fn
	tsnetUserLogMu.Unlock()
	return func() {
		tsnetUserLogMu.Lock()
		tsnetUserLogSink = prev
		tsnetUserLogMu.Unlock()
	}
}

func tsnetUserLogf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	if msg == "" {
		return
	}
	tsnetUserLogMu.RLock()
	sink := tsnetUserLogSink
	tsnetUserLogMu.RUnlock()
	if sink != nil {
		sink(strings.TrimRight(msg, "\r\n"))
		return
	}
	if os.Stderr == nil {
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

type tsnetDirLock struct {
	dir  string
	file *os.File
	once sync.Once
}

func tryLockTSNetDir(dir string) (*tsnetDirLock, error) {
	normDir, err := normalizeTSNetStateDir(dir)
	if err != nil {
		return nil, err
	}
	if normDir == "" {
		return nil, fmt.Errorf("%w: empty tailscale tsnet state_dir", ErrInvalidTransport)
	}
	tsnetLockMu.Lock()
	if _, dup := lockedTSNetDirs[normDir]; dup {
		tsnetLockMu.Unlock()
		return nil, errTSNetDirLocked
	}
	tsnetLockMu.Unlock()

	if err := os.MkdirAll(normDir, 0o700); err != nil {
		return nil, fmt.Errorf("create tailscale tsnet state_dir %q: %w", normDir, err)
	}
	lockPath := filepath.Join(normDir, ".geminus-tsnet.lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open tailscale tsnet lock %q: %w", lockPath, err)
	}
	if err := acquireOSFileLock(f); err != nil {
		_ = f.Close()
		return nil, err
	}

	tsnetLockMu.Lock()
	if _, dup := lockedTSNetDirs[normDir]; dup {
		tsnetLockMu.Unlock()
		_ = releaseOSFileLock(f)
		_ = f.Close()
		return nil, errTSNetDirLocked
	}
	lockedTSNetDirs[normDir] = struct{}{}
	tsnetLockMu.Unlock()
	return &tsnetDirLock{dir: normDir, file: f}, nil
}

func (l *tsnetDirLock) Release() error {
	if l == nil {
		return nil
	}
	var err error
	l.once.Do(func() {
		tsnetLockMu.Lock()
		delete(lockedTSNetDirs, l.dir)
		tsnetLockMu.Unlock()
		err = errors.Join(releaseOSFileLock(l.file), l.file.Close())
	})
	return err
}

func sanitizeTSNetHostname(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return "geminus"
	}
	var b strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-.")
	if out == "" {
		return "geminus"
	}
	return out
}

func resolveDefaultTSNetStateDir(hostname string) (string, error) {
	cfgDir, err := os.UserConfigDir()
	if err != nil || strings.TrimSpace(cfgDir) == "" {
		cfgDir = os.TempDir()
	}
	return normalizeTSNetStateDir(filepath.Join(cfgDir, "geminus", "tsnet", sanitizeTSNetHostname(hostname)))
}

func authKeyEnvName(spec TransportSpec) string {
	envName := strings.TrimSpace(spec.AuthKeyEnv)
	if envName == "" {
		return defaultTSAuthKeyEnv
	}
	return envName
}

func randomTSNetSuffix() string {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "tmp"
	}
	return hex.EncodeToString(b[:])
}

func acquireTSNetStateDir(spec TransportSpec, defaultHostname string, isListener bool) (dir, hostname string, ephemeral bool, cleanup func(), err error) {
	hostname = strings.TrimSpace(spec.Hostname)
	if hostname == "" {
		hostname = defaultHostname
	}
	dir, err = normalizeTSNetStateDir(spec.StateDir)
	if err != nil {
		return "", "", false, nil, fmt.Errorf("%w: invalid tailscale tsnet state_dir %q: %v", ErrInvalidTransport, spec.StateDir, err)
	}
	if dir == "" {
		dir, err = resolveDefaultTSNetStateDir(hostname)
		if err != nil {
			return "", "", false, nil, fmt.Errorf("%w: resolve tailscale tsnet state_dir: %v", ErrInvalidTransport, err)
		}
	}

	lock, lerr := tryLockTSNetDir(dir)
	if lerr == nil {
		return dir, hostname, false, func() { _ = lock.Release() }, nil
	}
	if !errors.Is(lerr, errTSNetDirLocked) {
		return "", "", false, nil, lerr
	}
	if isListener {
		return "", "", false, nil, fmt.Errorf("%w: tailscale tsnet state_dir %q is already in use by another process", ErrInvalidTransport, dir)
	}
	if resolveTailscaleAuthKey(spec) == "" {
		return "", "", false, nil, fmt.Errorf("%w: tailscale tsnet state_dir %q is already in use by another geminus process (set %s for concurrent ephemeral clients or configure a separate state_dir)", ErrInvalidTransport, dir, authKeyEnvName(spec))
	}

	tmpDir, terr := os.MkdirTemp("", "geminus-tsnet-*")
	if terr != nil {
		return "", "", false, nil, fmt.Errorf("create ephemeral tailscale tsnet state_dir: %w", terr)
	}
	_ = os.Chmod(tmpDir, 0o700)
	ephHost := fmt.Sprintf("%s-%s", hostname, randomTSNetSuffix())
	return tmpDir, ephHost, true, func() { _ = os.RemoveAll(tmpDir) }, nil
}

type tsnetClientInstance interface {
	Up(ctx context.Context) error
	Dial(ctx context.Context, network, address string) (net.Conn, error)
	Close() error
}

type realTSNetClient struct {
	srv *tsnet.Server
}

func (c *realTSNetClient) Up(ctx context.Context) error {
	_, err := c.srv.Up(ctx)
	return err
}

func (c *realTSNetClient) Dial(ctx context.Context, network, address string) (net.Conn, error) {
	return c.srv.Dial(ctx, network, address)
}

func (c *realTSNetClient) Close() error {
	return c.srv.Close()
}

var newTSNetClientInstance = func(spec TransportSpec, defaultHostname string, ephemeral bool) tsnetClientInstance {
	srv := newTailscaleServer(spec, defaultHostname)
	srv.Ephemeral = ephemeral
	return &realTSNetClient{srv: srv}
}

type tsnetPoolKey struct {
	stateDir   string
	hostname   string
	controlURL string
	authKeyEnv string
}

type tsnetPoolEntry struct {
	key       tsnetPoolKey
	inst      tsnetClientInstance
	cleanup   func()
	upMu      sync.Mutex
	upDone    bool
	closed    bool
	closeOnce sync.Once
}

func (e *tsnetPoolEntry) close() error {
	var err error
	e.closeOnce.Do(func() {
		e.upMu.Lock()
		e.closed = true
		e.upMu.Unlock()
		if e.inst != nil {
			err = e.inst.Close()
		}
		if e.cleanup != nil {
			e.cleanup()
		}
	})
	return err
}

type tsnetClientPool struct {
	mu      sync.Mutex
	entries map[tsnetPoolKey]*tsnetPoolEntry
}

var defaultTSNetClientPool = &tsnetClientPool{
	entries: make(map[tsnetPoolKey]*tsnetPoolEntry),
}

func poolKeyForSpec(spec TransportSpec) (tsnetPoolKey, error) {
	hostname := strings.TrimSpace(spec.Hostname)
	if hostname == "" {
		hostname = "geminus-client"
	}
	dir, err := normalizeTSNetStateDir(spec.StateDir)
	if err != nil {
		return tsnetPoolKey{}, fmt.Errorf("%w: invalid tailscale tsnet state_dir %q: %v", ErrInvalidTransport, spec.StateDir, err)
	}
	if dir == "" {
		dir, err = resolveDefaultTSNetStateDir(hostname)
		if err != nil {
			return tsnetPoolKey{}, fmt.Errorf("%w: resolve tailscale tsnet state_dir: %v", ErrInvalidTransport, err)
		}
	}
	return tsnetPoolKey{
		stateDir:   dir,
		hostname:   hostname,
		controlURL: strings.TrimSpace(spec.ControlURL),
		authKeyEnv: authKeyEnvName(spec),
	}, nil
}

func (p *tsnetClientPool) evictIfMatch(key tsnetPoolKey, entry *tsnetPoolEntry) {
	p.mu.Lock()
	if p.entries[key] == entry {
		delete(p.entries, key)
	}
	p.mu.Unlock()
}

func (p *tsnetClientPool) acquire(ctx context.Context, spec TransportSpec) (*tsnetPoolEntry, error) {
	key, err := poolKeyForSpec(spec)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	entry := p.entries[key]
	if entry == nil {
		dir, hostname, ephemeral, cleanup, aerr := acquireTSNetStateDir(spec, "geminus-client", false)
		if aerr != nil {
			p.mu.Unlock()
			return nil, aerr
		}
		instSpec := spec
		instSpec.StateDir = dir
		instSpec.Hostname = hostname
		entry = &tsnetPoolEntry{
			key:     key,
			inst:    newTSNetClientInstance(instSpec, "geminus-client", ephemeral),
			cleanup: cleanup,
		}
		p.entries[key] = entry
	}
	p.mu.Unlock()

	entry.upMu.Lock()
	if entry.closed {
		entry.upMu.Unlock()
		p.evictIfMatch(key, entry)
		return nil, ErrClosed
	}
	if !entry.upDone {
		if err := entry.inst.Up(ctx); err != nil {
			entry.upMu.Unlock()
			p.evictIfMatch(key, entry)
			_ = entry.close()
			return nil, err
		}
		entry.upDone = true
	}
	entry.upMu.Unlock()
	return entry, nil
}

func (p *tsnetClientPool) closeAll() error {
	p.mu.Lock()
	list := make([]*tsnetPoolEntry, 0, len(p.entries))
	for k, e := range p.entries {
		list = append(list, e)
		delete(p.entries, k)
	}
	p.mu.Unlock()

	var errs []error
	for _, e := range list {
		if err := e.close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// CloseTSNetClients shuts down all pooled client tsnet.Server instances and
// releases their state_dir locks / ephemeral directories.
func CloseTSNetClients() error {
	return defaultTSNetClientPool.closeAll()
}

type tsnetFrameConn struct {
	*SOCKS5FrameConn
}

type tsnetStreamListener struct {
	*netStreamListener
	srv     *tsnet.Server
	cleanup func()
	once    sync.Once
}

func (l *tsnetStreamListener) Close() error {
	var err error
	l.once.Do(func() {
		err = errors.Join(l.netStreamListener.Close(), l.srv.Close())
		if l.cleanup != nil {
			l.cleanup()
		}
	})
	return err
}

func dialTailscaleTSNet(ctx context.Context, spec TransportSpec) (FrameConn, error) {
	entry, err := defaultTSNetClientPool.acquire(ctx, spec)
	if err != nil {
		return nil, err
	}
	conn, err := entry.inst.Dial(ctx, "tcp", strings.TrimSpace(spec.Addr))
	if err != nil {
		return nil, err
	}
	return &tsnetFrameConn{
		SOCKS5FrameConn: WrapNamedStreamFrameConn(conn, "tailscale-tsnet"),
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
	dir, hostname, _, cleanup, err := acquireTSNetStateDir(spec, "geminised-node", true)
	if err != nil {
		return nil, err
	}
	srvSpec := spec
	srvSpec.StateDir = dir
	srvSpec.Hostname = hostname
	srv := newTailscaleServer(srvSpec, "geminised-node")
	if _, err := srv.Up(ctx); err != nil {
		_ = srv.Close()
		cleanup()
		return nil, err
	}
	ln, err := listenTSNetOnServer(srv, spec.Addr)
	if err != nil {
		_ = srv.Close()
		cleanup()
		return nil, err
	}
	return &tsnetStreamListener{
		netStreamListener: newNetStreamListener(ln, "tailscale-tsnet"),
		srv:               srv,
		cleanup:           cleanup,
	}, nil
}
