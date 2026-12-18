package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/services/bundle"
	"github.com/presmihaylov/shard/services/sandboxstate"
	"github.com/presmihaylov/shard/services/supervisor"
)

// linkHosts is a line per link of the sandbox named self; a target whose name holds _ also answers to it spelled with -, which every resolver takes.
func linkHosts(self string, links []models.Link) []models.Host {
	claims := map[string]int{self: 1}
	for _, l := range links {
		claims[l.Target]++
		if alias := dnsAlias(l.Target); alias != l.Target {
			claims[alias]++
		}
	}

	hosts := make([]models.Host, 0, len(links))
	for _, l := range links {
		names := []string{l.Target}
		// An alias another name holds would answer two addresses, so neither target takes it.
		if alias := dnsAlias(l.Target); alias != l.Target && validHostname(alias) && claims[alias] == 1 {
			names = append(names, alias)
		}
		hosts = append(hosts, models.Host{Address: l.Address, Names: names})
	}

	return hosts
}

func dnsAlias(name string) string { return strings.ReplaceAll(name, "_", "-") }

// validHostname is one RFC 1123 label, in the lower case a sandbox name already is.
func validHostname(name string) bool {
	if name == "" || len(name) > 63 || strings.HasPrefix(name, "-") || strings.HasSuffix(name, "-") {
		return false
	}

	return !strings.ContainsFunc(name, func(c rune) bool { return (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' })
}

// hostsCaughtUp rewrites the lines of a guest that came up with booted if its links changed meanwhile, since a link change skips a sandbox not yet running.
func (s *Service) hostsCaughtUp(ctx context.Context, id string, booted []models.Host) {
	sb, err := s.cfg.Repo.Get(id)
	// A record that cannot be read fails the write too, which reports it.
	if err == nil && slices.EqualFunc(linkHosts(nameOf(id, sb), sb.Links), booted, sameHost) {
		return
	}
	s.hostsReported(ctx, id)
}

func sameHost(a, b models.Host) bool { return a.Address == b.Address && slices.Equal(a.Names, b.Names) }

// hostsReported is hostsChanged for a verb whose own work stands without the lines: a guest that refuses them is reported, and the next link change or start writes them again.
func (s *Service) hostsReported(ctx context.Context, ids ...string) {
	if err := s.hostsChanged(ctx, ids...); err != nil {
		s.report(err.Error())
	}
}

// DefaultHostsBudget bounds one rewrite of a guest's block that the daemon starts on its own, so a guest whose exec stalls holds no other guest's.
const DefaultHostsBudget = 20 * time.Second

func (s *Service) hostsBudget() time.Duration {
	if s.cfg.HostsBudget != 0 {
		return s.cfg.HostsBudget
	}

	return DefaultHostsBudget
}

// hostsRefreshed is hostsReported under a budget of its own, for a daemon loop whose context lives as long as the daemon, so one stalled guest cannot hold it.
func (s *Service) hostsRefreshed(ctx context.Context, id string) {
	ctx, cancel := context.WithTimeout(ctx, s.hostsBudget())
	defer cancel()

	s.hostsReported(ctx, id)
}

// AdoptHosts writes each running guest's block once a daemon starts, links or none: a remove the last daemon did not finish left a line no record names.
func (s *Service) AdoptHosts(ctx context.Context, sandboxes []models.Sandbox) {
	for _, sb := range sandboxes {
		if ctx.Err() != nil {
			return
		}
		s.hostsRefreshed(ctx, sb.ID)
	}
}

// hostsChanged writes the links of each sandbox into its guest's /etc/hosts, apart, so one guest that refuses leaves the rest written.
func (s *Service) hostsChanged(ctx context.Context, ids ...string) error {
	var errs []error
	for _, id := range ids {
		if err := s.writeHosts(ctx, id); err != nil {
			errs = append(errs, fmt.Errorf("the links of sandbox %s did not reach its /etc/hosts: %w", id, err))
		}
	}

	return errors.Join(errs...)
}

// lockHosts is a lock apart from the verb's, since a remove writes the sandboxes that linked it without holding theirs.
func (s *Service) lockHosts(ctx context.Context, id string) (func(), error) {
	return s.lock(ctx, "hosts/"+id)
}

// writeHosts rewrites shard's block of a running guest's /etc/hosts from its record; a guest that is not up gets it as it starts or resumes.
func (s *Service) writeHosts(ctx context.Context, id string) error {
	unlock, err := s.lockHosts(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()

	// Read under the lock, so of two writes the later one writes the newer links.
	sb, err := s.cfg.Repo.Get(id)
	if errors.Is(err, sandboxstate.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if sb.State != models.StateRunning {
		return nil
	}
	if _, _, err := s.readyForExec(ctx, id); err != nil {
		return err
	}

	// The file is root's whoever the sandbox runs as, and an exec with no user runs as the sandbox's.
	asRoot := func(ctx context.Context, spec models.ExecSpec) (models.ExitStatus, error) {
		spec.User = "0"

		return s.cfg.Provider.Exec(ctx, id, spec)
	}
	current, mode, err := supervisor.GuestFiles(ctx, asRoot, bundle.MaxGuestFile)("etc/hosts")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	hosts := supervisor.WithHosts(current, linkHosts(nameOf(id, sb), sb.Links))
	if bytes.Equal(hosts, current) {
		return nil
	}
	// A file shard-init will not read reads as empty, and a put would rename a links-only file over it.
	if err == nil && !mode.IsRegular() {
		return errors.New("the guest's /etc/hosts is not a regular file, so shard leaves it as it is")
	}

	conn, err := supervisor.OpenFiles(ctx, asRoot, "")
	if err != nil {
		return err
	}
	err = supervisor.Put(conn, supervisor.FileHeader{Path: "/etc/hosts", Size: int64(len(hosts)), Mode: DefaultFileMode}, bytes.NewReader(hosts))

	return errors.Join(err, conn.Close())
}
