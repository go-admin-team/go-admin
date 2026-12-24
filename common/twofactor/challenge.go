package twofactor

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strconv"
	"time"

	"github.com/go-admin-team/go-admin-core/v2/sdk"
)

// ChallengeTTL is how long the second step may take after the password was
// accepted.
const ChallengeTTL = 5 * time.Minute

// ErrChallenge covers a challenge that was never issued, has expired or was
// already exchanged. The three are not told apart to the caller.
var ErrChallenge = errors.New("登录已超时，请重新输入账号密码")

// A challenge says "this account's password was correct a moment ago" and
// nothing else. It is a random string rather than a signed token, so that it
// can be used once and so that nothing which verifies tokens can be talked
// into accepting one.
//
// It lives in the cache the captcha already lives in, with the same
// consequence: several instances behind a load balancer need a shared one
// (settings.cache.redis).
//
// Only a digest is stored, so reading the cache does not yield a challenge.
func challengeKey(challenge string) string {
	sum := sha256.Sum256([]byte(challenge))
	return "twofactor:challenge:" + hex.EncodeToString(sum[:])
}

// IssueChallenge records that userID passed the first step.
func IssueChallenge(userID int) (string, error) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails; see crypto/rand
	challenge := base64.RawURLEncoding.EncodeToString(b)
	err := sdk.Runtime.GetCacheAdapter().
		Set(challengeKey(challenge), strconv.Itoa(userID), int(ChallengeTTL/time.Second))
	return challenge, err
}

// ChallengeUser returns the account a challenge was issued to. The challenge
// stays valid: a mistyped code must not send the user back to the password.
// What bounds the guessing is the per-account limit in Store.reserve.
func ChallengeUser(challenge string) (int, error) {
	// A missing key is an empty string in the memory cache and an error in the
	// Redis one. Neither is worth telling apart from the other here.
	v, err := sdk.Runtime.GetCacheAdapter().Get(challengeKey(challenge))
	if err != nil || v == "" {
		return 0, ErrChallenge
	}
	id, err := strconv.Atoi(v)
	if err != nil {
		return 0, ErrChallenge
	}
	return id, nil
}

// ConsumeChallenge ends a challenge once it has been exchanged for a token.
func ConsumeChallenge(challenge string) error {
	return sdk.Runtime.GetCacheAdapter().Del(challengeKey(challenge))
}
