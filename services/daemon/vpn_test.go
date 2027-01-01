package daemon

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/pkg/tunnel"
)

// A route is told once, so a round that failed is tried again with no further change.
func TestAFailedRoundIsTriedAgainWithNoOtherChange(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		changes := make(chan struct{}, 1)
		rounds := 0
		go follow(ctx, changes, time.Second, func(context.Context) error {
			rounds++
			if rounds < 4 {
				return errors.New("nft refused")
			}

			return nil
		})
		time.Sleep(time.Hour)
		synctest.Wait()
		if rounds != 0 {
			t.Fatalf("%d rounds ran before any change", rounds)
		}
		changes <- struct{}{}
		time.Sleep(time.Hour)
		synctest.Wait()
		if rounds != 4 {
			t.Errorf("%d rounds ran, want the three that failed and the one that did not", rounds)
		}
		cancel()
		synctest.Wait()
	})
}

// A tailnet may hand its routes over while a starting daemon writes its first rules.
func TestARouteLearnedDuringTheFirstRoundAsksForAnother(t *testing.T) {
	changed := func() {}
	changes, err := watched(func(f func()) { changed = f }, func() error {
		changed()
		changed()

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-changes:
	default:
		t.Fatal("the change was lost")
	}
	if len(changes) != 0 {
		t.Error("two changes in one round asked for two more")
	}
}

// publishing is one sandbox with a public forward on each port of the range.
func publishing(from, to uint16) []models.Sandbox {
	sb := models.Sandbox{ID: "old"}
	for port := from; port <= to; port++ {
		sb.Ports = append(sb.Ports, models.PortForward{HostPort: port, GuestPort: 80, Public: true})
	}

	return []models.Sandbox{sb}
}

func listenLocal(port uint16) (net.Listener, error) {
	return net.Listen("tcp", netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), port).String())
}

func TestTheVPNPortIsNeverOneTheDaemonOrASandboxNeeds(t *testing.T) {
	for _, last := range []uint16{tunnel.Port, proxy.PlainPort - 1, proxy.TLSPort - 1} {
		ln, port, err := listenVPN(listenLocal, publishing(tunnel.Port, last))
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(fixedPorts, port) || port <= last {
			t.Errorf("with %d to %d published it took %d", tunnel.Port, last, port)
		}
		if err := ln.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := listenVPN(listenLocal, publishing(tunnel.Port, tunnel.Port+vpnPortTries)); err == nil {
		t.Error("a port was found where every one is published")
	}
}

func TestTheVPNPortIsOneTheForwarderHoldsItself(t *testing.T) {
	// A service of the host has the usual port on every address.
	other, err := net.Listen("tcp4", netip.AddrPortFrom(netip.IPv4Unspecified(), tunnel.Port).String())
	if err != nil {
		t.Skipf("port %d is in use here: %v", tunnel.Port, err)
	}
	defer func() {
		if err := other.Close(); err != nil {
			t.Error(err)
		}
	}()
	// At boot the gateway has no address until the bridge is up, and no port may be taken for free then.
	booting := func(uint16) (net.Listener, error) { return nil, syscall.EADDRNOTAVAIL }
	if _, port, err := listenVPN(booting, nil); err == nil {
		t.Errorf("with no bridge it took port %d", port)
	}
	held := func(port uint16) (net.Listener, error) {
		if port == tunnel.Port {
			return nil, syscall.EADDRINUSE
		}

		return listenLocal(port)
	}
	ln, port, err := listenVPN(held, nil)
	if err != nil {
		t.Fatal(err)
	}
	if port == tunnel.Port {
		t.Error("it took the port the host's service has")
	}
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
}
