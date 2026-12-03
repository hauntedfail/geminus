// Package p2pwire implements Layer 3 transport-neutral signed envelopes,
// fail-closed transport policy state transitions, and profile-scoped encrypted
// local session storage. It has zero dependency on Honcho CRUD, shared group
// HMAC secrets, or third-party push doorbells.
package p2pwire

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Multiplexed Layer 3 stream classes carried over Layer 2 E2E frames.
const (
	StreamControl     uint8 = 0
	StreamInteractive uint8 = 1
	StreamMail        uint8 = 2
	StreamBulkOTA     uint8 = 3
)

const (
	ownerPromptDomain = "geminus-p2p-owner-prompt-v1:"
	ownerAnswerDomain = "geminus-p2p-owner-answer-v1:"
	peerRecordDomain  = "geminus-p2p-peer-record-v1:"
)

var (
	ErrInvalidEnvelope   = errors.New("p2pwire: invalid envelope fields")
	ErrBadSignature      = errors.New("p2pwire: ed25519 signature verification failed")
	ErrTargetPeerMismatch = errors.New("p2pwire: owner prompt target_peer_pubkey mismatch (cross-peer redirection blocked)")
)

// Tuning specifies per-turn runtime parameters signed by the owner.
type Tuning struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	Mode   string `json:"mode,omitempty"`
}

// PromptEnvelope is an owner-authored prompt canonically bound to one target
// peer's Ed25519 public key so compromised sibling peers cannot redirect it.
type PromptEnvelope struct {
	Version         int    `json:"v"`
	TargetPeerPub   string `json:"target_peer_pubkey"`
	SessionID       string `json:"session_id"`
	TurnNonce       string `json:"turn_nonce"`
	Runtime         string `json:"runtime"`
	CWD             string `json:"cwd"`
	Tuning          Tuning `json:"tuning"`
	Payload         string `json:"payload"`
	Timestamp       int64  `json:"ts"`
	OwnerSigHex     string `json:"owner_sig"`
}

func digestHex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func promptSigningInput(p PromptEnvelope) []byte {
	h := sha256.New()
	h.Write([]byte(ownerPromptDomain))
	parts := []string{
		strconv.Itoa(p.Version),
		strings.ToLower(strings.TrimSpace(p.TargetPeerPub)),
		digestHex(p.SessionID),
		digestHex(p.TurnNonce),
		digestHex(p.Runtime),
		digestHex(p.CWD),
		digestHex(p.Tuning.Model),
		digestHex(p.Tuning.Effort),
		digestHex(p.Tuning.Mode),
		digestHex(p.Payload),
		strconv.FormatInt(p.Timestamp, 10),
	}
	h.Write([]byte(strings.Join(parts, "|")))
	return h.Sum(nil)
}

// SignPrompt canonically binds and signs a PromptEnvelope using the owner's Ed25519 key.
func SignPrompt(ownerPriv ed25519.PrivateKey, targetPeerPub ed25519.PublicKey, p PromptEnvelope) (PromptEnvelope, error) {
	if len(ownerPriv) != ed25519.PrivateKeySize || len(targetPeerPub) != ed25519.PublicKeySize {
		return PromptEnvelope{}, ErrInvalidEnvelope
	}
	if strings.TrimSpace(p.SessionID) == "" || strings.TrimSpace(p.TurnNonce) == "" {
		return PromptEnvelope{}, ErrInvalidEnvelope
	}
	p.Version = 1
	p.TargetPeerPub = hex.EncodeToString(targetPeerPub)
	sig := ed25519.Sign(ownerPriv, promptSigningInput(p))
	p.OwnerSigHex = hex.EncodeToString(sig)
	return p, nil
}

// VerifyPromptForTarget checks both canonical Ed25519 owner authority AND that
// target_peer_pubkey strictly matches localPeerPub (blocking A4 redirection).
func VerifyPromptForTarget(p PromptEnvelope, localPeerPub ed25519.PublicKey, ownerPubs []ed25519.PublicKey) error {
	if p.Version != 1 || len(localPeerPub) != ed25519.PublicKeySize || len(ownerPubs) == 0 {
		return ErrInvalidEnvelope
	}
	if strings.TrimSpace(p.SessionID) == "" || strings.TrimSpace(p.TurnNonce) == "" {
		return ErrInvalidEnvelope
	}
	targetBytes, err := hex.DecodeString(strings.TrimSpace(p.TargetPeerPub))
	if err != nil || len(targetBytes) != ed25519.PublicKeySize {
		return ErrInvalidEnvelope
	}
	if !bytes.Equal(targetBytes, localPeerPub) {
		return ErrTargetPeerMismatch
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(p.OwnerSigHex))
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return ErrBadSignature
	}
	msg := promptSigningInput(p)
	for _, pub := range ownerPubs {
		if len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, msg, sigBytes) {
			return nil
		}
	}
	return ErrBadSignature
}

// AnswerEnvelope binds an owner's permission or question decision to one target peer and ask ID.
type AnswerEnvelope struct {
	Version       int    `json:"v"`
	TargetPeerPub string `json:"target_peer_pubkey"`
	SessionID     string `json:"session_id"`
	TurnNonce     string `json:"turn_nonce"`
	RequestID     string `json:"request_id"`
	Decision      string `json:"decision"`
	Timestamp     int64  `json:"ts"`
	OwnerSigHex   string `json:"owner_sig"`
}

const (
	AskKindPermission = "permission"
	AskKindQuestion   = "question"
)

// AskOption is one selectable choice for an agent-to-user question.
type AskOption struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

// AskQuestion describes one structured question emitted by an agent tool
// (such as Claude Code AskUserQuestion or Hermes clarify).
type AskQuestion struct {
	ID          string      `json:"id,omitempty"`
	Header      string      `json:"header,omitempty"`
	Question    string      `json:"question"`
	Options     []AskOption `json:"options,omitempty"`
	MultiSelect bool        `json:"multi_select,omitempty"`
	AllowOther  bool        `json:"allow_other,omitempty"`
}

// AskPayload is carried inside PeerRecord{Kind: "ask"}.Body for both
// tool permission prompts and general agent-to-user questions.
type AskPayload struct {
	RequestID     string        `json:"request_id"`
	Kind          string        `json:"kind,omitempty"`
	Tool          string        `json:"tool,omitempty"`
	Question      string        `json:"question,omitempty"`
	Detail        string        `json:"detail,omitempty"`
	Choices       []string      `json:"choices,omitempty"`
	Questions     []AskQuestion `json:"questions,omitempty"`
	AllowFreeText bool          `json:"allow_free_text,omitempty"`
	Deadline      int64         `json:"deadline,omitempty"`
}

// EffectiveKind returns AskKindQuestion when structured questions or free-text
// input are requested, otherwise AskKindPermission.
func (a AskPayload) EffectiveKind() string {
	k := strings.ToLower(strings.TrimSpace(a.Kind))
	if k == AskKindQuestion || len(a.Questions) > 0 || a.AllowFreeText {
		return AskKindQuestion
	}
	return AskKindPermission
}

// QuestionAnswerPayload is serialized as JSON into AnswerEnvelope.Decision when
// answering a general agent question (AskKindQuestion).
type QuestionAnswerPayload struct {
	Answers   map[string]string `json:"answers,omitempty"`
	Cancelled bool              `json:"cancelled,omitempty"`
}

func answerSigningInput(a AnswerEnvelope) []byte {
	h := sha256.New()
	h.Write([]byte(ownerAnswerDomain))
	parts := []string{
		strconv.Itoa(a.Version),
		strings.ToLower(strings.TrimSpace(a.TargetPeerPub)),
		digestHex(a.SessionID),
		digestHex(a.TurnNonce),
		digestHex(a.RequestID),
		digestHex(a.Decision),
		strconv.FormatInt(a.Timestamp, 10),
	}
	h.Write([]byte(strings.Join(parts, "|")))
	return h.Sum(nil)
}

// SignAnswer signs an owner approval answer bound to targetPeerPub.
func SignAnswer(ownerPriv ed25519.PrivateKey, targetPeerPub ed25519.PublicKey, a AnswerEnvelope) (AnswerEnvelope, error) {
	if len(ownerPriv) != ed25519.PrivateKeySize || len(targetPeerPub) != ed25519.PublicKeySize {
		return AnswerEnvelope{}, ErrInvalidEnvelope
	}
	if strings.TrimSpace(a.SessionID) == "" || strings.TrimSpace(a.RequestID) == "" {
		return AnswerEnvelope{}, ErrInvalidEnvelope
	}
	a.Version = 1
	a.TargetPeerPub = hex.EncodeToString(targetPeerPub)
	a.OwnerSigHex = hex.EncodeToString(ed25519.Sign(ownerPriv, answerSigningInput(a)))
	return a, nil
}

// VerifyAnswerForTarget validates owner authority and target_peer_pubkey binding.
func VerifyAnswerForTarget(a AnswerEnvelope, localPeerPub ed25519.PublicKey, ownerPubs []ed25519.PublicKey) error {
	if a.Version != 1 || len(localPeerPub) != ed25519.PublicKeySize || len(ownerPubs) == 0 {
		return ErrInvalidEnvelope
	}
	targetBytes, err := hex.DecodeString(strings.TrimSpace(a.TargetPeerPub))
	if err != nil || !bytes.Equal(targetBytes, localPeerPub) {
		return ErrTargetPeerMismatch
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(a.OwnerSigHex))
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return ErrBadSignature
	}
	msg := answerSigningInput(a)
	for _, pub := range ownerPubs {
		if len(pub) == ed25519.PublicKeySize && ed25519.Verify(pub, msg, sigBytes) {
			return nil
		}
	}
	return ErrBadSignature
}

// PeerRecord is a peer-signed record (output, stream_delta, node_card, mail, ask).
// Signed strictly by the sending peer's Ed25519 identity key (zero shared HMAC).
type PeerRecord struct {
	Version      int             `json:"v"`
	Kind         string          `json:"kind"`
	SenderPubHex string          `json:"sender_pubkey"`
	SessionID    string          `json:"session_id,omitempty"`
	TurnNonce    string          `json:"turn_nonce,omitempty"`
	Seq          uint64          `json:"seq"`
	Final        bool            `json:"final,omitempty"`
	OK           bool            `json:"ok,omitempty"`
	Body         json.RawMessage `json:"body"`
	Timestamp    int64           `json:"ts"`
	PeerSigHex   string          `json:"peer_sig"`
}

func peerRecordSigningInput(r PeerRecord) []byte {
	h := sha256.New()
	h.Write([]byte(peerRecordDomain))
	finalBit := "0"
	if r.Final {
		finalBit = "1"
	}
	okBit := "0"
	if r.OK {
		okBit = "1"
	}
	parts := []string{
		strconv.Itoa(r.Version),
		digestHex(r.Kind),
		strings.ToLower(strings.TrimSpace(r.SenderPubHex)),
		digestHex(r.SessionID),
		digestHex(r.TurnNonce),
		strconv.FormatUint(r.Seq, 10),
		finalBit,
		okBit,
		digestHex(string(r.Body)),
		strconv.FormatInt(r.Timestamp, 10),
	}
	h.Write([]byte(strings.Join(parts, "|")))
	return h.Sum(nil)
}

// SignPeerRecord signs a peer-authored record with peerPriv.
func SignPeerRecord(peerPriv ed25519.PrivateKey, r PeerRecord) (PeerRecord, error) {
	if len(peerPriv) != ed25519.PrivateKeySize || strings.TrimSpace(r.Kind) == "" {
		return PeerRecord{}, ErrInvalidEnvelope
	}
	pub := peerPriv.Public().(ed25519.PublicKey)
	r.Version = 1
	r.SenderPubHex = hex.EncodeToString(pub)
	r.PeerSigHex = hex.EncodeToString(ed25519.Sign(peerPriv, peerRecordSigningInput(r)))
	return r, nil
}

// VerifyPeerRecord verifies that r was signed strictly by expectedSenderPub.
func VerifyPeerRecord(r PeerRecord, expectedSenderPub ed25519.PublicKey) error {
	if r.Version != 1 || len(expectedSenderPub) != ed25519.PublicKeySize {
		return ErrInvalidEnvelope
	}
	senderBytes, err := hex.DecodeString(strings.TrimSpace(r.SenderPubHex))
	if err != nil || !bytes.Equal(senderBytes, expectedSenderPub) {
		return ErrBadSignature
	}
	sigBytes, err := hex.DecodeString(strings.TrimSpace(r.PeerSigHex))
	if err != nil || len(sigBytes) != ed25519.SignatureSize {
		return ErrBadSignature
	}
	if !ed25519.Verify(expectedSenderPub, peerRecordSigningInput(r), sigBytes) {
		return ErrBadSignature
	}
	return nil
}

// MarshalJSON encodes any Layer 3 record cleanly.
func MarshalJSON(v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("p2pwire: marshal: %w", err)
	}
	return b, nil
}
