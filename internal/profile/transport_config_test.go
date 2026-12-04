package profile

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestLocalP2PPeerLegacyAndMultiTransportResolution(t *testing.T) {
	legacy := LocalP2PPeer{
		Relay:   "wss://relay.example.com/geminise/relay",
		SlotIn:  "aa",
		SlotOut: "bb",
	}
	if got := legacy.DefaultTransportName(); got != "relay" {
		t.Fatalf("DefaultTransportName=%q want relay", got)
	}
	name, route, ok := legacy.ResolveTransport("")
	if !ok || name != "relay" || route.Driver != "relay" || route.URL != legacy.Relay {
		t.Fatalf("unexpected legacy route: ok=%v name=%q route=%+v", ok, name, route)
	}

	home := t.TempDir()
	cfg := LocalConfig{
		P2P: &LocalP2PConfig{
			Peers: map[string]LocalP2PPeer{
				"peer-a": {
					Relay:            "wss://relay.example.com/geminise/relay",
					SlotIn:           "11",
					SlotOut:          "22",
					DefaultTransport: "nostr",
					Transports: map[string]TransportRouteConfig{
						"nostr": {
							Relays: []string{"wss://relay.damus.io", "wss://nos.lol"},
						},
						"tailscale": {
							Mode:     "tsnet",
							Addr:     "peer-a:8653",
							StateDir: "p2p/tsnet/client",
						},
					},
				},
			},
		},
	}
	peer, ok := cfg.ResolveP2PPeerIn("peer-a", home)
	if !ok {
		t.Fatal("expected peer-a")
	}
	wantList := []string{"nostr", "relay", "tailscale"}
	if got := peer.ListTransports(); !reflect.DeepEqual(got, wantList) {
		t.Fatalf("ListTransports=%v want %v", got, wantList)
	}
	name, nostrRoute, ok := peer.ResolveTransport("")
	if !ok || name != "nostr" || nostrRoute.Driver != "nostr" || nostrRoute.SlotIn != "11" || nostrRoute.SlotOut != "22" {
		t.Fatalf("unexpected default nostr route: %+v", nostrRoute)
	}
	_, tsRoute, ok := peer.ResolveTransport("tailscale")
	if !ok || tsRoute.StateDir != filepath.Join(home, "p2p", "tsnet", "client") {
		t.Fatalf("unexpected tailscale StateDir: %+v", tsRoute)
	}
	if _, _, ok := peer.ResolveTransport("unknown"); ok {
		t.Fatal("expected unknown transport to fail resolution")
	}
}
