package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/presmihaylov/shard/pkg/hangup"
	"github.com/presmihaylov/shard/pkg/termrelay"
	"github.com/presmihaylov/shard/services/supervisor"
)

// runHangUp hangs up the exec the host names by its guest pid, and answers by its exit code.
func runHangUp(args []string) int {
	left, err := hangUp(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "shard-init:", err)

		return 1
	}
	if left {
		return supervisor.HangUpLeftCode
	}

	return 0
}

func hangUp(args []string) (left bool, err error) {
	if len(args) == 1 && args[0] == supervisor.HangUpReady {
		return false, nil
	}
	if len(args) != 2 {
		return false, errors.New("the hangup needs a pid and a grace")
	}
	pid, err := strconv.Atoi(args[0])
	if err != nil || pid <= 1 {
		return false, fmt.Errorf("the hangup needs the pid of an exec, got %q", args[0])
	}
	grace, err := time.ParseDuration(args[1])
	if err != nil {
		return false, fmt.Errorf("read the grace: %w", err)
	}

	// Behind the terminal relay the command is the relay's child, on a terminal of its own.
	pid, err = hangup.Behind(pid, []string{supervisor.InitPath, termrelay.Mode})
	if err != nil {
		return false, err
	}
	left, err = hangup.End(context.Background(), pid, func() error { return nil }, grace)
	if err != nil {
		return false, fmt.Errorf("hang up pid %d: %w", pid, err)
	}

	return left, nil
}
