//go:build integration

package network_test

import (
	"context"
	"net"
	"strings"
	"testing"
)

// lowestMAC sorts below any random MAC, so a bridge that follows its ports takes it.
const lowestMAC = "02:00:00:00:00:01"

func bridgeMAC(t *testing.T) string {
	t.Helper()

	return strings.TrimSpace(readFile(t, "/sys/class/net/"+testBridge+"/address"))
}

// A gateway MAC that moves cuts every other sandbox off until its neighbour entry for the gateway expires.
func TestTheBridgeKeepsItsMACWhenTheSandboxWithTheLowestGoes(t *testing.T) {
	s, _ := newService(t)
	lowest := allocate(t, s, "amber-otter")
	allocate(t, s, "brisk-heron")
	run(t, "ip", "link", "set", lowest.HostInterface, "address", lowestMAC)
	before := bridgeMAC(t)

	if err := s.Release(t.Context(), "amber-otter"); err != nil {
		t.Fatalf("Release: %v", err)
	}

	if after := bridgeMAC(t); after != before {
		t.Errorf("the bridge's MAC went from %s to %s", before, after)
	}
}

// An upgrade meets a bridge that follows its ports, with sandboxes on it that know the MAC it has now.
func TestEnsurePinsTheMACABridgeAlreadyHas(t *testing.T) {
	s, m := newService(t)
	run(t, "ip", "link", "add", testBridge, "type", "bridge")
	run(t, "ip", "link", "add", "shardt1", "address", lowestMAC, "type", "veth", "peer", "name", "shardt2")
	t.Cleanup(func() {
		if err := m.DeleteLink(context.Background(), "shardt1"); err != nil {
			t.Logf("remove the test port: %v", err)
		}
	})
	run(t, "ip", "link", "set", "shardt1", "master", testBridge)
	before := bridgeMAC(t)

	if err := s.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if after := bridgeMAC(t); after != before {
		t.Errorf("Ensure moved the bridge's MAC from %s to %s", before, after)
	}

	run(t, "ip", "link", "delete", "shardt1")
	if after := bridgeMAC(t); after != before {
		t.Errorf("the bridge's MAC went from %s to %s with its port", before, after)
	}
}

// An upgrade on a host with no sandbox left meets a bridge with no MAC at all, which cannot be pinned as it is.
func TestEnsureGivesAnIdleBridgeAMACOfItsOwn(t *testing.T) {
	s, _ := newService(t)
	run(t, "ip", "link", "add", testBridge, "type", "bridge")
	run(t, "ip", "link", "add", "shardt1", "type", "veth", "peer", "name", "shardt2")
	run(t, "ip", "link", "set", "shardt1", "master", testBridge)
	run(t, "ip", "link", "delete", "shardt1")

	if err := s.Ensure(t.Context()); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	mac, err := net.ParseMAC(bridgeMAC(t))
	if err != nil {
		t.Fatalf("read the bridge's MAC: %v", err)
	}
	if mac[0]&3 != 2 {
		t.Errorf("%s is not a locally administered unicast address", mac)
	}
}
