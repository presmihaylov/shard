package models

import "context"

// RebuildSpec is a sandbox built again over another image, with what of its writable layer stays.
type RebuildSpec struct {
	// SandboxSpec leaves Env, WorkDir and User empty: what create set explicitly is read back off the substrate.
	SandboxSpec
	// From and To are the configs of the old image and the new one, which tell a create's own settings from the image's defaults.
	From, To ImageConfig
	// Keep is the clean absolute guest paths that move across, none inside another.
	Keep []string
	// Users are the users the named processes run as, whose ids must be the same in both images.
	Users []string
}

// RebuildRefusedError is a rebuild refused before it changed anything; its reason names guest paths and users only.
type RebuildRefusedError struct {
	Reason string
}

func (e *RebuildRefusedError) Error() string { return e.Reason }

// RebuildPhase is how far a rebuild came, so a daemon that restarts under one knows which way to finish it.
type RebuildPhase string

const (
	// RebuildPreparing has changed nothing yet: the journal only holds the new image against a prune.
	RebuildPreparing RebuildPhase = "preparing"
	// RebuildSwapping may have the old layer set aside, and the sandbox goes back to it unless it runs.
	RebuildSwapping RebuildPhase = "swapping"
	// RebuildSettling runs on the new image, and only the old layer is left to delete.
	RebuildSettling RebuildPhase = "settling"
	// RebuildStartOwed is back on the old image and was running before, so the daemon still owes it a start.
	RebuildStartOwed RebuildPhase = "start-owed"
)

// Rebuild is the journal of a rebuild under way, absent once it is done or rolled back.
type Rebuild struct {
	Phase RebuildPhase `json:"phase"`
	// Image and Digest are the image the record does not name, held until the rebuild ends: the new one before the switch, the old one after.
	Image  string `json:"image,omitempty"`
	Digest string `json:"digest,omitempty"`
	// WasRunning says a rollback starts the sandbox again.
	WasRunning bool `json:"was_running,omitempty"`
}

// StartOwed reports a rolled back rebuild whose sandbox ran before it and has not been started since.
func (r *Rebuild) StartOwed() bool { return r != nil && r.Phase == RebuildStartOwed }

// NoRebuild is embedded by a provider whose writable layer lives in a guest disk, which no host can move a folder out of.
type NoRebuild struct {
	Provider string
}

func (n NoRebuild) CheckRebuild(context.Context, RebuildSpec) error {
	return Unsupported(n.Provider, VerbRebuild)
}

func (n NoRebuild) Rebuild(context.Context, RebuildSpec) error {
	return Unsupported(n.Provider, VerbRebuild)
}

func (n NoRebuild) RollbackRebuild(context.Context, string) error {
	return Unsupported(n.Provider, VerbRebuild)
}

func (n NoRebuild) SettleRebuild(context.Context, string) error {
	return Unsupported(n.Provider, VerbRebuild)
}
