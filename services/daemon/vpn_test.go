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
