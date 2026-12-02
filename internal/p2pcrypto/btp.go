package p2pcrypto

import (
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math/big"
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
	// IntroSlotBlockSize is the number of consecutive one-time intro slots
	// reserved per handshake attempt (covers a 4096-byte handshake plus retransmit).
	IntroSlotBlockSize = 8
	// IntroWindowSlots is the per-direction, per-epoch lookahead window for
	// rotating handshake introduction tags (128 disjoint 8-slot blocks).
	IntroWindowSlots = 1024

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

var (
	introSlotMu    sync.Mutex
	introSlotEpoch uint64
	introSlotUsed  = make(map[uint32]struct{})
)

// RandomIntroSlotStart selects a CSPRNG-randomized starting slot aligned to
// IntroSlotBlockSize within [IntroSlotBlockSize, IntroWindowSlots-IntroSlotBlockSize]
// (non-zero-biased so fresh endpoints in the same 5-minute epoch avoid colliding
// with slot 0 or with each other's recently issued intro slot blocks).
func RandomIntroSlotStart() (uint32, error) {
	return randomIntroSlotStartAt(time.Now())
}

func randomIntroSlotStartAt(now time.Time) (uint32, error) {
	numBlocks := IntroWindowSlots / IntroSlotBlockSize
	if numBlocks <= 1 {
		return 0, nil
	}
	nonZeroBlocks := uint32(numBlocks - 1)
	ep := CurrentDemuxEpoch(now)

	introSlotMu.Lock()
	defer introSlotMu.Unlock()

	if introSlotEpoch != ep || uint32(len(introSlotUsed)) >= nonZeroBlocks {
		introSlotEpoch = ep
		clear(introSlotUsed)
	}

	// Collect available non-zero block indices and pick uniformly with crypto/rand.
	avail := make([]uint32, 0, int(nonZeroBlocks)-len(introSlotUsed))
	for b := uint32(1); b <= nonZeroBlocks; b++ {
		if _, used := introSlotUsed[b]; !used {
			avail = append(avail, b)
		}
	}
	n, err := rand.Int(rand.Reader, big.NewInt(int64(len(avail))))
	if err != nil {
		return 0, err
	}
	chosen := avail[n.Int64()]
	introSlotUsed[chosen] = struct{}{}
	return chosen * IntroSlotBlockSize, nil
}

type tagEntry struct {
	peerKey string
	slot    uint32
	oneTime bool
	isIntro bool
}

type introKey struct {
	peerKey string
	dir     byte
}

type introTagState struct {
	peerKey    string
	pairShared [32]byte
	dir        byte
	epoch      uint64
	tagsByEp   map[uint64][]DemuxTag
}

type peerTagState struct {
	peerKey   string
	demuxRoot [32]byte
	dir       byte
	epoch     uint64
	baseSlot  uint32
	tagsByEp  map[uint64][]DemuxTag
}

// TagTable maps rotating 16-byte BTP ephemeral demux tags to pairwise peer
// sessions in O(1) without trial decryption or cleartext PeerIDs.
type TagTable struct {
	mu     sync.Mutex
	tags   map[DemuxTag]tagEntry
	intros map[introKey]*introTagState
	peers  map[string]*peerTagState
	nowFn  func() time.Time
}

// NewTagTable creates an empty O(1) rotating demux table.
func NewTagTable() *TagTable {
	return &TagTable{
		tags:   make(map[DemuxTag]tagEntry),
		intros: make(map[introKey]*introTagState),
		peers:  make(map[string]*peerTagState),
		nowFn:  time.Now,
	}
}

// RegisterStaticEpochTag registers and retains a directional window of one-time
// rotating handshake introduction tags (slots 0..IntroWindowSlots-1 across
// epoch-1..epoch+1). The registration record is retained so advancing epochs
// automatically refresh the intro window on Refresh or before Lookup.
func (t *TagTable) RegisterStaticEpochTag(peerKey string, pairShared [32]byte, recvDir byte, now time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	k := introKey{peerKey: peerKey, dir: recvDir}
	if old := t.intros[k]; old != nil {
		for _, epTags := range old.tagsByEp {
			for _, tag := range epTags {
				delete(t.tags, tag)
			}
		}
		Zeroize(old.pairShared[:])
	}

	ep := CurrentDemuxEpoch(now)
	st := &introTagState{
		peerKey:    peerKey,
		pairShared: pairShared,
		dir:        recvDir,
		epoch:      ep,
		tagsByEp:   make(map[uint64][]DemuxTag, 3),
	}
	t.intros[k] = st
	return t.populateIntroWindowLocked(st, ep)
}

func (t *TagTable) populateIntroWindowLocked(st *introTagState, centerEp uint64) error {
	for ep, epTags := range st.tagsByEp {
		if centerEp > 0 && ep < centerEp-1 {
			for _, tag := range epTags {
				delete(t.tags, tag)
			}
			delete(st.tagsByEp, ep)
		}
	}
	for delta := int64(-1); delta <= 1; delta++ {
		if int64(centerEp)+delta < 0 {
			continue
		}
		targetEp := uint64(int64(centerEp) + delta)
		if _, already := st.tagsByEp[targetEp]; already {
			// Never re-populate an already-populated epoch, preserving one-time consumption.
			continue
		}
		epTags := make([]DemuxTag, 0, IntroWindowSlots)
		for slot := uint32(0); slot < IntroWindowSlots; slot++ {
			tag, err := DeriveHandshakeDemuxTag(st.pairShared, st.dir, targetEp, slot)
			if err != nil {
				return err
			}
			t.tags[tag] = tagEntry{peerKey: st.peerKey, slot: slot, oneTime: true, isIntro: true}
			epTags = append(epTags, tag)
		}
		st.tagsByEp[targetEp] = epTags
	}
	st.epoch = centerEp
	return nil
}

// RegisterSession populates the rotating one-time tag window for a pairwise session.
func (t *TagTable) RegisterSession(peerKey string, demuxRoot [32]byte, recvDir byte, now time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if old := t.peers[peerKey]; old != nil {
		for _, epTags := range old.tagsByEp {
			for _, tag := range epTags {
				delete(t.tags, tag)
			}
		}
		Zeroize(old.demuxRoot[:])
	}
	ep := CurrentDemuxEpoch(now)
	st := &peerTagState{
		peerKey:   peerKey,
		demuxRoot: demuxRoot,
		dir:       recvDir,
		epoch:     ep,
		baseSlot:  0,
		tagsByEp:  make(map[uint64][]DemuxTag, 3),
	}
	t.peers[peerKey] = st
	return t.populateSessionWindowLocked(st, ep)
}

func (t *TagTable) populateSessionWindowLocked(st *peerTagState, centerEp uint64) error {
	for ep, epTags := range st.tagsByEp {
		if centerEp > 0 && ep < centerEp-1 {
			for _, tag := range epTags {
				delete(t.tags, tag)
			}
			delete(st.tagsByEp, ep)
		}
	}
	for delta := int64(-1); delta <= 1; delta++ {
		if int64(centerEp)+delta < 0 {
			continue
		}
		ep := uint64(int64(centerEp) + delta)
		if _, already := st.tagsByEp[ep]; already {
			continue
		}
		if err := t.populateSessionSlotsForEpochLocked(st, ep, st.baseSlot, DemuxWindowSlots); err != nil {
			return err
		}
	}
	st.epoch = centerEp
	return nil
}

func (t *TagTable) populateSessionSlotsForEpochLocked(st *peerTagState, ep uint64, from, count uint32) error {
	epTags := st.tagsByEp[ep]
	for i := uint32(0); i < count; i++ {
		slot := from + i
		tag, err := DeriveDemuxTag(st.demuxRoot, st.dir, ep, slot)
		if err != nil {
			return err
		}
		t.tags[tag] = tagEntry{peerKey: st.peerKey, slot: slot, oneTime: true}
		epTags = append(epTags, tag)
	}
	st.tagsByEp[ep] = epTags
	return nil
}

func (t *TagTable) populateLocked(st *peerTagState, from, count uint32) error {
	for delta := int64(-1); delta <= 1; delta++ {
		if int64(st.epoch)+delta < 0 {
			continue
		}
		ep := uint64(int64(st.epoch) + delta)
		if err := t.populateSessionSlotsForEpochLocked(st, ep, from, count); err != nil {
			return err
		}
	}
	return nil
}

// Refresh advances both static introduction and active session tag windows to
// the epoch containing now (or t.nowFn() when now is zero), evicting expired
// epochs without resurrecting already-consumed tags.
func (t *TagTable) Refresh(now time.Time) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if now.IsZero() {
		now = t.nowFn()
	}
	return t.refreshEpochsLocked(now)
}

// refreshEpochsLocked rolls static introduction and active peer session tag
// windows forward whenever wall-clock time crosses a 5-minute BTP epoch boundary.
func (t *TagTable) refreshEpochsLocked(now time.Time) error {
	curEp := CurrentDemuxEpoch(now)
	var firstErr error
	for _, st := range t.intros {
		if curEp > st.epoch {
			if err := t.populateIntroWindowLocked(st, curEp); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	for _, st := range t.peers {
		if curEp > st.epoch {
			if err := t.populateSessionWindowLocked(st, curEp); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// Lookup resolves a 16-byte incoming tag in O(1), refreshing advancing epoch
// windows first, consuming one-time tags to prevent outer UDP replay, and
// sliding session slot windows forward.
// Returns ErrUnknownDemuxTag on miss so callers perform immediate Silent Drop.
func (t *TagTable) Lookup(raw []byte) (string, error) {
	if len(raw) < DemuxTagSize {
		return "", ErrUnknownDemuxTag
	}
	var tag DemuxTag
	copy(tag[:], raw[:DemuxTagSize])

	t.mu.Lock()
	defer t.mu.Unlock()
	_ = t.refreshEpochsLocked(t.nowFn())
	ent, ok := t.tags[tag]
	if !ok {
		return "", ErrUnknownDemuxTag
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
				_ = t.populateLocked(st, nextStart, advance)
				st.baseSlot += advance
			}
		}
	}
	return ent.peerKey, nil
}
