package llmtools

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Scrin/siikabot/webfetch"
)

// The WHOIS tool, against the registries' and RIPEstat's answers captured on 2026-12-11 (testdata/rdap), with
// IANA's bootstrap files trimmed to the registries the tests ask

// rdapServers serves the captured answers by host and path, and a 404 for anything else
func rdapServers(t *testing.T, ripestatDown bool) map[string]http.HandlerFunc {
	file := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			body, err := os.ReadFile("testdata/rdap/" + name)
			if err != nil {
				t.Fatal(err)
			}
			w.Header().Set("Content-Type", "application/rdap+json")
			_, _ = w.Write(body)
		}
	}
	byPath := func(files map[string]string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			name, ok := files[r.URL.Path]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"errorCode":404,"title":"Not Found"}`))
				return
			}
			file(name)(w, r)
		}
	}
	ripestat := byPath(map[string]string{
		"/data/prefix-overview/data.json": "ripestat-prefix-overview.json",
		"/data/rpki-validation/data.json": "ripestat-rpki-validation.json",
		"/data/routing-status/data.json":  "ripestat-routing-status.json",
		"/data/as-overview/data.json":     "ripestat-as-overview.json",
	})
	if ripestatDown {
		ripestat = status(http.StatusServiceUnavailable)
	}
	return map[string]http.HandlerFunc{
		"data.iana.org": byPath(map[string]string{
			"/rdap/dns.json": "bootstrap-dns.json", "/rdap/ipv4.json": "bootstrap-ipv4.json", "/rdap/asn.json": "bootstrap-asn.json",
		}),
		"rdap.verisign.com":    byPath(map[string]string{"/com/v1/domain/github.com": "registry-github.com.json"}),
		"rdap.markmonitor.com": byPath(map[string]string{"/rdap/domain/GITHUB.COM": "registrar-github.com.json"}),
		"rdap.fi":              byPath(map[string]string{"/rdap/rdap/domain/yle.fi": "registry-yle.fi.json"}),
		"rdap.apnic.net":       byPath(map[string]string{"/ip/1.1.1.1": "apnic-1.1.1.1.json"}),
		"rdap.arin.net":        byPath(map[string]string{"/registry/autnum/13335": "arin-AS13335.json"}),
		"stat.ripe.net":        ripestat,
	}
}

// A domain's record comes from its registry, with the registrar's record, which the registry links to, for the
// details the registry doesn't keep
func TestWhoisDomain(t *testing.T) {
	net := useFakeInternet(t, rdapServers(t, false))

	result := call(t, handleWhoisToolCall, `{"query":"www.GitHub.com."}`)
	if !strings.HasPrefix(result, webfetch.UntrustedLabel) {
		t.Errorf("the record isn't under the untrusted label:\n%s", result)
	}
	assertContains(t, result, "**RDAP record of github.com**", "(www.github.com is under github.com, the registered domain)",
		"Registrar: MarkMonitor Inc.", "Registrant: not public",
		"Status: client delete prohibited, client transfer prohibited, client update prohibited",
		"Registered 2007-10-09 | Expires 2028-10-09 | Changed 2026-09-07",
		"Nameservers: dns1.p08.nsone.net, dns2.p08.nsone.net", "DNSSEC: not signed",
		"Abuse contact: abusecomplaints@markmonitor.com")
	if len(net.Requests("rdap.markmonitor.com")) != 1 {
		t.Error("the registrar's record wasn't read")
	}

	assertContains(t, call(t, handleWhoisToolCall, `{"query":"yle.fi"}`), "Registrant: Yleisradio Oy", "Registered 1991-01-01",
		"Expires 2027-08-31")
	assertContains(t, call(t, handleWhoisToolCall, `{"query":"no-such-name-here.com"}`), "no-such-name-here.com isn't registered")
	assertContains(t, call(t, handleWhoisToolCall, `{"query":"co.uk"}`), "isn't a domain anyone can register")
	// IANA's bootstrap files are read once, not for each lookup
	if n := len(net.Requests("data.iana.org")); n != 1 {
		t.Errorf("IANA was asked %d times", n)
	}
}

// An address gets its network and holder from its regional registry, and how it's routed from RIPEstat
func TestWhoisAddress(t *testing.T) {
	useFakeInternet(t, rdapServers(t, false))

	result := call(t, handleWhoisToolCall, `{"query":"1.1.1.1"}`)
	if !strings.HasPrefix(result, webfetch.UntrustedLabel) {
		t.Errorf("the record isn't under the untrusted label:\n%s", result)
	}
	assertContains(t, result, "**RDAP record of 1.1.1.1**", "Network: 1.1.1.0/24 (APNIC-LABS), assigned portable",
		"Holder: APNIC Research and Development <helpdesk@apnic.net>", "Country: AU", "Registered: 2011-08-10",
		"Abuse contact: IRT-APNICRANDNET-AU <helpdesk@apnic.net>",
		"Routing: 1.1.1.0/24 is announced by AS13335 (CLOUDFLARENET - Cloudflare, Inc.), RPKI valid",
		"Seen by 324 of RIPE's 325 route collectors' peers, first seen 2001-11-14 from AS19855")

	assertContains(t, call(t, handleWhoisToolCall, `{"query":"10.1.2.3"}`), "isn't a public address")
}

func TestWhoisASNumber(t *testing.T) {
	useFakeInternet(t, rdapServers(t, false))

	for _, query := range []string{"AS13335", "as13335", "13335"} {
		assertContains(t, call(t, handleWhoisToolCall, `{"query":"`+query+`"}`), "**RDAP record of AS13335**",
			"Name: CLOUDFLARENET", "Holder: Cloudflare, Inc.", "Abuse contact: Cloudflare, Inc. <abuse@cloudflare.com>",
			"Routing: announced on the Internet")
	}
}

// RIPEstat is an extra: when it's down, the registry's record is still given, and says so
func TestWhoisWithoutRIPEstat(t *testing.T) {
	useFakeInternet(t, rdapServers(t, true))

	assertContains(t, call(t, handleWhoisToolCall, `{"query":"1.1.1.1"}`), "Network: 1.1.1.0/24", "Routing: RIPEstat couldn't be asked.")
	assertContains(t, call(t, handleWhoisToolCall, `{"query":"AS13335"}`), "Name: CLOUDFLARENET", "Routing: RIPEstat couldn't be asked.")
}
