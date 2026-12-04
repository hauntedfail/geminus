package p2p

import (
	"context"
	"encoding/binary"
	"io"
	"time"
	"unicode/utf8"
)

func (c *wsConn) writeControlFrame(opcode byte, payload []byte) error {
	ctx, cancel := context.WithTimeout(context.Background(), wsControlWriteTimeout)
	defer cancel()
	return c.writeFrameContext(ctx, opcode, payload)
}

func closeReplyPayload(payload []byte) []byte {
	if len(payload) < 2 {
		return nil
	}
	code := binary.BigEndian.Uint16(payload[:2])
	// Never echo status codes that RFC 6455 section 7.4 forbids on the wire.
	if code < 1000 || code == 1004 || code == 1005 || code == 1006 || code == 1015 ||
		(code >= 1016 && code < 3000) || code >= 5000 {
		return nil
	}
	return payload[:2]
}

func (c *wsConn) replyClose(payload []byte) {
	if c.closeSent.Load() {
		return
	}
	_ = c.writeControlFrame(wsOpClose, closeReplyPayload(payload))
}

// ReadText reads one complete RFC 6455 text message (handling continuation
// frames and control ping/pong/close frames) for text-based protocols such as Nostr.
func (c *wsConn) ReadText() ([]byte, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()

	var msg []byte
	inFrag := false
	for {
		if rd := time.Duration(c.readTimeout.Load()); rd > 0 {
			_ = c.conn.SetReadDeadline(time.Now().Add(rd))
		}
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := hdr[0]&0x80 != 0
		op := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		plen := uint64(hdr[1] & 0x7f)

		isControl := op&0x08 != 0
		if isControl {
			// RFC 6455 section 5.5: control frames MUST NOT be fragmented and
			// MUST have a payload length of 125 bytes or less.
			if !fin || plen > wsMaxControlPayload {
				return nil, ErrWSProtocol
			}
			if op != wsOpPing && op != wsOpPong && op != wsOpClose {
				return nil, ErrWSProtocol
			}
		} else {
			switch op {
			case wsOpText:
				if inFrag {
					return nil, ErrWSProtocol
				}
			case wsOpCont:
				if !inFrag {
					return nil, ErrWSProtocol
				}
			default:
				return nil, ErrWSProtocol
			}
			switch plen {
			case 126:
				var ext [2]byte
				if _, err := io.ReadFull(c.br, ext[:]); err != nil {
					return nil, err
				}
				plen = uint64(binary.BigEndian.Uint16(ext[:]))
			case 127:
				var ext [8]byte
				if _, err := io.ReadFull(c.br, ext[:]); err != nil {
					return nil, err
				}
				plen = binary.BigEndian.Uint64(ext[:])
			}
			// Enforce aggregate payload limit only on data frames contributing text bytes.
			if plen > wsMaxPayload || uint64(len(msg)) > wsMaxPayload-plen {
				return nil, ErrOversizedFrame
			}
		}

		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return nil, err
			}
		}
		data := make([]byte, plen)
		if _, err := io.ReadFull(c.br, data); err != nil {
			return nil, err
		}
		if masked {
			for i := range data {
				data[i] ^= mask[i&3]
			}
		}
		c.touch()

		switch op {
		case wsOpPing:
			if err := c.writeControlFrame(wsOpPong, data); err != nil {
				return nil, err
			}
		case wsOpPong:
			continue
		case wsOpClose:
			c.replyClose(data)
			return nil, io.EOF
		case wsOpText:
			if fin {
				if !utf8.Valid(data) {
					return nil, ErrWSProtocol
				}
				return data, nil
			}
			msg = data
			inFrag = true
		case wsOpCont:
			msg = append(msg, data...)
			if fin {
				if !utf8.Valid(msg) {
					return nil, ErrWSProtocol
				}
				return msg, nil
			}
		default:
			return nil, ErrWSProtocol
		}
	}
}
