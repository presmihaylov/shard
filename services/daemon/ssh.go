package daemon

import (
	"context"
	"fmt"
	"log"
	"net"
	"path/filepath"

	"github.com/presmihaylov/shard/pkg/sshproxy"
	"github.com/presmihaylov/shard/services/broker"
	"github.com/presmihaylov/shard/services/provider/vzvm"
	"github.com/presmihaylov/shard/services/sshkey"
)

// sshTask runs the ssh proxy, which every connection to a server a sandbox holds a key for is turned to.
type sshTask struct {
	deps *deps
	up   *gate
}

func (sshTask) Name() string { return "ssh-proxy" }

func (t sshTask) Run(ctx context.Context) error {
	repo, err := t.deps.repo()
	if err != nil {
		return err
	}
	source, err := t.deps.egress()
	if err != nil {
		return err
	}
	decisions, err := t.deps.egressLog()
	if err != nil {
		return err
	}
	keys, err := t.deps.sshKeys()
	if err != nil {
		return err
	}
	ca, err := t.deps.sshCA()
	if err != nil {
		return err
	}
	// Nothing can listen on the gateway before the bridge carries it, so the host side is built first.
	hostNet, err := t.deps.net()
	if err != nil {
		return err
	}
	if err := hostNet.ReapplyAll(ctx); err != nil {
		return err
	}

	logger := log.New(t.deps.cfg.Out, "", log.LstdFlags)
	server, err := sshproxy.New(sshproxy.Config{
		CA: ca,
		// It never judges a web request, so it is given no secret to redeem.
		Director: broker.NewSSH(broker.New(repo, source, nil, nil, decisions), keys, hostNet),
		Log:      logger,
	})
	if err != nil {
		return err
	}
	ln, err := t.deps.sshFront()
	if err != nil {
		return fmt.Errorf("listen for ssh: %w", err)
	}

	logger.Printf("ssh proxy listening on %s, port %d", hostNet.Gateway(), sshproxy.Port)
	t.up.open()
	t.deps.serveProxy(t.Name(), server.Recheck)
	defer t.deps.serveProxy(t.Name(), nil)

	return server.Serve(ctx, ln)
}

// sshFront is where the turned connections land, each saying where the guest dialed: the host's NAT turns them on Linux, and the stack hands them on for a VM host.
func (d *deps) sshFront() (net.Listener, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.providerName() == vzvm.Name {
		stack, err := d.stackLocked()
		if err != nil {
			return nil, err
		}

		return stack.Captured(sshproxy.Port), nil
	}
	front, err := d.frontLocked()
	if err != nil {
		return nil, err
	}
	ln, err := front.ListenTCP(sshproxy.Port)
	if err != nil {
		return nil, err
	}

	return sshproxy.Redirected(ln), nil
}

// sshCA is what a sandbox with an ssh key trusts the proxy by, made on the first ask and read back after.
func (d *deps) sshCA() (*sshproxy.CA, error) {
	d.sshCAMu.Lock()
	defer d.sshCAMu.Unlock()

	return sshproxy.LoadCA(filepath.Join(d.cfg.Root, "ssh-proxy"))
}

func (d *deps) sshKeys() (*sshkey.Store, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.sshKeysLocked()
}

func (d *deps) sshKeysLocked() (*sshkey.Store, error) {
	if d.sshKeySvc != nil {
		return d.sshKeySvc, nil
	}
	keys, err := sshkey.New(filepath.Join(d.cfg.Root, "ssh-keys"))
	if err != nil {
		return nil, err
	}
	d.sshKeySvc = keys

	return d.sshKeySvc, nil
}
