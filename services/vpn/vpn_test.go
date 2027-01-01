package vpn_test

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun/netstack"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/tunnel"
	"github.com/presmihaylov/shard/pkg/tunnel/wireguard"
	"github.com/presmihaylov/shard/services/vpn"
)

var subnet = netip.MustParsePrefix("10.87.0.0/16")

// metadata is the one reserved address here, since the companies of these tests are on loopback.
var metadata = netip.MustParseAddr("169.254.169.254")

func reserved(addr netip.Addr) (bool, error) { return addr == metadata, nil }

func anyRoutes([]netip.Prefix, []string) error { return nil }

func newService(t *testing.T, dir string) *vpn.Service {
	t.Helper()
	s, err := vpn.New(dir, subnet, reserved, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})

	return s
}

func newKey(t *testing.T) *ecdh.PrivateKey {
	t.Helper()
	key, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}

	return key
}

func configOf(client, server *ecdh.PrivateKey, port int, allowed string) string {
	return fmt.Sprintf("[Interface]\nPrivateKey = %s\nAddress = 10.50.0.2/32\n[Peer]\nPublicKey = %s\nAllowedIPs = %s\nEndpoint = 127.0.0.1:%d\n",
		base64.StdEncoding.EncodeToString(client.Bytes()), base64.StdEncoding.EncodeToString(server.PublicKey().Bytes()), allowed, port)
}

// company is a network at 10.50.0.0/24 whose one server says its name, and the config that joins it; stop takes it off the air.
func company(t *testing.T, name string) (config string, stop func()) {
	t.Helper()
	client, server := newKey(t), newKey(t)
	tun, stack, err := netstack.CreateNetTUN([]netip.Addr{netip.MustParseAddr("10.50.0.1")}, nil, 1420)
	if err != nil {
		t.Fatal(err)
	}
	dev := device.NewDevice(tun, conn.NewDefaultBind(), device.NewLogger(device.LogLevelSilent, ""))
	t.Cleanup(dev.Close)
	if err := dev.IpcSet(fmt.Sprintf("private_key=%s\nlisten_port=0\npublic_key=%s\nallowed_ip=10.50.0.2/32\n", hex.EncodeToString(server.Bytes()), hex.EncodeToString(client.PublicKey().Bytes()))); err != nil {
		t.Fatal(err)
	}
	if err := dev.Up(); err != nil {
		t.Fatal(err)
	}
	state, err := dev.IpcGet()
	if err != nil {
		t.Fatal(err)
	}
	port := 0
	for line := range strings.Lines(state) {
		if value, ok := strings.CutPrefix(line, "listen_port="); ok {
			if _, err := fmt.Sscan(value, &port); err != nil {
				t.Fatal(err)
			}
		}
	}
	listener, err := stack.ListenTCP(&net.TCPAddr{Port: 80})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			if _, err := io.WriteString(c, name); err != nil {
				t.Logf("%s: answer: %v", name, err)
			}
			if err := c.Close(); err != nil {
				t.Logf("%s: close: %v", name, err)
			}
		}
	}()

	return configOf(client, server, port, "10.50.0.0/24"), dev.Close
}

func set(t *testing.T, s *vpn.Service, name, config string) error {
	t.Helper()
	_, err := s.Set(t.Context(), name, models.VPNWireGuard, vpn.Secret{Config: config}, anyRoutes)

	return err
}

// whoAnswers is the name of the server a tunnel leads to, over the one address every company here has.
func whoAnswers(t *testing.T, through tunnel.Tunnel, wait time.Duration) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), wait)
	defer cancel()
	c, err := through.Dial(ctx, "tcp", "10.50.0.1:80")
	if err != nil {
		return "", err
	}
	defer c.Close()
	if err := c.SetDeadline(time.Now().Add(wait)); err != nil {
		return "", err
	}
	got, err := io.ReadAll(c)

	return string(got), err
}

func TestTwoVPNsOfOneRangeStayApartAndADownOneReachesNothing(t *testing.T) {
	s := newService(t, filepath.Join(t.TempDir(), "vpns"))
	one, stop := company(t, "one")
	two, _ := company(t, "two")
	for name, config := range map[string]string{"one": one, "two": two} {
		if err := set(t, s, name, config); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"one", "two"} {
		if got, err := whoAnswers(t, s.Tunnel(name), 15*time.Second); err != nil || got != name {
			t.Errorf("vpn %s led to %q, %v", name, got, err)
		}
	}
	stop()
	if got, err := whoAnswers(t, s.Tunnel("one"), 2*time.Second); err == nil {
		t.Errorf("with its far side down, vpn one led to %q", got)
	}
	if got, err := whoAnswers(t, s.Tunnel("two"), 15*time.Second); err != nil || got != "two" {
		t.Errorf("with vpn one down, vpn two led to %q, %v", got, err)
	}
}

func TestAStoredVPNIsPrivateAndOpensAgainAfterARestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vpns")
	s := newService(t, dir)
	config, _ := company(t, "one")
	if err := set(t, s, "one", config); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) != 2 {
		t.Fatalf("the store holds %v, %v", files, err)
	}
	for _, file := range files {
		info, err := file.Info()
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v, %v", file.Name(), info.Mode(), err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "broken.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	again := newService(t, dir)
	if err := again.Start(); err != nil {
		t.Fatal(err)
	}
	if got, err := whoAnswers(t, again.Tunnel("one"), 15*time.Second); err != nil || got != "one" {
		t.Errorf("after a restart it led to %q, %v", got, err)
	}
	if status := again.Status("broken"); status.State != tunnel.Failed {
		t.Errorf("the vpn whose file does not read is %+v", status)
	}
	// What its file said is unknown, so no private address leaves another way.
	if !slices.ContainsFunc(again.Routes("broken"), func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr("10.50.0.1")) }) {
		t.Errorf("the vpn whose file does not read carries %v", again.Routes("broken"))
	}
}

func TestAnOwnerStaysThroughAReplacementAndARestart(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vpns")
	s := newService(t, dir)
	config, _ := company(t, "one")
	if err := set(t, s, "one", config); err != nil {
		t.Fatal(err)
	}
	before, err := s.Get("one")
	if err != nil || before.Owner != "" {
		t.Fatalf("a new vpn is %+v, %v", before, err)
	}
	up := s.Tunnel("one")
	// The time stays: it tells a caller that the VPN signs in with something new.
	after, err := s.SetOwner("one", "org_01ACME")
	if err != nil || after.Owner != "org_01ACME" || !after.UpdatedAt.Equal(before.UpdatedAt) || s.Tunnel("one") != up {
		t.Errorf("with an owner it is %+v, %v, was %+v", after, err, before)
	}
	var invalid *vpn.InvalidError
	for _, owner := range []string{"two words", "-x", "a/b", "line\n", strings.Repeat("a", 65)} {
		if _, err := s.SetOwner("one", owner); !errors.As(err, &invalid) {
			t.Errorf("the owner %q got %v", owner, err)
		}
	}
	if _, err := s.SetOwner("two", "org_01ACME"); !errors.Is(err, vpn.ErrNotFound) {
		t.Errorf("an owner of no vpn got %v", err)
	}
	if err := set(t, s, "one", config); err != nil || s.Owner("one") != "org_01ACME" {
		t.Errorf("replaced, its owner is %q, %v", s.Owner("one"), err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	again := newService(t, dir)
	if err := again.Start(); err != nil || again.Owner("one") != "org_01ACME" {
		t.Errorf("after a restart its owner is %q, %v", again.Owner("one"), err)
	}
	if _, err := again.SetOwner("one", ""); err != nil || again.Owner("one") != "" {
		t.Errorf("without one its owner is %q, %v", again.Owner("one"), err)
	}
}

// v0.1.36 wrote this shape.
func TestARecordFromBeforeOwnersOpens(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vpns")
	s := newService(t, dir)
	config, _ := company(t, "one")
	quoted, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	blob := `{"type":"wireguard","config":` + string(quoted) + `,"updated_at":"2027-01-01T13:29:21.5Z"}`
	if err := os.WriteFile(filepath.Join(dir, "one.json"), []byte(blob), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := s.Start(); err != nil || s.Tunnel("one") == nil || s.Owner("one") != "" {
		t.Errorf("the old record opened as %v with the owner %q, %v", s.Tunnel("one"), s.Owner("one"), err)
	}
}

func TestOneWireGuardKeyIsOneVPN(t *testing.T) {
	s := newService(t, filepath.Join(t.TempDir(), "vpns"))
	config, _ := company(t, "customer-a")
	if err := set(t, s, "customer-a", config); err != nil {
		t.Fatal(err)
	}
	var used *vpn.KeyInUseError
	if err := set(t, s, "customer-b", config); !errors.As(err, &used) || strings.Contains(err.Error(), "customer-a") {
		t.Errorf("a second vpn with the key got %v; want a refusal that names no other vpn", err)
	}
	if err := set(t, s, "customer-a", config); err != nil {
		t.Errorf("a vpn could not be stored again with its own key: %v", err)
	}
}

func TestAVPNCarriesPrivateRangesAlone(t *testing.T) {
	for allowed, want := range map[string]string{
		"10.50.0.0/24":             "10.50.0.0/24",
		"0.0.0.0/0":                "10.0.0.0/8 100.64.0.0/10 172.16.0.0/12 192.168.0.0/16",
		"10.50.0.0/24, 8.8.8.0/24": "10.50.0.0/24",
		"8.8.8.0/24":               "",
		"10.87.1.0/24":             "",
		"169.254.0.0/16":           "",
		"127.0.0.0/8":              "",
	} {
		s := newService(t, filepath.Join(t.TempDir(), "vpns"))
		err := set(t, s, "office", configOf(newKey(t), newKey(t), 9, allowed))
		if (err == nil) != (want != "") {
			t.Errorf("%s: %v", allowed, err)
		}
		if want == "" {
			continue
		}
		var got []string
		for _, route := range s.Routes("office") {
			got = append(got, route.String())
		}
		slices.Sort(got)
		if strings.Join(got, " ") != want {
			t.Errorf("%s carries %v, want %s", allowed, got, want)
		}
	}
}

func TestARefusedReplacementLeavesTheVPNRunning(t *testing.T) {
	s := newService(t, filepath.Join(t.TempDir(), "vpns"))
	config, _ := company(t, "one")
	if err := set(t, s, "one", config); err != nil {
		t.Fatal(err)
	}
	other, _ := company(t, "other")
	refused := errors.New("overlap")
	if _, err := s.Set(t.Context(), "one", models.VPNWireGuard, vpn.Secret{Config: other}, func([]netip.Prefix, []string) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("the replacement got %v", err)
	}
	if got, err := whoAnswers(t, s.Tunnel("one"), 15*time.Second); err != nil || got != "one" {
		t.Errorf("after a refused replacement it led to %q, %v", got, err)
	}
}

func TestAVPNRemovedWhileHeldKeepsItsRangesAndNamesFromLeavingAnotherWay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "vpns")
	s := newService(t, dir)
	config, _ := company(t, "one")
	config = strings.Replace(config, "[Peer]", "DNS = 10.50.0.1, corp.internal\n[Peer]", 1)
	if err := set(t, s, "one", config); err != nil {
		t.Fatal(err)
	}
	names := s.Domains("one")
	if !slices.Contains(names, "corp.internal") {
		t.Fatalf("the vpn answers for %v", names)
	}
	if err := s.Remove("one", func() error { return nil }); err != nil {
		t.Fatal(err)
	}
	// The daemon that starts later has only what is on disk.
	for when, s := range map[string]*vpn.Service{"at once": s, "after a restart": newService(t, dir)} {
		if got := s.Domains("one"); !slices.Equal(got, names) {
			t.Errorf("%s: it answers for %v, want %v", when, got, names)
		}
		for _, addr := range []string{"10.50.0.1", "192.168.1.1", "100.64.0.1"} {
			if !slices.ContainsFunc(s.Routes("one"), func(p netip.Prefix) bool { return p.Contains(netip.MustParseAddr(addr)) }) {
				t.Errorf("%s: %s may leave another way", when, addr)
			}
		}
	}
}

func TestAnEndpointNeverLeadsToTheHostItself(t *testing.T) {
	s := newService(t, filepath.Join(t.TempDir(), "vpns"))
	for _, host := range []string{"169.254.169.254", "[::ffff:169.254.169.254]", "10.87.0.5"} {
		config := strings.Replace(configOf(newKey(t), newKey(t), 9, "10.50.0.0/24"), "127.0.0.1", host, 1)
		var invalid *vpn.InvalidError
		if err := set(t, s, "office", config); !errors.As(err, &invalid) {
			t.Errorf("an endpoint at %s got %v", host, err)
		}
	}
	// A name is judged by the address it has when the tunnel opens.
	named, err := vpn.New(filepath.Join(t.TempDir(), "vpns"), subnet, func(addr netip.Addr) (bool, error) { return addr.IsLoopback(), nil }, log.New(io.Discard, "", 0))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := named.Close(); err != nil {
			t.Error(err)
		}
	}()
	config, _ := company(t, "here")
	if err := set(t, named, "office", strings.Replace(config, "127.0.0.1", "localhost", 1)); err != nil {
		t.Fatal(err)
	}
	if got, err := whoAnswers(t, named.Tunnel("office"), 3*time.Second); err == nil {
		t.Errorf("a name that leads to the host opened %q", got)
	}
	if status := named.Status("office"); !strings.Contains(status.Reason, "this server itself") {
		t.Errorf("the status is %+v", status)
	}
}

// Every change of any sandbox's rules goes through all the routes, so a long list would hold up the whole host.
func TestAConfigWithTooManyRangesIsRefusedBeforeTheyAreCompared(t *testing.T) {
	s := newService(t, t.TempDir())
	ranges := func(n int) string {
		list := make([]string, n)
		for i := range list {
			list[i] = fmt.Sprintf("10.%d.%d.%d/32", i>>16, i>>8&255, i&255)
		}

		return strings.Join(list, "\nAllowedIPs = ")
	}
	client, server := newKey(t), newKey(t)
	began := time.Now()
	err := set(t, s, "one", configOf(client, server, 51820, ranges(60000)))
	if _, limit := errors.AsType[*vpn.LimitError](err); !limit || !strings.Contains(err.Error(), "more than 1000") {
		t.Errorf("60000 ranges: %v", err)
	}
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("the refusal took %s", took)
	}
	cfg := configOf(client, server, 51820, ranges(600))
	two := cfg + cfg[strings.Index(cfg, "[Peer]"):]
	if _, err := wireguard.Parse(two); err == nil || !strings.Contains(err.Error(), "more than 1000") {
		t.Errorf("two peers with 600 ranges each: %v", err)
	}
	if _, err := wireguard.Parse(configOf(client, server, 51820, ranges(tunnel.MaxRoutes))); err != nil {
		t.Errorf("%d ranges: %v", tunnel.MaxRoutes, err)
	}
}

func TestAConfigPastALimitIsRefusedAndOneAtItIsNot(t *testing.T) {
	head := configOf(newKey(t), newKey(t), 51820, "10.0.0.0/24")
	dns := func(list []string) string {
		return strings.Replace(head, "[Peer]", "DNS = "+strings.Join(list, ", ")+"\n[Peer]", 1)
	}
	build := map[string]struct {
		most int
		file func(n int) string
	}{
		"peers": {tunnel.MaxPeers, func(n int) string {
			file := head
			for i := range n - 1 {
				key := base64.StdEncoding.EncodeToString(newKey(t).PublicKey().Bytes())
				file += fmt.Sprintf("[Peer]\nPublicKey = %s\nEndpoint = 127.0.0.1:1\nAllowedIPs = 10.0.%d.0/24\n", key, i+1)
			}

			return file
		}},
		"search domains in DNS": {tunnel.MaxDomains, func(n int) string {
			list := make([]string, n)
			for i := range list {
				list[i] = fmt.Sprintf("d%d.corp", i)
			}

			return dns(list)
		}},
		"nameservers in DNS": {tunnel.MaxServers, func(n int) string {
			list := make([]string, n)
			for i := range list {
				list[i] = fmt.Sprintf("10.0.0.%d", i+1)
			}

			return dns(list)
		}},
	}
	for what, tc := range build {
		if _, err := wireguard.Parse(tc.file(tc.most)); err != nil {
			t.Errorf("%d %s: %v", tc.most, what, err)
		}
		_, err := wireguard.Parse(tc.file(tc.most + 1))
		if _, limit := errors.AsType[*tunnel.LimitError](err); !limit || !strings.Contains(err.Error(), what) {
			t.Errorf("%d %s: %v", tc.most+1, what, err)
		}
	}
}

func TestAHostHoldsABoundedNumberOfVPNs(t *testing.T) {
	dir := t.TempDir()
	s := newService(t, dir)
	for i := range tunnel.MaxVPNs - 1 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("v%d.json", i)), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	last := configOf(newKey(t), newKey(t), 51820, "10.0.0.0/24")
	if err := set(t, s, "last", last); err != nil {
		t.Fatalf("the last one: %v", err)
	}
	err := set(t, s, "more", configOf(newKey(t), newKey(t), 51820, "10.0.0.0/24"))
	if _, full := errors.AsType[*vpn.HostFullError](err); !full {
		t.Errorf("one more: %v", err)
	}
	if err := set(t, s, "last", last); err != nil {
		t.Errorf("replace one on a full host: %v", err)
	}
}
