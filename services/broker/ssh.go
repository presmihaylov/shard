package broker

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/services/egress"
	"github.com/presmihaylov/shard/services/sshkey"
)

// SSHKeys is the part of the ssh key store the broker reads, once per login.
type SSHKeys interface {
	Signer(name string) (models.SSHKey, ssh.Signer, error)
}

// Resolved is every name a sandbox resolved an address from through shard's resolver.
type Resolved interface {
	Names(id string, addr netip.Addr) []string
}

// SSH implements sshproxy.Director: it finds the key a sandbox may use for the login it asks for.
type SSH struct {
	broker *Broker
	keys   SSHKeys
	names  Resolved
}

// NewSSH shares the broker's records, rules and log.
func NewSSH(b *Broker, keys SSHKeys, names Resolved) *SSH {
	return &SSH{broker: b, keys: keys, names: names}
}

// Guest names the sandbox and what it may have called the server it dialed. Only that sandbox trusts the
// certificate, so * lets no other be fooled, and covers a short name or an alias.
func (s *SSH) Guest(source netip.Addr, destination netip.AddrPort) (string, []string, error) {
	sb, err := s.broker.sandbox(source)
	if err != nil {
		return "", nil, err
	}

	return sb.ID, append(s.names.Names(sb.ID, destination.Addr()), destination.Addr().String(), "*"), nil
}

// Authorize picks the key for one login and logs the decision; a login that cannot be logged is refused.
func (s *SSH) Authorize(_ context.Context, req sshproxy.Request) (sshproxy.Login, error) {
	sb, err := s.broker.sandbox(req.Source)
	if err != nil {
		return sshproxy.Login{}, err
	}
	login, err := s.pick(sb, req)
	if refusal, ok := errors.AsType[*sshproxy.Refusal](err); ok {
		refused := egress.Decision{Action: models.ActionDeny, Reason: refusal.Reason}

		return sshproxy.Login{}, errors.Join(err, s.record(sb, req, req.Destination.Addr().String(), refused))
	}
	if err != nil {
		return sshproxy.Login{}, err
	}
	decision, err := s.decide(sb, login)
	if err != nil {
		return sshproxy.Login{}, err
	}
	if err := s.record(sb, req, login.Host, decision); err != nil {
		return sshproxy.Login{}, err
	}
	if decision.Action != models.ActionAllow {
		return sshproxy.Login{}, &sshproxy.Refusal{Reason: fmt.Sprintf("the network policy refuses %s on port %d: %s", login.Host, req.Destination.Port(), decision.Reason)}
	}

	return login, nil
}

// decide judges the server by every name it has here, as the policy may refuse one that is not the first.
func (s *SSH) decide(sb models.Sandbox, login sshproxy.Login) (egress.Decision, error) {
	var decision egress.Decision
	for _, name := range append([]string{login.Host}, login.Also...) {
		var err error
		decision, err = s.broker.egress.Decide(sb, name, int(login.Address.Port()), login.Address.Addr())
		if err != nil || decision.Action != models.ActionAllow {
			return decision, err
		}
	}

	return decision, nil
}

func (s *SSH) record(sb models.Sandbox, req sshproxy.Request, host string, decision egress.Decision) error {
	record := egress.Record{
		Time:    time.Now().UTC(),
		Source:  egress.SourceSSH,
		Verdict: string(decision.Action),
		Host:    host,
		Port:    int(req.Destination.Port()),
		Address: req.Destination.Addr().String(),
		Rule:    decision.ID,
		Reason:  decision.Reason,
	}
	if decision.Rule.Destination.Kind != "" {
		record.RuleText = egress.FormatRule(decision.Rule.Rule)
	}
	if err := s.broker.log.Append(sb.ID, record); err != nil {
		return fmt.Errorf("log the egress decision of sandbox %s: %w", sb.ID, err)
	}

	return nil
}

// pick is the one key allowed for the user on the server the guest dialed.
func (s *SSH) pick(sb models.Sandbox, req sshproxy.Request) (sshproxy.Login, error) {
	names := s.names.Names(sb.ID, req.Destination.Addr())
	var found []sshproxy.Login
	var users []string
	for _, name := range sb.SSHKeys {
		key, signer, err := s.keys.Signer(name)
		if errors.Is(err, sshkey.ErrNotFound) {
			continue
		}
		if err != nil {
			return sshproxy.Login{}, err
		}
		for _, server := range key.Servers {
			if server.Port != int(req.Destination.Port()) || server.Host != req.Destination.Addr().String() && !slices.Contains(names, server.Host) {
				continue
			}
			if server.User != req.User {
				users = append(users, server.User)

				continue
			}
			host, err := sshkey.ParseHostKey(server.HostKey)
			if err != nil {
				return sshproxy.Login{}, fmt.Errorf("ssh key %s, server %s: %w", name, server, err)
			}
			found = append(found, sshproxy.Login{Key: name, Host: server.Host, User: server.User, Address: req.Destination, Signer: signer, HostKey: host})
		}
	}
	if len(found) == 0 && len(users) == 0 {
		return sshproxy.Login{}, &sshproxy.Refusal{Reason: "this sandbox has no ssh key for this server"}
	}
	if len(found) == 0 {
		slices.Sort(users)

		return sshproxy.Login{}, &sshproxy.Refusal{Reason: fmt.Sprintf("the ssh key is not allowed for user %q on this server, only for %s", req.User, strings.Join(slices.Compact(users), ", "))}
	}
	for _, other := range found[1:] {
		// Two names on one address look the same from here, so only one key and one host key make them one login.
		if other.Key != found[0].Key || !sshproxy.SameKey(other.HostKey, found[0].HostKey) {
			return sshproxy.Login{}, &sshproxy.Refusal{Reason: fmt.Sprintf("%s and %s are one address with different ssh keys, and ssh does not say which one it means: give them different ports or users", found[0].Host, other.Host)}
		}
	}

	login := found[0]
	for _, other := range found[1:] {
		login.Also = append(login.Also, other.Host)
	}

	return login, nil
}

// Allowed says whether an open connection may stay: the sandbox still holds the key, the key the server, and the policy the address.
// It never asks what the guest resolved, since an answer runs out long before a session does.
func (s *SSH) Allowed(_ context.Context, source netip.Addr, login sshproxy.Login) (bool, error) {
	sb, err := s.broker.sandbox(source)
	if err != nil {
		return false, err
	}
	if !slices.Contains(sb.SSHKeys, login.Key) {
		return false, nil
	}
	key, _, err := s.keys.Signer(login.Key)
	if err != nil {
		return false, err
	}
	held := slices.ContainsFunc(key.Servers, func(server models.SSHServer) bool {
		if server.User != login.User || server.Host != login.Host || server.Port != int(login.Address.Port()) {
			return false
		}
		host, err := sshkey.ParseHostKey(server.HostKey)

		return err == nil && sshproxy.SameKey(host, login.HostKey)
	})
	if !held {
		return false, nil
	}
	decision, err := s.decide(sb, login)

	return err == nil && decision.Action == models.ActionAllow, err
}
