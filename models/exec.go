package models

import "time"

// ExecState is where one exec is: still running, or ended with an exit status.
type ExecState string

const (
	ExecRunning ExecState = "running"
	ExecExited  ExecState = "exited"
)

// Exec is one command in a sandbox, as the API answers it. It outlives the attach that watches it,
// so a create returns it running and a later get finds how it ended.
type Exec struct {
	ID         string      `json:"exec"`
	Sandbox    string      `json:"sandbox"`
	Command    []string    `json:"command"`
	State      ExecState   `json:"state" enum:"running,exited"`
	ExitStatus *ExitStatus `json:"exit_status"`
	StartedAt  time.Time   `json:"started_at"`
	ExitedAt   *time.Time  `json:"exited_at"`
	// Truncated says the 8 MiB output buffer dropped its oldest bytes, so a replay is not the whole output.
	Truncated bool `json:"truncated" doc:"The output passed the 8 MiB buffer, which dropped its oldest bytes, so a replay is not the whole output."`
	// LostBytes counts the output the buffer evicted before any client took it, so a nonzero value is a gap.
	LostBytes int64 `json:"lost_bytes" doc:"The output bytes the buffer dropped before any client read them."`
}
