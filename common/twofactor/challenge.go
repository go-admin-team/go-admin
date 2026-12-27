package twofactor

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	ext "go-admin/config"
)

// ChallengeTTL is how long the second step may take after the password was
// accepted, and how long a secret waits for the code that confirms it.
const ChallengeTTL = 5 * time.Minute

// ErrChallenge covers a challenge that was never issued, has expired, was
// already exchanged or belongs to somebody else. They are not told apart to
// the caller.
var ErrChallenge = errors.New("登录已超时，请重新输入账号密码")

// Purpose is what a challenge may be used for. One is not accepted in place of
// the other.
type Purpose string

const (
	// PurposeLogin is the second step of a login.
	PurposeLogin Purpose = "login"
	// PurposeSetup is a user turning the second factor on from the profile page.
	PurposeSetup Purpose = "setup"
)

// Challenge says "this account's password was correct a moment ago" and
// nothing else. The caller holds a random string rather than a signed token, so
// that it can be used once and so that nothing which verifies tokens can be
// talked into accepting one.
//
// It is a row in the account's own database and not a cache entry, for three
// reasons. All tenants share one cache, where the challenge of user 7 of one
// tenant would open user 7 of another. storage.AdapterCache has no operation
// that takes an entry and says whether there was one, so nothing kept in it can
// be redeemed exactly once. And several instances share a database anyway,
// while the default cache belongs to one process.
type Challenge struct {
	// ID is a digest, so reading the table does not yield a challenge.
	ID      string  `json:"-" gorm:"column:id;primaryKey;size:64;comment:挑战摘要"`
	UserID  int     `json:"-" gorm:"column:user_id;not null;index;comment:用户编码"`
	Purpose Purpose `json:"-" gorm:"column:purpose;size:16;not null;comment:用途"`
	// Stamp is what the account looked like when the challenge was issued, see
	// stampOf.
	Stamp string `json:"-" gorm:"column:stamp;size:64;not null;comment:签发时的账号状态摘要"`
	// Secret is the encrypted secret this challenge is enrolling, if it is.
	// Keeping it here is what binds an enrolment to whoever started it: only the
	// holder of this challenge can confirm this secret.
	Secret string `json:"-" gorm:"column:secret;size:255;comment:待确认的两步验证密钥(加密)"`
	// ExpiresAt is in Unix seconds.
	ExpiresAt int64 `json:"-" gorm:"column:expires_at;not null;index;comment:过期时间"`
}

func (Challenge) TableName() string { return "sys_user_challenge" }

func digest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// EndChallenges ends every challenge an account has outstanding. Whatever
// changes its password or its second factor calls this in the same transaction,
// after writing the account, see lock.
//
// It deletes them, so putting the account back the way it was does not bring
// one back.
func EndChallenges(tx *gorm.DB, userID int) error {
	return tx.Where("user_id = ?", userID).Delete(&Challenge{}).Error
}

// lock makes the rest of tx wait for whoever else is writing this account, and
// them for it. A change to the account is then either finished before a
// challenge is written or redeemed, which sees it, or starts afterwards, when
// EndChallenges finds what was written.
//
// It has to be the first statement in tx: MySQL settles what a transaction reads
// at its first read. It is an update that changes nothing because the dialects
// this repository supports do not agree on SELECT ... FOR UPDATE.
func lock(tx *gorm.DB, userID int) error {
	return row(tx, userID).UpdateColumn("two_factor_fails", gorm.Expr("two_factor_fails")).Error
}

// stampOf digests the parts of an account a challenge vouches for. EndChallenges
// is what ends a challenge when they change. This is for a change made around
// it, by a script or by hand in the database.
func stampOf(db *gorm.DB, userID int) (stamp, bcryptHash string, err error) {
	var a struct {
		Username     string
		PasswordHash string `gorm:"column:password"` // bcrypt, never the password itself
		Enabled      *bool  `gorm:"column:two_factor_enabled"`
		Secret       string `gorm:"column:two_factor_secret"`
	}
	err = row(db, userID).
		Select("username", "password", "two_factor_enabled", "COALESCE(two_factor_secret, '') AS two_factor_secret").
		Take(&a).Error
	if err != nil {
		return "", "", err
	}
	// %q keeps the parts apart, whatever is in them.
	return digest(fmt.Sprintf("%d %q %q %t %q",
		userID, a.Username, a.PasswordHash, a.Enabled != nil && *a.Enabled, a.Secret)), a.PasswordHash, nil
}

// Issue records that userID proved its password, and returns the challenge.
//
// bcryptHash is the stored hash the password was checked against. If the account
// has another one by now the password was changed in the meantime, and the answer
// is ErrChallenge.
func (s *Store) Issue(userID int, bcryptHash string, purpose Purpose) (token string, err error) {
	b := make([]byte, 32)
	_, _ = rand.Read(b) // never fails; see crypto/rand
	token = base64.RawURLEncoding.EncodeToString(b)
	now := s.now()
	s.sweep(now)
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := lock(tx, userID); err != nil {
			return err
		}
		stamp, current, err := stampOf(tx, userID)
		if err != nil {
			return err
		}
		if subtle.ConstantTimeCompare([]byte(current), []byte(bcryptHash)) != 1 {
			return ErrChallenge
		}
		return tx.Create(&Challenge{
			ID:        digest(token),
			UserID:    userID,
			Purpose:   purpose,
			Stamp:     stamp,
			ExpiresAt: now.Add(ChallengeTTL).Unix(),
		}).Error
	})
	if err != nil {
		return "", err
	}
	return token, nil
}

// sweep clears challenges nobody came back for. Failing at that is no reason to
// refuse a login: what is left behind is expired either way.
//
// It deletes them one at a time by primary key. One delete over expires_at locks
// that index before the rows, the reverse of what every other delete here does,
// and MySQL may settle the deadlock by turning away the password change.
func (s *Store) sweep(now time.Time) {
	var ids []string
	err := s.db.Model(&Challenge{}).Where("expires_at <= ?", now.Unix()).Limit(20).Pluck("id", &ids).Error
	if err != nil {
		return
	}
	for _, id := range ids {
		_ = s.db.Where("id = ?", id).Delete(&Challenge{}).Error
	}
}

// Find returns a challenge that is still good, or ErrChallenge. It stays good:
// a mistyped code must not send the user back to the password. What bounds the
// guessing is the per-account limit in reserve.
func (s *Store) Find(token string, purpose Purpose) (ch Challenge, err error) {
	err = s.live(s.db, digest(token)).Where("purpose = ?", purpose).Take(&ch).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return Challenge{}, ErrChallenge
	}
	if err != nil {
		return Challenge{}, err
	}
	if err = sameAccount(s.db, ch); err != nil {
		return Challenge{}, err
	}
	return ch, nil
}

func (s *Store) live(db *gorm.DB, id string) *gorm.DB {
	return db.Model(&Challenge{}).Where("id = ? AND expires_at > ?", id, s.now().Unix())
}

func sameAccount(db *gorm.DB, ch Challenge) error {
	stamp, _, err := stampOf(db, ch.UserID)
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return ErrChallenge
	}
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(stamp), []byte(ch.Stamp)) != 1 {
		return ErrChallenge
	}
	return nil
}

// redeem ends a challenge. The delete decides, so of two requests carrying the
// same challenge exactly one gets through, on whichever instance they arrive.
// It runs in the transaction that spends the code: either both are used up or
// neither is.
func (s *Store) redeem(tx *gorm.DB, ch Challenge) error {
	if err := lock(tx, ch.UserID); err != nil {
		return err
	}
	res := s.live(tx, ch.ID).Delete(&Challenge{})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrChallenge
	}
	return sameAccount(tx, ch)
}

// Enroll gives the challenge a secret and returns it in both forms the
// enrolment page needs. The account is not touched until Enable sees a code
// made from it, and the secret goes when the challenge does.
//
// Asking again returns the same secret, so that a lost answer can be repeated.
// The first time counts as an attempt, see reserve, which is what limits how
// many secrets an account can be asked for.
func (s *Store) Enroll(ch Challenge, username string) (secret, uri string, err error) {
	if ch.Secret == "" {
		if err = s.reserve(ch.UserID, false); err != nil {
			return "", "", err
		}
		sealed, err := seal(s.key, ch.UserID, newSecret())
		if err != nil {
			return "", "", err
		}
		err = s.live(s.db, ch.ID).Where("(secret IS NULL OR secret = '')").Update("secret", sealed).Error
		if err != nil {
			return "", "", err
		}
		// Whichever request got there first, both answer with what is stored.
		err = s.live(s.db, ch.ID).Take(&ch).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", "", ErrChallenge
		}
		if err != nil {
			return "", "", err
		}
	}
	secret, err = open(s.key, ch.UserID, ch.Secret)
	if err != nil {
		return "", "", err
	}
	return secret, provisioningURI(ext.ExtConfig.TwoFactor.IssuerName(), username, secret), nil
}
