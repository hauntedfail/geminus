package p2p

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

type bridgeReplayKey struct {
	targetPeer string
	sessionID  string
	turnNonce  string
}

type bridgeReplayGuard struct {
	mu    sync.Mutex
	max   int
	seen  map[bridgeReplayKey]struct{}
	order []bridgeReplayKey
}

func newBridgeReplayGuard(max int) *bridgeReplayGuard {
	if max < 1 {
		max = 1
	}
	return &bridgeReplayGuard{
		max:  max,
		seen: make(map[bridgeReplayKey]struct{}),
	}
}

func (g *bridgeReplayGuard) checkAndMark(targetPeer, sessionID, turnNonce string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	key := bridgeReplayKey{
		targetPeer: targetPeer,
		sessionID:  sessionID,
		turnNonce:  turnNonce,
	}
	if _, dup := g.seen[key]; dup {
		return false
	}
	g.seen[key] = struct{}{}
	g.order = append(g.order, key)
	if len(g.seen) > g.max {
		oldest := g.order[0]
		g.order = g.order[1:]
		delete(g.seen, oldest)
	}
	return true
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.max {
		rem := b.max - b.buf.Len()
		if len(p) > rem {
			b.buf.Write(p[:rem])
		} else {
			b.buf.Write(p)
		}
	}
	return len(p), nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(b.buf.String())
}

const (
	maxBridgeSessionWorkers = 16
	bridgeIdleWorkerTTL     = 30 * time.Minute
)

type bridgePoolEntry struct {
	worker   *bridgeWorker
	inFlight atomic.Int32
	lastUsed atomic.Int64
}

type bridgeEvent struct {
	Type          string                `json:"type"`
	Kind          string                `json:"kind"`
	Text          string                `json:"text"`
	Output        string                `json:"output"`
	Error         string                `json:"error"`
	OK            bool                  `json:"ok"`
	ExitCode      int                   `json:"exit_code"`
	RequestID     string                `json:"request_id"`
	Tool          string                `json:"tool"`
	Question      string                `json:"question"`
	Detail        string                `json:"detail"`
	Choices       []string              `json:"choices"`
	Questions     []p2pwire.AskQuestion `json:"questions"`
	AllowFreeText bool                  `json:"allow_free_text"`
	Deadline      int64                 `json:"deadline"`
}

// bridgeWorkerPool routes verified prompts to per-session bridgeWorker
// instances so concurrent P2P terminals execute in parallel while preserving
// each session's native agent continuity and sharing one replay guard.
type bridgeWorkerPool struct {
	mu           sync.Mutex
	template     *bridgeWorker
	sharedReplay *bridgeReplayGuard
	workers      map[string]*bridgePoolEntry
	order        []string
	closed       bool
	idleTTL      time.Duration
}

func newBridgeWorkerPool(cmdline, localPeerPubHex, ownerPubHex, storeDir string) (*bridgeWorkerPool, error) {
	tmpl, err := newBridgeWorker(cmdline, localPeerPubHex, ownerPubHex, storeDir)
	if err != nil {
		return nil, err
	}
	return &bridgeWorkerPool{
		template:     tmpl,
		sharedReplay: tmpl.replay,
		workers:      make(map[string]*bridgePoolEntry),
		idleTTL:      bridgeIdleWorkerTTL,
	}, nil
}

func (p *bridgeWorkerPool) reapIdleLocked(now time.Time) []*bridgeWorker {
	if p.idleTTL <= 0 {
		return nil
	}
	var evicted []*bridgeWorker
	keep := p.order[:0]
	for _, k := range p.order {
		e := p.workers[k]
		if e == nil {
			continue
		}
		last := time.Unix(0, e.lastUsed.Load())
		if e.inFlight.Load() == 0 && !last.IsZero() && now.Sub(last) >= p.idleTTL {
			delete(p.workers, k)
			evicted = append(evicted, e.worker)
			continue
		}
		keep = append(keep, k)
	}
	p.order = keep
	return evicted
}

func (p *bridgeWorkerPool) acquireWorker(sessionID string) *bridgePoolEntry {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	now := time.Now()
	toClose := p.reapIdleLocked(now)

	key := sessionID
	if key == "" {
		key = "_default"
	}
	if e, ok := p.workers[key]; ok {
		e.inFlight.Add(1)
		e.lastUsed.Store(now.UnixNano())
		p.touchLocked(key)
		p.mu.Unlock()
		for _, old := range toClose {
			go func(w *bridgeWorker) { _ = w.Close() }(old)
		}
		return e
	}
	if len(p.order) >= maxBridgeSessionWorkers {
		// Prefer evicting the oldest idle worker so active turns keep continuity.
		victimIdx := 0
		for i, k := range p.order {
			if e := p.workers[k]; e != nil && e.inFlight.Load() == 0 {
				victimIdx = i
				break
			}
		}
		victimKey := p.order[victimIdx]
		copy(p.order[victimIdx:], p.order[victimIdx+1:])
		p.order = p.order[:len(p.order)-1]
		if victim := p.workers[victimKey]; victim != nil {
			toClose = append(toClose, victim.worker)
		}
		delete(p.workers, victimKey)
	}
	argvCopy := append([]string(nil), p.template.argv...)
	w := &bridgeWorker{
		argv:            argvCopy,
		localPeerPubHex: p.template.localPeerPubHex,
		ownerPubHex:     p.template.ownerPubHex,
		replay:          p.sharedReplay,
	}
	e := &bridgePoolEntry{worker: w}
	e.inFlight.Store(1)
	e.lastUsed.Store(now.UnixNano())
	p.workers[key] = e
	p.order = append(p.order, key)
	p.mu.Unlock()

	for _, old := range toClose {
		go func(oldW *bridgeWorker) { _ = oldW.Close() }(old)
	}
	return e
}

func (p *bridgeWorkerPool) touchLocked(key string) {
	for i, k := range p.order {
		if k == key {
			copy(p.order[i:], p.order[i+1:])
			p.order[len(p.order)-1] = key
			return
		}
	}
}

func (p *bridgeWorkerPool) Execute(ctx context.Context, prompt p2pwire.PromptEnvelope, emit func(string)) (string, error) {
	return p.ExecuteInteractive(ctx, prompt, emit, nil)
}

func (p *bridgeWorkerPool) ExecuteInteractive(ctx context.Context, prompt p2pwire.PromptEnvelope, emit func(string), askOwner AskCallback) (string, error) {
	e := p.acquireWorker(prompt.SessionID)
	if e == nil {
		return "", ErrClosed
	}
	defer func() {
		e.lastUsed.Store(time.Now().UnixNano())
		e.inFlight.Add(-1)
	}()
	return e.worker.ExecuteInteractive(ctx, prompt, emit, askOwner)
}

func (p *bridgeWorkerPool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	toClose := make([]*bridgeWorker, 0, len(p.workers)+1)
	for _, e := range p.workers {
		toClose = append(toClose, e.worker)
	}
	p.workers = nil
	p.order = nil
	tmpl := p.template
	p.mu.Unlock()

	var firstErr error
	for _, w := range toClose {
		if err := w.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if tmpl != nil {
		if err := tmpl.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}
