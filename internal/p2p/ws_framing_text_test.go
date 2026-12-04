package p2p

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

func withShortWSControlTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	orig := wsControlWriteTimeout
	wsControlWriteTimeout = d
	t.Cleanup(func() {
		wsControlWriteTimeout = orig
	})
}

func writeRawWSFrame(w io.Writer, fin bool, op byte, masked bool, payload []byte) error {
	var hdr [14]byte
	if fin {
		hdr[0] = 0x80 | (op & 0x0f)
	} else {
		hdr[0] = op & 0x0f
	}
	n := 2
	maskBit := byte(0)
	if masked {
		maskBit = 0x80
	}
	switch {
	case len(payload) <= 125:
		hdr[1] = maskBit | byte(len(payload))
	case len(payload) <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
		n = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(len(payload)))
		n = 10
	}
	var mask [4]byte
	if masked {
		mask = [4]byte{0x12, 0x34, 0x56, 0x78}
		copy(hdr[n:n+4], mask[:])
		n += 4
	}
	if _, err := w.Write(hdr[:n]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	if !masked {
		_, err := w.Write(payload)
		return err
	}
	out := make([]byte, len(payload))
	for i := range payload {
		out[i] = payload[i] ^ mask[i&3]
	}
	_, err := w.Write(out)
	return err
}

func readRawWSFrame(r *bufio.Reader) (fin bool, op byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err = io.ReadFull(r, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = hdr[0]&0x80 != 0
	op = hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	plen := uint64(hdr[1] & 0x7f)
	switch plen {
	case 126:
		var ext [2]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err = io.ReadFull(r, ext[:]); err != nil {
			return false, 0, nil, err
		}
		plen = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err = io.ReadFull(r, mask[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, plen)
	if _, err = io.ReadFull(r, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i&3]
		}
	}
	return fin, op, payload, nil
}

func makeRawPipeWS(t *testing.T, client bool) (ws *wsConn, peer net.Conn) {
	t.Helper()
	c1, c2 := net.Pipe()
	t.Cleanup(func() {
		_ = c1.Close()
		_ = c2.Close()
	})
	return newWSConn(c1, bufio.NewReader(c1), client), c2
}

// Finding 1: Aggregate message size limit applies only to data frames, so
// interleaved control frames (Ping/Pong) do not count against wsMaxPayload.
func TestReadTextMaxPayloadWithInterleavedControlFrames(t *testing.T) {
	ws, peer := makeRawPipeWS(t, true)
	peerReader := bufio.NewReader(peer)

	fullText := bytes.Repeat([]byte("a"), wsMaxPayload)
	ping1 := []byte("p")
	ping125 := bytes.Repeat([]byte("z"), wsMaxControlPayload)

	peerErr := make(chan error, 1)
	go func() {
		if err := writeRawWSFrame(peer, false, wsOpText, false, fullText); err != nil {
			peerErr <- err
			return
		}
		if err := writeRawWSFrame(peer, true, wsOpPing, false, ping1); err != nil {
			peerErr <- err
			return
		}
		fin, op, gotPong1, err := readRawWSFrame(peerReader)
		if err != nil {
			peerErr <- err
			return
		}
		if !fin || op != wsOpPong || !bytes.Equal(gotPong1, ping1) {
			peerErr <- errors.New("unexpected first pong frame")
			return
		}
		if err := writeRawWSFrame(peer, true, wsOpPing, false, ping125); err != nil {
			peerErr <- err
			return
		}
		fin, op, gotPong125, err := readRawWSFrame(peerReader)
		if err != nil {
			peerErr <- err
			return
		}
		if !fin || op != wsOpPong || !bytes.Equal(gotPong125, ping125) {
			peerErr <- errors.New("unexpected 125-byte pong frame")
			return
		}
		if err := writeRawWSFrame(peer, true, wsOpCont, false, nil); err != nil {
			peerErr <- err
			return
		}
		peerErr <- nil
	}()

	got, err := ws.ReadText()
	if err != nil {
		t.Fatalf("ReadText() failed on max-size text with interleaved pings: %v", err)
	}
	if len(got) != wsMaxPayload || !bytes.Equal(got, fullText) {
		t.Fatalf("ReadText() payload mismatch: got %d bytes, want %d", len(got), wsMaxPayload)
	}
	if err := <-peerErr; err != nil {
		t.Fatalf("peer error: %v", err)
	}
}

func TestReadTextOversizedDataFramesRejected(t *testing.T) {
	t.Run("continuation_exceeds_max_payload", func(t *testing.T) {
		ws, peer := makeRawPipeWS(t, true)
		fullText := bytes.Repeat([]byte("a"), wsMaxPayload)

		go func() {
			_ = writeRawWSFrame(peer, false, wsOpText, false, fullText)
			_ = writeRawWSFrame(peer, true, wsOpCont, false, []byte("x"))
		}()

		_, err := ws.ReadText()
		if !errors.Is(err, ErrOversizedFrame) {
			t.Fatalf("ReadText() err = %v, want ErrOversizedFrame", err)
		}
	})

	t.Run("single_text_frame_exceeds_max_payload", func(t *testing.T) {
		ws, peer := makeRawPipeWS(t, true)

		go func() {
			// Write only the frame header declaring wsMaxPayload+1 bytes;
			// ReadText must reject before reading the payload.
			var hdr [10]byte
			hdr[0] = 0x80 | wsOpText
			hdr[1] = 127
			binary.BigEndian.PutUint64(hdr[2:10], uint64(wsMaxPayload+1))
			_, _ = peer.Write(hdr[:])
		}()

		_, err := ws.ReadText()
		if !errors.Is(err, ErrOversizedFrame) {
			t.Fatalf("ReadText() err = %v, want ErrOversizedFrame", err)
		}
	})
}

// Finding 2: Reject non-final or >125-byte control frames before processing,
// while still answering valid 125-byte final Ping frames with Pong.
func TestReadTextRejectsInvalidControlFrames(t *testing.T) {
	cases := []struct {
		name    string
		fin     bool
		op      byte
		payload []byte
	}{
		{name: "non_final_ping", fin: false, op: wsOpPing, payload: []byte("hi")},
		{name: "oversized_ping_126", fin: true, op: wsOpPing, payload: bytes.Repeat([]byte("p"), 126)},
		{name: "non_final_pong", fin: false, op: wsOpPong, payload: []byte("hi")},
		{name: "oversized_pong_126", fin: true, op: wsOpPong, payload: bytes.Repeat([]byte("o"), 126)},
		{name: "non_final_close", fin: false, op: wsOpClose, payload: nil},
		{name: "oversized_close_126", fin: true, op: wsOpClose, payload: bytes.Repeat([]byte("c"), 126)},
		{name: "unknown_control_opcode", fin: true, op: 0x0B, payload: nil},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws, peer := makeRawPipeWS(t, true)

			// Monitor peer reads to verify no Pong or Close reply is sent.
			replyCh := make(chan []byte, 1)
			go func() {
				buf := make([]byte, 256)
				n, _ := peer.Read(buf)
				replyCh <- buf[:n]
			}()

			go func() {
				_ = writeRawWSFrame(peer, tc.fin, tc.op, false, tc.payload)
			}()

			_, err := ws.ReadText()
			if !errors.Is(err, ErrWSProtocol) {
				t.Fatalf("ReadText() err = %v, want ErrWSProtocol", err)
			}
			// Closing local conn unblocks peer.Read immediately if nothing was written.
			_ = ws.Close()
			if reply := <-replyCh; len(reply) != 0 {
				t.Fatalf("expected no control reply on invalid frame, got %d bytes: %x", len(reply), reply)
			}
		})
	}
}

func TestReadTextAcceptsMaxControlPing125Bytes(t *testing.T) {
	ws, peer := makeRawPipeWS(t, true)
	peerReader := bufio.NewReader(peer)
	pingPayload := bytes.Repeat([]byte("k"), wsMaxControlPayload)

	peerErr := make(chan error, 1)
	go func() {
		if err := writeRawWSFrame(peer, true, wsOpPing, false, pingPayload); err != nil {
			peerErr <- err
			return
		}
		fin, op, got, err := readRawWSFrame(peerReader)
		if err != nil {
			peerErr <- err
			return
		}
		if !fin || op != wsOpPong || !bytes.Equal(got, pingPayload) {
			peerErr <- errors.New("unexpected pong for 125-byte ping")
			return
		}
		if err := writeRawWSFrame(peer, true, wsOpText, false, []byte("after-ping")); err != nil {
			peerErr <- err
			return
		}
		peerErr <- nil
	}()

	got, err := ws.ReadText()
	if err != nil {
		t.Fatalf("ReadText() failed: %v", err)
	}
	if string(got) != "after-ping" {
		t.Fatalf("ReadText() = %q, want %q", got, "after-ping")
	}
	if err := <-peerErr; err != nil {
		t.Fatalf("peer error: %v", err)
	}
}

// Finding 3: A stalled peer that sends Ping and stops reading cannot hold
// ReadText (or rmu) indefinitely because Pong writes use a bounded deadline.
func TestReadTextStalledPeerPingTimesOut(t *testing.T) {
	withShortWSControlTimeout(t, 60*time.Millisecond)
	ws, peer := makeRawPipeWS(t, true)

	// Send Ping and never read from peer so Pong write blocks on net.Pipe.
	go func() {
		_ = writeRawWSFrame(peer, true, wsOpPing, false, []byte("stall"))
	}()

	errCh := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := ws.ReadText()
		errCh <- err
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("ReadText() err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("ReadText() took %v to time out stalled Pong write", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadText() hung indefinitely on stalled Ping peer")
	}

	// Verify rmu was released and the connection is closed.
	done := make(chan error, 1)
	go func() {
		_, err := ws.ReadText()
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected subsequent ReadText on closed conn to fail")
		}
	case <-time.After(time.Second):
		t.Fatal("subsequent ReadText blocked; rmu may still be held")
	}
}

// Finding 4: Reply to a peer-initiated Close once with a bounded deadline,
// and never send a duplicate Close when the local side already initiated Close.
func TestReadTextPeerInitiatedCloseRepliesOnce(t *testing.T) {
	cases := []struct {
		name        string
		peerPayload []byte
		wantReply   []byte
	}{
		{
			name:        "echoes_normal_status_code",
			peerPayload: append([]byte{0x03, 0xe8}, []byte("bye")...), // 1000 + reason
			wantReply:   []byte{0x03, 0xe8},
		},
		{
			name:        "empty_close_payload",
			peerPayload: nil,
			wantReply:   []byte{},
		},
		{
			name:        "does_not_echo_forbidden_status_code",
			peerPayload: []byte{0x03, 0xed}, // 1005 (forbidden on wire)
			wantReply:   []byte{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ws, peer := makeRawPipeWS(t, true)
			peerReader := bufio.NewReader(peer)

			type closeObservation struct {
				fin     bool
				op      byte
				payload []byte
				err     error
				extra   error
			}
			obsCh := make(chan closeObservation, 1)
			go func() {
				if err := writeRawWSFrame(peer, true, wsOpClose, false, tc.peerPayload); err != nil {
					obsCh <- closeObservation{err: err}
					return
				}
				fin, op, payload, err := readRawWSFrame(peerReader)
				if err != nil {
					obsCh <- closeObservation{err: err}
					return
				}
				// Wait for local ws.Close() and confirm no second frame arrives.
				_, _, _, extraErr := readRawWSFrame(peerReader)
				obsCh <- closeObservation{fin: fin, op: op, payload: payload, extra: extraErr}
			}()

			_, err := ws.ReadText()
			if !errors.Is(err, io.EOF) {
				t.Fatalf("ReadText() err = %v, want io.EOF", err)
			}
			_ = ws.Close()

			obs := <-obsCh
			if obs.err != nil {
				t.Fatalf("peer failed reading Close reply: %v", obs.err)
			}
			if !obs.fin || obs.op != wsOpClose {
				t.Fatalf("peer got fin=%v op=0x%x, want fin=true op=0x%x", obs.fin, obs.op, wsOpClose)
			}
			if !bytes.Equal(obs.payload, tc.wantReply) {
				t.Fatalf("Close reply payload = %x, want %x", obs.payload, tc.wantReply)
			}
			if !errors.Is(obs.extra, io.EOF) {
				t.Fatalf("expected EOF after single Close reply, got %v", obs.extra)
			}
		})
	}
}

func TestReadTextLocalInitiatedCloseDoesNotDuplicateReply(t *testing.T) {
	ws, peer := makeRawPipeWS(t, true)
	peerReader := bufio.NewReader(peer)

	closeCode := []byte{0x03, 0xe8} // 1000
	peerErr := make(chan error, 1)
	extraFrameCh := make(chan error, 1)

	go func() {
		// Expect the single locally-initiated Close frame.
		fin, op, payload, err := readRawWSFrame(peerReader)
		if err != nil {
			peerErr <- err
			return
		}
		if !fin || op != wsOpClose || !bytes.Equal(payload, closeCode) {
			peerErr <- errors.New("unexpected local-initiated Close frame")
			return
		}
		// Send peer's Close acknowledgement back.
		if err := writeRawWSFrame(peer, true, wsOpClose, false, closeCode); err != nil {
			peerErr <- err
			return
		}
		peerErr <- nil

		// After ReadText processes peer's Close and local closes, no second Close frame may be sent.
		_, _, _, extraErr := readRawWSFrame(peerReader)
		extraFrameCh <- extraErr
	}()

	if err := ws.writeFrame(wsOpClose, closeCode); err != nil {
		t.Fatalf("local writeFrame(wsOpClose) failed: %v", err)
	}
	// A duplicate explicit writeFrame(wsOpClose) must also be a no-op.
	if err := ws.writeFrame(wsOpClose, closeCode); err != nil {
		t.Fatalf("second writeFrame(wsOpClose) failed: %v", err)
	}

	_, err := ws.ReadText()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("ReadText() err = %v, want io.EOF", err)
	}
	_ = ws.Close()

	if err := <-peerErr; err != nil {
		t.Fatalf("peer close handshake error: %v", err)
	}
	if extraErr := <-extraFrameCh; !errors.Is(extraErr, io.EOF) {
		t.Fatalf("expected EOF with no duplicate Close frame, got err=%v", extraErr)
	}
}

func TestReadTextPeerCloseStalledPeerUnblocks(t *testing.T) {
	withShortWSControlTimeout(t, 60*time.Millisecond)
	ws, peer := makeRawPipeWS(t, true)

	// Peer writes Close and stops reading so the Close reply write times out.
	go func() {
		_ = writeRawWSFrame(peer, true, wsOpClose, false, []byte{0x03, 0xe8})
	}()

	errCh := make(chan error, 1)
	start := time.Now()
	go func() {
		_, err := ws.ReadText()
		errCh <- err
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("ReadText() err = %v, want io.EOF", err)
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("ReadText() took %v to unblock on stalled Close peer", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ReadText() hung indefinitely replying to Close from stalled peer")
	}
}

func TestWSConnCloseAndReadRaceFree(t *testing.T) {
	ws, peer := makeRawPipeWS(t, true)

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		_ = writeRawWSFrame(peer, true, wsOpClose, false, []byte{0x03, 0xe8})
	}()
	go func() {
		defer wg.Done()
		_, _ = ws.ReadText()
	}()
	go func() {
		defer wg.Done()
		_ = ws.Close()
	}()
	wg.Wait()
}

// Finding 5: Validate UTF-8 on the complete reassembled text message for both
// single-frame and fragmented messages without rejecting valid multibyte runes
// split across fragment boundaries.
func TestReadTextUTF8Validation(t *testing.T) {
	t.Run("valid_single_frame_utf8", func(t *testing.T) {
		ws, peer := makeRawPipeWS(t, true)
		want := "hello 世界 🚀"
		go func() {
			_ = writeRawWSFrame(peer, true, wsOpText, false, []byte(want))
		}()

		got, err := ws.ReadText()
		if err != nil {
			t.Fatalf("ReadText() failed: %v", err)
		}
		if string(got) != want {
			t.Fatalf("ReadText() = %q, want %q", got, want)
		}
	})

	t.Run("valid_multibyte_split_across_fragments", func(t *testing.T) {
		ws, peer := makeRawPipeWS(t, true)
		peerReader := bufio.NewReader(peer)

		// Split 4-byte '🚀' (F0 9F 9A 80) and 3-byte 'あ' (E3 81 82) across 3 fragments,
		// with a Ping interleaved mid-rune.
		frag1 := []byte{'h', 'i', ' ', 0xf0, 0x9f}
		frag2 := []byte{0x9a, 0x80, ' ', 0xe3}
		frag3 := []byte{0x81, 0x82, '!'}
		want := "hi 🚀 あ!"

		peerErr := make(chan error, 1)
		go func() {
			if err := writeRawWSFrame(peer, false, wsOpText, false, frag1); err != nil {
				peerErr <- err
				return
			}
			if err := writeRawWSFrame(peer, true, wsOpPing, false, []byte("mid")); err != nil {
				peerErr <- err
				return
			}
			fin, op, pong, err := readRawWSFrame(peerReader)
			if err != nil {
				peerErr <- err
				return
			}
			if !fin || op != wsOpPong || string(pong) != "mid" {
				peerErr <- errors.New("unexpected interleaved pong")
				return
			}
			if err := writeRawWSFrame(peer, false, wsOpCont, false, frag2); err != nil {
				peerErr <- err
				return
			}
			if err := writeRawWSFrame(peer, true, wsOpCont, false, frag3); err != nil {
				peerErr <- err
				return
			}
			peerErr <- nil
		}()

		got, err := ws.ReadText()
		if err != nil {
			t.Fatalf("ReadText() failed on valid split UTF-8: %v", err)
		}
		if string(got) != want {
			t.Fatalf("ReadText() = %q, want %q", got, want)
		}
		if err := <-peerErr; err != nil {
			t.Fatalf("peer error: %v", err)
		}
	})

	t.Run("invalid_single_frame_utf8", func(t *testing.T) {
		badPayloads := [][]byte{
			{0xff, 0xfe},           // invalid bytes
			{'o', 'k', 0xe3, 0x81}, // truncated 3-byte rune
			{0xed, 0xa0, 0x80},     // UTF-16 surrogate half
			{0xc0, 0xaf},           // overlong encoding
		}
		for _, bad := range badPayloads {
			ws, peer := makeRawPipeWS(t, true)
			go func(p []byte) {
				_ = writeRawWSFrame(peer, true, wsOpText, false, p)
			}(bad)

			_, err := ws.ReadText()
			if !errors.Is(err, ErrWSProtocol) {
				t.Fatalf("ReadText(%x) err = %v, want ErrWSProtocol", bad, err)
			}
		}
	})

	t.Run("invalid_fragmented_utf8", func(t *testing.T) {
		ws, peer := makeRawPipeWS(t, true)
		go func() {
			_ = writeRawWSFrame(peer, false, wsOpText, false, []byte{'h', 'i', ' ', 0xf0, 0x9f})
			_ = writeRawWSFrame(peer, true, wsOpCont, false, []byte{'!'})
		}()

		_, err := ws.ReadText()
		if !errors.Is(err, ErrWSProtocol) {
			t.Fatalf("ReadText() on invalid fragmented UTF-8 err = %v, want ErrWSProtocol", err)
		}
	})
}
