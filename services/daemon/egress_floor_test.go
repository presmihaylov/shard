package daemon

import (
	"bytes"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/presmihaylov/shard/services/network"
)

// The daemon refuses a range the floor never opens, and says in its log what it opened.
func TestTheDaemonParsesItsEgressSettingsAtStart(t *testing.T) {
	var out bytes.Buffer
	d := &deps{cfg: Config{Out: &out, AllowPrivate: []string{"10.20.0.0/16"}, Nameservers: []string{"10.20.0.2"}}}
	if err := d.parseEgress(); err != nil {
		t.Fatal(err)
	}
	if !d.floor.Opens(netip.MustParseAddr("10.20.0.5")) || !slices.Equal(d.resolvers(), []netip.Addr{netip.MustParseAddr("10.20.0.2")}) {
		t.Errorf("floor %v, resolvers %v", d.floor, d.resolvers())
	}
	if !strings.Contains(out.String(), "10.20.0.0/16 is open") || !strings.Contains(out.String(), "[10.20.0.2]") {
		t.Errorf("the log does not name the settings:\n%s", out.String())
	}

	none := &deps{}
	if err := none.parseEgress(); err != nil || len(none.floor.Opened) != 0 || !slices.Equal(none.resolvers(), network.DefaultNameservers) {
		t.Errorf("no settings: %v, floor %v, resolvers %v", err, none.floor, none.resolvers())
	}

	for _, cfg := range []Config{{AllowPrivate: []string{"169.254.169.254"}}, {AllowPrivate: []string{"127.0.0.0/8"}}, {AllowPrivate: []string{"10.87.0.0/24"}}, {Nameservers: []string{"::1"}}} {
		if err := (&deps{cfg: cfg}).parseEgress(); err == nil {
			t.Errorf("%+v was accepted", cfg)
		}
	}
}
