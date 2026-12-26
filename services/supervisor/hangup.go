package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/presmihaylov/shard/models"
)

// HangUpMode is shard-init's first argument for a hangup in a guest the host cannot see into: the exec's pid and the grace follow it.
const HangUpMode = "hangup"

// HangUpLeftCode is how the hangup says the command itself ignores it and runs on.
const HangUpLeftCode = 3

// hangUpBound is how long a hangup may take past its grace, its own start included.
const hangUpBound = 15 * time.Second

// HangUp runs `/.shard/init hangup` as root to hang up the exec on the guest pid; left says the command itself runs on.
func HangUp(ctx context.Context, run ExecFunc, pid int, grace time.Duration) (left bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, grace+hangUpBound)
	defer cancel()

	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return false, fmt.Errorf("open the hangup's streams: %w", err)
	}
	defer func() { err = errors.Join(err, null.Close()) }()

	argv := []string{InitPath, HangUpMode, strconv.Itoa(pid), grace.String()}
	exit, err := run(ctx, models.ExecSpec{Argv: argv, User: "0:0", WorkDir: "/", Stdin: null, Stdout: null, Stderr: null})
	if err != nil {
		return false, fmt.Errorf("run %s %s: %w", InitPath, HangUpMode, err)
	}
	if exit.Signal == 0 && exit.Code == HangUpLeftCode {
		return true, nil
	}
	if exit != (models.ExitStatus{}) {
		// A shard-init from before this mode ends here too, taking it for a bad flag.
		return false, fmt.Errorf("%s %s of pid %d ended with code %d and signal %d", InitPath, HangUpMode, pid, exit.Code, exit.Signal)
	}

	return false, nil
}
