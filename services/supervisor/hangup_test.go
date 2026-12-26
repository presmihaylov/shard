package supervisor

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/presmihaylov/shard/models"
)

func TestHangUpReadsWhetherTheCommandRunsOn(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit models.ExitStatus
		left bool
		fail bool
	}{
		{name: "gone"},
		{name: "runs on", exit: models.ExitStatus{Code: HangUpLeftCode}, left: true},
		{name: "a shard-init without the mode", exit: models.ExitStatus{Code: 1}, fail: true},
		{name: "killed", exit: models.ExitStatus{Signal: 9}, fail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got models.ExecSpec
			run := func(_ context.Context, spec models.ExecSpec) (models.ExitStatus, error) {
				got = spec

				return tc.exit, nil
			}
			left, err := HangUp(t.Context(), run, 42, 5*time.Second)
			if left != tc.left || (err != nil) != tc.fail {
				t.Errorf("HangUp = %v, %v; want left %v and an error %v", left, err, tc.left, tc.fail)
			}
			if strings.Join(got.Argv, " ") != "/.shard/init hangup 42 5s" || got.User != "0:0" || got.WorkDir != "/" {
				t.Errorf("the exec ran %+v, want the hangup of 42 as 0:0 in /", got)
			}
		})
	}
}

func TestCanHangUpRefusesAShardInitWithoutTheMode(t *testing.T) {
	for _, tc := range []struct {
		name string
		exit models.ExitStatus
		want error
	}{
		{name: "ready"},
		{name: "older", exit: models.ExitStatus{Code: 1}, want: models.ErrOldInit},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got models.ExecSpec
			run := func(_ context.Context, spec models.ExecSpec) (models.ExitStatus, error) {
				got = spec

				return tc.exit, nil
			}
			if err := CanHangUp(t.Context(), run); !errors.Is(err, tc.want) {
				t.Errorf("CanHangUp = %v, want %v", err, tc.want)
			}
			if strings.Join(got.Argv, " ") != "/.shard/init hangup ready" || got.User != "0:0" {
				t.Errorf("the exec ran %+v, want the question as 0:0", got)
			}
		})
	}
}
