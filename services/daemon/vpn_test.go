package daemon

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// A route is told once, so a round that failed is tried again with no further change.
func TestAFailedRoundIsTriedAgainWithNoOtherChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		changes := make(chan struct{}, 1)
		rounds := 0
		go follow(ctx, changes, time.Second, func(context.Context) error {
			rounds++
			if rounds < 4 {
				return errors.New("nft refused")
			}

			return nil
		})
		time.Sleep(time.Hour)
		if rounds != 0 {
			t.Fatalf("%d rounds ran before any change", rounds)
		}
		changes <- struct{}{}
		time.Sleep(time.Hour)
		if rounds != 4 {
			t.Errorf("%d rounds ran, want the three that failed and the one that did not", rounds)
		}
		cancel()
		synctest.Wait()
	})
}

// A tailnet may hand its routes over while a starting daemon writes its first rules.
func TestARouteLearnedDuringTheFirstRoundAsksForAnother(t *testing.T) {
	changed := func() {}
	changes, err := watched(func(f func()) { changed = f }, func() error {
		changed()
		changed()

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changes:
	default:
		t.Fatal("the change was lost")
	}
	if len(changes) != 0 {
		t.Error("two changes in one round asked for two more")
	}
}
