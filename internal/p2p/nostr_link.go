package p2p

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"
)

var (
	// nostrSetupTimeout bounds TCP/TLS/WS dial, REQ write, and waiting for a
	// matching NIP-01 EOSE from a relay.
	nostrSetupTimeout = wsSetupTimeout
	// nostrWriteTimeout bounds a single relay WebSocket write for one event chunk.
	nostrWriteTimeout = 5 * time.Second
	// nostrOKTimeout bounds waiting for a matching NIP-01 OK response after write.
	nostrOKTimeout = 5 * time.Second
	// nostrReadyGrace is the short post-first-EOSE grace window during initial
	// dial to let sibling relays finish subscription setup before returning.
	nostrReadyGrace = 150 * time.Millisecond
)

// redactRelayURL strips userinfo, query parameters, and fragments from a relay
// URL so diagnostic errors never expose embedded credentials or tokens.
func redactRelayURL(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "<redacted-relay-url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

type recoverablePublishRejectError interface {
	error
	RecoverablePublishReject() bool
}

func isRecoverablePublishReject(err error) bool {
	var re recoverablePublishRejectError
	return errors.As(err, &re) && re.RecoverablePublishReject()
}

type nostrPublishRejectedError struct {
	relay   string
	eventID string
	reason  string
}

func (e *nostrPublishRejectedError) Error() string {
	if e.reason != "" {
		return fmt.Sprintf("p2p: nostr: relay %s rejected event %s (%s): %v", e.relay, e.eventID, e.reason, ErrBearerFailed)
	}
	return fmt.Sprintf("p2p: nostr: relay %s rejected event %s: %v", e.relay, e.eventID, ErrBearerFailed)
}

func (e *nostrPublishRejectedError) Unwrap() error { return ErrBearerFailed }

func (e *nostrPublishRejectedError) RecoverablePublishReject() bool { return true }

type nostrOKResult struct {
	accepted bool
	message  string
	err      error
}

type nostrRelayLink struct {
	url       string
	label     string
	mu        sync.Mutex
	ws        *wsConn
	pendingOK map[string]chan nostrOKResult
}

func newNostrRelayLink(relayURL string) *nostrRelayLink {
	return &nostrRelayLink{
		url:       relayURL,
		label:     redactRelayURL(relayURL),
		pendingOK: make(map[string]chan nostrOKResult),
	}
}

func (l *nostrRelayLink) labelText() string {
	if l.label != "" {
		return l.label
	}
	return redactRelayURL(l.url)
}

func (l *nostrRelayLink) currentWS() *wsConn {
	l.mu.Lock()
	ws := l.ws
	l.mu.Unlock()
	return ws
}

func (l *nostrRelayLink) failPendingLocked(err error) {
	for id, ch := range l.pendingOK {
		select {
		case ch <- nostrOKResult{err: err}:
		default:
		}
		delete(l.pendingOK, id)
	}
}

func (l *nostrRelayLink) setWS(ws *wsConn) {
	l.mu.Lock()
	old := l.ws
	if old != ws {
		l.failPendingLocked(fmt.Errorf("p2p: nostr: relay %s connection reset: %w", l.labelText(), ErrBearerFailed))
		l.ws = ws
	}
	l.mu.Unlock()
	if old != nil && old != ws {
		_ = old.Close()
	}
}

// clearWSIf clears and closes l.ws only when l.ws still points to ws, ensuring
// a stale write failure on an older socket never closes a newly connected one.
func (l *nostrRelayLink) clearWSIf(ws *wsConn) bool {
	if ws == nil {
		return false
	}
	l.mu.Lock()
	if l.ws != ws {
		l.mu.Unlock()
		return false
	}
	l.ws = nil
	l.failPendingLocked(fmt.Errorf("p2p: nostr: relay %s connection closed: %w", l.labelText(), ErrBearerFailed))
	l.mu.Unlock()
	_ = ws.Close()
	return true
}

func (l *nostrRelayLink) registerOK(eventID string) (*wsConn, chan nostrOKResult, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ws == nil {
		return nil, nil, fmt.Errorf("p2p: nostr: relay %s not connected: %w", l.labelText(), ErrBearerFailed)
	}
	if l.pendingOK == nil {
		l.pendingOK = make(map[string]chan nostrOKResult)
	}
	ch := make(chan nostrOKResult, 1)
	if prev, exists := l.pendingOK[eventID]; exists {
		select {
		case prev <- nostrOKResult{err: fmt.Errorf("p2p: nostr: relay %s superseded event %s: %w", l.labelText(), eventID, ErrBearerFailed)}:
		default:
		}
	}
	l.pendingOK[eventID] = ch
	return l.ws, ch, nil
}

func (l *nostrRelayLink) unregisterOK(ws *wsConn, eventID string, ch chan nostrOKResult) {
	l.mu.Lock()
	if l.ws == ws && l.pendingOK[eventID] == ch {
		delete(l.pendingOK, eventID)
	}
	l.mu.Unlock()
}

func (l *nostrRelayLink) resolveOK(ws *wsConn, eventID string, accepted bool, message string) {
	l.mu.Lock()
	if l.ws != ws {
		l.mu.Unlock()
		return
	}
	ch, ok := l.pendingOK[eventID]
	if ok {
		delete(l.pendingOK, eventID)
	}
	l.mu.Unlock()
	if ok {
		select {
		case ch <- nostrOKResult{accepted: accepted, message: message}:
		default:
		}
	}
}

// publishEvent writes wireMsg to the link's currently installed ws under a
// bounded write timeout and waits for a matching NIP-01 OK true within
// ackTimeout. Stale write failures use clearWSIf so newer sockets stay intact.
func (l *nostrRelayLink) publishEvent(
	parentCtx context.Context,
	eventID string,
	wireMsg []byte,
	writeTimeout, ackTimeout time.Duration,
) error {
	if err := parentCtx.Err(); err != nil {
		return err
	}
	ws, okCh, err := l.registerOK(eventID)
	if err != nil {
		return err
	}
	defer l.unregisterOK(ws, eventID, okCh)

	writeCtx, writeCancel := context.WithTimeout(parentCtx, writeTimeout)
	werr := ws.WriteTextContext(writeCtx, wireMsg)
	writeCancel()
	if werr != nil {
		l.clearWSIf(ws)
		return fmt.Errorf("p2p: nostr: relay %s write event %s: %w", l.labelText(), eventID, werr)
	}

	ackTimer := time.NewTimer(ackTimeout)
	defer ackTimer.Stop()

	select {
	case res := <-okCh:
		if res.err != nil {
			return res.err
		}
		if !res.accepted {
			return &nostrPublishRejectedError{
				relay:   l.labelText(),
				eventID: eventID,
				reason:  res.message,
			}
		}
		return nil
	case <-ackTimer.C:
		return fmt.Errorf("p2p: nostr: relay %s OK ack timeout for %s: %w", l.labelText(), eventID, context.DeadlineExceeded)
	case <-parentCtx.Done():
		return parentCtx.Err()
	}
}

func nostrEffectiveTimeout(base time.Duration, ctx context.Context) time.Duration {
	if base <= 0 {
		base = 5 * time.Second
	}
	if ctx == nil {
		return base
	}
	if dl, ok := ctx.Deadline(); ok {
		rem := time.Until(dl)
		if rem <= 0 {
			return time.Nanosecond
		}
		if rem < base {
			return rem
		}
	}
	return base
}

func parseNostrWireMessage(raw []byte) (string, []json.RawMessage, bool) {
	var msg []json.RawMessage
	if err := json.Unmarshal(raw, &msg); err != nil || len(msg) < 2 {
		return "", nil, false
	}
	var typ string
	if err := json.Unmarshal(msg[0], &typ); err != nil || typ == "" {
		return "", nil, false
	}
	return typ, msg, true
}

func parseNostrSubID(msg []json.RawMessage) (string, bool) {
	if len(msg) < 2 {
		return "", false
	}
	var subID string
	if err := json.Unmarshal(msg[1], &subID); err != nil || subID == "" {
		return "", false
	}
	return subID, true
}

func parseNostrClosed(msg []json.RawMessage) (subID, reason string, ok bool) {
	subID, ok = parseNostrSubID(msg)
	if !ok {
		return "", "", false
	}
	if len(msg) >= 3 {
		_ = json.Unmarshal(msg[2], &reason)
	}
	return subID, reason, true
}

func parseNostrOK(msg []json.RawMessage) (eventID string, accepted bool, reason string, ok bool) {
	if len(msg) < 4 {
		return "", false, "", false
	}
	var eventIDPtr *string
	if err := json.Unmarshal(msg[1], &eventIDPtr); err != nil || eventIDPtr == nil || *eventIDPtr == "" {
		return "", false, "", false
	}
	var acceptedPtr *bool
	if err := json.Unmarshal(msg[2], &acceptedPtr); err != nil || acceptedPtr == nil {
		return "", false, "", false
	}
	var reasonPtr *string
	if err := json.Unmarshal(msg[3], &reasonPtr); err != nil || reasonPtr == nil {
		return "", false, "", false
	}
	return *eventIDPtr, *acceptedPtr, *reasonPtr, true
}

func nostrEventHasPTag(tags [][]string, want string) bool {
	for _, tag := range tags {
		if len(tag) >= 2 && tag[0] == "p" && tag[1] == want {
			return true
		}
	}
	return false
}
