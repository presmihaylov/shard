package main

import (
	"testing"

	"github.com/presmihaylov/shard/services/supervisor"
)

// The host asks this before an ssh command, and an older shard-init answers 1.
func TestTheHangupAnswersThatItIsReady(t *testing.T) {
	if code := runHangUp([]string{supervisor.HangUpReady}); code != 0 {
		t.Errorf("the question answered %d, want 0", code)
	}
	if code := runHangUp([]string{"later"}); code != 1 {
		t.Errorf("an unknown question answered %d, want 1", code)
	}
}
