//go:build !darwin && !linux

package tui

import (
	"io"
	"os"
	"sync"
)

// InputReader wraps an *os.File so a blocked Read can be cancelled cleanly
// without closing the underlying file descriptor.
type InputReader struct {
	in *os.File

	mu     sync.Mutex
	closed bool
}

// NewInputReader creates a cancellable reader over in.
func NewInputReader(in *os.File) *InputReader {
	return &InputReader{in: in}
}

// Read reads from in unless Close has been called.
func (r *InputReader) Read(buf []byte) (int, error) {
	if r == nil || r.in == nil {
		return 0, io.EOF
	}
	r.mu.Lock()
	closed := r.closed
	r.mu.Unlock()
	if closed {
		return 0, io.EOF
	}
	return r.in.Read(buf)
}

// Close cancels any pending synchronous read on in.
func (r *InputReader) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	in := r.in
	r.mu.Unlock()
	CancelInputRead(in)
}
