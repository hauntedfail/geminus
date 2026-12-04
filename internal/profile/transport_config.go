package profile

import (
	"sort"
	"strings"
)

// TransportRouteConfig defines one named Layer 1 transport route for a peer in
// geminus.json. It stays inside internal/profile (foundation layer) with zero
// dependency on internal/p2p.
type TransportRouteConfig struct {
	Driver     string            `json:"driver,omitempty"`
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

// LegacyTransportRoute synthesizes a TransportRouteConfig from legacy flat
// LocalP2PPeer fields so existing geminus.json and p2p/routes/*.json files work
// without migration.
func (p LocalP2PPeer) LegacyTransportRoute() (string, TransportRouteConfig, bool) {
	switch {
	case strings.TrimSpace(p.UDP) != "":
		return "udp", TransportRouteConfig{
			Driver: "udp",
			Tier:   p.Tier,
			Addr:   strings.TrimSpace(p.UDP),
		}, true
	case strings.TrimSpace(p.Hop1) != "" || strings.TrimSpace(p.Hop2) != "":
		return "relay2", TransportRouteConfig{
			Driver:  "relay2",
			Tier:    p.Tier,
			Hop1:    strings.TrimSpace(p.Hop1),
			Hop2:    strings.TrimSpace(p.Hop2),
			SlotIn:  strings.TrimSpace(p.SlotIn),
			SlotOut: strings.TrimSpace(p.SlotOut),
		}, true
	case strings.TrimSpace(p.Relay) != "":
		return "relay", TransportRouteConfig{
			Driver:  "relay",
			Tier:    p.Tier,
			URL:     strings.TrimSpace(p.Relay),
			SlotIn:  strings.TrimSpace(p.SlotIn),
			SlotOut: strings.TrimSpace(p.SlotOut),
		}, true
	case strings.TrimSpace(p.TorSOCKS5) != "" || strings.TrimSpace(p.Onion) != "":
		return "tor", TransportRouteConfig{
			Driver: "tor",
			Tier:   2,
			Proxy:  strings.TrimSpace(p.TorSOCKS5),
			Addr:   strings.TrimSpace(p.Onion),
		}, true
	default:
		return "", TransportRouteConfig{}, false
	}
}

// ListTransports returns sorted names of all transports configured on p,
// including any legacy flat bearer route.
func (p LocalP2PPeer) ListTransports() []string {
	seen := make(map[string]bool)
	var out []string
	for k := range p.Transports {
		n := strings.ToLower(strings.TrimSpace(k))
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	if legacyName, _, ok := p.LegacyTransportRoute(); ok && !seen[legacyName] {
		seen[legacyName] = true
		out = append(out, legacyName)
	}
	sort.Strings(out)
	return out
}

// DefaultTransportName returns the preferred transport name for p.
func (p LocalP2PPeer) DefaultTransportName() string {
	if def := strings.ToLower(strings.TrimSpace(p.DefaultTransport)); def != "" {
		return def
	}
	if legacyName, _, ok := p.LegacyTransportRoute(); ok {
		return legacyName
	}
	names := p.ListTransports()
	if len(names) > 0 {
		return names[0]
	}
	return ""
}

// ResolveTransport resolves a named transport (or the peer default when name is
// empty) into its canonical name and TransportRouteConfig.
func (p LocalP2PPeer) ResolveTransport(name string) (string, TransportRouteConfig, bool) {
	target := strings.ToLower(strings.TrimSpace(name))
	if target == "" {
		target = p.DefaultTransportName()
	}
	if target == "" {
		return "", TransportRouteConfig{}, false
	}
	if p.Transports != nil {
		for k, raw := range p.Transports {
			if strings.EqualFold(strings.TrimSpace(k), target) {
				cfg := raw
				if strings.TrimSpace(cfg.Driver) == "" {
					cfg.Driver = target
				}
				if cfg.Tier == 0 {
					cfg.Tier = p.Tier
				}
				if cfg.SlotIn == "" && p.SlotIn != "" {
					cfg.SlotIn = p.SlotIn
				}
				if cfg.SlotOut == "" && p.SlotOut != "" {
					cfg.SlotOut = p.SlotOut
				}
				return target, cfg, true
			}
		}
	}
	if legacyName, legacyCfg, ok := p.LegacyTransportRoute(); ok && legacyName == target {
		return legacyName, legacyCfg, true
	}
	return "", TransportRouteConfig{}, false
}

func resolvePeerTransportPaths(p *LocalP2PPeer, home string) {
	if p == nil || len(p.Transports) == 0 {
		return
	}
	resolved := make(map[string]TransportRouteConfig, len(p.Transports))
	for k, cfg := range p.Transports {
		if cfg.StateDir != "" {
			cfg.StateDir = resolvePath(cfg.StateDir, home)
		}
		resolved[k] = cfg
	}
	p.Transports = resolved
}
