package p2pcrypto

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sync"
	"time"
)

const (
	// DemuxTagSize is the 16-byte rotating ephemeral UDP demux tag length (BTP-style).
	DemuxTagSize = 16
	// DemuxEpochDuration rotates the outer demux epoch every 5 minutes.
	DemuxEpochDuration = 5 * time.Minute
	// DemuxWindowSlots is the lookahead tag window per peer per epoch.
	DemuxWindowSlots = 128

	// Distinct directional bytes prevent bidirectional tag/mask reuse during handshakes.
	DirHandshakeInitToResp byte = 0
	DirSessionInitToResp   byte = 1
	DirSessionRespToInit   byte = 2
	DirHandshakeRespToInit byte = 3
)

var (
	ErrUnknownDemuxTag = errors.New("p2pcrypto: unknown demux tag (silent drop)")
)

// DemuxTag is a 16-byte pseudorandom rotating ephemeral tag with zero
// cleartext peer ID or static protocol magic.
type DemuxTag [DemuxTagSize]byte

// DeriveDemuxTag computes a Briar/Bramble BTP-style rotating ephemeral demux tag
// from a pairwise secret, direction byte, time epoch, and per-datagram slot index.
func DeriveDemuxTag(demuxRoot [32]byte, dir byte, epoch uint64, slot uint32) (DemuxTag, error) {
	var tag DemuxTag
	var salt [13]byte
	salt[0] = dir
	binary.BigEndian.PutUint64(salt[1:9], epoch)
	binary.BigEndian.PutUint32(salt[9:13], slot)
	raw, err := hkdf.Key(sha256.New, demuxRoot[:], salt[:], "p2p-btp-demux-v1", DemuxTagSize)
	if err != nil {
		return tag, err
	}
	copy(tag[:], raw)
	Zeroize(raw)
	return tag, nil
}

// DeriveHandshakeDemuxTag computes a directional, per-chunk one-time introduction
// tag from a pairwise static shared secret so every handshake UDP datagram carries
// a distinct 16-byte tag with zero tag or header-mask reuse (F2).
func DeriveHandshakeDemuxTag(pairShared [32]byte, dir byte, epoch uint64, slot uint32) (DemuxTag, error) {
	return DeriveDemuxTag(pairShared, dir, epoch, slot)
}

// PairStaticIntroSecret derives the pairwise static shared secret used exclusively
// for BTP rotating handshake introduction tags (zero shared group key).
func PairStaticIntroSecret(local *PeerIdentity, remote PeerPublic) ([32]byte, error) {
	var out [32]byte
	if local == nil {
		return out, ErrInvalidIdentity
	}
	remoteDH, _, err := remote.Validate()
	if err != nil {
		return out, err
	}
	shared, err := local.DHPriv.ECDH(remoteDH)
	if err != nil {
		return out, err
	}
	defer Zeroize(shared)
	dom, err := PairDomain(local.SignPub, remote.SignPub)
	if err != nil {
		return out, err
	}
	return hkdfKey32(shared, dom, "p2p-btp-intro-v1")
}

// CurrentDemuxEpoch returns the coarse time epoch index for BTP tag rotation.
func CurrentDemuxEpoch(now time.Time) uint64 {
	if now.IsZero() {
		now = time.Now()
	}
	sec := now.Unix()
	if sec < 0 {
		return 0
	}
	return uint64(sec) / uint64(DemuxEpochDuration/time.Second)
}

type tagEntry struct {
	peerKey string
	slot    uint32
	oneTime bool
	isIntro bool
}

type peerTagState struct {
	peerKey   string
	demuxRoot [32]byte
	dir       byte
	epoch     uint64
	baseSlot  uint32
}

// TagTable maps rotating 16-byte BTP ephemeral demux tags to pairwise peer
// sessions in O(1) without trial decryption or cleartext PeerIDs.
type TagTable struct {
	mu    sync.Mutex
	tags  map[DemuxTag]tagEntry
	peers map[string]*peerTagState
	nowFn func() time.Time
}

// NewTagTable creates an empty O(1) rotating demux table.
func NewTagTable() *TagTable {
	return &TagTable{
		tags:  make(map[DemuxTag]tagEntry),
		peers: make(map[string]*peerTagState),
		nowFn: time.Now,
	}
}

// RegisterStaticEpochTag registers a directional window of one-time rotating
// handshake tags (slots 0..DemuxWindowSlots-1 across epoch-1..epoch+1) so every
// handshake chunk has a unique tag and cannot be replayed or correlated.
func (t *TagTable) RegisterStaticEpochTag(peerKey string, pairShared [32]byte, recvDir byte, now time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	ep := CurrentDemuxEpoch(now)
	for delta := int64(-1); delta <= 1; delta++ {
		if int64(ep)+delta < 0 {
			continue
		}
		targetEp := uint64(int64(ep) + delta)
		for slot := uint32(0); slot < DemuxWindowSlots; slot++ {
			tag, err := DeriveHandshakeDemuxTag(pairShared, recvDir, targetEp, slot)
			if err != nil {
				return err
			}
			t.tags[tag] = tagEntry{peerKey: peerKey, slot: slot, oneTime: true, isIntro: true}
		}
	}
	return nil
}

// RegisterSession populates the rotating one-time tag window for a pairwise session.
func (t *TagTable) RegisterSession(peerKey string, demuxRoot [32]byte, recvDir byte, now time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	ep := CurrentDemuxEpoch(now)
	st := &peerTagState{
		peerKey:   peerKey,
		demuxRoot: demuxRoot,
		dir:       recvDir,
		epoch:     ep,
		baseSlot:  0,
	}
	t.peers[peerKey] = st
	return t.populateLocked(st, 0, DemuxWindowSlots)
}

func (t *TagTable) populateLocked(st *peerTagState, from, count uint32) error {
	for delta := int64(-1); delta <= 1; delta++ {
		if int64(st.epoch)+delta < 0 {
			continue
		}
		ep := uint64(int64(st.epoch) + delta)
		for i := uint32(0); i < count; i++ {
			slot := from + i
			tag, err := DeriveDemuxTag(st.demuxRoot, st.dir, ep, slot)
			if err != nil {
				return err
			}
			t.tags[tag] = tagEntry{peerKey: st.peerKey, slot: slot, oneTime: true}
		}
	}
	return nil
}

// refreshEpochsLocked rolls active peer session tag tables forward whenever
// wall-clock time crosses a 5-minute BTP epoch boundary (F6.2).
func (t *TagTable) refreshEpochsLocked() {
	curEp := CurrentDemuxEpoch(t.nowFn())
	for _, st := range t.peers {
		if curEp > st.epoch {
			st.epoch = curEp
			_ = t.populateLocked(st, st.baseSlot, DemuxWindowSlots)
		}
	}
}

// Lookup resolves a 16-byte incoming tag in O(1), consuming one-time tags to
// prevent outer UDP replay and sliding both slot and epoch windows forward.
// Returns ErrUnknownDemuxTag on miss so callers perform immediate Silent Drop.
func (t *TagTable) Lookup(raw []byte) (string, error) {
	if len(raw) < DemuxTagSize {
		return "", ErrUnknownDemuxTag
	}
	var tag DemuxTag
	copy(tag[:], raw[:DemuxTagSize])

	t.mu.Lock()
	defer t.mu.Unlock()
	ent, ok := t.tags[tag]
	if !ok {
		t.refreshEpochsLocked()
		ent, ok = t.tags[tag]
		if !ok {
			return "", ErrUnknownDemuxTag
		}
	}
	if ent.oneTime {
		delete(t.tags, tag)
		if !ent.isIntro {
			if st := t.peers[ent.peerKey]; st != nil && ent.slot+DemuxWindowSlots/2 > st.baseSlot+DemuxWindowSlots {
				nextStart := st.baseSlot + DemuxWindowSlots
				advance := (ent.slot + DemuxWindowSlots/2) - nextStart + 1
				if advance > DemuxWindowSlots {
					advance = DemuxWindowSlots
				}
				curEp := CurrentDemuxEpoch(t.nowFn())
				if curEp > st.epoch {
					st.epoch = curEp
				}
				_ = t.populateLocked(st, nextStart, advance)
				st.baseSlot += advance
			}
		}
	}
	return ent.peerKey, nil
}
