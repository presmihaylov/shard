package sandbox

import (
	"context"
	"errors"
	"net"

	"github.com/presmihaylov/shard/models"
)

// ShellScript picks the shell in the sandbox, and no login shell, whose /etc/profile resets the image's PATH.
const ShellScript = "command -v bash >/dev/null 2>&1 && exec bash -i; exec sh -i"

// ReadyForSSH answers the id of a sandbox a command can run in, so an ssh upgrade is refused before its 101.
// removed closes once the sandbox is removed, since a later one may draw the same id.
func (s *Service) ReadyForSSH(ctx context.Context, ref string) (id string, removed <-chan struct{}, err error) {
	id, _, err = s.readyForExec(ctx, ref)
	if err != nil {
		return "", nil, err
	}

	removed = s.sshRemoved(id)
	// A remove that ended before the channel existed closed nothing.
	if _, err := s.cfg.Repo.Get(id); err != nil {
		s.closeSSH(id)

		return "", nil, err
	}

	return id, removed, nil
}

func (s *Service) sshRemoved(id string) <-chan struct{} {
	s.sshMu.Lock()
	defer s.sshMu.Unlock()

	removed, found := s.sshOpen[id]
	if !found {
		removed = make(chan struct{})
		s.sshOpen[id] = removed
	}

	return removed
}

// closeSSH ends every ssh connection into sandbox id.
func (s *Service) closeSSH(id string) {
	s.sshMu.Lock()
	defer s.sshMu.Unlock()

	delete(s.sshHangs, id)
	removed, found := s.sshOpen[id]
	if !found {
		return
	}
	close(removed)
	delete(s.sshOpen, id)
}

// requireHangUp refuses an ssh command that a lost connection could not end whole, in a sandbox from before the hangup.
func (s *Service) requireHangUp(ctx context.Context, id, name string) error {
	s.sshMu.Lock()
	ready := s.sshHangs[id]
	s.sshMu.Unlock()
	if ready {
		return nil
	}

	err := s.cfg.Provider.CanHangUp(ctx, id)
	if errors.Is(err, models.ErrOldInit) {
		return &models.CommandNotStartedError{Sandbox: name, Reason: "the sandbox has run since before this shard release, and ssh needs the shard-init of this one: stop and start it, then connect again", Code: models.CommandNotExecutableExitCode}
	}
	if err != nil {
		return err
	}

	s.sshMu.Lock()
	defer s.sshMu.Unlock()
	s.sshHangs[id] = true

	return nil
}

// DialPort opens one connection to a port on the sandbox's loopback, the way a host port forward reaches it.
func (s *Service) DialPort(ctx context.Context, ref string, port uint16) (net.Conn, error) {
	if err := requireVerb(s.cfg.Provider, models.VerbPort); err != nil {
		return nil, err
	}
	id, _, err := s.readyForExec(ctx, ref)
	if err != nil {
		return nil, err
	}

	return s.cfg.Provider.DialPort(ctx, id, port)
}
