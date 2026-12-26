package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/presmihaylov/shard/models"
)

// HangUpMode is shard-init's first argument for a hangup in a guest the host cannot see into: the exec's pid and the grace follow it.
const HangUpMode = "hangup"

// HangUpReady is the hangup's one argument when the host only asks whether this shard-init has the mode.
const HangUpReady = "ready"

// HangUpLeftCode is how the hangup says the command itself ignores it and runs on.
const HangUpLeftCode = 3

// hangUpBound is how long a hangup may take past its grace, its own start included.
const hangUpBound = 15 * time.Second

// CanHangUp refuses a guest whose shard-init is older than the hangup, since a kill of the command alone leaves its children.
func CanHangUp(ctx context.Context, run ExecFunc) error {
	ctx, cancel := context.WithTimeout(ctx, hangUpBound)
	defer cancel()

	exit, err := runInit(ctx, run, HangUpMode, HangUpReady)
	if err != nil {
		return err
	}
	if exit != (models.ExitStatus{}) {
		return models.ErrOldInit
	}

	return nil
}

// HangUp runs `/.shard/init hangup` as root to hang up the exec on the guest pid; left says the command itself runs on.
func HangUp(ctx context.Context, run ExecFunc, pid int, grace time.Duration) (left bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, grace+hangUpBound)
	defer cancel()

	exit, err := runInit(ctx, run, HangUpMode, strconv.Itoa(pid), grace.String())
	if err != nil {
		return false, err
	}
	if exit.Signal == 0 && exit.Code == HangUpLeftCode {
		return true, nil
	}
	if exit != (models.ExitStatus{}) {
		return false, fmt.Errorf("%s %s of pid %d ended with code %d and signal %d", InitPath, HangUpMode, pid, exit.Code, exit.Signal)
	}

	return false, nil
}

// runInit runs one mode of the guest's shard-init as root, with no input and no output.
func runInit(ctx context.Context, run ExecFunc, args ...string) (exit models.ExitStatus, err error) {
	null, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return models.ExitStatus{}, fmt.Errorf("open the streams of %s: %w", InitPath, err)
	}
	defer func() { err = errors.Join(err, null.Close()) }()

	argv := append([]string{InitPath}, args...)
	exit, err = run(ctx, models.ExecSpec{Argv: argv, User: "0:0", WorkDir: "/", Stdin: null, Stdout: null, Stderr: null})
	if err != nil {
		return models.ExitStatus{}, fmt.Errorf("run %s: %w", strings.Join(argv, " "), err)
	}

	return exit, nil
}
