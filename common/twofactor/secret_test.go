package twofactor

import (
	"bytes"
	"strings"
	"testing"

	"github.com/go-admin-team/go-admin-core/v2/sdk/config"

	ext "go-admin/config"
)

func useKeys(t *testing.T, own, jwt string) {
	t.Helper()
	previousOwn, previousJwt := ext.ExtConfig.TwoFactor.SecretKey, config.JwtConfig.Secret
	ext.ExtConfig.TwoFactor.SecretKey, config.JwtConfig.Secret = own, jwt
	t.Cleanup(func() {
		ext.ExtConfig.TwoFactor.SecretKey, config.JwtConfig.Secret = previousOwn, previousJwt
	})
}

func mustKey(t *testing.T) []byte {
	t.Helper()
	key, err := encryptionKey()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func TestSealedSecretOpensOnlyWhereItBelongs(t *testing.T) {
	useKeys(t, "", "jwt")
	key := mustKey(t)
	secret := newSecret()
	sealed, err := seal(key, 7, secret)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sealed, secret) {
		t.Fatal("the secret is stored as it is")
	}
	if got, err := open(key, 7, sealed); err != nil || got != secret {
		t.Fatalf("open gave %q, %v", got, err)
	}
	if _, err := open(key, 8, sealed); err == nil {
		t.Error("the secret of one account opened on another")
	}
	useKeys(t, "", "another")
	if _, err := open(mustKey(t), 7, sealed); err == nil {
		t.Error("the secret opened with another key")
	}
	for _, damaged := range []string{"", "v1:", "v1:!", "v2:" + sealed[3:], sealed[:len(sealed)-2]} {
		if _, err := open(key, 7, damaged); err == nil {
			t.Errorf("%q opened", damaged)
		}
	}
}

func TestEncryptionKeySource(t *testing.T) {
	useKeys(t, "", "")
	if _, err := encryptionKey(); err == nil {
		t.Fatal("a key was derived from nothing")
	}
	useKeys(t, "", "jwt")
	fallback := mustKey(t)
	if bytes.Contains(fallback, []byte("jwt")) {
		t.Error("the JWT secret is used as it is")
	}
	useKeys(t, "own", "jwt")
	if bytes.Equal(fallback, mustKey(t)) {
		t.Error("twoFactor.secretKey is ignored")
	}
}
