package main

import (
	"net"
	"os"
	"testing"

	"github.com/miekg/dns"
)

func TestDelegatedNameserversReadsTheReferral(t *testing.T) {
	resp := new(dns.Msg)
	for _, rr := range []string{
		"example.app. 172800 IN NS ns-1.awsdns-00.com.",
		"example.app. 172800 IN NS ns-2.awsdns-00.net.",
		"other.app. 172800 IN NS ns-9.awsdns-00.org.",
	} {
		r, err := dns.NewRR(rr)
		if err != nil {
			t.Fatal(err)
		}
		resp.Ns = append(resp.Ns, r)
	}
	got := delegatedNameservers(resp, "example.app")
	if len(got) != 2 || got[0] != "ns-1.awsdns-00.com" || got[1] != "ns-2.awsdns-00.net" {
		t.Errorf("delegatedNameservers = %v", got)
	}
}

// Resolver caches holding an older nameserver set must not keep a delegation
// the parent already publishes in "pending".
func TestPropagationTrustsTheParentOverStaleCaches(t *testing.T) {
	previous := delegationLookup
	t.Cleanup(func() { delegationLookup = previous })
	delegationLookup = func(string) ([]string, error) { return testZoneNS, nil }

	m := rootDomainModel()
	m.manualReason = "set the nameservers yourself"
	m.checking = true
	m.Update(dnsPropagationMsg{
		results:  map[string]dohVerdict{"Google": dohStale, "Cloudflare": dohResolved, "AdGuard": dohStale, "NextDNS": dohStale},
		ok:       true,
		atParent: true,
	})
	if m.checking {
		t.Error("the manual countdown stayed frozen on checking")
	}
	if m.firstAgreementAt.IsZero() {
		t.Error("a delegation published at the parent did not start the settle window")
	}
}

// Only an answer with authority proves that there is no delegation.
func TestDelegationAtAParentWithoutIt(t *testing.T) {
	for name, test := range map[string]struct {
		rcode         int
		authoritative bool
		proof         bool
	}{
		"no such name":                      {dns.RcodeNameError, true, true},
		"no such record":                    {dns.RcodeSuccess, true, true},
		"no such name, without authority":   {dns.RcodeNameError, false, false},
		"no such record, without authority": {dns.RcodeSuccess, false, false},
		"SERVFAIL":                          {dns.RcodeServerFailure, false, false},
		"REFUSED":                           {dns.RcodeRefused, false, false},
	} {
		handler := dns.HandlerFunc(func(w dns.ResponseWriter, q *dns.Msg) {
			m := new(dns.Msg)
			m.SetRcode(q, test.rcode)
			m.Authoritative = test.authoritative
			_ = w.WriteMsg(m)
		})
		udp, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		tcp, err := net.Listen("tcp", udp.LocalAddr().String())
		if err != nil {
			t.Fatal(err)
		}
		for _, server := range []*dns.Server{{PacketConn: udp, Handler: handler}, {Listener: tcp, Handler: handler}} {
			started := make(chan struct{})
			server.NotifyStartedFunc = func() { close(started) }
			go func() { _ = server.ActivateAndServe() }()
			<-started
			t.Cleanup(func() { _ = server.Shutdown() })
		}
		if ns, err := delegationAt([]string{udp.LocalAddr().String()}, "dev.example.com"); len(ns) != 0 || (err == nil) != test.proof {
			t.Errorf("%s: %v, %v", name, ns, err)
		}
	}
}

// MEROKU_LIVE_DNS=example.app runs the lookup against the real registry.
func TestDelegationAtParentLive(t *testing.T) {
	zone := os.Getenv("MEROKU_LIVE_DNS")
	if zone == "" {
		t.Skip("set MEROKU_LIVE_DNS to a delegated domain")
	}
	ns, err := delegationAtParent(zone)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%s is delegated to %v", zone, ns)
	if len(ns) == 0 {
		t.Error("no delegation found")
	}
}
