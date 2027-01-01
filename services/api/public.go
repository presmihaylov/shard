package api

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/image"
	"github.com/presmihaylov/shard/services/sandbox"
)

// Sandbox is the record a public route answers. It is built field by field, so a field the record gains stays off the wire until it is named here.
type Sandbox struct {
	ID               string               `json:"id"`
	Name             string               `json:"name,omitempty"`
	Image            string               `json:"image"`
	Digest           string               `json:"digest,omitempty"`
	Snapshot         string               `json:"snapshot,omitempty"`
	ForkedFrom       string               `json:"forked_from,omitempty"`
	Provider         string               `json:"provider"`
	Kernel           string               `json:"kernel,omitempty"`
	State            models.State         `json:"state" enum:"pending,created,running,paused,unresponsive,stopped,failed"`
	StoppedReason    string               `json:"stopped_reason,omitempty"`
	OOM              *OOM                 `json:"oom,omitempty"`
	FailedReason     string               `json:"failed_reason,omitempty"`
	Resources        models.Resources     `json:"resources"`
	Processes        []models.Process     `json:"processes,omitempty"`
	Secrets          []string             `json:"secrets,omitempty"`
	SSHKeys          []string             `json:"ssh_keys,omitempty" doc:"The ssh keys the sandbox logs in with, by name."`
	VPNs             []string             `json:"vpns,omitempty" doc:"The VPNs the sandbox may use, by name."`
	SecretEnv        map[string]string    `json:"secret_env,omitempty" doc:"The variable a granted secret's placeholder is in, by secret name, when it is not the secret's name; an empty one is a grant that set no variable."`
	SandboxSecrets   []string             `json:"sandbox_secrets,omitempty" doc:"The secrets the sandbox owns, by name; GET /v0/sandboxes/{id}/secrets has their placeholders and destinations."`
	Policy           string               `json:"policy,omitempty"`
	Ports            []models.PortForward `json:"ports,omitempty"`
	StopGraceSeconds int                  `json:"stop_grace_seconds" required:"false" doc:"How long every stop, forced remove and kill gives a process after SIGTERM before the kill, in seconds: the create's stop_grace_seconds, else 30. A stop can set its own with grace_seconds. Older daemons leave the field out and wait 30."`
	StartedAt        time.Time            `json:"started_at,omitzero"`
	CreatedAt        time.Time            `json:"created_at"`
}

// OOM is what the host's memory kills did to the sandbox, which the daemon starts again after each one.
type OOM struct {
	Kills     int       `json:"kills" minimum:"1" doc:"Every time the host ended the sandbox for its memory."`
	KilledAt  time.Time `json:"killed_at" doc:"When the host last ended the sandbox for its memory."`
	RestartAt time.Time `json:"restart_at,omitzero" doc:"When the daemon starts the sandbox again; absent once a start ran or a stop called it off."`
}

// Inspection is the public record beside the egress rules the host enforces for it.
type Inspection struct {
	Sandbox
	Egress *egress.Effective `json:"egress,omitempty"`
}

// Event is one step of the pull a create runs, less the host path the image lands at.
type Event struct {
	Status    string `json:"status" enum:"cached,pulling,layer,unpacking,unpacked,building,pulled" doc:"cached and pulled carry reference and digest; pulling adds layers and bytes, the whole download; layer carries one layer's digest, bytes and present; unpacking carries reference, digest and layers; unpacked carries one layer's digest, layer and layers; building carries nothing more."`
	Reference string `json:"reference,omitempty"`
	Digest    string `json:"digest,omitempty"`
	Layers    int    `json:"layers,omitempty"`
	Layer     int    `json:"layer,omitempty"`
	Bytes     int64  `json:"bytes,omitempty"`
	Present   bool   `json:"present,omitempty"`
}

// UnmarshalJSON reads a daemon from before the stop grace, which leaves it out and waits the default, without turning that into an immediate kill.
func (s *Sandbox) UnmarshalJSON(data []byte) error {
	type plain Sandbox
	out := plain{StopGraceSeconds: int(models.StopGrace / time.Second)}
	if err := json.Unmarshal(data, &out); err != nil {
		return err
	}
	*s = Sandbox(out)

	return nil
}

// UnmarshalJSON decodes the two halves apart, since the embedded Sandbox's own decode would otherwise take the whole record and drop egress.
func (i *Inspection) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &i.Sandbox); err != nil {
		return err
	}
	var rest struct {
		Egress *egress.Effective `json:"egress"`
	}
	if err := json.Unmarshal(data, &rest); err != nil {
		return err
	}
	i.Egress = rest.Egress

	return nil
}

// PublicSandbox leaves out the host side: the pid, the netns, the veth, the address, the checkpoint path and the daemon's own diagnosis.
func PublicSandbox(sb models.Sandbox) Sandbox {
	return Sandbox{
		ID:               sb.ID,
		Name:             sb.Name,
		Image:            sb.Image,
		Digest:           sb.Digest,
		Snapshot:         sb.Snapshot,
		ForkedFrom:       sb.ForkedFrom,
		Provider:         sb.Provider,
		Kernel:           sb.Kernel,
		State:            sb.State,
		StoppedReason:    publicStoppedReason(sb.StoppedReason),
		OOM:              publicOOM(sb.OOM),
		FailedReason:     sandbox.PublicReason(sb),
		Resources:        sb.Resources,
		Processes:        sb.Processes,
		Secrets:          sb.Secrets,
		SSHKeys:          sb.SSHKeys,
		VPNs:             sb.VPNs,
		SecretEnv:        sb.SecretEnv,
		SandboxSecrets:   sb.SandboxSecrets,
		Policy:           sb.Policy,
		Ports:            sb.Ports,
		StopGraceSeconds: int(sb.StopGrace() / time.Second),
		StartedAt:        sb.StartedAt,
		CreatedAt:        sb.CreatedAt,
	}
}

// publicStoppedReason permits only fixed diagnoses, so an old or new raw cause never reaches the wire.
func publicStoppedReason(reason string) string {
	switch reason {
	case "", sandbox.OOMKilledReason, sandbox.DiedReason, sandbox.LostReason, sandbox.HostShutdownReason:
		return reason
	}
	if strings.HasPrefix(reason, sandbox.SupervisorFailedReason+":") && strings.Contains(reason, models.ErrLostState.Error()) {
		return "the sandbox lost its lifecycle state; start it again"
	}
	if reason == sandbox.SupervisorFailedReason || strings.HasPrefix(reason, sandbox.SupervisorFailedReason+":") {
		return "the init process of the sandbox failed; remove it and create another sandbox"
	}

	return "the sandbox stopped; the daemon log has the cause"
}

// publicOOM leaves out the kills in a row, which only the backoff reads.
func publicOOM(o *models.OOM) *OOM {
	if o == nil {
		return nil
	}

	return &OOM{Kills: o.Kills, KilledAt: o.KilledAt, RestartAt: o.RestartAt}
}

func PublicInspection(insp sandbox.Inspection) Inspection {
	return Inspection{Sandbox: PublicSandbox(insp.Sandbox), Egress: publicEgress(insp.Egress)}
}

// publicEgress names what an implied rule opens as the dns group, never the bridge gateway shard's resolver sits on; ids keep their place, so an egress log still names the same rule.
func publicEgress(e *egress.Effective) *egress.Effective {
	if e == nil {
		return nil
	}

	out := *e
	out.Rules = listOf(slices.Clone(e.Rules))
	for i := range out.Rules {
		if out.Rules[i].Implied != "" {
			out.Rules[i].Destination = models.Destination{Kind: models.DestinationGroup, Value: egress.GroupDNS}
		}
	}

	return &out
}

func publicEvent(e image.Event) Event {
	return Event{Status: e.Status, Reference: e.Reference, Digest: e.Digest, Layers: e.Layers, Layer: e.Layer, Bytes: e.Bytes, Present: e.Present}
}
