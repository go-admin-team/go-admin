package twofactor

import (
	"crypto/rand"
	"errors"
	"strings"
	"time"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

const (
	// maxFailures wrong codes in a row lock the second step of an account for
	// lockout. Without this the whole feature is worth a few hours: six digits
	// are a million codes, three of them right at any moment.
	maxFailures = 5
	lockout     = 15 * time.Minute

	backupCodeCount = 10
	// backupCodeLen base32 characters are 50 bits.
	backupCodeLen = 10
)

// backupCodeCost is a variable for the tests, which hash hundreds of codes.
var backupCodeCost = bcrypt.DefaultCost

// Method is what the second step was passed with.
type Method string

const (
	MethodTOTP   Method = "totp"
	MethodBackup Method = "backup"
)

// Methods lists what an enrolled account may answer a challenge with. It is a
// list on the wire so that another factor can be added without changing the
// shape of the login answer.
var Methods = []Method{MethodTOTP, MethodBackup}

var (
	// ErrCode is a wrong code.
	ErrCode = errors.New("验证码错误或已失效")
	// ErrCodeUsed is a right code that was already spent. The user is told the
	// same as for ErrCode; the login log tells them apart.
	ErrCodeUsed = errors.New("验证码错误或已失效")
	// ErrLocked is an account with too many wrong codes in a row.
	ErrLocked         = errors.New("验证码错误次数过多，请15分钟后再试")
	ErrNotEnabled     = errors.New("该账号未启用两步验证")
	ErrAlreadyEnabled = errors.New("该账号已启用两步验证")
)

// Account is the second-factor half of a sys_user row.
//
// It is kept apart from the two SysUser models on purpose. Both are loaded,
// changed and written back whole by code that has never heard of a second
// factor - a password reset ends in Save(&model) - and both are serialised
// into responses. Neither can leak or overwrite a column it does not have.
type Account struct {
	UserID int `json:"-" gorm:"column:user_id;primaryKey"`
	// Enabled is nullable rather than defaulted: the dialects this repository
	// supports do not agree on how a boolean default is spelled. NULL is off.
	Enabled *bool `json:"-" gorm:"column:two_factor_enabled;comment:是否启用两步验证"`
	// Secret is encrypted, see secret.go. One that no code has confirmed yet is
	// in its Challenge and not here.
	Secret string `json:"-" gorm:"column:two_factor_secret;size:255;comment:两步验证密钥(加密)"`
	// LastStep is the newest TOTP step accepted. Nothing at or below it is
	// accepted again.
	LastStep int64 `json:"-" gorm:"column:two_factor_last_step;not null;default:0;comment:两步验证最近通过的时间步"`
	// Fails and FailsUntil count wrong codes. They live in the row rather than
	// in the cache so that a restart does not hand out five more guesses.
	Fails      int   `json:"-" gorm:"column:two_factor_fails;not null;default:0;comment:两步验证连续失败次数"`
	FailsUntil int64 `json:"-" gorm:"column:two_factor_fails_until;not null;default:0;comment:两步验证失败计数到期时间"`
}

func (Account) TableName() string { return "sys_user" }

// IsEnabled reports whether logging in to this account takes a second step.
func (a Account) IsEnabled() bool { return a.Enabled != nil && *a.Enabled }

// BackupCode is one unused backup code. Using a code deletes its row.
type BackupCode struct {
	ID     int `json:"-" gorm:"primaryKey;autoIncrement;comment:主键编码"`
	UserID int `json:"-" gorm:"column:user_id;not null;index;comment:用户编码"`
	// CodeHash is a bcrypt hash, like the password it stands beside.
	CodeHash  string    `json:"-" gorm:"column:code_hash;size:128;not null;comment:备用码哈希"`
	CreatedAt time.Time `json:"-" gorm:"comment:创建时间"`
}

func (BackupCode) TableName() string { return "sys_user_backup_code" }

// Store reads and writes the second factor of an account.
type Store struct {
	db  *gorm.DB
	key []byte
	now func() time.Time
}

// Primary is db with its reads kept on the connection that takes the writes.
//
// With registers configured, dbresolver sends every query outside a transaction
// to a replica, and a replica may be behind: it can still have the old password,
// or not have the challenge that was issued a moment ago. Whatever decides about
// a login reads through this. Without registers it changes nothing.
func Primary(db *gorm.DB) *gorm.DB {
	return db.Clauses(dbresolver.Write).Session(&gorm.Session{})
}

// NewStore fails only when there is no key to encrypt secrets with.
func NewStore(db *gorm.DB) (*Store, error) {
	key, err := encryptionKey()
	if err != nil {
		return nil, err
	}
	return &Store{db: Primary(db), key: key, now: time.Now}, nil
}

// row starts a query on one live account.
func row(db *gorm.DB, userID int) *gorm.DB {
	return db.Model(&Account{}).Where("user_id = ? AND deleted_at = 0", userID)
}

const notEnabled = "(two_factor_enabled IS NULL OR two_factor_enabled = ?)"

// Load returns the account, or gorm.ErrRecordNotFound.
func (s *Store) Load(userID int) (a Account, err error) {
	err = row(s.db, userID).First(&a).Error
	return a, err
}

// BackupCodesLeft counts the unused backup codes of an account.
func (s *Store) BackupCodesLeft(userID int) (n int64, err error) {
	err = s.db.Model(&BackupCode{}).Where("user_id = ?", userID).Count(&n).Error
	return n, err
}

// Enable turns the second factor on, given a code that proves the secret from
// Enroll reached an authenticator, and ends the challenge. It returns the
// backup codes, which are not readable afterwards.
func (s *Store) Enable(ch Challenge, code string) (backupCodes []string, err error) {
	if ch.Secret == "" {
		return nil, ErrCode
	}
	if err = s.reserve(ch.UserID, false); err != nil {
		return nil, err
	}
	secret, err := open(s.key, ch.UserID, ch.Secret)
	if err != nil {
		return nil, err
	}
	step, ok, err := matchStep(secret, normalise(code), s.now())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrCode
	}

	backupCodes, rows, err := newBackupCodes(ch.UserID)
	if err != nil {
		return nil, err
	}
	err = s.db.Transaction(func(tx *gorm.DB) error {
		if err := s.redeem(tx, ch); err != nil {
			return err
		}
		res := row(tx, ch.UserID).Where(notEnabled, false).
			Updates(map[string]any{
				"two_factor_enabled":     true,
				"two_factor_secret":      ch.Secret,
				"two_factor_last_step":   step,
				"two_factor_fails":       0,
				"two_factor_fails_until": 0,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrAlreadyEnabled
		}
		if err := EndChallenges(tx, ch.UserID); err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", ch.UserID).Delete(&BackupCode{}).Error; err != nil {
			return err
		}
		return tx.Create(&rows).Error
	})
	if err != nil {
		return nil, err
	}
	return backupCodes, nil
}

// Verify checks a code from an authenticator or a backup code against an
// enrolled account, and spends it.
func (s *Store) Verify(userID int, code string) (Method, error) {
	return s.verify(userID, code, nil)
}

// Redeem is Verify for the holder of a challenge, and ends the challenge along
// with the code. A right code for a challenge somebody else just used is not
// spent, and a wrong code leaves the challenge as it was.
func (s *Store) Redeem(ch Challenge, code string) (Method, error) {
	return s.verify(ch.UserID, code, func(tx *gorm.DB) error { return s.redeem(tx, ch) })
}

// verify runs with, if there is one, in the transaction that spends the code.
func (s *Store) verify(userID int, code string, with func(tx *gorm.DB) error) (method Method, err error) {
	if err = s.reserve(userID, true); err != nil {
		return "", err
	}
	code = normalise(code)
	method = MethodBackup
	check := s.checkBackup
	if looksLikeTOTP(code) {
		method = MethodTOTP
		check = s.checkTOTP
	}
	spend, err := check(userID, code)
	if err != nil {
		return method, err
	}
	return method, s.db.Transaction(func(tx *gorm.DB) error {
		if with != nil {
			if err := with(tx); err != nil {
				return err
			}
		}
		return spend(tx)
	})
}

// reserve counts an attempt before anything is looked at, and refuses it when
// the account has used up its attempts. Wrong codes count, and so does every
// secret handed out for enrolment.
//
// Counting first is what makes the limit hold: checked first and counted
// after, a burst of parallel requests would all be checked against the same
// count. A right code sets the count back to zero.
//
// enrolled is whether the caller takes the account to have a second factor. An
// account where that is not so is refused with the error that says it.
func (s *Store) reserve(userID int, enrolled bool) error {
	now := s.now().Unix()
	err := row(s.db, userID).
		Where("two_factor_fails > 0 AND two_factor_fails_until <= ?", now).
		Update("two_factor_fails", 0).Error
	if err != nil {
		return err
	}
	state := notEnabled
	if enrolled {
		state = "two_factor_enabled = ?"
	}
	res := row(s.db, userID).Where(state, enrolled).
		Where("two_factor_fails < ?", maxFailures).
		Updates(map[string]any{
			"two_factor_fails":       gorm.Expr("two_factor_fails + 1"),
			"two_factor_fails_until": now + int64(lockout/time.Second),
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected > 0 {
		return nil
	}
	account, err := s.Load(userID)
	if err != nil {
		return err
	}
	switch {
	case enrolled && !account.IsEnabled():
		return ErrNotEnabled
	case !enrolled && account.IsEnabled():
		return ErrAlreadyEnabled
	}
	return ErrLocked
}

// spender uses up a code that was found to be right, or reports that somebody
// else did in the meantime.
type spender func(tx *gorm.DB) error

func (s *Store) checkTOTP(userID int, code string) (spender, error) {
	account, err := s.Load(userID)
	if err != nil {
		return nil, err
	}
	secret, err := open(s.key, userID, account.Secret)
	if err != nil {
		return nil, err
	}
	step, ok, err := matchStep(secret, code, s.now())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrCode
	}
	return func(tx *gorm.DB) error { return accept(tx, userID, step) }, nil
}

// accept records the step of a right code, unless that step or a later one was
// recorded before. The comparison and the write are one statement, so of two
// requests carrying the same code exactly one gets through.
func accept(tx *gorm.DB, userID int, step int64) error {
	res := row(tx, userID).
		Where("two_factor_enabled = ? AND two_factor_last_step < ?", true, step).
		Updates(map[string]any{
			"two_factor_last_step": step,
			"two_factor_fails":     0,
		})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return ErrCodeUsed
	}
	return nil
}

func (s *Store) checkBackup(userID int, code string) (spender, error) {
	if len(code) != backupCodeLen {
		return nil, ErrCode
	}
	var rows []BackupCode
	if err := s.db.Where("user_id = ?", userID).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		if bcrypt.CompareHashAndPassword([]byte(r.CodeHash), []byte(code)) != nil {
			continue
		}
		return func(tx *gorm.DB) error {
			// The delete decides, for the reason accept's update does.
			res := tx.Where("id = ?", r.ID).Delete(&BackupCode{})
			if res.Error != nil {
				return res.Error
			}
			if res.RowsAffected == 0 {
				return ErrCodeUsed
			}
			return row(tx, userID).Update("two_factor_fails", 0).Error
		}, nil
	}
	return nil, ErrCode
}

// Disable turns the second factor off and forgets everything about it. It
// checks nothing; deciding who may is the caller's part.
func (s *Store) Disable(userID int) error {
	return s.db.Transaction(func(tx *gorm.DB) error {
		res := row(tx, userID).Where("two_factor_enabled = ?", true).
			Updates(map[string]any{
				"two_factor_enabled":     false,
				"two_factor_secret":      "",
				"two_factor_last_step":   0,
				"two_factor_fails":       0,
				"two_factor_fails_until": 0,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return ErrNotEnabled
		}
		if err := EndChallenges(tx, userID); err != nil {
			return err
		}
		return tx.Where("user_id = ?", userID).Delete(&BackupCode{}).Error
	})
}

// newBackupCodes returns the codes as they are shown and as they are stored.
func newBackupCodes(userID int) (shown []string, rows []BackupCode, err error) {
	for range backupCodeCount {
		code := strings.ToLower(rand.Text()[:backupCodeLen])
		hash, err := bcrypt.GenerateFromPassword([]byte(code), backupCodeCost)
		if err != nil {
			return nil, nil, err
		}
		shown = append(shown, code[:backupCodeLen/2]+"-"+code[backupCodeLen/2:])
		rows = append(rows, BackupCode{UserID: userID, CodeHash: string(hash)})
	}
	return shown, rows, nil
}

// normalise undoes what people and authenticators do to a code: "123 456",
// and a backup code typed in capitals or without its dash.
func normalise(code string) string {
	return strings.ToLower(strings.NewReplacer(" ", "", "-", "").Replace(code))
}
