package p2pcrypto

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

const (
	// FrameHeaderBytes is the fixed unencrypted AAD header size of a Layer 2 frame.
	FrameHeaderBytes = 24
	// PlainPrefixBytes is the encrypted inner prefix: 4B payload_len + 1B stream + 1B kind.
	PlainPrefixBytes = 6
	// AEADTagBytes is the Poly1305 authentication tag length.
	AEADTagBytes = 16
	// FrameOverhead is the exact wire overhead for a data frame without ratchet keys (46 bytes).
	FrameOverhead = FrameHeaderBytes + PlainPrefixBytes + AEADTagBytes

	// Declared strict size buckets (IF-6 / G2).
	BucketSmall  = 256
	BucketMedium = 1024
	BucketLarge  = 4096

	// DefaultCoalesceWindow sits in the middle of the P-CERT v1 40-80ms window.
	DefaultCoalesceWindow = 50 * time.Millisecond
	MinCoalesceWindow     = 40 * time.Millisecond
	MaxCoalesceWindow     = 80 * time.Millisecond
)

// Frame kinds inside the encrypted Layer 2 payload.
const (
	FrameKindData  uint8 = 1
	FrameKindCover uint8 = 2
)

var (
	ErrFrameTruncated = errors.New("p2pcrypto: padded frame truncated or invalid")
)

// BucketSizeForWire rounds a required total wire length into the strict
// declared bucket set {256, 1024, 4096} or exact multiples of 4096.
func BucketSizeForWire(minWireLen int) int {
	if minWireLen <= BucketSmall {
		return BucketSmall
	}
	if minWireLen <= BucketMedium {
		return BucketMedium
	}
	if minWireLen <= BucketLarge {
		return BucketLarge
	}
	return ((minWireLen + BucketLarge - 1) / BucketLarge) * BucketLarge
}

// BucketSize computes the total wire frame length for a standard data payload
// of length payloadLen (ratchetHdrLen == 0).
func BucketSize(payloadLen int) int {
	if payloadLen < 0 {
		payloadLen = 0
	}
	return BucketSizeForWire(payloadLen + FrameOverhead)
}

// IsValidBucket reports whether wireLen belongs strictly to the declared
// P-CERT v1 bucket set ({256, 1024, 4096} or positive multiples of 4096).
func IsValidBucket(wireLen int) bool {
	if wireLen == BucketSmall || wireLen == BucketMedium || wireLen == BucketLarge {
		return true
	}
	return wireLen > BucketLarge && wireLen%BucketLarge == 0
}

// packPaddedPlaintext builds the inner plaintext buffer sized so that
// FrameHeaderBytes + ratchetHdrLen + len(out) + AEADTagBytes == BucketSizeForWire(...).
func packPaddedPlaintext(streamClass, kind uint8, payload []byte, ratchetHdrLen int) ([]byte, error) {
	minWire := FrameHeaderBytes + ratchetHdrLen + PlainPrefixBytes + len(payload) + AEADTagBytes
	targetWire := BucketSizeForWire(minWire)
	plainLen := targetWire - FrameHeaderBytes - ratchetHdrLen - AEADTagBytes

	buf := make([]byte, plainLen)
	binary.BigEndian.PutUint32(buf[0:4], uint32(len(payload)))
	buf[4] = streamClass
	buf[5] = kind
	copy(buf[PlainPrefixBytes:], payload)
	padStart := PlainPrefixBytes + len(payload)
	if padStart < len(buf) {
		if _, err := rand.Read(buf[padStart:]); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

// unpackPaddedPlaintext strips bucket padding after AEAD verification.
func unpackPaddedPlaintext(plain []byte) (streamClass, kind uint8, payload []byte, err error) {
	if len(plain) < PlainPrefixBytes {
		return 0, 0, nil, ErrFrameTruncated
	}
	n := int(binary.BigEndian.Uint32(plain[0:4]))
	if n < 0 || PlainPrefixBytes+n > len(plain) {
		return 0, 0, nil, ErrFrameTruncated
	}
	streamClass = plain[4]
	kind = plain[5]
	payload = append([]byte(nil), plain[PlainPrefixBytes:PlainPrefixBytes+n]...)
	return streamClass, kind, payload, nil
}

// CoalescedBatch is emitted by StreamCoalescer on each fixed micro-cadence tick.
type CoalescedBatch struct {
	Data  []byte
	Cover bool
}

// StreamCoalescer buffers rapid token-by-token LLM output deltas and emits
// micro-batched payloads on a fixed 40-80ms cadence to mitigate Weiss et al.
// token-length and inter-token timing side channels (G2).
type StreamCoalescer struct {
	// Lock ordering: always acquire emitMu before mu.
	// Push only acquires mu so callers never block during emitFn execution.
	emitMu   sync.Mutex
	mu       sync.Mutex
	buf      []byte
	window   time.Duration
	cover    bool
	emitFn   func(CoalescedBatch) error
	firstErr error
	stopCh   chan struct{}
	doneCh   chan struct{}
	started  bool
	stopped  bool
}

// NewStreamCoalescer creates a coalescer clamped to [40ms, 80ms].
// If emitCover is true, idle ticks emit a cover batch so traffic cadence stays flat.
func NewStreamCoalescer(window time.Duration, emitCover bool, emitFn func(CoalescedBatch) error) *StreamCoalescer {
	if window <= 0 {
		window = DefaultCoalesceWindow
	}
	if window < MinCoalesceWindow {
		window = MinCoalesceWindow
	}
	if window > MaxCoalesceWindow {
		window = MaxCoalesceWindow
	}
	return &StreamCoalescer{
		window: window,
		cover:  emitCover,
		emitFn: emitFn,
		stopCh: make(chan struct{}),
		doneCh: make(chan struct{}),
	}
}

// Window returns the active clamped micro-batch cadence.
func (c *StreamCoalescer) Window() time.Duration {
	return c.window
}

// Start begins periodic coalescing ticks.
func (c *StreamCoalescer) Start() {
	c.mu.Lock()
	if c.started || c.stopped {
		c.mu.Unlock()
		return
	}
	c.started = true
	c.mu.Unlock()

	go func() {
		defer close(c.doneCh)
		tk := time.NewTicker(c.window)
		defer tk.Stop()
		for {
			select {
			case <-c.stopCh:
				return
			case <-tk.C:
				if err := c.flushTick(); err != nil {
					c.mu.Lock()
					if c.firstErr == nil {
						c.firstErr = err
					}
					c.mu.Unlock()
				}
			}
		}
	}()
}

// Push appends a token delta into the current coalescing window.
func (c *StreamCoalescer) Push(delta []byte) {
	if len(delta) == 0 {
		return
	}
	c.mu.Lock()
	c.buf = append(c.buf, delta...)
	c.mu.Unlock()
}

func (c *StreamCoalescer) flushTick() error {
	c.emitMu.Lock()
	defer c.emitMu.Unlock()

	c.mu.Lock()
	data := c.buf
	c.buf = nil
	emitCover := c.cover
	fn := c.emitFn
	c.mu.Unlock()

	if fn == nil {
		return nil
	}
	if len(data) > 0 {
		return fn(CoalescedBatch{Data: data, Cover: false})
	}
	if emitCover {
		return fn(CoalescedBatch{Data: nil, Cover: true})
	}
	return nil
}

// Flush immediately drains any buffered deltas (e.g. on tool call or turn completion).
func (c *StreamCoalescer) Flush() error {
	c.emitMu.Lock()
	defer c.emitMu.Unlock()

	c.mu.Lock()
	data := c.buf
	c.buf = nil
	fn := c.emitFn
	c.mu.Unlock()
	if len(data) == 0 || fn == nil {
		return nil
	}
	return fn(CoalescedBatch{Data: data, Cover: false})
}

// Close flushes remaining data and stops the ticker goroutine.
func (c *StreamCoalescer) Close() error {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return nil
	}
	c.stopped = true
	started := c.started
	close(c.stopCh)
	c.mu.Unlock()

	if started {
		<-c.doneCh
	}
	if err := c.Flush(); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.firstErr
}
