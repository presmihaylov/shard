package supervisor

import (
	"context"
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
