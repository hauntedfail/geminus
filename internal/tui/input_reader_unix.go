//go:build darwin || linux

package tui

import (
	"io"
	"os"
	"sync"
)

// InputReader wraps an *os.File so a blocked Read can be cancelled cleanly
// without closing the underlying file descriptor (e.g. os.Stdin across peer
// switches or /update relaunches).
type InputReader struct {
	in *os.File

	mu     sync.Mutex
	wakeR  *os.File
	wakeW  *os.File
	inRead bool
	closed bool
}

// NewInputReader creates a cancellable reader over in.
func NewInputReader(in *os.File) *InputReader {
	r := &InputReader{in: in}
	if in != nil {
		if pr, pw, err := os.Pipe(); err == nil {
			r.wakeR, r.wakeW = pr, pw
		}
	}
	return r
}

// Read waits until in has bytes available or Close is called. Once Close is
// called, Read returns (0, io.EOF) without consuming any bytes from in.
func (r *InputReader) Read(buf []byte) (int, error) {
	if r == nil || r.in == nil {
		return 0, io.EOF
	}
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return 0, io.EOF
	}
	r.inRead = true
	wakeFD := -1
	if r.wakeR != nil {
		wakeFD = int(r.wakeR.Fd())
	}
	r.mu.Unlock()

	defer func() {
		r.mu.Lock()
		r.inRead = false
		if r.closed && r.wakeR != nil {
			_ = r.wakeR.Close()
			r.wakeR = nil
		}
		r.mu.Unlock()
	}()

	if wakeFD >= 0 {
		readyIn, readyWake, err := selectRead2(int(r.in.Fd()), wakeFD)
		if err != nil {
			return 0, err
		}
		if readyWake || !readyIn {
			return 0, io.EOF
		}
		r.mu.Lock()
		closed := r.closed
		r.mu.Unlock()
		if closed {
			return 0, io.EOF
		}
	}
	return r.in.Read(buf)
}

// Close wakes any blocked Read immediately and prevents further reads from in.
func (r *InputReader) Close() {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return
	}
	r.closed = true
	if r.wakeW != nil {
		_ = r.wakeW.Close()
		r.wakeW = nil
	}
	if !r.inRead && r.wakeR != nil {
		_ = r.wakeR.Close()
		r.wakeR = nil
	}
}
