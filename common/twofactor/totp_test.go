package twofactor

import (
	"net/url"
	"strings"
	"testing"
	"time"
)

// The SHA-1 vectors of RFC 6238 appendix B. They are printed with eight digits;
// six digits are the last six of them.
func TestCodesMatchRFC6238(t *testing.T) {
	secret := secretEncoding.EncodeToString([]byte("12345678901234567890"))
	for at, want := range map[int64]string{
		59:          "287082",
		1111111109:  "081804",
		1111111111:  "050471",
		1234567890:  "005924",
		2000000000:  "279037",
		20000000000: "353130",
	} {
		got, err := codeAt(secret, stepAt(time.Unix(at, 0)))
		if err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("code at %d is %s, want %s", at, got, want)
		}
	}
}

func TestOnlyOnePeriodOfSkewIsAccepted(t *testing.T) {
	secret := newSecret()
	now := time.Unix(1_800_000_000, 0)
	for offset := int64(-3); offset <= 3; offset++ {
		code, err := codeAt(secret, stepAt(now)+offset)
		if err != nil {
			t.Fatal(err)
		}
		step, ok, err := matchStep(secret, code, now)
		if err != nil {
			t.Fatal(err)
		}
		want := offset >= -1 && offset <= 1
		if ok != want {
			t.Errorf("a code %d periods away: accepted=%v, want %v", offset, ok, want)
		}
		if ok && step != stepAt(now)+offset {
			t.Errorf("a code %d periods away was placed at step %d", offset, step-stepAt(now))
		}
	}
}

func TestProvisioningURIIsReadableByAuthenticators(t *testing.T) {
	raw := provisioningURI("My Admin", "a b@example.com", "ABC")
	if strings.Contains(raw, "+") {
		t.Errorf("%s has a plus where a space belongs", raw)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "otpauth" || u.Host != "totp" || u.Path != "/My Admin:a b@example.com" {
		t.Errorf("%s parses as scheme=%q host=%q path=%q", raw, u.Scheme, u.Host, u.Path)
	}
	for k, want := range map[string]string{
		"secret": "ABC", "issuer": "My Admin", "algorithm": "SHA1", "digits": "6", "period": "30",
	} {
		if got := u.Query().Get(k); got != want {
			t.Errorf("%s is %q, want %q", k, got, want)
		}
	}
}
