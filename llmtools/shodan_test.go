package llmtools

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
)

// The shodan tool, against Shodan's API as it answered on 2026-12-12 (testdata/shodan). The two hosts' records are
// trimmed to the fields the tool reads, with their addresses, names and organizations replaced by documentation
// values: 192.0.2.10 has 15 services, and 198.51.100.20 is an old Apache with 372 CVEs, every one inferred.

const shodanTestKey = "test-shodan-key"

var (
	// shodanTestCredits is how many query credits the fake Shodan says the account has left
	shodanTestCredits int
	// shodanTestTrendsDelay is how long the fake Trends takes to answer, and the most searches it had at once
	shodanTestTrendsDelay      time.Duration
	shodanTestTrendsInFlight   atomic.Int32
	shodanTestTrendsMostAtOnce atomic.Int32
)

// useShodan serves Shodan's API, and a catalogue of exploited CVEs with one of the Apache host's in it. statuses
// answers the requests for a path with these statuses first, one each, before answering as Shodan would.
func useShodan(t *testing.T, statuses map[string][]int) *fakeInternet {
	t.Helper()
	previousKey := config.ShodanAPIKey
	config.ShodanAPIKey = shodanTestKey
	t.Cleanup(func() { config.ShodanAPIKey = previousKey })
	shodanTestCredits, shodanTestTrendsDelay = 99, 0
	shodanTestTrendsInFlight.Store(0)
	shodanTestTrendsMostAtOnce.Store(0)

	file := func(name string) http.HandlerFunc { return serveFile(t, "application/json", "shodan/"+name) }
	return useFakeInternet(t, map[string]http.HandlerFunc{
		"api.shodan.io": func(w http.ResponseWriter, r *http.Request) {
			if pending := statuses[r.URL.Path]; len(pending) > 0 {
				statuses[r.URL.Path] = pending[1:]
				w.WriteHeader(pending[0])
				_, _ = w.Write([]byte(`{"error": "Something went wrong."}`))
				return
			}
			minified := r.URL.Query().Get("minify") == "true"
			switch r.URL.Path {
			case "/shodan/host/192.0.2.10", "/shodan/host/93.184.216.34":
				file("host-many-services.json")(w, r)
			case "/shodan/host/198.51.100.20":
				if minified {
					file("host-old-apache-minified.json")(w, r)
				} else {
					file("host-old-apache.json")(w, r)
				}
			case "/shodan/host/count":
				switch r.URL.Query().Get("query") {
				case "port:6379 country:FI":
					file("count-redis-fi.json")(w, r)
				case "product:nginx country:FI":
					file("count-nginx-vuln-tag.json")(w, r)
				default:
					file("count-zero.json")(w, r)
				}
			case "/shodan/host/search/facets":
				file("facets.json")(w, r)
			case "/api-info":
				// What else Shodan says of the account, which must go nowhere
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"plan": "secret-plan", "monitored_ips": 4242, "query_credits": %d, "scan_credits": 100,
					"usage_limits": {"query_credits": 100, "scan_credits": 100, "monitored_ips": 16}}`, shodanTestCredits)
			default:
				w.WriteHeader(http.StatusNotFound)
				file("host-404.json")(w, r)
			}
		},
		"trends.shodan.io": func(w http.ResponseWriter, r *http.Request) {
			now := shodanTestTrendsInFlight.Add(1)
			defer shodanTestTrendsInFlight.Add(-1)
			if now > shodanTestTrendsMostAtOnce.Load() {
				shodanTestTrendsMostAtOnce.Store(now)
			}
			time.Sleep(shodanTestTrendsDelay)
			switch query := r.URL.Query().Get("query"); {
			case r.URL.Path != "/api/v1/search":
				w.WriteHeader(http.StatusNotFound)
			case query == "port:6379 country:FI":
				file("trends-redis-fi-org.json")(w, r)
			case query == "port:":
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"error": "Invalid search query"}`))
			default:
				serve("application/json", `{"total": 0, "matches": [], "facets": {}}`)(w, r)
			}
		},
		"www.cisa.gov": serve("application/json", `{"vulnerabilities":[{"cveID":"CVE-2021-40438"}]}`),
	})
}

func callShodan(t *testing.T, arguments string) string {
	t.Helper()
	return call(t, handleShodanToolCall, arguments)
}

func TestShodanHost(t *testing.T) {
	net := useShodan(t, nil)

	result := callShodan(t, `{"kind":"host","host":"192.0.2.10"}`)
	if !strings.HasPrefix(result, webfetch.UntrustedLabel+"\n") || !strings.HasSuffix(result, shodanCredit) {
		t.Errorf("the record isn't under the untrusted label, or doesn't end with Shodan's credit:\n%s", result)
	}
	assertContains(t, result, "**Shodan's record of 192.0.2.10**, last updated 2026-12-11",
		"Network: Example Research, ISP Example Networks, AS64500", "Location: Brisbane, Australia",
		"Host names: name0.example.org, name1.example.org, name2.example.org", "Tags: pqc",
		"Open ports (14): 53, 69, 80, 161, 443, 2082,",
		`- 443/tcp CloudFlare, seen 2026-12-11; HTTP 403 "403 Forbidden"; TLS host`,
		"from SSL.com SSL Intermediate CA ECC R2, expires 2026-12-21, TLSv1.2, TLSv1.3")
	// Versions a service refuses aren't shown as its own
	if strings.Contains(result, "-SSLv3") || strings.Contains(result, "TLSv1.1") {
		t.Errorf("the versions a service refuses are shown:\n%s", result)
	}
	if len(result) > 4096 {
		t.Errorf("a host's record takes %d bytes, more than later turns replay", len(result))
	}

	requests := net.Requests("api.shodan.io")
	if len(requests) != 1 || requests[0].URL.Path != "/shodan/host/192.0.2.10" ||
		requests[0].URL.Query().Get("key") != shodanTestKey || requests[0].Method != http.MethodGet {
		t.Errorf("Shodan was asked %v", requests)
	}
	// The record is kept for a while, rather than asked for again
	if again := callShodan(t, `{"kind":"host","host":"192.0.2.10"}`); again != result || len(net.Requests("api.shodan.io")) != 1 {
		t.Error("the record was asked for again rather than kept")
	}
}

// Shodan infers most CVEs from the version in a banner, so the result says how many it verified, and lists the
// verified first, then the likeliest to be exploited, marking the ones CISA has seen exploited
func TestShodanHostCVEs(t *testing.T) {
	useShodan(t, nil)

	result := callShodan(t, `{"kind":"host","host":"198.51.100.20"}`)
	assertContains(t, result, "### CVEs: 0 verified by Shodan, 372 inferred from the versions in banners",
		"may be a false positive", "- CVE-2021-40438, inferred, CVSS 9.0, EPSS 0.99999, in CISA's catalogue",
		"- CVE-2012-1823, inferred", "And 362 more. Ask software_info with kind advisory",
		`- 25/tcp (smtp), seen`, `banner "220 host1.example.org ESMTP unknown"`, `HTTP 200 "Example Society"`)
	if strings.Index(result, "CVE-2021-40438") > strings.Index(result, "CVE-2012-1823") ||
		strings.Index(result, "CVE-2012-1823") > strings.Index(result, "CVE-2020-11022") {
		t.Errorf("the CVEs aren't the likeliest to be exploited first:\n%s", result)
	}
	if strings.Count(result, "\n- CVE-") != maxShodanCVEs {
		t.Errorf("%d CVEs are listed, not %d", strings.Count(result, "\n- CVE-"), maxShodanCVEs)
	}
	if len(result) > 4096 {
		t.Errorf("a host's record takes %d bytes, more than later turns replay", len(result))
	}
}

// A host's record that's too large is read again shortened, without its services
func TestShodanHostTooLarge(t *testing.T) {
	net := useShodan(t, nil)
	previous := maxShodanHostBytes
	maxShodanHostBytes = 20000
	t.Cleanup(func() { maxShodanHostBytes = previous })

	result := callShodan(t, `{"kind":"host","host":"198.51.100.20"}`)
	assertContains(t, result, "too large to read, so this is its summary", "Open ports (6): 21, 25, 80, 110, 443, 587",
		"372 inferred")
	if strings.Contains(result, "### Services") {
		t.Errorf("a shortened record has services:\n%s", result)
	}
	requests := net.Requests("api.shodan.io")
	if len(requests) != 2 || requests[0].URL.Query().Get("minify") != "" || requests[1].URL.Query().Get("minify") != "true" {
		t.Errorf("Shodan was asked %v", requests)
	}
}

// A name is looked up by its address, which the result says
func TestShodanHostByName(t *testing.T) {
	useFakeDNS(t)
	net := useShodan(t, nil)

	result := callShodan(t, `{"kind":"host","host":"www.example.com."}`)
	if !strings.HasPrefix(result, webfetch.UntrustedLabel+"\nwww.example.com resolves to 93.184.216.34.\n**Shodan's record of") {
		t.Errorf("the name's address isn't said first, under the label:\n%s", result)
	}
	if requests := net.Requests("api.shodan.io"); len(requests) != 1 || requests[0].URL.Path != "/shodan/host/93.184.216.34" {
		t.Errorf("Shodan was asked %v", requests)
	}

	assertContains(t, callShodan(t, `{"kind":"host","host":"nosuch.example.com"}`), "nosuch.example.com doesn't exist")
	assertContains(t, callShodan(t, `{"kind":"host","host":"printer.local"}`), "isn't a public host name")
	for _, address := range []string{"10.0.0.1", "192.168.1.1", "::1", "fe80::1", "127.0.0.1"} {
		assertContains(t, callShodan(t, `{"kind":"host","host":"`+address+`"}`), "isn't a public address")
	}
	if requests := net.Requests("api.shodan.io"); len(requests) != 1 {
		t.Errorf("Shodan was asked about names and addresses that aren't public: %v", requests)
	}
}

// An address goes only to Shodan, which answers from its own records and never contacts the host, so it's looked
// up even when the turn hasn't seen it. A name is resolved first, which reaches its DNS, so an unseen one isn't.
func TestShodanLooksUpUnseenAddresses(t *testing.T) {
	net := useShodan(t, nil)

	result, err := handleShodanToolCall(restrictedTurn(), `{"kind":"host","host":"198.51.100.20"}`)
	if err != nil || !strings.Contains(result, "**Shodan's record of 198.51.100.20**") {
		t.Errorf("an unseen address was refused: %q, %v", result, err)
	}
	result, err = handleShodanToolCall(restrictedTurn(), `{"kind":"host","host":"unseen.example.org"}`)
	if err != nil || result != webfetch.DeniedNameMessage {
		t.Errorf("an unseen name was looked up: %q, %v", result, err)
	}
	if len(net.Requests("api.shodan.io")) != 1 {
		t.Errorf("Shodan was asked %v", net.Requests("api.shodan.io"))
	}
}

func TestShodanHostNotFound(t *testing.T) {
	useShodan(t, nil)
	assertContains(t, callShodan(t, `{"kind":"host","host":"203.0.113.5"}`), "Shodan has no record of 203.0.113.5")
	if _, err := handleShodanToolCall(context.Background(), `{"kind":"host"}`); err == nil {
		t.Error("a host lookup without a host gave no error")
	}
	if _, err := handleShodanToolCall(context.Background(), `{"kind":"scan","host":"203.0.113.5"}`); err == nil {
		t.Error("an unknown kind gave no error")
	}
}

func TestShodanCount(t *testing.T) {
	net := useShodan(t, nil)

	result := callShodan(t, `{"kind":"count","query":"port:6379 country:FI"}`)
	if !strings.HasPrefix(result, webfetch.UntrustedLabel+"\n") || !strings.HasSuffix(result, shodanCredit) {
		t.Errorf("the count isn't under the untrusted label, or doesn't end with Shodan's credit:\n%s", result)
	}
	assertContains(t, result, `**Hosts in Shodan's records matching "port:6379 country:FI": 2060**`,
		"### By country\n- FI: 2060", "### By org\n- Hetzner Online GmbH: 1530\n- ELISA: 156", "### By product\n")

	counts := net.Requests("api.shodan.io")
	var asked []string
	for _, r := range counts {
		if r.URL.Path == "/shodan/host/count" {
			asked = append(asked, r.URL.Query().Get("query")+" | "+r.URL.Query().Get("facets"))
		}
	}
	if len(asked) != 1 || asked[0] != "port:6379 country:FI | country,org,product" {
		t.Errorf("Shodan was asked to count %q", asked)
	}
	// The same count again is kept, and so is the list of facets
	callShodan(t, `{"kind":"count","query":"port:6379 country:FI"}`)
	if len(net.Requests("api.shodan.io")) != len(counts) {
		t.Errorf("the same count was asked for again: %v", net.Requests("api.shodan.io"))
	}

	// Shodan answers a malformed query with no hosts rather than an error
	assertContains(t, callShodan(t, `{"kind":"count","query":"port:notanumber"}`), `No hosts in Shodan's records match "port:notanumber"`,
		"check its syntax")
}

func TestShodanCountFacets(t *testing.T) {
	net := useShodan(t, nil)

	result := callShodan(t, `{"kind":"count","query":"product:nginx country:FI","facets":"vuln:5, tag:5"}`)
	assertContains(t, result, "### By vuln\n- CVE-2025-23419: 110271\n- CVE-2023-44487: 108031", "### By tag\n- eol-product: 139796")

	callShodan(t, `{"kind":"count","query":"product:nginx country:FI","facets":"org:50"}`)
	requests := net.Requests("api.shodan.io")
	if facets := requests[len(requests)-1].URL.Query().Get("facets"); facets != "org:10" {
		t.Errorf("a facet's count wasn't held to %d: asked for %q", maxShodanFacetValues, facets)
	}

	// Shodan drops a facet it doesn't know without a word, so the tool says so instead
	for arguments, want := range map[string]string{
		`{"kind":"count","query":"nginx","facets":"nosuch"}`:              `no Shodan facet is called "nosuch"`,
		`{"kind":"count","query":"nginx","facets":"country,org,port,os"}`: "at most 3 facets",
		`{"kind":"count","query":"nginx","facets":"org:many"}`:            "whole number",
		`{"kind":"count"}`: "query is required",
	} {
		if _, err := handleShodanToolCall(context.Background(), arguments); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s gave %v, want an error saying %q", arguments, err, want)
		}
	}
}

// Shodan's key goes in the URL, so the tool adds it beneath the tracing layer: Shodan gets it, and nothing else
// does, the log and the results and errors the model sees included
func TestShodanKeyStaysWithShodan(t *testing.T) {
	var logged bytes.Buffer
	previousLogger, previousLevel := log.Logger, zerolog.GlobalLevel()
	log.Logger = zerolog.New(&logged)
	zerolog.SetGlobalLevel(zerolog.DebugLevel)
	t.Cleanup(func() {
		log.Logger = previousLogger
		zerolog.SetGlobalLevel(previousLevel)
	})
	net := useShodan(t, map[string][]int{"/shodan/host/203.0.113.9": {http.StatusInternalServerError}})

	results := callShodan(t, `{"kind":"host","host":"198.51.100.20"}`) + callShodan(t, `{"kind":"count","query":"port:6379 country:FI"}`)
	_, failure := handleShodanToolCall(context.Background(), `{"kind":"host","host":"203.0.113.9"}`)
	if failure == nil {
		t.Fatal("a request Shodan failed gave no error")
	}

	for _, r := range net.Requests("api.shodan.io") {
		if r.URL.Query().Get("key") != shodanTestKey {
			t.Errorf("Shodan was asked without the key: %s", r.URL)
		}
	}
	if kev := net.Requests("www.cisa.gov"); len(kev) == 0 || strings.Contains(kev[0].URL.String(), shodanTestKey) {
		t.Errorf("the catalogue of exploited CVEs was asked %v", kev)
	}
	for what, text := range map[string]string{"the results": results, "the error": failure.Error(), "the log": logged.String()} {
		if strings.Contains(text, shodanTestKey) {
			t.Errorf("%s hold the key:\n%s", what, text)
		}
	}
	if !strings.Contains(logged.String(), "/shodan/host/203.0.113.9") {
		t.Errorf("the failed request wasn't logged, so the log was never checked:\n%s", logged.String())
	}
}

// The tool only queries. Whatever is asked of its client, nothing about the account's own monitoring, alerts, scans
// or anything else is sent, and nothing goes anywhere but Shodan's API.
func TestShodanClientSendsOnlyTheToolsRequests(t *testing.T) {
	net := useShodan(t, nil)
	for _, request := range []struct{ method, url string }{
		{http.MethodGet, "https://api.shodan.io/shodan/alert/info"},
		{http.MethodGet, "https://api.shodan.io/notifier"},
		{http.MethodPost, "https://api.shodan.io/shodan/scan"},
		{http.MethodGet, "https://api.shodan.io/account/profile"},
		{http.MethodGet, "https://api.shodan.io/shodan/host/search?query=nginx"},
		{http.MethodGet, "https://api.shodan.io/dns/domain/example.org"},
		{http.MethodDelete, "https://api.shodan.io/shodan/host/192.0.2.10"},
		{http.MethodGet, "http://api.shodan.io/shodan/host/192.0.2.10"},
		{http.MethodGet, "https://example.org/shodan/host/192.0.2.10"},
		{http.MethodGet, "https://api.shodan.io/shodan/host/not-an-address"},
		{http.MethodPost, "https://api.shodan.io/api-info"},
		{http.MethodGet, "https://trends.shodan.io/api/v1/search/facets"},
		{http.MethodGet, "https://trends.shodan.io/"},
	} {
		req, err := http.NewRequest(request.method, request.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		if resp, err := shodanClient.Do(req); err == nil {
			resp.Body.Close()
			t.Errorf("%s %s was sent", request.method, request.url)
		} else if strings.Contains(err.Error(), shodanTestKey) {
			t.Errorf("refusing %s %s showed the key: %v", request.method, request.url, err)
		}
	}
	if len(net.Requests("api.shodan.io")) != 0 || len(net.Requests("trends.shodan.io")) != 0 || len(net.Requests("example.org")) != 0 {
		t.Errorf("requests the tool doesn't make reached the network: %v", net.Requests("api.shodan.io"))
	}
}

// Asked too often, Shodan answers 429, and the tool asks once more
func TestShodanAsksAgainWhenAskedTooOften(t *testing.T) {
	net := useShodan(t, map[string][]int{
		"/shodan/host/192.0.2.10":    {http.StatusTooManyRequests},
		"/shodan/host/198.51.100.20": {http.StatusTooManyRequests, http.StatusTooManyRequests},
	})

	assertContains(t, callShodan(t, `{"kind":"host","host":"192.0.2.10"}`), "**Shodan's record of 192.0.2.10**")
	if _, err := handleShodanToolCall(context.Background(), `{"kind":"host","host":"198.51.100.20"}`); err == nil ||
		!strings.Contains(err.Error(), "429") {
		t.Errorf("asked too often twice gave %v", err)
	}
	if n := len(net.Requests("api.shodan.io")); n != 4 {
		t.Errorf("Shodan was asked %d times, not twice for each host", n)
	}
}

// Requests to Shodan leave at most one a second, as Shodan asks, however many calls there are at once
func TestShodanSpacesItsRequests(t *testing.T) {
	useShodan(t, nil)
	shodanInterval = 100 * time.Millisecond

	start := time.Now()
	done := make(chan struct{})
	for _, address := range []string{"192.0.2.10", "198.51.100.20", "203.0.113.5"} {
		go func() {
			defer func() { done <- struct{}{} }()
			_, _ = handleShodanToolCall(context.Background(), `{"kind":"host","host":"`+address+`"}`)
		}()
	}
	for range 3 {
		<-done
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Errorf("3 requests left within %v, less than 2 intervals of %v", elapsed, shodanInterval)
	}
}

// useShodanNow sets the time now, which says whether Trends' latest month is over
func useShodanNow(t *testing.T, now time.Time) {
	previous := shodanNow
	shodanNow = func() time.Time { return now }
	t.Cleanup(func() { shodanNow = previous })
}

func TestShodanTrends(t *testing.T) {
	net := useShodan(t, nil)
	useShodanNow(t, time.Date(2026, 12, 12, 1, 0, 0, 0, time.UTC))

	result := callShodan(t, `{"kind":"trends","query":"port:6379 country:FI","facets":"org"}`)
	if !strings.HasPrefix(result, webfetch.UntrustedLabel+"\n") || !strings.HasSuffix(result, shodanCredit) {
		t.Errorf("the trend isn't under the untrusted label, or doesn't end with Shodan's credit:\n%s", result)
	}
	assertContains(t, result,
		`**Hosts in Shodan's records matching "port:6379 country:FI", month by month** (Shodan's Trends, 2017-06 to 2026-12)`,
		"- 2017: 53 (46–65), from 7 months\n", "- 2025: 3525 (2827–4795)\n", ", from 11 months\n",
		"### The last 12 months\n- 2026-01: ", "- 2026-12: 1521, so far: the month isn't over\n",
		"### By org in 2026-11, with 2025-11 for comparison\n- Hetzner Online GmbH: 1808 (3885 a year earlier)\n"+
			"- Elisa Oyj: 164 (248 a year earlier)")
	if len(result) > 4096 {
		t.Errorf("a trend takes %d bytes, more than later turns replay", len(result))
	}

	searches := net.Requests("trends.shodan.io")
	if len(searches) != 1 || searches[0].URL.Query().Get("query") != "port:6379 country:FI" ||
		searches[0].URL.Query().Get("facets") != "org" || searches[0].URL.Query().Get("key") != shodanTestKey {
		t.Errorf("Trends was asked %v", searches)
	}
	// The credits left are read before a search, and the same search again is kept, which spends nothing
	callShodan(t, `{"kind":"trends","query":"port:6379 country:FI","facets":"org"}`)
	if len(net.Requests("trends.shodan.io")) != 1 || len(shodanRequestsFor(net, "/api-info")) != 1 {
		t.Errorf("the same search was made again, or the credits read again: %v", net.Requests("api.shodan.io"))
	}

	// A search spends a credit, so the next one reads the credits left again
	assertContains(t, callShodan(t, `{"kind":"trends","query":"port:31337 country:AQ"}`),
		`No hosts in Shodan's Trends have ever matched "port:31337 country:AQ"`)
	if n := len(shodanRequestsFor(net, "/api-info")); n != 2 {
		t.Errorf("the credits left were read %d times for 2 searches", n)
	}

	for arguments, want := range map[string]string{
		`{"kind":"trends","query":"nginx","facets":"org,country"}`: "one facet",
		`{"kind":"trends","query":"nginx","facets":"nosuch"}`:      `no Shodan facet is called "nosuch"`,
		`{"kind":"trends","query":"port:"}`:                        "refused by Shodan, which said: {\"error\": \"Invalid search query\"}",
		`{"kind":"trends"}`:                                        "query is required",
	} {
		if _, err := handleShodanToolCall(context.Background(), arguments); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s gave %v, want an error saying %q", arguments, err, want)
		}
	}
}

// shodanRequestsFor are the requests made of a path of Shodan's API
func shodanRequestsFor(net *fakeInternet, path string) []*http.Request {
	var requests []*http.Request
	for _, r := range net.Requests("api.shodan.io") {
		if r.URL.Path == path {
			requests = append(requests, r)
		}
	}
	return requests
}

// A Trends search spends one of the account's monthly query credits, and the last shodanCreditReserve are left for
// other uses
func TestShodanTrendsKeepsTheReserve(t *testing.T) {
	net := useShodan(t, nil)
	shodanTestCredits = shodanCreditReserve

	assertContains(t, callShodan(t, `{"kind":"trends","query":"port:6379 country:FI"}`),
		"the bot's monthly allowance of Shodan searches is used up until it renews", "(kind count)")
	if len(net.Requests("trends.shodan.io")) != 0 {
		t.Errorf("Trends was searched with only the reserve left: %v", net.Requests("trends.shodan.io"))
	}

	shodanTestCredits = shodanCreditReserve + 1
	shodanCredits.clear()
	assertContains(t, callShodan(t, `{"kind":"trends","query":"port:6379 country:FI"}`), "month by month")
	if len(net.Requests("trends.shodan.io")) != 1 {
		t.Errorf("Trends wasn't searched with a credit to spend")
	}
}

// Only the number of query credits is read of what Shodan says of the account: its plan, its monitoring and the rest
// reach neither the model nor the log
func TestShodanTrendsTellsNothingOfTheAccount(t *testing.T) {
	var logged bytes.Buffer
	previousLogger := log.Logger
	log.Logger = zerolog.New(&logged).Level(zerolog.DebugLevel)
	t.Cleanup(func() { log.Logger = previousLogger })
	useShodan(t, nil)

	results := callShodan(t, `{"kind":"trends","query":"port:6379 country:FI","facets":"org"}`)
	shodanTestCredits = 1
	shodanCredits.clear()
	results += callShodan(t, `{"kind":"trends","query":"port:22 country:FI"}`)
	for what, text := range map[string]string{"the results": results, "the log": logged.String()} {
		if strings.Contains(text, "secret-plan") || strings.Contains(text, "4242") || strings.Contains(text, "credits\":") {
			t.Errorf("%s tell of the account:\n%s", what, text)
		}
	}
}

// Shodan allows one Trends search at a time for each key
func TestShodanTrendsSearchesOneAtATime(t *testing.T) {
	useShodan(t, nil)
	shodanTestTrendsDelay = 50 * time.Millisecond

	done := make(chan struct{})
	for _, query := range []string{"port:6379 country:FI", "port:22 country:FI", "port:3389 country:FI"} {
		go func() {
			defer func() { done <- struct{}{} }()
			_, _ = handleShodanToolCall(context.Background(), `{"kind":"trends","query":"`+query+`"}`)
		}()
	}
	for range 3 {
		<-done
	}
	if most := shodanTestTrendsMostAtOnce.Load(); most != 1 {
		t.Errorf("%d Trends searches ran at once", most)
	}
}
