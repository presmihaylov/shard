// Package checkpointhost is what a pause records of the runtime and the host its checkpoint was saved under, and the rule a resume checks it by.
package checkpointhost

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/presmihaylov/shard/models"
)

// Host is what a pause records beside its checkpoint; a field a provider leaves empty is one its restore does not lean on.
type Host struct {
	Runtime  string   `json:"runtime"`
	Kernel   string   `json:"kernel,omitempty"`
	Arch     string   `json:"arch,omitempty"`
	CPU      string   `json:"cpu,omitempty"`
	CPUFlags []string `json:"cpu_flags,omitempty"`
}

// flagsShown bounds the flags a refusal names on each side, since two CPU models differ in dozens.
const flagsShown = 8

// Check refuses a resume under another runtime or host than the pause recorded; a checkpoint from before the record, nil, resumes as it always did.
func Check(sandbox, provider string, saved *Host, now Host) error {
	if saved == nil {
		return nil
	}
	changes := Changes(*saved, now)
	if len(changes) == 0 {
		return nil
	}

	return &models.CheckpointIncompatibleError{Sandbox: sandbox, Provider: provider, Changes: changes}
}

// Changes is every recorded field that differs now: compatible means equal, as neither Firecracker nor Apple promises a restore across any change.
func Changes(saved, now Host) []models.CheckpointChange {
	var changes []models.CheckpointChange
	for _, field := range []struct{ what, was, now string }{
		{"runtime", saved.Runtime, now.Runtime},
		{"host kernel", saved.Kernel, now.Kernel},
		{"host architecture", saved.Arch, now.Arch},
		{"host CPU", saved.CPU, now.CPU},
	} {
		if field.was == "" || field.was == field.now {
			continue
		}
		changes = append(changes, models.CheckpointChange{What: field.what, Detail: fmt.Sprintf("was %s, now %s", field.was, cmp.Or(field.now, "unknown"))})
	}
	if len(saved.CPUFlags) == 0 {
		return changes
	}
	lost := without(apart(saved.CPUFlags), now.CPUFlags)
	gained := without(apart(now.CPUFlags), saved.CPUFlags)
	if len(lost) == 0 && len(gained) == 0 {
		return changes
	}

	return append(changes, models.CheckpointChange{What: "host CPU flags", Detail: fmt.Sprintf("only the pause's host had %s; only this host has %s", listed(lost), listed(gained))})
}

// apart is a sorted copy, so the caller's slice keeps its order.
func apart(flags []string) []string {
	sorted := slices.Clone(flags)
	slices.Sort(sorted)

	return slices.Compact(sorted)
}

// without is the flags that other does not hold.
func without(flags, other []string) []string {
	return slices.DeleteFunc(flags, func(flag string) bool { return slices.Contains(other, flag) })
}

func listed(flags []string) string {
	if len(flags) == 0 {
		return "none"
	}
	if len(flags) <= flagsShown {
		return strings.Join(flags, " ")
	}

	return fmt.Sprintf("%s and %d more", strings.Join(flags[:flagsShown], " "), len(flags)-flagsShown)
}
