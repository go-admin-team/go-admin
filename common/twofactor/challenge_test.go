package twofactor

import (
	"errors"
	"sync"
	"testing"
	"time"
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
