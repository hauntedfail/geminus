package p2p

import (
	"context"
	"fmt"
	"net/url"
	"strings"

	"github.com/hauntedfail/geminus/internal/p2pwire"
)

func init() {
	if err := RegisterTransport(nostrDriver{}); err != nil {
		panic(err)
	}
}

func normalizeNostrRelays(relays []string) ([]string, error) {
	seen := make(map[string]bool)
	var out []string
	for _, raw := range relays {
		u := strings.TrimSpace(raw)
		if u == "" || seen[u] {
			continue
		}
		parsed, err := url.Parse(u)
		if err != nil || (parsed.Scheme != "ws" && parsed.Scheme != "wss") || parsed.Host == "" {
			return nil, fmt.Errorf("%w: invalid nostr relay URL %q (must be ws:// or wss://)", ErrInvalidTransport, raw)
		}
		seen[u] = true
		out = append(out, u)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: nostr requires at least one relay URL", ErrInvalidTransport)
	}
	return out, nil
}

type nostrDriver struct{}

func (nostrDriver) Name() string                { return "nostr" }
func (nostrDriver) Tier() p2pwire.TransportMode { return p2pwire.ModeP2PPrivacyTier1 }

func (nostrDriver) Validate(spec TransportSpec, _ bool) error {
	relays := spec.Relays
	if len(relays) == 0 && strings.TrimSpace(spec.URL) != "" {
		relays = []string{spec.URL}
	}
	if _, err := normalizeNostrRelays(relays); err != nil {
		return err
	}
	if _, err := ParseSlotHex(spec.SlotIn); err != nil {
		return fmt.Errorf("%w: nostr slot_in: %w", ErrInvalidTransport, err)
	}
	if _, err := ParseSlotHex(spec.SlotOut); err != nil {
		return fmt.Errorf("%w: nostr slot_out: %w", ErrInvalidTransport, err)
	}
	return nil
}

func (nostrDriver) Dial(ctx context.Context, spec TransportSpec, dc DialContext) (FrameConn, error) {
	relays := spec.Relays
	if len(relays) == 0 && strings.TrimSpace(spec.URL) != "" {
		relays = []string{spec.URL}
	}
	slotIn, err := ParseSlotHex(spec.SlotIn)
	if err != nil {
		return nil, err
	}
	slotOut, err := ParseSlotHex(spec.SlotOut)
	if err != nil {
		return nil, err
	}
	return DialNostrRelays(ctx, relays, dc.TLSConfig, slotOut, slotIn)
}

func (nostrDriver) Listen(ctx context.Context, spec TransportSpec, lc ListenContext) (Listener, error) {
	relays := spec.Relays
	if len(relays) == 0 && strings.TrimSpace(spec.URL) != "" {
		relays = []string{spec.URL}
	}
	slotIn, err := ParseSlotHex(spec.SlotIn)
	if err != nil {
		return nil, err
	}
	slotOut, err := ParseSlotHex(spec.SlotOut)
	if err != nil {
		return nil, err
	}
	fc, err := DialNostrRelays(ctx, relays, lc.TLSConfig, slotOut, slotIn)
	if err != nil {
		return nil, err
	}
	return newSingleSharedListener(fc, strings.Join(relays, ",")), nil
}
