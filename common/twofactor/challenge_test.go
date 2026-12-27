package twofactor

import (
	"errors"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
)

func challenges(t *testing.T, s *Store) (n int64) {
	t.Helper()
	if err := s.db.Model(&Challenge{}).Count(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

func TestChallenge(t *testing.T) {
	s, now := testStore(t)
	a, ch := issue(t, s, PurposeLogin)
	b, _ := issue(t, s, PurposeLogin)
	if a == b || len(a) < 40 {
		t.Fatalf("challenges are %q and %q", a, b)
	}
	if ch.ID == a || ch.UserID != userID {
		t.Errorf("stored as %+v", ch)
	}
	for _, dead := range []string{"", "made-up", ch.ID} {
		if _, err := s.Find(dead, PurposeLogin); !errors.Is(err, ErrChallenge) {
			t.Errorf("%q gave %v", dead, err)
		}
	}
	if _, err := s.Find(a, PurposeSetup); !errors.Is(err, ErrChallenge) {
		t.Errorf("a login challenge passed for an enrolment: %v", err)
	}

	*now = now.Add(ChallengeTTL - time.Second)
	find(t, s, a, PurposeLogin)
	*now = now.Add(time.Second)
	if _, err := s.Find(a, PurposeLogin); !errors.Is(err, ErrChallenge) {
		t.Errorf("an expired challenge gave %v", err)
	}
	issue(t, s, PurposeLogin)
	if n := challenges(t, s); n != 1 {
		t.Errorf("%d rows, the expired ones were not cleared", n)
	}
}

// A challenge vouches for the account it was issued for as that account was.
func TestAChallengeEndsWhenTheAccountChanges(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, s *Store, now *time.Time) error{
		"password": func(t *testing.T, s *Store, _ *time.Time) error {
			return row(s.db, userID).Update("password", "another hash").Error
		},
		"enrolled": func(t *testing.T, s *Store, now *time.Time) error { enrol(t, s, now); return nil },
		"deleted": func(t *testing.T, s *Store, _ *time.Time) error {
			return row(s.db, userID).Update("deleted_at", 1).Error
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := testStore(t)
			token, ch := issue(t, s, PurposeLogin)
			if err := change(t, s, now); err != nil {
				t.Fatal(err)
			}
			if _, err := s.Find(token, PurposeLogin); !errors.Is(err, ErrChallenge) {
				t.Errorf("find gave %v", err)
			}
			// Found before the change and redeemed after it.
			if err := s.redeem(s.db, ch); !errors.Is(err, ErrChallenge) {
				t.Errorf("redeem gave %v", err)
			}
		})
	}
}

// A change ends the challenges before it even when a later one puts the account
// back the way it was, so that nothing about the account tells them apart.
func TestAChallengeStaysEndedWhenTheAccountChangesBack(t *testing.T) {
	setHash := func(t *testing.T, s *Store, hash string) {
		t.Helper()
		err := s.db.Transaction(func(tx *gorm.DB) error {
			if err := row(tx, userID).Update("password", hash).Error; err != nil {
				return err
			}
			return EndChallenges(tx, userID)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	disable := func(t *testing.T, s *Store) {
		t.Helper()
		if err := s.Disable(userID); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		before       func(t *testing.T, s *Store, now *time.Time)
		awayThenBack func(t *testing.T, s *Store, now *time.Time)
	}{
		"password changed and restored": {
			awayThenBack: func(t *testing.T, s *Store, _ *time.Time) {
				setHash(t, s, "another hash")
				setHash(t, s, "")
			},
		},
		"second factor on and off again": {
			awayThenBack: func(t *testing.T, s *Store, now *time.Time) {
				enrol(t, s, now)
				disable(t, s)
			},
		},
		"second factor off and on again": {
			before: func(t *testing.T, s *Store, now *time.Time) { enrol(t, s, now) },
			awayThenBack: func(t *testing.T, s *Store, _ *time.Time) {
				was, err := s.Load(userID)
				if err != nil {
					t.Fatal(err)
				}
				disable(t, s)
				// No enrolment gives the same secret twice, but a restored
				// backup would.
				err = row(s.db, userID).Updates(map[string]any{
					"two_factor_enabled": true, "two_factor_secret": was.Secret,
				}).Error
				if err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, now := testStore(t)
			if c.before != nil {
				c.before(t, s, now)
			}
			stamp, _, err := stampOf(s.db, userID)
			if err != nil {
				t.Fatal(err)
			}
			held := map[Purpose]Challenge{}
			tokens := map[Purpose]string{}
			for _, purpose := range []Purpose{PurposeLogin, PurposeSetup} {
				tokens[purpose], held[purpose] = issue(t, s, purpose)
			}
			other, err := s.Issue(userID+1, "", PurposeLogin)
			if err != nil {
				t.Fatal(err)
			}

			c.awayThenBack(t, s, now)

			if again, _, err := stampOf(s.db, userID); err != nil || again != stamp {
				t.Fatalf("the account is not back the way it was, %v", err)
			}
			for purpose, token := range tokens {
				if _, err := s.Find(token, purpose); !errors.Is(err, ErrChallenge) {
					t.Errorf("%s: find gave %v", purpose, err)
				}
				err := s.db.Transaction(func(tx *gorm.DB) error { return s.redeem(tx, held[purpose]) })
				if !errors.Is(err, ErrChallenge) {
					t.Errorf("%s: redeem gave %v", purpose, err)
				}
			}
			if _, err := s.Find(other, PurposeLogin); err != nil {
				t.Errorf("somebody else's challenge gave %v", err)
			}
		})
	}
}

// The password was right when it was checked and is changed before the
// challenge is written, and then changed back.
func TestALoginUnderWayDoesNotOutliveThePassword(t *testing.T) {
	s, _ := testStore(t)
	const before, after = "the hash it was checked against", "another hash"
	set := func(hash string) error {
		return s.db.Transaction(func(tx *gorm.DB) error {
			if err := row(tx, userID).Update("password", hash).Error; err != nil {
				return err
			}
			return EndChallenges(tx, userID)
		})
	}
	for range 50 {
		if err := row(s.db, userID).Update("password", before).Error; err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		var issued, changed error
		wg.Go(func() { _, issued = s.Issue(userID, before, PurposeLogin) })
		wg.Go(func() { changed = set(after) })
		wg.Wait()
		if changed != nil || issued != nil && !errors.Is(issued, ErrChallenge) {
			t.Fatalf("issue gave %v, the change %v", issued, changed)
		}
		if n := challenges(t, s); n != 0 {
			t.Fatalf("%d challenges outlived the password, issue gave %v", n, issued)
		}
	}
}

func TestResettingEndsAChallenge(t *testing.T) {
	s, now := testStore(t)
	enrol(t, s, now)
	token, _ := issue(t, s, PurposeLogin)
	if err := s.Disable(userID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Find(token, PurposeLogin); !errors.Is(err, ErrChallenge) {
		t.Errorf("gave %v", err)
	}
}

// An authenticator code and the backup codes are all right at the same moment,
// so spending each once is not enough to spend the challenge once.
func TestParallelRequestsRedeemAChallengeOnce(t *testing.T) {
	s, now := testStore(t)
	secret, backup := enrol(t, s, now)
	_, ch := issue(t, s, PurposeLogin)
	codes := append([]string{codeFor(t, secret, *now)}, backup[:maxFailures-1]...)

	// Another instance has a store of its own and shares the database only.
	other, err := NewStore(s.db)
	if err != nil {
		t.Fatal(err)
	}
	other.now = s.now
	stores := []*Store{s, other}

	var wg sync.WaitGroup
	errs := make([]error, len(codes))
	for i, code := range codes {
		wg.Go(func() { _, errs[i] = stores[i%2].Redeem(ch, code) })
	}
	wg.Wait()
	accepted := 0
	for _, err := range errs {
		if err == nil {
			accepted++
		} else if !errors.Is(err, ErrChallenge) {
			t.Error(err)
		}
	}
	if accepted != 1 {
		t.Errorf("redeemed %d times", accepted)
	}
	// The codes that lost are not spent: at most one backup code is gone.
	if left, _ := s.BackupCodesLeft(userID); left < backupCodeCount-1 {
		t.Errorf("%d backup codes left", left)
	}
}

func TestAWrongCodeLeavesTheChallenge(t *testing.T) {
	s, now := testStore(t)
	secret, _ := enrol(t, s, now)
	token, ch := issue(t, s, PurposeLogin)
	if _, err := s.Redeem(ch, wrongCode(t, secret, *now)); !errors.Is(err, ErrCode) {
		t.Fatalf("gave %v", err)
	}
	if _, err := s.Redeem(find(t, s, token, PurposeLogin), codeFor(t, secret, *now)); err != nil {
		t.Fatalf("the right code gave %v", err)
	}
	if _, err := s.Find(token, PurposeLogin); !errors.Is(err, ErrChallenge) {
		t.Errorf("it is still there: %v", err)
	}
}

// Two sessions enrolling the same account each have a secret of their own, and
// neither can confirm the other's.
func TestAnEnrolmentBelongsToWhoeverStartedIt(t *testing.T) {
	s, now := testStore(t)
	mine, mySecret := setup(t, s)
	theirs, theirSecret := setup(t, s)
	if mySecret == theirSecret {
		t.Fatal("both were given the same secret")
	}
	if _, err := s.Enable(theirs, codeFor(t, mySecret, *now)); !errors.Is(err, ErrCode) {
		t.Errorf("one enrolment was confirmed through the other: %v", err)
	}
	if _, err := s.Enable(mine, codeFor(t, mySecret, *now)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enable(theirs, codeFor(t, theirSecret, *now)); !errors.Is(err, ErrAlreadyEnabled) {
		t.Errorf("the slower enrolment gave %v", err)
	}
	if _, err := s.Verify(userID, codeFor(t, mySecret, now.Add(period*time.Second))); err != nil {
		t.Errorf("the confirmed secret does not work: %v", err)
	}
}

func TestParallelRequestsEnrolOnce(t *testing.T) {
	s, now := testStore(t)
	ch, secret := setup(t, s)
	code := codeFor(t, secret, *now)
	var wg sync.WaitGroup
	errs := make([]error, maxFailures-1) // issuing the secret was one attempt
	for i := range errs {
		wg.Go(func() { _, errs[i] = s.Enable(ch, code) })
	}
	wg.Wait()
	accepted := 0
	for _, err := range errs {
		if err == nil {
			accepted++
		} else if !errors.Is(err, ErrChallenge) && !errors.Is(err, ErrAlreadyEnabled) {
			t.Error(err)
		}
	}
	if accepted != 1 {
		t.Errorf("enabled %d times", accepted)
	}
	if left, _ := s.BackupCodesLeft(userID); left != backupCodeCount {
		t.Errorf("%d backup codes", left)
	}
}

func TestEnrolmentExpires(t *testing.T) {
	s, now := testStore(t)
	ch, secret := setup(t, s)
	*now = now.Add(ChallengeTTL)
	if _, err := s.Enable(ch, codeFor(t, secret, *now)); !errors.Is(err, ErrChallenge) {
		t.Errorf("gave %v", err)
	}
	if a, _ := s.Load(userID); a.IsEnabled() {
		t.Error("enabled by an expired enrolment")
	}
}

func TestEnrolmentIsRateLimited(t *testing.T) {
	t.Run("secrets", func(t *testing.T) {
		s, now := testStore(t)
		for range maxFailures {
			setup(t, s)
		}
		_, ch := issue(t, s, PurposeSetup)
		if _, _, err := s.Enroll(ch, "alice"); !errors.Is(err, ErrLocked) {
			t.Errorf("one more gave %v", err)
		}
		*now = now.Add(lockout)
		setup(t, s)
	})
	t.Run("codes", func(t *testing.T) {
		s, now := testStore(t)
		ch, secret := setup(t, s)
		for range maxFailures - 1 {
			if _, err := s.Enable(ch, wrongCode(t, secret, *now)); !errors.Is(err, ErrCode) {
				t.Fatalf("a wrong code gave %v", err)
			}
		}
		if _, err := s.Enable(ch, codeFor(t, secret, *now)); !errors.Is(err, ErrLocked) {
			t.Errorf("the right code after the limit gave %v", err)
		}
	})
}
