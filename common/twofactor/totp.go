// Package twofactor is the second step of a login: TOTP codes (RFC 6238), the
// single-use backup codes that stand in for them, and the challenge that ties
// the second step to the password that was checked in the first.
//
// It knows nothing about HTTP. common/middleware/handler drives it during a
// login and app/admin drives it from the profile page and the user list.
package twofactor

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

const (
	digits = 6
	// period is how long one code is shown, in seconds.
	period = 30
	// skew is how many periods either side of now are accepted: one, which is
	// what RFC 6238 section 5.2 recommends. Every extra period is another code
	// that is right at the same moment.
	skew = 1
	// secretBytes is the 160 bits RFC 4226 section 4 recommends.
	secretBytes = 20
)

var secretEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// newSecret returns a fresh shared secret in the form authenticators accept.
func newSecret() string {
	b := make([]byte, secretBytes)
	_, _ = rand.Read(b) // never fails; see crypto/rand
	return secretEncoding.EncodeToString(b)
}

// provisioningURI is the otpauth:// address the enrolment page draws as a QR
// code.
//
// Only the parameters every authenticator defaults to are used, and they are
// still spelled out: a client that guessed differently would show codes that
// never match.
func provisioningURI(issuer, account, secret string) string {
	q := url.Values{}
	q.Set("secret", secret)
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(digits))
	q.Set("period", fmt.Sprint(period))
	// Encode writes a space as "+", which authenticators show literally.
	return "otpauth://totp/" + url.PathEscape(issuer+":"+account) + "?" +
		strings.ReplaceAll(q.Encode(), "+", "%20")
}

// stepAt is the number of whole periods since the epoch.
func stepAt(t time.Time) int64 { return t.Unix() / period }

// codeAt computes the code for one step (RFC 4226 section 5.3).
func codeAt(secret string, step int64) (string, error) {
	key, err := secretEncoding.DecodeString(secret)
	if err != nil {
		return "", fmt.Errorf("two-factor secret is not base32: %w", err)
	}
	var counter [8]byte
	binary.BigEndian.PutUint64(counter[:], uint64(step))
	mac := hmac.New(sha1.New, key)
	mac.Write(counter[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", digits, value%1_000_000), nil
}

// matchStep returns the step a code belongs to. ok is false when it belongs to
// none of the steps accepted at now.
//
// Whether that step was already used is not decided here: only the database
// can answer that for every process at once. See Store.accept.
func matchStep(secret, code string, now time.Time) (step int64, ok bool, err error) {
	current := stepAt(now)
	for s := current - skew; s <= current+skew; s++ {
		want, err := codeAt(secret, s)
		if err != nil {
			return 0, false, err
		}
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			step, ok = s, true
		}
	}
	return step, ok, nil
}

// looksLikeTOTP tells a code from an authenticator from a backup code.
func looksLikeTOTP(code string) bool {
	if len(code) != digits {
		return false
	}
	for _, r := range code {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
