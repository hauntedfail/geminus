/-
  geminus P2P Privacy Certification (P-CERT v1 / I-SPEC v1) — Lean 4 Proofs.
  Formally proves core state-machine, replay-window, bucket-padding, and
  pairwise key-domain isolation invariants with zero `sorry` and standard
  Lean core axioms only.
-/

namespace GeminusP2P

-- ============================================================================
-- 1. Fail-Closed Transport Policy State Machine (IF-5 / G3)
-- ============================================================================

inductive TransportMode where
  | P2PPrivacyTier1
  | P2PPrivacyTier2
  | CentralHoncho
  | Plaintext
  | ThirdPartyPush
  deriving DecidableEq, Repr

inductive TransportEvent where
  | NetworkDrop
  | RelayUnreachable
  | DirectTimeout
  | ProbeMismatch
  | DowngradeHint
  | DirectPromoted
  | OperatorSwitch (target : TransportMode)
  deriving DecidableEq, Repr

def isPrivacyP2P : TransportMode -> Bool
  | .P2PPrivacyTier1 => true
  | .P2PPrivacyTier2 => true
  | _ => false

def isForbiddenFallback : TransportMode -> Bool
  | .CentralHoncho => true
  | .Plaintext => true
  | .ThirdPartyPush => true
  | _ => false

def isAutomaticEvent : TransportEvent -> Bool
  | .OperatorSwitch _ => false
  | _ => true

/-- Fail-closed transition function matching `internal/p2pwire/policy.go`. -/
def stepMode (m : TransportMode) (ev : TransportEvent) : TransportMode :=
  match ev with
  | .OperatorSwitch target => target
  | .NetworkDrop => m
  | .RelayUnreachable => m
  | .DirectTimeout => m
  | .ProbeMismatch => m
  | .DowngradeHint => m
  | .DirectPromoted => m

theorem fail_closed_no_silent_fallback
    (m : TransportMode) (ev : TransportEvent)
    (hPriv : isPrivacyP2P m = true)
    (hAuto : isAutomaticEvent ev = true) :
    isPrivacyP2P (stepMode m ev) = true ∧ isForbiddenFallback (stepMode m ev) = false := by
  cases m <;> cases ev <;> simp_all [isPrivacyP2P, isForbiddenFallback, isAutomaticEvent, stepMode]

theorem fail_closed_multi_step
    (m : TransportMode) (evs : List TransportEvent)
    (hPriv : isPrivacyP2P m = true)
    (hAllAuto : ∀ e ∈ evs, isAutomaticEvent e = true) :
    isPrivacyP2P (evs.foldl stepMode m) = true := by
  induction evs generalizing m with
  | nil => exact hPriv
  | cons e es ih =>
    have hE : isAutomaticEvent e = true := hAllAuto e (by simp)
    have hNext : isPrivacyP2P (stepMode m e) = true :=
      (fail_closed_no_silent_fallback m e hPriv hE).1
    exact ih (stepMode m e) hNext (fun x hx => hAllAuto x (by simp [hx]))

-- ============================================================================
-- 2. Strict Monotonic Replay Window Invariant (G3)
-- ============================================================================

structure ReplayWindow where
  windowSize : Nat
  initialized : Bool
  high : Nat
  seen : List Nat
  deriving Repr

def acceptSeq (w : ReplayWindow) (seq : Nat) : Option ReplayWindow :=
  if !w.initialized then
    some { w with initialized := true, high := seq, seen := [seq] }
  else if seq ∈ w.seen then
    none
  else if seq + w.windowSize < w.high then
    none
  else
    let newHigh := max w.high seq
    some { w with high := newHigh, seen := seq :: w.seen }

theorem replay_window_monotonic
    (w w' : ReplayWindow) (seq : Nat)
    (hInit : w.initialized = true)
    (hAcc : acceptSeq w seq = some w') :
    w.high ≤ w'.high ∧ seq ∈ w'.seen := by
  unfold acceptSeq at hAcc
  simp [hInit] at hAcc
  rcases hAcc with ⟨_, _, rfl⟩
  exact ⟨Nat.le_max_left w.high seq, by simp⟩

theorem replay_rejects_duplicate
    (w w' : ReplayWindow) (seq : Nat)
    (hAcc : acceptSeq w seq = some w') :
    acceptSeq w' seq = none := by
  unfold acceptSeq at hAcc
  cases hInit : w.initialized with
  | false =>
    simp [hInit] at hAcc
    subst hAcc
    simp [acceptSeq]
  | true =>
    simp [hInit] at hAcc
    rcases hAcc with ⟨_, _, rfl⟩
    simp [acceptSeq]

theorem replay_rejects_below_window
    (w : ReplayWindow) (seq : Nat)
    (hInit : w.initialized = true)
    (hBelow : seq + w.windowSize < w.high) :
    acceptSeq w seq = none := by
  unfold acceptSeq
  simp [hInit]
  intro _
  exact hBelow

-- ============================================================================
-- 3. Strict Bucket Padding Invariant (G2 / IF-6)
-- ============================================================================

def frameOverhead : Nat := 46

/-- Rounds `n + frameOverhead` into strict size buckets: 256, 1024, 4096,
    or exact multiples of 4096 for large bulk frames. Matches `internal/p2pcrypto/shaping.go`. -/
def bucketSize (payloadLen : Nat) : Nat :=
  let need := payloadLen + frameOverhead
  if need ≤ 256 then 256
  else if need ≤ 1024 then 1024
  else if need ≤ 4096 then 4096
  else ((need + 4095) / 4096) * 4096

def isValidBucket (b : Nat) : Prop :=
  b = 256 ∨ b = 1024 ∨ b = 4096 ∨ (b > 4096 ∧ b % 4096 = 0)

theorem bucket_covers_payload (n : Nat) :
    n + frameOverhead ≤ bucketSize n := by
  unfold bucketSize
  dsimp only
  split
  · assumption
  · split
    · assumption
    · split
      · assumption
      · omega

theorem bucket_always_aligned (n : Nat) :
    isValidBucket (bucketSize n) := by
  unfold bucketSize isValidBucket
  dsimp only
  split
  · exact Or.inl rfl
  · split
    · exact Or.inr (Or.inl rfl)
    · split
      · exact Or.inr (Or.inr (Or.inl rfl))
      · right; right; right
        constructor
        · omega
        · exact Nat.mul_mod_left _ 4096

theorem bucket_indistinguishable_tier1 (n1 n2 : Nat)
    (h1 : n1 + frameOverhead ≤ 256)
    (h2 : n2 + frameOverhead ≤ 256) :
    bucketSize n1 = bucketSize n2 := by
  simp [bucketSize, h1, h2]

theorem bucket_indistinguishable_tier2 (n1 n2 : Nat)
    (h1lo : ¬(n1 + frameOverhead ≤ 256)) (h1hi : n1 + frameOverhead ≤ 1024)
    (h2lo : ¬(n2 + frameOverhead ≤ 256)) (h2hi : n2 + frameOverhead ≤ 1024) :
    bucketSize n1 = bucketSize n2 := by
  simp [bucketSize, h1lo, h1hi, h2lo, h2hi]

-- ============================================================================
-- 4. Strict Pairwise Key-Domain Isolation (G1 / G4 / IF-1)
-- ============================================================================

/-- Canonical sorted pair domain identifier for pairwise key derivation. -/
def pairDomain (a b : Nat) : Nat × Nat :=
  if a ≤ b then (a, b) else (b, a)

theorem pairDomain_comm (a b : Nat) :
    pairDomain a b = pairDomain b a := by
  unfold pairDomain
  by_cases h1 : a ≤ b <;> by_cases h2 : b ≤ a
  · have hEq : a = b := Nat.le_antisymm h1 h2
    simp [hEq]
  · simp [h1, h2]
  · simp [h1, h2]
  · omega

theorem pairwise_domain_isolation (a b c d : Nat)
    (hNeA : c ≠ a) (hNeB : c ≠ b) :
    pairDomain c d ≠ pairDomain a b := by
  unfold pairDomain
  by_cases hcd : c ≤ d <;> by_cases hab : a ≤ b <;> simp [hcd, hab] <;> omega

end GeminusP2P
