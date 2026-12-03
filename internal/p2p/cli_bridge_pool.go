package p2p

import (
	"context"
	"sync"

	"github.com/hauntedfail/geminus/internal/p2pwire"
)

const maxBridgeSessionWorkers = 16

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
	mu              sync.Mutex
	template        *bridgeWorker
	sharedReplay    *bridgeReplayGuard
	workers         map[string]*bridgeWorker
	order           []string
	closed          bool
}

func newBridgeWorkerPool(cmdline, localPeerPubHex, ownerPubHex, storeDir string) (*bridgeWorkerPool, error) {
	tmpl, err := newBridgeWorker(cmdline, localPeerPubHex, ownerPubHex, storeDir)
	if err != nil {
		return nil, err
	}
	return &bridgeWorkerPool{
		template:     tmpl,
		sharedReplay: tmpl.replay,
		workers:      make(map[string]*bridgeWorker),
	}, nil
}

func (p *bridgeWorkerPool) workerForSession(sessionID string) *bridgeWorker {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	key := sessionID
	if key == "" {
		key = "_default"
	}
	if w, ok := p.workers[key]; ok {
		p.touchLocked(key)
		return w
	}
	var evict *bridgeWorker
	if len(p.order) >= maxBridgeSessionWorkers {
		oldest := p.order[0]
		p.order = p.order[1:]
		evict = p.workers[oldest]
		delete(p.workers, oldest)
	}
	argvCopy := append([]string(nil), p.template.argv...)
	w := &bridgeWorker{
		argv:            argvCopy,
		localPeerPubHex: p.template.localPeerPubHex,
		ownerPubHex:     p.template.ownerPubHex,
		replay:          p.sharedReplay,
	}
	p.workers[key] = w
	p.order = append(p.order, key)
	if evict != nil {
		go func(old *bridgeWorker) { _ = old.Close() }(evict)
	}
	return w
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
	w := p.workerForSession(prompt.SessionID)
	if w == nil {
		return "", ErrClosed
	}
	return w.ExecuteInteractive(ctx, prompt, emit, askOwner)
}

func (p *bridgeWorkerPool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	toClose := make([]*bridgeWorker, 0, len(p.workers)+1)
	for _, w := range p.workers {
		toClose = append(toClose, w)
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
