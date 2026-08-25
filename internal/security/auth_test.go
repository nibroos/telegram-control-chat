package security

import (
	"testing"
	"time"
)

func TestAuthorizerAllowsOnlyListedUsers(t *testing.T) {
	auth := NewAuthorizer([]int64{123456789, 987654321})

	if !auth.IsAuthorized(123456789) {
		t.Fatal("a listed user was rejected")
	}
	for _, id := range []int64{0, 1, -123456789, 123456780} {
		if auth.IsAuthorized(id) {
			t.Fatalf("user %d was authorised but is not on the list", id)
		}
	}
}

func TestAuthorizerIgnoresZeroIDs(t *testing.T) {
	auth := NewAuthorizer([]int64{0, 0})

	if auth.Count() != 0 {
		t.Fatal("zero user IDs were added to the allow-list")
	}
	if auth.IsAuthorized(0) {
		t.Fatal("user ID 0 was authorised")
	}
}

func TestRateLimiterAllowsBurstThenRefuses(t *testing.T) {
	limiter := NewRateLimiter(3)
	now := time.Now()
	limiter.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if ok, _ := limiter.Allow(1); !ok {
			t.Fatalf("request %d in the burst was refused", i+1)
		}
	}
	ok, wait := limiter.Allow(1)
	if ok {
		t.Fatal("the limit was not enforced")
	}
	if wait <= 0 {
		t.Fatal("no retry delay was reported")
	}
}

func TestRateLimiterRefillsOverTime(t *testing.T) {
	limiter := NewRateLimiter(60) // one token per second
	now := time.Now()
	limiter.now = func() time.Time { return now }

	for i := 0; i < 60; i++ {
		limiter.Allow(1)
	}
	if ok, _ := limiter.Allow(1); ok {
		t.Fatal("the bucket was not empty")
	}
	now = now.Add(2 * time.Second)
	if ok, _ := limiter.Allow(1); !ok {
		t.Fatal("the bucket did not refill")
	}
}

func TestRateLimiterIsPerUser(t *testing.T) {
	limiter := NewRateLimiter(1)

	if ok, _ := limiter.Allow(1); !ok {
		t.Fatal("the first user was refused")
	}
	if ok, _ := limiter.Allow(2); !ok {
		t.Fatal("one user's traffic consumed another user's budget")
	}
}

func TestAttemptLimiterBlocksAfterRepeatedFailures(t *testing.T) {
	limiter := NewAttemptLimiter(3, time.Minute)
	now := time.Now()
	limiter.now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if blocked, _ := limiter.Blocked(7); blocked {
			t.Fatalf("blocked after only %d failures", i)
		}
		limiter.Fail(7)
	}
	blocked, wait := limiter.Blocked(7)
	if !blocked {
		t.Fatal("brute-force attempts were not blocked")
	}
	if wait <= 0 {
		t.Fatal("no lockout duration was reported")
	}

	now = now.Add(2 * time.Minute)
	if blocked, _ := limiter.Blocked(7); blocked {
		t.Fatal("the lockout did not expire")
	}
}

func TestAttemptLimiterResetsAfterSuccess(t *testing.T) {
	limiter := NewAttemptLimiter(2, time.Minute)
	limiter.Fail(7)
	limiter.Fail(7)
	limiter.Reset(7)

	if blocked, _ := limiter.Blocked(7); blocked {
		t.Fatal("a successful pairing did not clear the failure count")
	}
}

func TestTokenHashingIsPepperedAndVerifiable(t *testing.T) {
	token, err := GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	if len(token) < 32 {
		t.Fatalf("token is only %d characters", len(token))
	}
	hash := HashToken("pepper-one", token)
	if hash == token {
		t.Fatal("the token was stored in plaintext")
	}
	if !TokenMatches("pepper-one", token, hash) {
		t.Fatal("a valid token failed verification")
	}
	if TokenMatches("pepper-two", token, hash) {
		t.Fatal("a different pepper produced a match: the pepper is not in the hash")
	}
	if TokenMatches("pepper-one", token+"x", hash) {
		t.Fatal("a modified token verified")
	}
}

func TestGeneratePairingCodeIsRandomAndNumeric(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		code, err := GeneratePairingCode(6)
		if err != nil {
			t.Fatal(err)
		}
		if len(code) != 6 {
			t.Fatalf("code %q is not six digits", code)
		}
		for _, c := range code {
			if c < '0' || c > '9' {
				t.Fatalf("code %q contains a non-digit", code)
			}
		}
		seen[code] = true
	}
	// 200 draws from a million values should essentially never repeat; a
	// constant generator would collapse to one entry.
	if len(seen) < 190 {
		t.Fatalf("only %d distinct codes in 200 draws", len(seen))
	}
}
