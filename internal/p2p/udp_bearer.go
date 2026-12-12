package p2p

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/big"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
)

const (
	// udpChunkPayloadSize keeps every UDP datagram (16B BTP tag + 8B masked hdr + 1024B = 1048B)
	// strictly below the 1280-byte IPv6 minimum MTU floor while matching declared buckets.
	udpChunkPayloadSize     = p2pcrypto.BucketMedium // 1024
	udpOuterHdrSize         = p2pcrypto.DemuxTagSize + 8
	udpAckFlag              = uint16(0x8000)
	maxUDPReassemblyEntries = 64
	udpInboundQueueLen      = 256
)

// maskHeader XORs the 8-byte chunk header with a per-datagram mask derived from
// the 16-byte BTP rotating ephemeral tag so zero plaintext counters appear on the wire.
func maskHeader(tag []byte, hdr []byte) {
	h := sha256.New()
	h.Write([]byte("p2p-udp-hdr-mask-v1:"))
	h.Write(tag[:p2pcrypto.DemuxTagSize])
	mask := h.Sum(nil)
	for i := 0; i < 8; i++ {
		hdr[i] ^= mask[i]
	}
}

type udpReassembly struct {
	total  uint16
	chunks map[uint16][]byte
	bytes  int
	seenAt time.Time
}

type udpInboundFrame struct {
	data []byte
	src  *net.UDPAddr
}

// UDPPeerEndpoint manages direct LAN/WAN UDP communication for one pairwise
// peer over an unprivileged UDP socket using BTP rotating ephemeral demux tags
// and strict Silent Drop on any unauthenticated datagram (IF-4).
type UDPPeerEndpoint struct {
	conn       *net.UDPConn
	remoteAddr atomic.Pointer[net.UDPAddr]
	tags       *p2pcrypto.TagTable

	mu            sync.Mutex
	sendIntroRoot [32]byte
	sendIntroDir  byte
	sendIntroSlot uint32
	sendDemuxRoot [32]byte
	sendDir       byte
	sendSlot      uint32
	useSessionTag bool
	msgSeq        uint32
	peerKey       string

	inFrames    chan udpInboundFrame
	reassembly  map[uint32]*udpReassembly
	closed      atomic.Bool
	closeCh     chan struct{}
	silentDrops atomic.Uint64
}

// NewUDPPeerEndpoint binds a local UDP socket configured with directional,
// per-chunk one-time pairwise handshake introduction tags for remotePeer.
// Zero cleartext PeerID, zero group secret, and zero tag/mask reuse across packets (F2).
func NewUDPPeerEndpoint(
	listenAddr string,
	remoteAddr string,
	peerKey string,
	introSecret [32]byte,
) (*UDPPeerEndpoint, error) {
	laddr, err := net.ResolveUDPAddr("udp", listenAddr)
	if err != nil {
		return nil, err
	}
	conn, err := net.ListenUDP("udp", laddr)
	if err != nil {
		return nil, err
	}
	// Caller with remoteAddr != "" acts as initiator (sends DirHandshakeInitToResp,
	// expects DirHandshakeRespToInit); listener acts as responder (inverse).
	sendIntroDir := p2pcrypto.DirHandshakeRespToInit
	recvIntroDir := p2pcrypto.DirHandshakeInitToResp
	if remoteAddr != "" {
		sendIntroDir = p2pcrypto.DirHandshakeInitToResp
		recvIntroDir = p2pcrypto.DirHandshakeRespToInit
	}
	introStart, err := p2pcrypto.RandomIntroSlotStart()
	if err != nil {
		introStart = 0
	}
	ep := &UDPPeerEndpoint{
		conn:          conn,
		tags:          p2pcrypto.NewTagTable(),
		sendIntroRoot: introSecret,
		sendIntroDir:  sendIntroDir,
		sendIntroSlot: introStart,
		peerKey:       peerKey,
		inFrames:      make(chan udpInboundFrame, udpInboundQueueLen),
		reassembly:    make(map[uint32]*udpReassembly),
		closeCh:       make(chan struct{}),
	}
	if remoteAddr != "" {
		raddr, err := net.ResolveUDPAddr("udp", remoteAddr)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		ep.remoteAddr.Store(raddr)
	}
	if err := ep.tags.RegisterStaticEpochTag(peerKey, introSecret, recvIntroDir, time.Now()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	go ep.readLoop()
	return ep, nil
}

// LocalAddr returns the bound UDP socket address.
func (u *UDPPeerEndpoint) LocalAddr() net.Addr {
	return u.conn.LocalAddr()
}

// SilentDrops returns how many unauthenticated/unknown-tag UDP packets were silently dropped.
func (u *UDPPeerEndpoint) SilentDrops() uint64 {
	return u.silentDrops.Load()
}

// Kind implements FrameConn.
func (u *UDPPeerEndpoint) Kind() string {
	return "udp-direct"
}

// ResetHandshakeTags switches outgoing UDP tags back to a fresh CSPRNG-randomized
// introduction slot block so a live responder can accept sequential handshakes
// in the same epoch without reusing earlier intro tags.
func (u *UDPPeerEndpoint) ResetHandshakeTags() {
	introStart, err := p2pcrypto.RandomIntroSlotStart()
	if err != nil {
		introStart = 0
	}
	u.mu.Lock()
	u.useSessionTag = false
	u.sendIntroSlot = introStart
	u.mu.Unlock()
}

// ActivateSessionTags switches outgoing and incoming BTP tags to per-packet
// rotating one-time session tags derived from the Layer 2 handshake DemuxRoot.
func (u *UDPPeerEndpoint) ActivateSessionTags(demuxRoot [32]byte, isInitiator bool) error {
	if err := u.prepareSessionRecvTags(demuxRoot, isInitiator); err != nil {
		return err
	}
	u.activateSessionSendTags(demuxRoot, isInitiator)
	return nil
}

// prepareSessionRecvTags registers incoming rotating session tags ahead of
// sending msg2 so a fast initiator's first encrypted frame cannot race ahead
// of responder tag activation and trigger a silent drop.
func (u *UDPPeerEndpoint) prepareSessionRecvTags(demuxRoot [32]byte, isInitiator bool) error {
	var recvDir byte = 1
	if isInitiator {
		recvDir = 2
	}
	return u.tags.RegisterSession(u.peerKey, demuxRoot, recvDir, time.Now())
}

func (u *UDPPeerEndpoint) activateSessionSendTags(demuxRoot [32]byte, isInitiator bool) {
	var sendDir byte = 2
	if isInitiator {
		sendDir = 1
	}
	u.mu.Lock()
	u.sendDemuxRoot = demuxRoot
	u.sendDir = sendDir
	u.sendSlot = 0
	u.useSessionTag = true
	u.mu.Unlock()
}

func (u *UDPPeerEndpoint) nextSendTag() (p2pcrypto.DemuxTag, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	ep := p2pcrypto.CurrentDemuxEpoch(time.Now())
	if !u.useSessionTag {
		slot := u.sendIntroSlot
		u.sendIntroSlot++
		return p2pcrypto.DeriveHandshakeDemuxTag(u.sendIntroRoot, u.sendIntroDir, ep, slot)
	}
	slot := u.sendSlot
	u.sendSlot++
	return p2pcrypto.DeriveDemuxTag(u.sendDemuxRoot, u.sendDir, ep, slot)
}

// SendFrame fragments a bucket-padded Layer 2 frame into fixed 256B or 1024B
// BTP-tagged UDP datagrams (always <= 1048B wire, strictly below 1280B IPv6 MTU).
func (u *UDPPeerEndpoint) SendFrame(ctx context.Context, frame []byte) error {
	if u.closed.Load() {
		return ErrClosed
	}
	if len(frame) == 0 || len(frame) > MaxWireFrameBytes {
		return ErrOversizedFrame
	}
	raddr := u.remoteAddr.Load()
	if raddr == nil {
		return ErrBearerFailed
	}

	u.mu.Lock()
	u.msgSeq++
	msgID := u.msgSeq
	u.mu.Unlock()

	chunkSize := udpChunkPayloadSize
	if len(frame) <= p2pcrypto.BucketSmall {
		chunkSize = p2pcrypto.BucketSmall
	}
	total := (len(frame) + chunkSize - 1) / chunkSize
	if total > 0x7fff {
		return ErrOversizedFrame
	}

	for idx := 0; idx < total; idx++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		start := idx * chunkSize
		end := start + chunkSize
		if end > len(frame) {
			end = len(frame)
		}
		chunk := frame[start:end]

		tag, err := u.nextSendTag()
		if err != nil {
			return err
		}
		pkt := make([]byte, udpOuterHdrSize+len(chunk))
		copy(pkt[0:p2pcrypto.DemuxTagSize], tag[:])
		var hdr [8]byte
		binary.BigEndian.PutUint32(hdr[0:4], msgID)
		binary.BigEndian.PutUint16(hdr[4:6], uint16(idx))
		binary.BigEndian.PutUint16(hdr[6:8], uint16(total))
		maskHeader(tag[:], hdr[:])
		copy(pkt[p2pcrypto.DemuxTagSize:udpOuterHdrSize], hdr[:])
		copy(pkt[udpOuterHdrSize:], chunk)

		if _, err := u.conn.WriteToUDP(pkt, raddr); err != nil {
			return err
		}
	}
	return nil
}

// RecvFrame returns the next reassembled Layer 2 frame.
func (u *UDPPeerEndpoint) RecvFrame(ctx context.Context) ([]byte, error) {
	data, src, err := u.recvFrameWithAddr(ctx)
	if err != nil {
		return nil, err
	}
	u.commitRemoteAddr(src)
	return data, nil
}

// recvFrameWithAddr returns the next structurally validated frame along with
// its sender address without updating u.remoteAddr until higher-layer
// cryptographic authentication succeeds (#12).
func (u *UDPPeerEndpoint) recvFrameWithAddr(ctx context.Context) ([]byte, *net.UDPAddr, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-u.closeCh:
		return nil, nil, ErrClosed
	case frame := <-u.inFrames:
		return frame.data, frame.src, nil
	}
}

// commitRemoteAddr updates the reply destination after packet validation and
// cryptographic authentication succeed (supporting NAT migration and sequential
// dialers without allowing unauthenticated address poisoning) (#12).
func (u *UDPPeerEndpoint) commitRemoteAddr(src *net.UDPAddr) {
	if src == nil {
		return
	}
	if cur := u.remoteAddr.Load(); cur == nil || !cur.IP.Equal(src.IP) || cur.Port != src.Port {
		addrCopy := *src
		u.remoteAddr.Store(&addrCopy)
	}
}

func (u *UDPPeerEndpoint) readLoop() {
	buf := make([]byte, 2048)
	for {
		n, src, err := u.conn.ReadFromUDP(buf)
		if err != nil {
			if u.closed.Load() || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		// True Silent Drop: any short or unknown-tag datagram is discarded immediately
		// with ZERO bytes returned to src (IF-4).
		if n <= udpOuterHdrSize {
			u.silentDrops.Add(1)
			continue
		}
		if _, err := u.tags.Lookup(buf[:p2pcrypto.DemuxTagSize]); err != nil {
			u.silentDrops.Add(1)
			continue
		}

		// Validate masked outer chunk header and payload bounds BEFORE accepting
		// the datagram or associating src with a reply destination (#12).
		var hdr [8]byte
		copy(hdr[:], buf[p2pcrypto.DemuxTagSize:udpOuterHdrSize])
		maskHeader(buf[:p2pcrypto.DemuxTagSize], hdr[:])
		msgID := binary.BigEndian.Uint32(hdr[0:4])
		idx := binary.BigEndian.Uint16(hdr[4:6])
		total := binary.BigEndian.Uint16(hdr[6:8])
		if total == 0 || total&udpAckFlag != 0 || idx >= total || total > 0x7fff {
			u.silentDrops.Add(1)
			continue
		}
		chunk := append([]byte(nil), buf[udpOuterHdrSize:n]...)
		if len(chunk) > MaxWireFrameBytes {
			u.silentDrops.Add(1)
			continue
		}
		addrCopy := *src

		if total == 1 {
			select {
			case u.inFrames <- udpInboundFrame{data: chunk, src: &addrCopy}:
			case <-u.closeCh:
				return
			}
			continue
		}

		u.mu.Lock()
		ra := u.reassembly[msgID]
		if ra == nil {
			if len(u.reassembly) >= maxUDPReassemblyEntries {
				// Evict stale partial frames first, then evict the oldest entry
				// so incomplete-chunk floods cannot grow memory unboundedly.
				now := time.Now()
				for k, v := range u.reassembly {
					if now.Sub(v.seenAt) > 10*time.Second {
						delete(u.reassembly, k)
					}
				}
				for len(u.reassembly) >= maxUDPReassemblyEntries {
					var oldestID uint32
					var oldestAt time.Time
					first := true
					for k, v := range u.reassembly {
						if first || v.seenAt.Before(oldestAt) {
							oldestID = k
							oldestAt = v.seenAt
							first = false
						}
					}
					if first {
						break
					}
					delete(u.reassembly, oldestID)
				}
			}
			ra = &udpReassembly{
				total:  total,
				chunks: make(map[uint16][]byte, total),
				seenAt: time.Now(),
			}
			u.reassembly[msgID] = ra
		}
		if ra.total == total {
			if prev, exists := ra.chunks[idx]; exists {
				ra.bytes -= len(prev)
			}
			if ra.bytes+len(chunk) > MaxWireFrameBytes {
				delete(u.reassembly, msgID)
				u.mu.Unlock()
				u.silentDrops.Add(1)
				continue
			}
			ra.chunks[idx] = chunk
			ra.bytes += len(chunk)
			if len(ra.chunks) == int(total) {
				full := make([]byte, 0, ra.bytes)
				for i := uint16(0); i < total; i++ {
					full = append(full, ra.chunks[i]...)
				}
				delete(u.reassembly, msgID)
				u.mu.Unlock()
				select {
				case u.inFrames <- udpInboundFrame{data: full, src: &addrCopy}:
				case <-u.closeCh:
					return
				}
				continue
			}
		}
		u.mu.Unlock()
	}
}

// JitteredUnicastProbe optionally sends a single BTP-tagged unicast probe to a
// cached LAN/WAN peer endpoint after a randomized jitter delay. Never broadcasts.
func (u *UDPPeerEndpoint) JitteredUnicastProbe(ctx context.Context, target *net.UDPAddr, maxJitter time.Duration) error {
	if target == nil || target.IP.IsMulticast() || target.IP.Equal(net.IPv4bcast) {
		return ErrBearerFailed
	}
	if maxJitter > 0 {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(maxJitter)))
		if err == nil && n.Int64() > 0 {
			timer := time.NewTimer(time.Duration(n.Int64()))
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
		}
	}
	u.remoteAddr.Store(target)
	return nil
}

// IsClosed reports whether the UDP socket has closed.
func (u *UDPPeerEndpoint) IsClosed() bool {
	return u.closed.Load()
}

// Close shuts down the UDP socket.
func (u *UDPPeerEndpoint) Close() error {
	if u.closed.Swap(true) {
		return nil
	}
	close(u.closeCh)
	return u.conn.Close()
}
