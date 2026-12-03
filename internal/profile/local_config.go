package profile

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// EnvLocalConfig overrides the path to geminus's local client settings file.
const EnvLocalConfig = "GEMINUS_CONFIG"

// LocalConfigFile is the filename inside HERMES_HOME for local settings
// (release channel, pinned version, auto-update, default transport, P2P routes).
const LocalConfigFile = "geminus.json"

// LocalConfig stores per-device geminus preferences that work without Honcho.
type LocalConfig struct {
	Channel       string          `json:"channel,omitempty"`
	PinnedVersion string          `json:"pinned_version,omitempty"`
	AutoUpdate    *bool           `json:"auto_update,omitempty"`
	Transport     string          `json:"transport,omitempty"`
	PostHuman     *bool           `json:"post_human,omitempty"`
	Clawd         *bool           `json:"clawd,omitempty"`
	P2P           *LocalP2PConfig `json:"p2p,omitempty"`
}

// LocalP2PConfig holds default P2P identity paths and named peer routes so
// `geminus [PEER]` runs over Post-Quantum P2P out of the box with no extra flags.
type LocalP2PConfig struct {
	DefaultPeer string                  `json:"default_peer,omitempty"`
	Identity    string                  `json:"identity,omitempty"`
	OwnerKey    string                  `json:"owner_key,omitempty"`
	StoreDir    string                  `json:"store_dir,omitempty"`
	Cover       bool                    `json:"cover,omitempty"`
	Peers       map[string]LocalP2PPeer `json:"peers,omitempty"`
}

// LocalP2PPeer describes how to dial one named peer over P2P.
type LocalP2PPeer struct {
	Tier             int                             `json:"tier,omitempty"`
	Identity         string                          `json:"identity,omitempty"`
	PeerPub          string                          `json:"peer_pub,omitempty"`
	OwnerKey         string                          `json:"owner_key,omitempty"`
	UDP              string                          `json:"udp,omitempty"`
	Relay            string                          `json:"relay,omitempty"`
	Hop1             string                          `json:"hop1,omitempty"`
	Hop2             string                          `json:"hop2,omitempty"`
	SlotIn           string                          `json:"slot_in,omitempty"`
	SlotOut          string                          `json:"slot_out,omitempty"`
	TorSOCKS5        string                          `json:"tor_socks5,omitempty"`
	Onion            string                          `json:"onion,omitempty"`
	DefaultTransport string                          `json:"default_transport,omitempty"`
	Transports       map[string]TransportRouteConfig `json:"transports,omitempty"`
	StoreDir         string                          `json:"store_dir,omitempty"`
	Runtime          string                          `json:"runtime,omitempty"`
	CWD              string                          `json:"cwd,omitempty"`
	Model            string                          `json:"model,omitempty"`
	Effort           string                          `json:"effort,omitempty"`
	Mode             string                          `json:"mode,omitempty"`
	Cover            *bool                           `json:"cover,omitempty"`
}

// LocalConfigPath returns the path to the local geminus settings file.
func LocalConfigPath() (string, error) {
	if p := strings.TrimSpace(os.Getenv(EnvLocalConfig)); p != "" {
		return expandPath(p), nil
	}
	home, err := hermesHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, LocalConfigFile), nil
}

// HermesHome returns the resolved Hermes profile directory for this computer.
func HermesHome() (string, error) { return hermesHome() }

// LoadLocalConfig reads local geminus settings. A missing file returns an empty
// LocalConfig without error and without creating any files.
func LoadLocalConfig() (LocalConfig, error) {
	path, err := LocalConfigPath()
	if err != nil {
		return LocalConfig{}, err
	}
	return LoadLocalConfigFrom(path)
}

// LoadLocalConfigFrom reads local geminus settings from path.
func LoadLocalConfigFrom(path string) (LocalConfig, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return LocalConfig{}, nil
		}
		return LocalConfig{}, err
	}
	var cfg LocalConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return LocalConfig{}, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// SaveLocalConfig atomically persists cfg to the local geminus settings path.
func SaveLocalConfig(cfg LocalConfig) error {
	path, err := LocalConfigPath()
	if err != nil {
		return err
	}
	return SaveLocalConfigTo(path, cfg)
}

// SaveLocalConfigTo atomically writes cfg to path with 0600 permissions on Unix.
func SaveLocalConfigTo(path string, cfg LocalConfig) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	tmp, err := os.CreateTemp(dir, ".geminus.json.tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if runtime.GOOS != "windows" {
		_ = tmp.Chmod(0o600)
	}
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

// LoadUpdateSecret reads only the group secret from geminise.json so OTA
// updates work even when Honcho is not configured or not used.
func LoadUpdateSecret() ([]byte, error) {
	home, err := hermesHome()
	if err != nil {
		return nil, err
	}
	return LoadUpdateSecretFrom(home)
}

// LoadUpdateSecretFrom reads the group secret from <home>/geminise.json.
func LoadUpdateSecretFrom(home string) ([]byte, error) {
	var group struct {
		Secret string `json:"secret"`
	}
	if err := readJSON(filepath.Join(home, "geminise.json"), &group); err != nil {
		return nil, err
	}
	secret, err := hex.DecodeString(group.Secret)
	if err != nil || len(secret) < minSecretBytes {
		return nil, errors.New("geminise.json holds no usable signing secret")
	}
	return secret, nil
}

// ResolveP2PPeer resolves a named P2P peer from LocalConfig or from a route file
// under <hermesHome>/p2p/routes/<name>.json. Returns (peer, true) when found.
func (c LocalConfig) ResolveP2PPeer(name string) (LocalP2PPeer, bool) {
	home, _ := hermesHome()
	return c.ResolveP2PPeerIn(name, home)
}

// ResolveP2PPeerIn resolves a named P2P peer using home for relative paths and
// fallback discovery under <home>/p2p/routes/<name>.json.
func (c LocalConfig) ResolveP2PPeerIn(name, home string) (LocalP2PPeer, bool) {
	name = strings.TrimSpace(name)
	if name == "" && c.P2P != nil {
		name = strings.TrimSpace(c.P2P.DefaultPeer)
	}
	if name == "" {
		return LocalP2PPeer{}, false
	}
	var peer LocalP2PPeer
	found := false
	if c.P2P != nil && c.P2P.Peers != nil {
		if p, ok := c.P2P.Peers[name]; ok {
			peer, found = p, true
		}
	}
	if !found && home != "" {
		if p, ok := loadRouteFile(filepath.Join(home, "p2p", "routes", name+".json")); ok {
			peer, found = p, true
		}
	}
	if !found {
		return LocalP2PPeer{}, false
	}
	if c.P2P != nil {
		if peer.Identity == "" {
			peer.Identity = c.P2P.Identity
		}
		if peer.OwnerKey == "" {
			peer.OwnerKey = c.P2P.OwnerKey
		}
		if peer.StoreDir == "" {
			peer.StoreDir = c.P2P.StoreDir
		}
		if peer.Cover == nil && c.P2P.Cover {
			v := true
			peer.Cover = &v
		}
	}
	if peer.Tier == 0 {
		if peer.TorSOCKS5 != "" || peer.Onion != "" {
			peer.Tier = 2
		} else {
			peer.Tier = 1
		}
	}
	if peer.OwnerKey == "" && home != "" {
		candidate := filepath.Join(home, HumanKeyFile)
		if _, err := os.Stat(candidate); err == nil {
			peer.OwnerKey = candidate
		}
	}
	if peer.PeerPub == "" && home != "" {
		candidate := filepath.Join(home, "p2p", "peers", name+".pub.json")
		if _, err := os.Stat(candidate); err == nil {
			peer.PeerPub = candidate
		}
	}
	peer.Identity = resolvePath(peer.Identity, home)
	peer.PeerPub = resolvePath(peer.PeerPub, home)
	peer.OwnerKey = resolvePath(peer.OwnerKey, home)
	peer.StoreDir = resolvePath(peer.StoreDir, home)
	resolvePeerTransportPaths(&peer, home)
	return peer, true
}

// ExplicitDefaultP2PPeer returns the explicitly configured default P2P peer
// name from LocalConfig, without implicitly selecting a sole configured peer.
func (c LocalConfig) ExplicitDefaultP2PPeer() string {
	if c.P2P == nil {
		return ""
	}
	return strings.TrimSpace(c.P2P.DefaultPeer)
}

// DefaultP2PPeerName returns the default P2P peer name if configured, or if
// exactly one peer route exists under LocalConfig or <home>/p2p/routes/.
func (c LocalConfig) DefaultP2PPeerName(home string) string {
	if c.P2P != nil && strings.TrimSpace(c.P2P.DefaultPeer) != "" {
		return strings.TrimSpace(c.P2P.DefaultPeer)
	}
	names := c.ListP2PPeers(home)
	if len(names) == 1 {
		return names[0]
	}
	return ""
}

// ListP2PPeers returns all peer names configured in LocalConfig or discovered
// under <home>/p2p/routes/*.json.
func (c LocalConfig) ListP2PPeers(home string) []string {
	seen := map[string]bool{}
	var out []string
	if c.P2P != nil {
		for k := range c.P2P.Peers {
			if k != "" && !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	if home != "" {
		entries, err := os.ReadDir(filepath.Join(home, "p2p", "routes"))
		if err == nil {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
					continue
				}
				name := strings.TrimSuffix(e.Name(), ".json")
				if name != "" && !seen[name] {
					seen[name] = true
					out = append(out, name)
				}
			}
		}
	}
	return out
}

func loadRouteFile(path string) (LocalP2PPeer, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return LocalP2PPeer{}, false
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return LocalP2PPeer{}, false
	}
	str := func(keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	var p LocalP2PPeer
	if t, ok := m["tier"].(float64); ok && int(t) > 0 {
		p.Tier = int(t)
	}
	p.Identity = str("identity", "identity_path", "client_key", "client_identity")
	p.PeerPub = str("peer_pub", "peer_pub_path", "remote_pub")
	p.OwnerKey = str("owner_key", "owner_key_path")
	p.UDP = str("udp", "udp_addr")
	p.Relay = str("relay", "relay_url")
	p.Hop1 = str("hop1", "hop1_url")
	p.Hop2 = str("hop2", "hop2_url")
	p.SlotIn = str("slot_in")
	p.SlotOut = str("slot_out")
	p.TorSOCKS5 = str("tor_socks5")
	p.Onion = str("onion", "onion_addr")
	p.StoreDir = str("store_dir", "store")
	p.Runtime = str("runtime")
	p.CWD = str("cwd")
	if b, ok := m["cover"].(bool); ok {
		p.Cover = &b
	}
	if p.UDP == "" && p.Relay == "" && p.Hop1 == "" && p.Onion == "" {
		return LocalP2PPeer{}, false
	}
	return p, true
}

func expandPath(p string) string {
	if p == "" {
		return ""
	}
	if strings.HasPrefix(p, "~/") || p == "~" {
		if u, err := os.UserHomeDir(); err == nil {
			if p == "~" {
				return u
			}
			return filepath.Join(u, p[2:])
		}
	}
	return p
}

func resolvePath(p, home string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	p = expandPath(p)
	if filepath.IsAbs(p) || home == "" {
		return p
	}
	return filepath.Join(home, p)
}
