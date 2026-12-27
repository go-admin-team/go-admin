package twofactor

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestMain(m *testing.M) {
	backupCodeCost = bcrypt.MinCost
	m.Run()
}

// userRow is as much of sys_user as Account leaves out and the store needs.
type userRow struct {
	Account
	Username  string
	Password  string
	DeletedAt int64 `gorm:"not null;default:0"`
}

func (userRow) TableName() string { return "sys_user" }

const userID = 7

// testStore is a store on a file database, so that concurrent requests get
// connections of their own, with one user and a clock the test moves.
func testStore(t *testing.T) (*Store, *time.Time) {
	t.Helper()
	useKeys(t, "", "test")
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "test.db")+"?_pragma=busy_timeout(10000)"),
		&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if conn, err := db.DB(); err == nil {
			_ = conn.Close()
		}
	})
	if err := db.AutoMigrate(&userRow{}, &BackupCode{}, &Challenge{}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int{userID, userID + 1} {
		if err := db.Create(&userRow{Account: Account{UserID: id}}).Error; err != nil {
			t.Fatal(err)
		}
	}
	s, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	s.now = func() time.Time { return now }
	return s, &now
}

func codeFor(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	code, err := codeAt(secret, stepAt(at))
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// wrongCode is a code that is right at no step near at.
func wrongCode(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	for _, code := range []string{"000000", "111111", "222222", "333333"} {
		if _, ok, err := matchStep(secret, code, at); err != nil {
			t.Fatal(err)
		} else if !ok {
			return code
		}
	}
	t.Fatal("four codes were all right")
	return ""
}

// issue is a challenge as the next request finds it.
func issue(t *testing.T, s *Store, purpose Purpose) (token string, ch Challenge) {
	t.Helper()
	_, hash, err := stampOf(s.db, userID)
	if err != nil {
		t.Fatal(err)
	}
	token, err = s.Issue(userID, hash, purpose)
	if err != nil {
		t.Fatal(err)
	}
	return token, find(t, s, token, purpose)
}

func find(t *testing.T, s *Store, token string, purpose Purpose) Challenge {
	t.Helper()
	ch, err := s.Find(token, purpose)
	if err != nil {
		t.Fatal(err)
	}
	return ch
}

// setup starts an enrolment.
func setup(t *testing.T, s *Store) (ch Challenge, secret string) {
	t.Helper()
	token, ch := issue(t, s, PurposeSetup)
	secret, _, err := s.Enroll(ch, "alice")
	if err != nil {
		t.Fatal(err)
	}
	return find(t, s, token, PurposeSetup), secret
}

// enrol enables the second factor and moves the clock past the code used.
func enrol(t *testing.T, s *Store, now *time.Time) (secret string, backupCodes []string) {
	t.Helper()
	ch, secret := setup(t, s)
	backupCodes, err := s.Enable(ch, codeFor(t, secret, *now))
	if err != nil {
		t.Fatal(err)
	}
	*now = now.Add(period * time.Second)
	return secret, backupCodes
}

func TestNothingIsOnUntilACodeConfirmsIt(t *testing.T) {
	s, now := testStore(t)
	token, ch := issue(t, s, PurposeSetup)
	if _, err := s.Enable(ch, "123456"); !errors.Is(err, ErrCode) {
		t.Errorf("enabling before a secret was issued gave %v", err)
	}
	secret, uri, err := s.Enroll(ch, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(uri, secret) || !strings.Contains(uri, "alice") {
		t.Errorf("uri %s lacks the secret or the account", uri)
	}
	ch = find(t, s, token, PurposeSetup)
	if ch.Secret == "" || strings.Contains(ch.Secret, secret) {
		t.Errorf("the pending secret is stored as %q", ch.Secret)
	}
	if a, _ := s.Load(userID); a.IsEnabled() || a.Secret != "" {
		t.Errorf("before a code the account is enabled=%v secret=%q", a.IsEnabled(), a.Secret)
	}
	if again, _, err := s.Enroll(ch, "alice"); err != nil || again != secret {
		t.Errorf("asking again gave another secret: %v", err)
	}
	if _, err := s.Enable(ch, wrongCode(t, secret, *now)); !errors.Is(err, ErrCode) {
		t.Errorf("a wrong code gave %v", err)
	}
	codes, err := s.Enable(ch, codeFor(t, secret, *now))
	if err != nil {
		t.Fatal(err)
	}
	if len(codes) != backupCodeCount {
		t.Errorf("%d backup codes, want %d", len(codes), backupCodeCount)
	}
	if a, _ := s.Load(userID); !a.IsEnabled() || a.Fails != 0 {
		t.Errorf("after a right code: %+v", a)
	}
	if a, _ := s.Load(userID + 1); a.IsEnabled() || a.Secret != "" {
		t.Error("another user was changed")
	}
}

func TestAnEnrolledAccountCannotBeEnrolledOver(t *testing.T) {
	s, now := testStore(t)
	secret, _ := enrol(t, s, now)
	_, ch := issue(t, s, PurposeSetup)
	if _, _, err := s.Enroll(ch, "alice"); !errors.Is(err, ErrAlreadyEnabled) {
		t.Errorf("enrolling gave %v", err)
	}
	// As if the secret had been issued a moment before the account was enrolled.
	ch.Secret = "anything"
	if _, err := s.Enable(ch, codeFor(t, secret, *now)); !errors.Is(err, ErrAlreadyEnabled) {
		t.Errorf("enable gave %v", err)
	}
	if m, err := s.Verify(userID, codeFor(t, secret, *now)); err != nil || m != MethodTOTP {
		t.Errorf("the original secret stopped working: %v, %v", m, err)
	}
}

func TestACodeWorksOnce(t *testing.T) {
	s, now := testStore(t)
	ch, secret := setup(t, s)
	code := codeFor(t, secret, *now)
	if _, err := s.Enable(ch, code); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(userID, code); !errors.Is(err, ErrCodeUsed) {
		t.Errorf("the code that enabled the factor logged in too: %v", err)
	}

	*now = now.Add(period * time.Second)
	next := codeFor(t, secret, *now)
	if _, err := s.Verify(userID, next[:3]+" "+next[3:]); err != nil {
		t.Fatalf("the next code, typed with a space: %v", err)
	}
	if _, err := s.Verify(userID, next); !errors.Is(err, ErrCodeUsed) {
		t.Errorf("a code was accepted twice: %v", err)
	}
	// Still inside the skew, but older than the one just used.
	if _, err := s.Verify(userID, code); !errors.Is(err, ErrCodeUsed) {
		t.Errorf("an earlier code was accepted after a later one: %v", err)
	}
}

func TestParallelRequestsSpendACodeOnce(t *testing.T) {
	s, now := testStore(t)
	secret, backup := enrol(t, s, now)
	// No more than maxFailures at once: the limit counts attempts in progress.
	for name, code := range map[string]string{"totp": codeFor(t, secret, *now), "backup": backup[0]} {
		var wg sync.WaitGroup
		errs := make([]error, maxFailures)
		for i := range errs {
			wg.Go(func() { _, errs[i] = s.Verify(userID, code) })
		}
		wg.Wait()
		accepted := 0
		for _, err := range errs {
			switch {
			case err == nil:
				accepted++
			case !errors.Is(err, ErrCodeUsed) && !errors.Is(err, ErrCode):
				t.Errorf("%s: %v", name, err)
			}
		}
		if accepted != 1 {
			t.Errorf("%s: accepted %d times", name, accepted)
		}
		if err := row(s.db, userID).Update("two_factor_fails", 0).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func TestWrongCodesLockTheAccountForAWhile(t *testing.T) {
	s, now := testStore(t)
	secret, backup := enrol(t, s, now)
	fail := func(times int) {
		t.Helper()
		for range times {
			if _, err := s.Verify(userID, wrongCode(t, secret, *now)); !errors.Is(err, ErrCode) {
				t.Fatalf("a wrong code gave %v", err)
			}
		}
	}

	fail(maxFailures - 1)
	if _, err := s.Verify(userID, codeFor(t, secret, *now)); err != nil {
		t.Fatalf("a right code before the limit: %v", err)
	}
	*now = now.Add(period * time.Second)
	fail(maxFailures) // the right code set the count back

	if _, err := s.Verify(userID, codeFor(t, secret, *now)); !errors.Is(err, ErrLocked) {
		t.Errorf("a right code while locked gave %v", err)
	}
	if _, err := s.Verify(userID, backup[0]); !errors.Is(err, ErrLocked) {
		t.Errorf("a backup code while locked gave %v", err)
	}
	*now = now.Add(lockout - time.Second)
	if _, err := s.Verify(userID, codeFor(t, secret, *now)); !errors.Is(err, ErrLocked) {
		t.Errorf("unlocked early: %v", err)
	}
	*now = now.Add(time.Second)
	if _, err := s.Verify(userID, codeFor(t, secret, *now)); err != nil {
		t.Errorf("still locked after %s: %v", lockout, err)
	}
	if left, _ := s.BackupCodesLeft(userID); left != backupCodeCount {
		t.Errorf("%d backup codes left, one was spent while locked", left)
	}
}

// The limit has to hold for requests that arrive together, not only for one
// after another.
func TestParallelGuessesDoNotOutrunTheLimit(t *testing.T) {
	s, now := testStore(t)
	secret, _ := enrol(t, s, now)
	wrong := wrongCode(t, secret, *now)
	var wg sync.WaitGroup
	errs := make([]error, 4*maxFailures)
	for i := range errs {
		wg.Go(func() { _, errs[i] = s.Verify(userID, wrong) })
	}
	wg.Wait()
	looked := 0
	for _, err := range errs {
		if errors.Is(err, ErrCode) {
			looked++
		} else if !errors.Is(err, ErrLocked) {
			t.Error(err)
		}
	}
	if looked != maxFailures {
		t.Errorf("%d codes were looked at, want %d", looked, maxFailures)
	}
}

func TestBackupCodes(t *testing.T) {
	s, now := testStore(t)
	_, backup := enrol(t, s, now)

	var stored []BackupCode
	if err := s.db.Find(&stored).Error; err != nil {
		t.Fatal(err)
	}
	for _, r := range stored {
		if !strings.HasPrefix(r.CodeHash, "$2a$") {
			t.Fatalf("a backup code is stored as %q", r.CodeHash)
		}
	}

	if m, err := s.Verify(userID, strings.ToUpper(strings.ReplaceAll(backup[3], "-", ""))); err != nil || m != MethodBackup {
		t.Fatalf("a backup code in capitals without its dash: %v, %v", m, err)
	}
	if _, err := s.Verify(userID, backup[3]); !errors.Is(err, ErrCode) {
		t.Errorf("a backup code was accepted twice: %v", err)
	}
	if left, _ := s.BackupCodesLeft(userID); left != backupCodeCount-1 {
		t.Errorf("%d codes left, want %d", left, backupCodeCount-1)
	}
}

func TestDisableForgetsEverything(t *testing.T) {
	s, now := testStore(t)
	if err := s.Disable(userID); !errors.Is(err, ErrNotEnabled) {
		t.Errorf("disabling what is off gave %v", err)
	}
	secret, backup := enrol(t, s, now)
	if err := s.Disable(userID); err != nil {
		t.Fatal(err)
	}
	a, err := s.Load(userID)
	if err != nil {
		t.Fatal(err)
	}
	if a.IsEnabled() || a.Secret != "" || a.LastStep != 0 || a.Fails != 0 {
		t.Errorf("left behind: %+v", a)
	}
	if left, _ := s.BackupCodesLeft(userID); left != 0 {
		t.Errorf("%d backup codes left behind", left)
	}
	for _, code := range []string{codeFor(t, secret, *now), backup[0]} {
		if _, err := s.Verify(userID, code); !errors.Is(err, ErrNotEnabled) {
			t.Errorf("a code still did something: %v", err)
		}
	}
	enrol(t, s, now) // and it can be turned on again
}

func TestADeletedUserHasNoSecondFactor(t *testing.T) {
	s, now := testStore(t)
	secret, _ := enrol(t, s, now)
	if err := row(s.db, userID).Update("deleted_at", 1).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(userID, codeFor(t, secret, *now)); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Errorf("verify gave %v", err)
	}
}
