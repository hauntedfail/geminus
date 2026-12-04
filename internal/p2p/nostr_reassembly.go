package p2p

import (
	"encoding/base64"
	"encoding/binary"
	"time"
)

const maxNostrChunks = (MaxWireFrameBytes + nostrChunkRawBytes - 1) / nostrChunkRawBytes

type nostrReassembly struct {
	total  uint16
	chunks map[uint16][]byte
	bytes  int
	seenAt time.Time
}

// handleIncomingEvent validates kind, #p tag, base64 payload, chunk header,
// NIP-01 event ID, and BIP-340 Schnorr signature strictly BEFORE deduplication
// so forged or malformed events can never poison dedupSet.
func (c *NostrFrameConn) handleIncomingEvent(ev nostrEvent) {
	if ev.Kind != NostrEphemeralKind || ev.ID == "" {
		return
	}
	if !nostrEventHasPTag(ev.Tags, c.recvTag) {
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(ev.Content)
	if err != nil || len(decoded) < nostrChunkHeaderBytes {
		return
	}
	msgID := binary.BigEndian.Uint32(decoded[0:4])
	idx := binary.BigEndian.Uint16(decoded[4:6])
	total := binary.BigEndian.Uint16(decoded[6:8])
	chunk := decoded[8:]
	if total == 0 || total > maxNostrChunks || idx >= total || len(chunk) > nostrChunkRawBytes {
		return
	}
	if total == 1 && len(chunk) > MaxWireFrameBytes {
		return
	}
	if err := nostrVerifyEvent(ev); err != nil {
		return
	}
	if !c.markEventSeen(ev.ID) {
		return
	}
	if total == 1 {
		c.enqueueFrame(chunk)
		return
	}
	full := c.reassembleChunk(msgID, idx, total, chunk)
	if full != nil {
		c.enqueueFrame(full)
	}
}

func (c *NostrFrameConn) markEventSeen(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.dedupSet[id]; exists {
		return false
	}
	if len(c.dedupOrder) >= nostrDedupCap {
		oldest := c.dedupOrder[0]
		delete(c.dedupSet, oldest)
		copy(c.dedupOrder, c.dedupOrder[1:])
		c.dedupOrder = c.dedupOrder[:len(c.dedupOrder)-1]
	}
	c.dedupSet[id] = struct{}{}
	c.dedupOrder = append(c.dedupOrder, id)
	return true
}

func (c *NostrFrameConn) reassembleChunk(msgID uint32, idx, total uint16, chunk []byte) []byte {
	if total == 0 || total > maxNostrChunks || idx >= total {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for id, r := range c.reassembly {
		if now.Sub(r.seenAt) > nostrReassemblyTTL {
			delete(c.reassembly, id)
		}
	}
	r, ok := c.reassembly[msgID]
	if !ok {
		if len(c.reassembly) >= nostrMaxReassembly {
			return nil
		}
		r = &nostrReassembly{
			total:  total,
			chunks: make(map[uint16][]byte, total),
			seenAt: now,
		}
		c.reassembly[msgID] = r
	}
	if r.total != total {
		return nil
	}
	if _, dup := r.chunks[idx]; !dup {
		if r.bytes+len(chunk) > MaxWireFrameBytes {
			delete(c.reassembly, msgID)
			return nil
		}
		cp := make([]byte, len(chunk))
		copy(cp, chunk)
		r.chunks[idx] = cp
		r.bytes += len(chunk)
	}
	r.seenAt = now
	if len(r.chunks) < int(total) {
		return nil
	}
	out := make([]byte, 0, r.bytes)
	for i := uint16(0); i < total; i++ {
		part, ok := r.chunks[i]
		if !ok {
			return nil
		}
		out = append(out, part...)
	}
	delete(c.reassembly, msgID)
	return out
}

func (c *NostrFrameConn) enqueueFrame(frame []byte) {
	cp := make([]byte, len(frame))
	copy(cp, frame)
	select {
	case c.inFrames <- cp:
	default:
	}
}
