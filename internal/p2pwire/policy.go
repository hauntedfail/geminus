package p2pwire

import "errors"

// TransportMode mirrors `GeminusP2P.TransportMode` proven in Lean 4
// (`verification/pcert/lean/P2PInvariants.lean`).
type TransportMode int

const (
	ModeP2PPrivacyTier1 TransportMode = iota
	ModeP2PPrivacyTier2
	ModeCentralHoncho
	ModePlaintext
	ModeThirdPartyPush
)

// TransportEvent mirrors `GeminusP2P.TransportEvent` in Lean 4.
type TransportEvent int

const (
	EventNetworkDrop TransportEvent = iota
	EventRelayUnreachable
	EventDirectTimeout
	EventProbeMismatch
	EventDowngradeHint
	EventDirectPromoted
	EventOperatorSwitch
)

var (
	ErrFailClosed = errors.New("p2pwire: fail-closed privacy policy refuses automatic fallback")
)

// IsPrivacyP2P reports whether mode is a certified P2P Privacy tier.
func (m TransportMode) IsPrivacyP2P() bool {
	return m == ModeP2PPrivacyTier1 || m == ModeP2PPrivacyTier2
}

// IsForbiddenFallback reports whether mode is forbidden as an automatic fallback (IF-5).
func (m TransportMode) IsForbiddenFallback() bool {
	return m == ModeCentralHoncho || m == ModePlaintext || m == ModeThirdPartyPush
}

// Policy enforces fail-closed transport state transitions matching Lean 4 `stepMode`.
type Policy struct {
	mode TransportMode
}

// NewPolicy starts in the requested initial transport mode.
func NewPolicy(initial TransportMode) *Policy {
	return &Policy{mode: initial}
}

// Mode returns the current active transport mode.
func (p *Policy) Mode() TransportMode {
	return p.mode
}

// ApplyAutomatic processes an automatic network/runtime event.
// In P2P Privacy modes it NEVER transitions to CentralHoncho, Plaintext, or ThirdPartyPush;
// fatal connectivity errors return ErrFailClosed while keeping the mode intact.
func (p *Policy) ApplyAutomatic(ev TransportEvent) error {
	switch ev {
	case EventDirectPromoted:
		return nil
	case EventNetworkDrop, EventRelayUnreachable, EventDirectTimeout, EventProbeMismatch, EventDowngradeHint:
		if p.mode.IsPrivacyP2P() {
			return ErrFailClosed
		}
		return nil
	default:
		return ErrFailClosed
	}
}

// OperatorSwitch explicitly changes transport mode only on direct human action.
func (p *Policy) OperatorSwitch(target TransportMode) {
	p.mode = target
}

// AllowsCentralHoncho reports whether Honcho network calls are permitted in the current mode.
func (p *Policy) AllowsCentralHoncho() bool {
	return p.mode == ModeCentralHoncho
}

// AllowsThirdPartyPush reports whether third-party push doorbells are permitted.
func (p *Policy) AllowsThirdPartyPush() bool {
	return p.mode == ModeCentralHoncho
}
