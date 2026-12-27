package twofactor

import (
	"errors"
	"io"
	"path/filepath"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

// withRegisters configures db the way settings.yml's registers do, with a replica
// that has what db has now and receives nothing after it: replication that is
// behind for as long as the test runs. With ownSource writes do not go to the
// connection db was opened with either.
func withRegisters(t *testing.T, db *gorm.DB, ownSource bool) {
	t.Helper()
	copyOf := func(name string) gorm.Dialector {
		t.Helper()
		file := filepath.Join(t.TempDir(), name)
		if err := db.Exec("VACUUM INTO ?", file).Error; err != nil {
			t.Fatal(err)
		}
		return sqlite.Open(file + "?_pragma=busy_timeout(10000)")
	}
	conf := dbresolver.Config{Replicas: []gorm.Dialector{copyOf("replica.db")}}
	if ownSource {
		conf.Sources = []gorm.Dialector{copyOf("source.db")}
	}
	resolver := dbresolver.Register(conf)
	if err := db.Use(resolver); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = resolver.Call(func(pool gorm.ConnPool) error {
			if conn, ok := pool.(io.Closer); ok {
				_ = conn.Close()
			}
			return nil
		})
	})
}

func TestPrimaryReadsWhatWasJustWritten(t *testing.T) {
	s, _ := testStore(t)
	db := s.db.Session(&gorm.Session{NewDB: true})
	withRegisters(t, db, false)
	if err := row(db, userID).Update("username", "renamed").Error; err != nil {
		t.Fatal(err)
	}
	read := func(db *gorm.DB) (name string) {
		t.Helper()
		if err := row(db, userID).Pluck("username", &name).Error; err != nil {
			t.Fatal(err)
		}
		return name
	}
	if read(db) == "renamed" {
		t.Fatal("the replica is not behind, so this test shows nothing")
	}
	primary := Primary(db)
	// Twice, because a handle that kept its first query would answer the second
	// one with both.
	for range 2 {
		if name := read(primary); name != "renamed" {
			t.Errorf("read %q", name)
		}
	}
	if read(db) == "renamed" {
		t.Error("Primary changed the handle it was given")
	}
}

// Everything the second factor goes through, with a replica that has seen none
// of it.
func TestAStaleReplicaDecidesNothing(t *testing.T) {
	first, now := testStore(t)
	db := first.db.Session(&gorm.Session{NewDB: true})
	withRegisters(t, db, false)
	s, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	s.now = first.now

	secret, backup := enrol(t, s, now)
	if a, err := s.Load(userID); err != nil || !a.IsEnabled() {
		t.Errorf("enabled, and read back as %+v, %v", a, err)
	}
	if left, err := s.BackupCodesLeft(userID); err != nil || left != backupCodeCount {
		t.Errorf("%d backup codes, %v", left, err)
	}
	for _, code := range []string{codeFor(t, secret, *now), backup[0]} {
		_, ch := issue(t, s, PurposeLogin)
		if _, err := s.Redeem(ch, code); err != nil {
			t.Errorf("a right code gave %v", err)
		}
		if _, err := s.Redeem(ch, backup[1]); !errors.Is(err, ErrChallenge) {
			t.Errorf("a spent challenge gave %v", err)
		}
	}

	// The replica still has the account without a second factor and with the old
	// password, which is what these two would be compared with.
	token, _ := issue(t, s, PurposeLogin)
	_, old, err := stampOf(s.db, userID)
	if err != nil {
		t.Fatal(err)
	}
	if err := row(db, userID).Update("password", "another hash").Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.Find(token, PurposeLogin); !errors.Is(err, ErrChallenge) {
		t.Errorf("after a new password: %v", err)
	}
	if _, err := s.Issue(userID, old, PurposeLogin); !errors.Is(err, ErrChallenge) {
		t.Errorf("a challenge for the old password: %v", err)
	}

	*now = now.Add(lockout)
	if err := s.Disable(userID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Verify(userID, backup[2]); !errors.Is(err, ErrNotEnabled) {
		t.Errorf("after disabling: %v", err)
	}
}

// Nor does it when a write goes to a source that is not the main connection.
func TestTheStoreFollowsTheConfiguredSource(t *testing.T) {
	first, now := testStore(t)
	db := first.db.Session(&gorm.Session{NewDB: true})
	withRegisters(t, db, true)
	s, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	s.now = first.now
	secret, _ := enrol(t, s, now)
	_, ch := issue(t, s, PurposeLogin)
	if _, err := s.Redeem(ch, codeFor(t, secret, *now)); err != nil {
		t.Errorf("a right code gave %v", err)
	}
	if n := challenges(t, s); n != 0 {
		t.Errorf("%d challenges left", n)
	}
	*now = now.Add(time.Minute)
	if err := s.Disable(userID); err != nil {
		t.Error(err)
	}
}
