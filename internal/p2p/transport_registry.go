package p2p

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

var (
	ErrUnknownTransport = errors.New("p2p: unknown transport driver")
	ErrInvalidTransport = errors.New("p2p: invalid transport configuration")
)

// TransportSpec is the driver-neutral configuration passed to any registered
// Layer 1 transport driver for dialing or listening.
type TransportSpec struct {
	Driver     string            `json:"driver"`
	Tier       int               `json:"tier,omitempty"`
	Addr       string            `json:"addr,omitempty"`
	URL        string            `json:"url,omitempty"`
	Hop1       string            `json:"hop1,omitempty"`
	Hop2       string            `json:"hop2,omitempty"`
	Relays     []string          `json:"relays,omitempty"`
	SlotIn     string            `json:"slot_in,omitempty"`
	SlotOut    string            `json:"slot_out,omitempty"`
	Proxy      string            `json:"proxy,omitempty"`
	Mode       string            `json:"mode,omitempty"`
	Hostname   string            `json:"hostname,omitempty"`
	StateDir   string            `json:"state_dir,omitempty"`
	AuthKeyEnv string            `json:"auth_key_env,omitempty"`
	ControlURL string            `json:"control_url,omitempty"`
	Extra      map[string]string `json:"extra,omitempty"`
}

// NormalizedDriver returns the canonical lower-cased driver name.
func (s TransportSpec) NormalizedDriver() string {
	return strings.ToLower(strings.TrimSpace(s.Driver))
}

// DialContext supplies cryptographic peer context to transport dialers.
type DialContext struct {
	LocalID   *p2pcrypto.PeerIdentity
	RemotePub p2pcrypto.PeerPublic
	TLSConfig *tls.Config
}

// ListenContext supplies identity and allowlist context to transport listeners.
type ListenContext struct {
	LocalID      *p2pcrypto.PeerIdentity
	AllowedPeers []p2pcrypto.PeerPublic
	TLSConfig    *tls.Config
	Stdout       io.Writer
}

// Listener abstracts both connection-per-stream bearers (TCP/Tor/Tailscale)
// and shared-media bearers (UDP/Relay/Nostr) for geminised node multiplexing.
type Listener interface {
	Kind() string
	Addr() string
	IsShared() bool
	Accept(ctx context.Context) (FrameConn, error)
	Close() error
}

// Driver implements one pluggable Layer 1 transport protocol.
type Driver interface {
	Name() string
	Tier() p2pwire.TransportMode
	Validate(spec TransportSpec, forListen bool) error
	Dial(ctx context.Context, spec TransportSpec, dc DialContext) (FrameConn, error)
	Listen(ctx context.Context, spec TransportSpec, lc ListenContext) (Listener, error)
}

// Registry stores pluggable Layer 1 transport drivers by name.
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]Driver
}

// NewRegistry creates an isolated transport registry.
func NewRegistry() *Registry {
	return &Registry{drivers: make(map[string]Driver)}
}

// Register attaches a transport driver under its canonical lower-case name.
func (r *Registry) Register(d Driver) error {
	if d == nil {
		return errors.New("p2p: nil transport driver")
	}
	name := strings.ToLower(strings.TrimSpace(d.Name()))
	if name == "" {
		return errors.New("p2p: empty transport driver name")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.drivers[name]; exists {
		return fmt.Errorf("p2p: transport driver %q already registered", name)
	}
	r.drivers[name] = d
	return nil
}

// Unregister detaches a named transport driver (useful for tests or custom builds).
func (r *Registry) Unregister(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.drivers, strings.ToLower(strings.TrimSpace(name)))
}

// Get returns the named driver if registered.
func (r *Registry) Get(name string) (Driver, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	d, ok := r.drivers[strings.ToLower(strings.TrimSpace(name))]
	return d, ok
}

// List returns sorted names of all registered drivers.
func (r *Registry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, 0, len(r.drivers))
	for k := range r.drivers {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Validate verifies that spec names a registered driver and passes its checks.
func (r *Registry) Validate(spec TransportSpec, forListen bool) (Driver, p2pwire.TransportMode, error) {
	name := spec.NormalizedDriver()
	if name == "" {
		return nil, 0, fmt.Errorf("%w: missing driver name", ErrInvalidTransport)
	}
	d, ok := r.Get(name)
	if !ok {
		return nil, 0, fmt.Errorf("%w: %q (available: %s)", ErrUnknownTransport, name, strings.Join(r.List(), ", "))
	}
	tier := d.Tier()
	if spec.Tier != 0 {
		switch spec.Tier {
		case 1:
			if tier == p2pwire.ModeP2PPrivacyTier2 {
				tier = p2pwire.ModeP2PPrivacyTier2
			}
		case 2:
			if tier != p2pwire.ModeP2PPrivacyTier2 {
				return nil, 0, fmt.Errorf("%w: tier 2 forbids non-anonymous transport %q", ErrInvalidTransport, name)
			}
			tier = p2pwire.ModeP2PPrivacyTier2
		default:
			return nil, 0, fmt.Errorf("%w: invalid tier %d", ErrInvalidTransport, spec.Tier)
		}
	}
	if err := d.Validate(spec, forListen); err != nil {
		return nil, 0, err
	}
	return d, tier, nil
}

// Dial validates spec and opens a Layer 1 FrameConn via the registered driver.
func (r *Registry) Dial(ctx context.Context, spec TransportSpec, dc DialContext) (FrameConn, p2pwire.TransportMode, error) {
	d, tier, err := r.Validate(spec, false)
	if err != nil {
		return nil, 0, err
	}
	fc, err := d.Dial(ctx, spec, dc)
	if err != nil {
		return nil, 0, err
	}
	return fc, tier, nil
}

// Listen validates spec and starts a Layer 1 Listener via the registered driver.
func (r *Registry) Listen(ctx context.Context, spec TransportSpec, lc ListenContext) (Listener, p2pwire.TransportMode, error) {
	d, tier, err := r.Validate(spec, true)
	if err != nil {
		return nil, 0, err
	}
	ln, err := d.Listen(ctx, spec, lc)
	if err != nil {
		return nil, 0, err
	}
	return ln, tier, nil
}

var defaultRegistry = NewRegistry()

func DefaultRegistry() *Registry                 { return defaultRegistry }
func RegisterTransport(d Driver) error           { return defaultRegistry.Register(d) }
func LookupTransport(name string) (Driver, bool) { return defaultRegistry.Get(name) }
func RegisteredTransports() []string             { return defaultRegistry.List() }
func DialTransport(ctx context.Context, spec TransportSpec, dc DialContext) (FrameConn, p2pwire.TransportMode, error) {
	return defaultRegistry.Dial(ctx, spec, dc)
}
func ListenTransport(ctx context.Context, spec TransportSpec, lc ListenContext) (Listener, p2pwire.TransportMode, error) {
	return defaultRegistry.Listen(ctx, spec, lc)
}
