package egress

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/presmihaylov/shard/models"
)

// nameserver answers every question with one code, and counts them; a silent one reads and says nothing.
type nameserver struct {
	addr  netip.AddrPort
	asked atomic.Int32
	// from is where the last question came from.
	from atomic.Pointer[net.UDPAddr]
}

const silent = dnsmessage.RCode(0xfff)

func serveNames(t *testing.T, code dnsmessage.RCode) *nameserver {
	t.Helper()

	conn, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	ns := &nameserver{addr: netip.MustParseAddrPort(conn.LocalAddr().String())}
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFrom(buf)
			if err != nil {
				return
			}
			ns.asked.Add(1)
			ns.from.Store(from.(*net.UDPAddr))

			var msg dnsmessage.Message
			if code == silent || msg.Unpack(buf[:n]) != nil {
				continue
			}
			msg.Response, msg.RecursionAvailable, msg.RCode, msg.Additionals = true, true, code, nil
			if code == dnsmessage.RCodeSuccess {
				msg.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: msg.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.AResource{A: [4]byte{93, 184, 216, 34}},
				}}
			}
			if out, err := msg.Pack(); err == nil {
				_, _ = conn.WriteTo(out, from)
			}
		}
	}()

	return ns
}

func TestTheNextNameserverIsAskedOnlyWhenOneGivesNoAnswer(t *testing.T) {
	const timeout = 300 * time.Millisecond

	cases := map[string]struct {
		codes    []dnsmessage.RCode
		found    bool
		notFound bool
		// tries says which nameservers are asked at all, and waits how many of them spend their whole budget.
		tries []bool
		waits int
	}{
		"a healthy first costs no wait":        {[]dnsmessage.RCode{dnsmessage.RCodeSuccess, dnsmessage.RCodeSuccess}, true, false, []bool{true, false}, 0},
		"a silent first":                       {[]dnsmessage.RCode{silent, dnsmessage.RCodeSuccess}, true, false, []bool{true, true}, 1},
		"a first that fails":                   {[]dnsmessage.RCode{dnsmessage.RCodeServerFailure, dnsmessage.RCodeSuccess}, true, false, []bool{true, true}, 0},
		"no such name is an answer":            {[]dnsmessage.RCode{dnsmessage.RCodeNameError, dnsmessage.RCodeSuccess}, false, true, []bool{true, false}, 0},
		"no such name from the second":         {[]dnsmessage.RCode{silent, dnsmessage.RCodeNameError}, false, true, []bool{true, true}, 1},
		"all silent, so each is asked twice":   {[]dnsmessage.RCode{silent, silent}, false, false, []bool{true, true}, 4},
		"a lone silent one is asked twice too": {[]dnsmessage.RCode{silent}, false, false, []bool{true}, 2},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var servers []*nameserver
			var addrs []netip.AddrPort
			for _, code := range tc.codes {
				ns := serveNames(t, code)
				servers, addrs = append(servers, ns), append(addrs, ns.addr)
			}

			began := time.Now()
			got, err := nameserverResolver{nameservers: addrs, timeout: timeout}.LookupNetIP(t.Context(), "ip4", "api.example.com")
			took := time.Since(began)

			if tc.found != (err == nil && len(got) == 1 && got[0].Unmap() == netip.MustParseAddr("93.184.216.34")) {
				t.Errorf("LookupNetIP = %v, %v", got, err)
			}
			if missing, ok := errors.AsType[*net.DNSError](err); tc.notFound != (ok && missing.IsNotFound) {
				t.Errorf("LookupNetIP = %v, want not found %v", err, tc.notFound)
			}
			if !tc.found && !tc.notFound && (err == nil || !strings.Contains(err.Error(), "no nameserver answered: 127.0.0.1")) {
				t.Errorf("LookupNetIP = %v, want it to say nobody answered", err)
			}
			for i, ns := range servers {
				if asked := ns.asked.Load() != 0; asked != tc.tries[i] {
					t.Errorf("nameserver %d was asked: %v, want %v", i+1, asked, tc.tries[i])
				}
			}
			if least := time.Duration(tc.waits) * timeout; took < least || took > least+timeout {
				t.Errorf("the lookup took %s, want %d budgets of %s", took, tc.waits, timeout)
			}
		})
	}
}

// A held socket keeps its port, so the port is free again only once the socket is closed.
func TestALookupHoldsNoSocketAfterItsBudget(t *testing.T) {
	ns := serveNames(t, silent)
	if _, err := (nameserverResolver{timeout: 200 * time.Millisecond}).ask(t.Context(), ns.addr, "ip4", "api.example.com"); err == nil {
		t.Fatal("ask = nil, want an error from a silent nameserver")
	}

	// Go's own lookup lets go of it after 5 seconds.
	var err error
	for range 20 {
		var conn *net.UDPConn
		if conn, err = net.ListenUDP("udp4", ns.from.Load()); err == nil {
			_ = conn.Close()

			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Errorf("the socket is still open 2 seconds after the budget: %v", err)
}

func TestACancelledLookupAsksNobodyElse(t *testing.T) {
	first, second := serveNames(t, silent), serveNames(t, dnsmessage.RCodeSuccess)
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	if _, err := ResolveThrough([]netip.AddrPort{first.addr, second.addr}).LookupNetIP(ctx, "ip4", "api.example.com"); err == nil || second.asked.Load() != 0 {
		t.Errorf("LookupNetIP = %v after %d questions to the second, want an error and none", err, second.asked.Load())
	}
}

// A save looks up every whole name, so one silent nameserver refused every policy that names a host.
func TestCompilesTakesAPolicyWhileTheFirstNameserverIsSilent(t *testing.T) {
	first, second := serveNames(t, silent), serveNames(t, dnsmessage.RCodeSuccess)
	svc := New(newStore(t), nil, gateway, nil, nameserverResolver{nameservers: []netip.AddrPort{first.addr, second.addr}, timeout: 200 * time.Millisecond})

	policy := models.Policy{Name: "web", Rules: []models.Rule{mustRule(t, models.ActionAllow, "api.example.com")}}
	if err := svc.Compiles(t.Context(), policy); err != nil {
		t.Errorf("Compiles = %v, want the second nameserver's answer", err)
	}
}
