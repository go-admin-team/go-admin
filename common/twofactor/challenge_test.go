package twofactor

import (
	"errors"
	"testing"
	"time"

	"github.com/go-admin-team/go-admin-core/v2/sdk"
	"github.com/go-admin-team/go-admin-core/v2/storage/cache"
)

func TestChallenge(t *testing.T) {
	previous := sdk.Runtime.GetCacheAdapter()
	memory := cache.NewMemory()
	sdk.Runtime.SetCacheAdapter(memory)
	t.Cleanup(func() { sdk.Runtime.SetCacheAdapter(previous) })

	a, err := IssueChallenge(7)
	if err != nil {
		t.Fatal(err)
	}
	b, err := IssueChallenge(8)
	if err != nil {
		t.Fatal(err)
	}
	if a == b || len(a) < 40 {
		t.Fatalf("challenges are %q and %q", a, b)
	}
	if v, _ := memory.Get("twofactor:challenge:" + a); v != "" {
		t.Error("the challenge itself is in the cache")
	}
	for range 2 {
		if id, err := ChallengeUser(a); err != nil || id != 7 {
			t.Fatalf("gave %d, %v", id, err)
		}
	}
	if err := ConsumeChallenge(a); err != nil {
		t.Fatal(err)
	}
	for _, dead := range []string{a, "", "made-up"} {
		if _, err := ChallengeUser(dead); !errors.Is(err, ErrChallenge) {
			t.Errorf("%q gave %v", dead, err)
		}
	}
	if id, err := ChallengeUser(b); err != nil || id != 8 {
		t.Errorf("the other challenge gave %d, %v", id, err)
	}

	if err := memory.Expire(challengeKey(b), time.Millisecond); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if _, err := ChallengeUser(b); !errors.Is(err, ErrChallenge) {
		t.Errorf("an expired challenge gave %v", err)
	}
}
