package broker

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"testing"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/presmihaylov/shard/models"
	"github.com/presmihaylov/shard/pkg/proxy"
	"github.com/presmihaylov/shard/services/egress"
)

// A nameserver that stopped answering failed every web request of a fronted sandbox, though the daemon names a second one.
func TestAWebRequestPassesWhileTheFirstNameserverIsSilent(t *testing.T) {
	first, second := listenNames(t), listenNames(t)
	go answerNames(second)

	store, err := egress.NewStore(filepath.Join(t.TempDir(), "policies"))
	if err != nil {
		t.Fatal(err)
	}
	web := models.Policy{Name: "web", Rules: []models.Rule{
		{Action: models.ActionAllow, Destination: models.Destination{Kind: models.DestinationDomain, Value: "api.example.com"}, Protocol: "tcp", Ports: []int{80, 443}},
	}}
	if err := store.Set(web); err != nil {
		t.Fatal(err)
	}
	records := fakeRecords{sandboxes: []models.Sandbox{{ID: "sb", Policy: "web", Address: netip.MustParsePrefix("10.87.0.2/16")}}}
	resolver := egress.ResolveThrough([]netip.AddrPort{addrPort(t, first.LocalAddr()), addrPort(t, second.LocalAddr())})
	log := &fakeLog{}
	b := New(records, egress.New(store, records, gateway, nil, resolver), fakeSecrets{}, &fakeOwned{}, log)

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "hello") }))
	defer site.Close()
	ca, err := proxy.LoadCA(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := newFront(t, ca, &pinned{Broker: b, source: source, upstream: addrPort(t, site.Listener.Addr())})

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+f.plain.Addr().String()+"/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Host = "api.example.com"
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, err := io.ReadAll(resp.Body); err != nil || resp.StatusCode != http.StatusOK || string(body) != "hello" {
		t.Errorf("the guest got %d %q, %v; want the site's answer", resp.StatusCode, body, err)
	}
	if len(log.records) != 1 || log.records[0].Verdict != string(models.ActionAllow) {
		t.Errorf("the log holds %+v, want one allow", log.records)
	}
}

func listenNames(t *testing.T) net.PacketConn {
	t.Helper()

	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return conn
}

func addrPort(t *testing.T, addr net.Addr) netip.AddrPort {
	t.Helper()

	parsed, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		t.Fatal(err)
	}

	return parsed
}

// answerNames gives every question the same address until the socket closes.
func answerNames(conn net.PacketConn) {
	buf := make([]byte, 1500)
	for {
		n, from, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}

		var msg dnsmessage.Message
		if msg.Unpack(buf[:n]) != nil {
			continue
		}
		msg.Response, msg.Additionals = true, nil
		msg.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: msg.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
			Body:   &dnsmessage.AResource{A: upstream.As4()},
		}}
		if out, err := msg.Pack(); err == nil {
			_, _ = conn.WriteTo(out, from)
		}
	}
}
