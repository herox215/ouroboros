package web

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestHashAndVerify(t *testing.T) {
	hash, err := Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "argon2id$v=19$") || strings.Contains(hash, "horse") {
		t.Fatalf("the hash is not one, and must not hold the password: %q", hash)
	}
	if !Verify(hash, "correct horse battery") {
		t.Fatal("the right password does not verify")
	}
	if Verify(hash, "correct horse batterY") {
		t.Fatal("a wrong password verifies")
	}
	for _, broken := range []string{
		"", "plain", "argon2id$v=19$m=65536,t=3,p=2$AAAA$", "bcrypt$v=19$m=65536,t=3,p=2$AAAA$AAAA",
		"argon2id$v=18$m=65536,t=3,p=2$AAAA$AAAA", "argon2id$v=19$m=99999999,t=3,p=2$AAAA$AAAA",
		"argon2id$v=19$m65536,t=3,p=2$AAAAAAAAAAA$AAAAAAAAAAA",
		"argon2id$v=19$m=abc,t=3,p=2$AAAAAAAAAAA$AAAAAAAAAAA",
		"argon2id$v=19$m=65536,t=3,p=2,x=1$AAAAAAAAAAA$AAAAAAAAAAA",
		"argon2id$v=19$m=65536,t=3,p=2$%%%$AAAAAAAAAAA",
		"argon2id$v=19$m=65536,t=3,p=2$AAAAAAAAAAA$%%%",
		// > 255 costs, narrowed to a uint8 it would pass as 4.
		"argon2id$v=19$m=65536,t=260,p=2$AAAA$AAAA",
	} {
		if Verify(broken, "correct horse battery") {
			t.Fatalf("%q verifies", broken)
		}
		if err := ValidHash(broken); err == nil {
			t.Fatalf("ValidHash(%q) succeeded", broken)
		}
	}
	if err := ValidHash(hash); err != nil {
		t.Fatalf("ValidHash rejected a valid hash: %v", err)
	}
	if _, err := Hash("short"); err == nil {
		t.Fatal("a short password is taken")
	}
	if _, err := Hash("null\x00byte!"); err == nil {
		t.Fatal("a password with a null byte is taken")
	}
}

func TestSessions(t *testing.T) {
	now := time.Now()
	s := NewSessions(time.Hour)
	s.now = func() time.Time { return now }
	token, err := s.Issue()
	if err != nil {
		t.Fatal(err)
	}
	if !s.Valid(token) || s.Valid("") || s.Valid("other") {
		t.Fatal("the session does not hold as one does")
	}
	now = now.Add(61 * time.Minute)
	if s.Valid(token) {
		t.Fatal("a session past its time holds")
	}
	second, _ := s.Issue()
	s.RevokeAll()
	if s.Valid(second) {
		t.Fatal("a session revoked with all holds")
	}
}

func TestThrottle(t *testing.T) {
	now := time.Now()
	th := NewThrottle(3, time.Minute, time.Hour)
	th.now = func() time.Time { return now }
	// try reserves an attempt and reports it as failed, as the login does.
	try := func(key string) time.Duration {
		t.Helper()
		if wait, ok := th.Start(key); !ok {
			t.Fatalf("%s is held up for %v before the limit", key, wait)
		}
		return th.Failed(key)
	}
	for range 2 {
		if wait := try("host"); wait != 0 {
			t.Fatalf("blocked after two failures: %v", wait)
		}
	}
	if wait, ok := th.Start("host"); !ok || wait != 0 {
		t.Fatalf("blocked before the limit: %v, %v", wait, ok)
	}
	if wait := th.Failed("host"); wait != time.Minute {
		t.Fatalf("the third failure blocks for %v", wait)
	}
	if wait, ok := th.Start("host"); ok || wait <= 0 {
		t.Fatalf("not blocked at the limit: %v, %v", wait, ok)
	}
	if _, ok := th.Start("other"); !ok {
		t.Fatal("another key is blocked too")
	}
	now = now.Add(time.Minute + time.Second)
	if _, ok := th.Start("host"); !ok {
		t.Fatal("still blocked after the first block")
	}
	if wait := th.Failed("host"); wait != 2*time.Minute {
		t.Fatalf("the next block is %v, not twice the first", wait)
	}
	th.Cleared("host")
	if _, ok := th.Start("host"); !ok {
		t.Fatal("a cleared key is still blocked")
	}
}

// Guesses that are on their way hold their place in the limit: a handful of
// parallel posts must not all get through while none of them has failed yet.
func TestThrottleReservesParallelAttempts(t *testing.T) {
	th := NewThrottle(2, time.Minute, time.Hour)
	for i := range 2 {
		if wait, ok := th.Start("host"); !ok {
			t.Fatalf("guess %d is held up for %v", i, wait)
		}
	}
	if wait, ok := th.Start("host"); ok || wait != time.Minute {
		t.Fatalf("a third guess goes ahead while two are on their way: %v, %v", wait, ok)
	}
	th.Cleared("host")
	if _, ok := th.Start("host"); !ok {
		t.Fatal("a cleared key is still held")
	}
}

// A key that is blocked has failed as often as it may: once the block is over,
// one attempt at a time gets through, not a burst of them.
func TestThrottleLetsOneGuessThroughAfterABlock(t *testing.T) {
	now := time.Now()
	th := NewThrottle(2, time.Minute, time.Hour)
	th.now = func() time.Time { return now }
	for range 2 {
		if _, ok := th.Start("host"); !ok {
			t.Fatal("held up before the limit")
		}
		th.Failed("host")
	}
	now = now.Add(time.Minute + time.Second)
	if _, ok := th.Start("host"); !ok {
		t.Fatal("still blocked after the block")
	}
	if wait, ok := th.Start("host"); ok || wait <= 0 {
		t.Fatalf("a second guess goes ahead beside the first: %v, %v", wait, ok)
	}
	if wait := th.Failed("host"); wait != 2*time.Minute {
		t.Fatalf("the next block is %v, not twice the first", wait)
	}
}

// A reservation that is taken back counts as neither an attempt nor a failure.
func TestThrottleCancelReleasesAReservation(t *testing.T) {
	th := NewThrottle(2, time.Minute, time.Hour)
	th.Start("host")
	th.Start("host")
	if _, ok := th.Start("host"); ok {
		t.Fatal("a third reservation goes ahead")
	}
	th.Cancel("host")
	if _, ok := th.Start("host"); !ok {
		t.Fatal("a cancelled reservation still counts")
	}
	th.Cancel("host")
	th.Cancel("host")
	if len(th.byKey) != 0 {
		t.Fatalf("a key that never failed is kept: %+v", th.byKey)
	}
}

// A spray of names must not be able to reset the count of the key it targets:
// only a key nobody tried for a while is forgotten.
func TestThrottlePruneKeepsCounts(t *testing.T) {
	now := time.Now()
	th := NewThrottle(3, time.Minute, time.Hour)
	th.now = func() time.Time { return now }
	for range 2 {
		th.Start("victim")
		th.Failed("victim")
	}
	for i := range 300 {
		key := fmt.Sprintf("junk-%d", i)
		th.Start(key)
		th.Failed(key)
	}
	// The spray is in the map, and the victim is still one failure from its
	// block: its count was not reset by any of them.
	if len(th.byKey) < 256 {
		t.Fatalf("the spray is pruned at once: %d keys", len(th.byKey))
	}
	if wait := th.Failed("victim"); wait != time.Minute {
		t.Fatalf("the victim's failures were forgotten: %v", wait)
	}
	// A key nobody tried for a while is forgotten.
	now = now.Add(2 * th.blockMax)
	th.Start("other")
	if _, ok := th.byKey["junk-0"]; ok {
		t.Fatal("a key nobody tried for hours is kept")
	}
}

func TestRandomFailureAndVerifyCancellation(t *testing.T) {
	hash, err := Hash("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}

	// Fill verifySlots so VerifyContext must wait and observe ctx.Done().
	filled := cap(verifySlots)
	for range filled {
		verifySlots <- struct{}{}
	}
	func() {
		defer func() {
			for range filled {
				<-verifySlots
			}
		}()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if VerifyContext(ctx, hash, "correct horse battery") {
			t.Fatal("VerifyContext verified with a canceled context while slots were full")
		}
	}()

	old := randRead
	t.Cleanup(func() { randRead = old })
	boom := errors.New("no entropy")
	randRead = func([]byte) (int, error) { return 0, boom }

	if _, err := Hash("correct horse battery"); !errors.Is(err, boom) {
		t.Fatalf("Hash without randomness: %v", err)
	}
	if _, err := Token(); !errors.Is(err, boom) {
		t.Fatalf("Token without randomness: %v", err)
	}
	if _, err := NewSessions(time.Hour).Issue(); !errors.Is(err, boom) {
		t.Fatalf("Sessions.Issue without randomness: %v", err)
	}
}

func TestSessionsRevokeAndPrune(t *testing.T) {
	now := time.Now()
	s := NewSessions(time.Hour)
	s.now = func() time.Time { return now }

	tok, err := s.Issue()
	if err != nil {
		t.Fatal(err)
	}
	s.Revoke(tok)
	if s.Valid(tok) {
		t.Fatal("a revoked session still holds")
	}

	// Issue 32 sessions that will expire and 32 that remain valid so pruneLocked
	// runs when len(s.expires) >= 64 and exercises both branches.
	var expired, active []string
	for range 32 {
		id, err := s.Issue()
		if err != nil {
			t.Fatal(err)
		}
		expired = append(expired, id)
	}
	now = now.Add(30 * time.Minute)
	for range 32 {
		id, err := s.Issue()
		if err != nil {
			t.Fatal(err)
		}
		active = append(active, id)
	}
	now = now.Add(31 * time.Minute)
	extra, err := s.Issue()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range expired {
		if s.Valid(id) {
			t.Fatalf("expired session %q was not pruned", id)
		}
	}
	for _, id := range append(active, extra) {
		if !s.Valid(id) {
			t.Fatalf("active session %q was lost during prune", id)
		}
	}
}

func TestThrottleEdgeCasesAndBlockCap(t *testing.T) {
	now := time.Now()
	th := NewThrottle(1, 2*time.Minute, 3*time.Minute)
	th.now = func() time.Time { return now }

	// Cancel on an unknown key does nothing.
	th.Cancel("missing")

	// Failed without a preceding Start records the attempt and caps at blockMax.
	if wait := th.Failed("direct"); wait != 2*time.Minute {
		t.Fatalf("first failure wait = %v, want 2m", wait)
	}
	// Second failure doubles 2m -> 4m, clamped down to blockMax (3m).
	if wait := th.Failed("direct"); wait != 3*time.Minute {
		t.Fatalf("second failure wait = %v, want 3m", wait)
	}
	// Third failure hits the loop break once wait >= blockMax (4m >= 3m).
	if wait := th.Failed("direct"); wait != 3*time.Minute {
		t.Fatalf("third failure wait = %v, want 3m", wait)
	}

	var none *Throttle
	if wait, ok := none.Start("k"); !ok || wait != 0 {
		t.Fatalf("nil throttle Start = %v, %v", wait, ok)
	}
	none.Cancel("k")
	if wait := none.Failed("k"); wait != 0 {
		t.Fatalf("nil throttle Failed = %v", wait)
	}
	none.Cleared("k")
}
