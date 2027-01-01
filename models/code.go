package models

// Code is the half of an API error body a program reads; https://useshards.com/docs/reference/errors/#error-codes says when each is answered.
type Code string

const (
	CodeInvalidRequest          Code = "invalid_request"
	CodeBodyTooLarge            Code = "body_too_large"
	CodeNotFound                Code = "not_found"
	CodeSandboxNotRunning       Code = "sandbox_not_running"
	CodeSandboxNotStopped       Code = "sandbox_not_stopped"
	CodeSandboxNotPaused        Code = "sandbox_not_paused"
	CodeSandboxLive             Code = "sandbox_live"
	CodeSandboxFailed           Code = "sandbox_failed"
	CodeNoCheckpoint            Code = "no_checkpoint"
	CodeCheckpointIncompatible  Code = "checkpoint_incompatible"
	CodeCheckpointLockedSession Code = "checkpoint_locked_session"
	CodeUnsupported             Code = "unsupported"
	CodeInUse                   Code = "in_use"
	CodeNameTaken               Code = "name_taken"
	CodeExecExited              Code = "exec_exited"
	CodeExecRunning             Code = "exec_running"
	CodeExecLimit               Code = "exec_limit"
	CodeConnectionLimit         Code = "connection_limit"
	CodeTokenLimit              Code = "token_limit"
	CodeNoProcess               Code = "no_process"
	CodeProcessLimit            Code = "process_limit"
	CodeUnauthorized            Code = "unauthorized"
	CodeForbidden               Code = "forbidden"
	CodeTimeout                 Code = "timeout"
	CodeCommandNotStarted       Code = "command_not_started"
	CodeSSHUnreachable          Code = "ssh_unreachable"
	CodeSSHHostKeyMismatch      Code = "ssh_host_key_mismatch"
	CodeSSHLoginRefused         Code = "ssh_login_refused"
	CodeVPNOverlap              Code = "vpn_overlap"
	CodeVPNKeyInUse             Code = "vpn_key_in_use"
	CodeVPNJoinFailed           Code = "vpn_join_failed"
	CodeInternal                Code = "internal"
)
