package twofactor

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/go-admin-team/go-admin-core/v2/sdk/config"

	ext "go-admin/config"
)

// sealedPrefix names the format, so that a later one can be told apart from it.
const sealedPrefix = "v1:"

var errNoKey = errors.New("neither extend.twoFactor.secretKey nor settings.jwt.secret is set; " +
	"two-factor secrets cannot be encrypted without one of them")

// encryptionKey derives the key secrets are encrypted with.
//
// Without a key of its own the feature falls back to the JWT secret, which
// every deployment already has. The value is never used directly: deriving it
// under a label of its own keeps the two uses apart.
func encryptionKey() ([]byte, error) {
	material := ext.ExtConfig.TwoFactor.SecretKey
	if material == "" {
		material = config.JwtConfig.Secret
	}
	if material == "" {
		return nil, errNoKey
	}
	return hkdf.Key(sha256.New, []byte(material), nil, "go-admin/two-factor/secret/v1", 32)
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// boundTo is the additional data a secret is sealed with. It ties the
// ciphertext to its row: copied onto another account, it does not open.
func boundTo(userID int) []byte { return fmt.Appendf(nil, "sys_user:%d", userID) }

func seal(key []byte, userID int, secret string) (string, error) {
	aead, err := newAEAD(key)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	_, _ = rand.Read(nonce) // never fails; see crypto/rand
	sealed := aead.Seal(nonce, nonce, []byte(secret), boundTo(userID))
	return sealedPrefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

func open(key []byte, userID int, sealed string) (string, error) {
	body, ok := strings.CutPrefix(sealed, sealedPrefix)
	if !ok {
		return "", errors.New("two-factor secret is stored in an unknown format")
	}
	raw, err := base64.RawStdEncoding.DecodeString(body)
	if err != nil {
		return "", fmt.Errorf("two-factor secret is not base64: %w", err)
	}
	aead, err := newAEAD(key)
	if err != nil {
		return "", err
	}
	if len(raw) < aead.NonceSize() {
		return "", errors.New("two-factor secret is truncated")
	}
	plain, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], boundTo(userID))
	if err != nil {
		return "", errors.New("two-factor secret does not open; " +
			"has extend.twoFactor.secretKey or settings.jwt.secret changed since it was stored?")
	}
	return string(plain), nil
}
