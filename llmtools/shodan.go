package llmtools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/testhooks"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/miekg/dns"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// ShodanToolDefinition looks up what Shodan's scans have seen on a host, and counts the hosts that match a search,
// now and month by month. It only queries: it never reads or changes the Shodan account's own monitoring, alerts or scans, and its client
// refuses every request but the tool's own (shodanKey). Banners, titles and certificate names are written by
// whoever runs a host, so its results are untrusted.
var ShodanToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "shodan",
		Description: "Shodan's records of the internet, from its own scans. Kinds: host: what Shodan has seen on an IP " +
			"address or host name: open ports and services with products and versions, certificates, its network, and " +
			"known CVEs. count: how many hosts match a Shodan search query, such as port:6379 country:FI or " +
			"vuln:CVE-2021-41773, with the top values of facets such as country, org, product, vuln or tag. trends: " +
			"how many hosts matched a query each month since 2017, with one facet's top values; it spends the bot's " +
			"monthly allowance of searches, so use it only to see change over time.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": {"type": "string", "enum": ["host", "count", "trends"]},
				"host": {"type": "string", "description": "host: an IP address or host name"},
				"query": {"type": "string", "description": "count and trends: a query in Shodan's search syntax"},
				"facets": {"type": "string", "description": "count: up to 3, such as country,org:10 (default country,org,product). trends: one"}
			},
			"required": ["kind"]
		}`),
	},
	Handler:          handleShodanToolCall,
	ValidityDuration: time.Hour,
}

// The kinds of the shodan tool
const (
	shodanKindHost   = "host"
	shodanKindCount  = "count"
	shodanKindTrends = "trends"
)

var shodanKinds = []string{shodanKindHost, shodanKindCount, shodanKindTrends}

const (
	shodanAPI       = "https://api.shodan.io"
	shodanTrendsAPI = "https://trends.shodan.io/api/v1/search"
	// shodanCreditReserve is how many of the account's monthly query credits the bot leaves for other uses: a
	// Trends search that isn't kept spends one, and isn't made once only this many are left
	shodanCreditReserve = 20
	// maxShodanTrendsBytes is the most of a Trends answer read: it has a facet's every value for every month, 177 KB
	// for Finland's Redis servers by organization
	maxShodanTrendsBytes  int64 = 8 << 20
	maxShodanTrendsValues       = 5
	// shodanCredit credits Shodan, as its terms ask of the data an integration shows
	shodanCredit = "Source: Shodan (shodan.io)."
	// shodanDefaultFacets are the facets a count gives when it asks for none
	shodanDefaultFacets  = "country,org,product"
	maxShodanFacets      = 3
	maxShodanFacetValues = 10
	// maxShodanCVEs is how many of a host's CVEs its result lists
	maxShodanCVEs = 10
	// maxShodanResultBytes keeps a host's result under the 4 KB that later turns replay whole
	maxShodanResultBytes = 4000
	maxShodanListed      = 5
	maxShodanPorts       = 40
	maxShodanBannerRunes = 100
	maxShodanTitleRunes  = 80
	shodanCacheTTL       = time.Hour
	shodanFacetListTTL   = 24 * time.Hour
	shodanTrendsTTL      = 24 * time.Hour
	shodanCreditsTTL     = time.Minute
	maxShodanCacheSize   = 200
)

var (
	// maxShodanHostBytes is the most of a host's record read. A record holds each service's HTML and each CVE's
	// references: 317 KB for 15 services, 1.4 MB for 6 services with 372 CVEs. A larger one is read again shortened.
	maxShodanHostBytes int64 = 16 << 20
	// shodanInterval spaces the requests to Shodan, which asks its plans for at most one a second
	shodanInterval = time.Second
	// shodanRetryWait is how long the tool waits before asking again after Shodan says it's asked too often
	shodanRetryWait = time.Second
)

// shodanBase is the transport the tool's requests leave by: the internet's, or a test's stand-in for it
var shodanBase = testhooks.Transport(http.DefaultTransport)

// shodanClient sends the tool's requests to Shodan. Shodan takes the key only in the URL, so shodanKey adds it
// beneath the tracing layer: the URL that is traced, that fetch logs, and that an error shows the model never holds
// it.
var shodanClient = &http.Client{
	Timeout:   toolHTTPTimeout,
	Transport: otelhttp.NewTransport(shodanKey{}),
	// Shodan's API doesn't redirect, so a redirect is answered as it is, never followed
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// shodanTrendsClient is shodanClient with more time, for Trends, which took 7 seconds for a search it hadn't kept
var shodanTrendsClient = &http.Client{
	Timeout:       30 * time.Second,
	Transport:     shodanClient.Transport,
	CheckRedirect: shodanClient.CheckRedirect,
}

// shodanKey adds the account's key to the tool's requests, and refuses every other request without sending it. The
// tool only queries, and whatever the code or the model asks for, the key never reaches the account's monitoring,
// alerts, scans or anything else.
type shodanKey struct{}

func (shodanKey) RoundTrip(req *http.Request) (*http.Response, error) {
	if !shodanAllows(req) {
		log.Error().Ctx(req.Context()).Str("method", req.Method).Str("host", req.URL.Host).Str("path", req.URL.Path).
			Msg("Refused a request the shodan tool doesn't make")
		return nil, fmt.Errorf("the shodan tool doesn't send %s %s%s", req.Method, req.URL.Host, req.URL.Path)
	}
	if err := waitForShodan(req.Context()); err != nil {
		return nil, err
	}
	keyed := req.Clone(req.Context())
	query := keyed.URL.Query()
	query.Set("key", config.ShodanAPIKey)
	keyed.URL.RawQuery = query.Encode()
	return shodanBase.RoundTrip(keyed)
}

// shodanAllows reports whether a request is one the tool makes: a GET of a host's record, a count, the list of
// facets, a Trends search, or the account's query credits, for the reserve
func shodanAllows(req *http.Request) bool {
	if req.Method != http.MethodGet || req.URL.Scheme != "https" {
		return false
	}
	switch req.URL.Host {
	case "trends.shodan.io":
		return req.URL.Path == "/api/v1/search"
	case "api.shodan.io":
	default:
		return false
	}
	switch req.URL.Path {
	case "/shodan/host/count", "/shodan/host/search/facets", "/api-info":
		return true
	}
	address, ok := strings.CutPrefix(req.URL.Path, "/shodan/host/")
	if !ok {
		return false
	}
	_, err := netip.ParseAddr(address)
	return err == nil
}

// shodanLimiter spaces the tool's requests to Shodan: next is when the next one may leave
var shodanLimiter struct {
	sync.Mutex
	next time.Time
}

// waitForShodan waits until a request may leave, keeping the requests shodanInterval apart
func waitForShodan(ctx context.Context) error {
	shodanLimiter.Lock()
	now := time.Now()
	at := now
	if shodanLimiter.next.After(now) {
		at = shodanLimiter.next
	}
	shodanLimiter.next = at.Add(shodanInterval)
	shodanLimiter.Unlock()

	wait := at.Sub(now)
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// shodanCache keeps answers for a while, at most maxShodanCacheSize of them, dropping the oldest first
type shodanCache[V any] struct {
	sync.Mutex
	ttl     time.Duration
	entries map[string]shodanCacheEntry[V]
}

type shodanCacheEntry[V any] struct {
	value V
	at    time.Time
}

func (c *shodanCache[V]) get(key string) (V, bool) {
	c.Lock()
	defer c.Unlock()
	entry, ok := c.entries[key]
	if !ok || time.Since(entry.at) > c.ttl {
		var zero V
		return zero, false
	}
	return entry.value, true
}

func (c *shodanCache[V]) put(key string, value V) {
	c.Lock()
	defer c.Unlock()
	if c.entries == nil {
		c.entries = map[string]shodanCacheEntry[V]{}
	}
	if _, ok := c.entries[key]; !ok && len(c.entries) >= maxShodanCacheSize {
		oldest, oldestAt := "", time.Time{}
		for k, entry := range c.entries {
			if oldest == "" || entry.at.Before(oldestAt) {
				oldest, oldestAt = k, entry.at
			}
		}
		delete(c.entries, oldest)
	}
	c.entries[key] = shodanCacheEntry[V]{value: value, at: time.Now()}
}

func (c *shodanCache[V]) clear() {
	c.Lock()
	defer c.Unlock()
	c.entries = nil
}

var (
	// shodanHosts holds hosts' results, by address
	shodanHosts = &shodanCache[string]{ttl: shodanCacheTTL}
	// shodanCounts holds counts' results, by query and facets
	shodanCounts = &shodanCache[string]{ttl: shodanCacheTTL}
	// shodanFacetNames holds the names of Shodan's facets, under one key
	shodanFacetNames = &shodanCache[[]string]{ttl: shodanFacetListTTL}
	// shodanTrendsResults holds Trends' results, by query and facet
	shodanTrendsResults = &shodanCache[string]{ttl: shodanTrendsTTL}
	// shodanCredits holds the account's query credits left, under one key
	shodanCredits = &shodanCache[int]{ttl: shodanCreditsTTL}
)

// shodanTrendsMu lets one Trends search run at a time, as Shodan allows for each key
var shodanTrendsMu sync.Mutex

// shodanNow is the time now, which tests set
var shodanNow = time.Now

type shodanArgs struct {
	Kind   string `json:"kind"`
	Host   string `json:"host"`
	Query  string `json:"query"`
	Facets string `json:"facets"`
}

func init() {
	for _, kind := range shodanKinds {
		metrics.InitializeShodanKind(kind)
	}
}

func handleShodanToolCall(ctx context.Context, arguments string) (string, error) {
	var args shodanArgs

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received shodan tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse shodan tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	if !slices.Contains(shodanKinds, kind) {
		return "", fmt.Errorf("unknown kind %q: use host or count", args.Kind)
	}
	trace.SpanFromContext(ctx).SetAttributes(attribute.String("siikabot.shodan.kind", kind))

	var result string
	var err error
	switch kind {
	case shodanKindHost:
		result, err = shodanHost(ctx, args.Host)
	case shodanKindCount:
		result, err = shodanCount(ctx, args.Query, args.Facets)
	case shodanKindTrends:
		result, err = shodanTrends(ctx, args.Query, args.Facets)
	}
	metrics.RecordShodan(kind, err == nil)
	return result, err
}

// shodanGet asks Shodan's API for a path and decodes its JSON answer into v. Told it's asked too often, it waits and
// asks once more.
func shodanGet(ctx context.Context, path string, params url.Values, maxBytes int64, v any) error {
	return shodanGetFrom(ctx, shodanClient, shodanAPI+path, params, maxBytes, v)
}

// shodanGetFrom is shodanGet for any of Shodan's URLs the tool asks, with a client of its choosing
func shodanGetFrom(ctx context.Context, client *http.Client, u string, params url.Values, maxBytes int64, v any) error {
	if len(params) > 0 {
		u += "?" + params.Encode()
	}
	options := fetchOptions{Client: client, MaxBytes: maxBytes}
	err := getJSON(ctx, u, options, v)
	if statusCode(err) == http.StatusTooManyRequests {
		log.Info().Ctx(ctx).Str("url", u).Msg("Shodan asked the tool to slow down, so it asks once more")
		timer := time.NewTimer(shodanRetryWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		err = getJSON(ctx, u, options, v)
	}
	return err
}

// shodanHostData is a host's record as Shodan gives it, with the fields the tool reads
type shodanHostData struct {
	IPStr       string          `json:"ip_str"`
	Org         string          `json:"org"`
	ISP         string          `json:"isp"`
	ASN         string          `json:"asn"`
	Hostnames   []string        `json:"hostnames"`
	Domains     []string        `json:"domains"`
	CountryName string          `json:"country_name"`
	City        string          `json:"city"`
	OS          string          `json:"os"`
	Tags        []string        `json:"tags"`
	Ports       []int           `json:"ports"`
	Vulns       []string        `json:"vulns"`
	LastUpdate  string          `json:"last_update"`
	Data        []shodanService `json:"data"`
}

// shodanService is one service Shodan has seen on a host: its banner, and what Shodan made of it
type shodanService struct {
	Port      int    `json:"port"`
	Transport string `json:"transport"`
	Product   string `json:"product"`
	Version   string `json:"version"`
	Timestamp string `json:"timestamp"`
	Banner    string `json:"data"`
	Shodan    struct {
		Module string `json:"module"`
	} `json:"_shodan"`
	HTTP *struct {
		Status int    `json:"status"`
		Title  string `json:"title"`
	} `json:"http"`
	SSL *struct {
		Cert struct {
			Subject map[string]any `json:"subject"`
			Issuer  map[string]any `json:"issuer"`
			Expires string         `json:"expires"`
			Expired bool           `json:"expired"`
		} `json:"cert"`
		Versions []string `json:"versions"`
	} `json:"ssl"`
	Vulns map[string]shodanVuln `json:"vulns"`
}

// shodanVuln is a CVE as Shodan gives it for a service. It's verified when Shodan checked the service for it, and
// otherwise inferred from the version in the banner.
type shodanVuln struct {
	CVSS     *float64 `json:"cvss"`
	EPSS     *float64 `json:"epss"`
	Verified bool     `json:"verified"`
}

// shodanTimeLayout is how Shodan writes the times of its scans, in UTC
const shodanTimeLayout = "2006-01-02T15:04:05.999999"

// shodanHost gives what Shodan has seen on an address, or on the address a name resolves to
func shodanHost(ctx context.Context, host string) (string, error) {
	host = strings.TrimSuffix(strings.Trim(strings.TrimSpace(host), "[]"), ".")
	if host == "" {
		return "", errors.New("host is required for host: an IP address or host name")
	}

	var resolved string
	addr, err := netip.ParseAddr(host)
	if err != nil {
		// Resolving a name reaches whoever runs its DNS, so names follow the provenance rule. An address isn't
		// checked: it goes only to Shodan, which answers from its own records, as count's query does.
		if !webfetch.ProvenanceFrom(ctx).AllowsName(host) {
			log.Info().Ctx(ctx).Str("host", host).Msg("Refused a Shodan lookup of a name the turn hasn't seen")
			return webfetch.DeniedNameMessage, nil
		}
		if !isPublicDomain(host) {
			log.Info().Ctx(ctx).Str("host", host).Msg("Refused a Shodan lookup of a name that isn't public")
			return fmt.Sprintf("%s isn't a public host name. This tool looks up only names under a public suffix, "+
				"such as .com or .fi.", host), nil
		}
		addrs, miss, err := resolveForShodan(ctx, host)
		if err != nil || miss != "" {
			return miss, err
		}
		addr = addrs[0]
		resolved = fmt.Sprintf("%s resolves to %s", host, addr)
		if len(addrs) > 1 {
			var others []string
			for _, other := range addrs[1:min(len(addrs), maxShodanListed+1)] {
				others = append(others, other.String())
			}
			resolved += fmt.Sprintf(", and to %s, which you can look up too", strings.Join(others, ", "))
			if len(addrs) > maxShodanListed+1 {
				resolved += fmt.Sprintf(", and %d more", len(addrs)-maxShodanListed-1)
			}
		}
		resolved += ".\n"
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		log.Info().Ctx(ctx).Str("address", addr.String()).Msg("Refused a Shodan lookup of an address that isn't public")
		return resolved + fmt.Sprintf("%s isn't a public address, and Shodan scans only the public internet.", addr), nil
	}

	record, err := shodanHostRecord(ctx, addr)
	if err != nil {
		return "", err
	}
	if resolved == "" {
		return record, nil
	}
	// The name and its addresses come from DNS, which whoever runs the name writes, so they go under the label too
	if rest, ok := strings.CutPrefix(record, webfetch.UntrustedLabel+"\n"); ok {
		return webfetch.UntrustedLabel + "\n" + resolved + rest, nil
	}
	return resolved + record, nil
}

// resolveForShodan finds a name's addresses with the resolver dns_lookup asks: its IPv4 addresses, or its IPv6 ones
// when it has none. A name without any is explained.
func resolveForShodan(ctx context.Context, name string) ([]netip.Addr, string, error) {
	resolver := dnsResolver()
	var failed error
	for _, recordType := range []string{"A", "AAAA"} {
		answer := askDNS(ctx, resolver, name, recordType)
		if answer.err != nil {
			failed = answer.err
			continue
		}
		if answer.rcode == dns.RcodeNameError {
			return nil, fmt.Sprintf("%s doesn't exist: DNS has no such name.", name), nil
		}
		var addrs []netip.Addr
		for _, rr := range answer.records {
			switch r := rr.(type) {
			case *dns.A:
				if a, ok := netip.AddrFromSlice(r.A.To4()); ok {
					addrs = append(addrs, a)
				}
			case *dns.AAAA:
				if a, ok := netip.AddrFromSlice(r.AAAA); ok {
					addrs = append(addrs, a)
				}
			}
		}
		if len(addrs) > 0 {
			return addrs, "", nil
		}
	}
	if failed != nil {
		return nil, "", fmt.Errorf("failed to resolve %s: %w", name, failed)
	}
	return nil, fmt.Sprintf("%s has no addresses in DNS, so there's no host to look up.", name), nil
}

// shodanHostRecord gives Shodan's record of an address
func shodanHostRecord(ctx context.Context, addr netip.Addr) (string, error) {
	key := addr.String()
	if cached, ok := shodanHosts.get(key); ok {
		return cached, nil
	}

	var record shodanHostData
	err := shodanGet(ctx, "/shodan/host/"+key, nil, maxShodanHostBytes, &record)
	shortened := false
	var tooLarge *tooLargeError
	if errors.As(err, &tooLarge) {
		log.Info().Ctx(ctx).Str("address", key).Int64("max_bytes", maxShodanHostBytes).
			Msg("A host's Shodan record is too large, so the tool reads it shortened")
		record, shortened = shodanHostData{}, true
		err = shodanGet(ctx, "/shodan/host/"+key, url.Values{"minify": {"true"}}, maxShodanHostBytes, &record)
	}
	if statusCode(err) == http.StatusNotFound {
		return fmt.Sprintf("Shodan has no record of %s: its scans haven't found anything open there.", key), nil
	}
	if err != nil {
		return "", fmt.Errorf("failed to read Shodan's record of %s: %w", key, err)
	}

	result := formatShodanHost(ctx, record, shortened)
	shodanHosts.put(key, result)
	return result, nil
}

// formatShodanHost writes a host's record out, within maxShodanResultBytes: what it is, its services as far as they
// fit, and its CVEs
func formatShodanHost(ctx context.Context, h shodanHostData, shortened bool) string {
	var head strings.Builder
	head.WriteString(webfetch.UntrustedLabel + "\n")
	fmt.Fprintf(&head, "**Shodan's record of %s**", h.IPStr)
	if updated, err := time.Parse(shodanTimeLayout, h.LastUpdate); err == nil {
		fmt.Fprintf(&head, ", last updated %s", updated.Format("2006-01-02"))
	}
	head.WriteString("\n")
	var network []string
	if h.Org != "" {
		network = append(network, shodanText(h.Org, maxShodanTitleRunes))
	}
	if h.ISP != "" && h.ISP != h.Org {
		network = append(network, "ISP "+shodanText(h.ISP, maxShodanTitleRunes))
	}
	if h.ASN != "" {
		network = append(network, h.ASN)
	}
	if len(network) > 0 {
		fmt.Fprintf(&head, "Network: %s\n", strings.Join(network, ", "))
	}
	if place := strings.Trim(strings.Join([]string{h.City, h.CountryName}, ", "), ", "); place != "" {
		fmt.Fprintf(&head, "Location: %s\n", place)
	}
	writeShodanList(&head, "Host names", h.Hostnames)
	writeShodanList(&head, "Domains", h.Domains)
	if h.OS != "" {
		fmt.Fprintf(&head, "OS: %s\n", shodanText(h.OS, maxShodanTitleRunes))
	}
	writeShodanList(&head, "Tags", h.Tags)
	ports := slices.Sorted(slices.Values(h.Ports))
	portTexts := make([]string, 0, min(len(ports), maxShodanPorts))
	for _, port := range ports[:min(len(ports), maxShodanPorts)] {
		portTexts = append(portTexts, strconv.Itoa(port))
	}
	fmt.Fprintf(&head, "Open ports (%d): %s", len(ports), strings.Join(portTexts, ", "))
	if len(ports) > maxShodanPorts {
		fmt.Fprintf(&head, ", and %d more", len(ports)-maxShodanPorts)
	}
	head.WriteString("\n")
	if shortened {
		head.WriteString("Shodan's full record of this host is too large to read, so this is its summary: the open " +
			"ports and the IDs of the CVEs, without the services.\n")
	}

	cves := shodanCVESection(ctx, h)
	tail := cves + shodanCredit

	// The services take what room is left, each in a line of its own, the most-seen ports first as Shodan lists them
	services := slices.Clone(h.Data)
	slices.SortStableFunc(services, func(a, b shodanService) int {
		return cmp.Or(cmp.Compare(a.Port, b.Port), cmp.Compare(a.Transport, b.Transport))
	})
	var body strings.Builder
	if len(services) > 0 {
		body.WriteString("\n### Services\n")
	}
	// The room left also keeps space for the line on services left out, and for the name a host was asked by
	room := maxShodanResultBytes - head.Len() - len(tail) - 400
	shown := 0
	for _, service := range services {
		line := shodanServiceLine(service)
		if body.Len()+len(line) > room {
			break
		}
		body.WriteString(line)
		shown++
	}
	switch left := len(services) - shown; {
	case left == 1:
		body.WriteString("1 more service isn't detailed here, to keep this short. Its port is listed above.\n")
	case left > 1:
		fmt.Fprintf(&body, "%d more services aren't detailed here, to keep this short. Their ports are listed above.\n", left)
	}
	return head.String() + body.String() + tail
}

// writeShodanList writes a line of a host's names or tags, at most maxShodanListed of them
func writeShodanList(sb *strings.Builder, label string, items []string) {
	if len(items) == 0 {
		return
	}
	shown := make([]string, 0, min(len(items), maxShodanListed))
	for _, item := range items[:min(len(items), maxShodanListed)] {
		shown = append(shown, shodanText(item, maxShodanTitleRunes))
	}
	fmt.Fprintf(sb, "%s: %s", label, strings.Join(shown, ", "))
	if len(items) > maxShodanListed {
		fmt.Fprintf(sb, ", and %d more", len(items)-maxShodanListed)
	}
	sb.WriteString("\n")
}

// shodanServiceLine writes one service: what it is, when Shodan saw it, and what it answered
func shodanServiceLine(s shodanService) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "- %d/%s", s.Port, s.Transport)
	if s.Product != "" {
		sb.WriteString(" " + shodanText(s.Product, maxShodanTitleRunes))
		if s.Version != "" {
			sb.WriteString(" " + shodanText(s.Version, maxShodanTitleRunes))
		}
	} else if module := s.Shodan.Module; module != "" && module != "auto" {
		fmt.Fprintf(&sb, " (%s)", module)
	}
	if seen, err := time.Parse(shodanTimeLayout, s.Timestamp); err == nil {
		fmt.Fprintf(&sb, ", seen %s", seen.Format("2006-01-02"))
	}
	if s.HTTP != nil {
		fmt.Fprintf(&sb, "; HTTP %d", s.HTTP.Status)
		if title := shodanText(s.HTTP.Title, maxShodanTitleRunes); title != "" {
			fmt.Fprintf(&sb, " \"%s\"", title)
		}
	} else if banner := shodanText(strings.SplitN(s.Banner, "\n", 2)[0], maxShodanBannerRunes); banner != "" {
		fmt.Fprintf(&sb, "; banner \"%s\"", banner)
	}
	if s.SSL != nil {
		cert := s.SSL.Cert
		sb.WriteString("; TLS")
		if subject, ok := cert.Subject["CN"].(string); ok && shodanText(subject, maxShodanTitleRunes) != "" {
			sb.WriteString(" " + shodanText(subject, maxShodanTitleRunes))
		}
		if issuer, ok := cert.Issuer["CN"].(string); ok && shodanText(issuer, maxShodanTitleRunes) != "" {
			sb.WriteString(" from " + shodanText(issuer, maxShodanTitleRunes))
		}
		if expires, err := time.Parse("20060102150405Z", cert.Expires); err == nil {
			if cert.Expired {
				fmt.Fprintf(&sb, ", expired %s", expires.Format("2006-01-02"))
			} else {
				fmt.Fprintf(&sb, ", expires %s", expires.Format("2006-01-02"))
			}
		}
		// Shodan marks the versions a service refuses with a leading minus
		var enabled []string
		for _, version := range s.SSL.Versions {
			if !strings.HasPrefix(version, "-") {
				enabled = append(enabled, shodanText(version, 20))
			}
		}
		if len(enabled) > 0 {
			sb.WriteString(", " + strings.Join(enabled, ", "))
		}
	}
	sb.WriteString("\n")
	return sb.String()
}

// shodanCVE is one of a host's CVEs, as its services have it
type shodanCVE struct {
	id         string
	cvss, epss *float64
	verified   bool
}

// shodanCVESection writes a host's CVEs: how many Shodan verified and inferred, and the first maxShodanCVEs of them,
// the verified first and then the likeliest to be exploited. Shodan infers most from the version in a banner, which
// can't show a fix a distribution backported, so they're labelled as what they are.
func shodanCVESection(ctx context.Context, h shodanHostData) string {
	byID := map[string]*shodanCVE{}
	for _, id := range h.Vulns {
		byID[id] = &shodanCVE{id: id}
	}
	for _, service := range h.Data {
		for id, vuln := range service.Vulns {
			cve := byID[id]
			if cve == nil {
				cve = &shodanCVE{id: id}
				byID[id] = cve
			}
			cve.verified = cve.verified || vuln.Verified
			if vuln.CVSS != nil && (cve.cvss == nil || *vuln.CVSS > *cve.cvss) {
				cve.cvss = vuln.CVSS
			}
			if vuln.EPSS != nil && (cve.epss == nil || *vuln.EPSS > *cve.epss) {
				cve.epss = vuln.EPSS
			}
		}
	}
	if len(byID) == 0 {
		return ""
	}
	cves := make([]*shodanCVE, 0, len(byID))
	verified := 0
	for _, cve := range byID {
		cves = append(cves, cve)
		if cve.verified {
			verified++
		}
	}
	epss := func(c *shodanCVE) float64 {
		if c.epss == nil {
			return -1
		}
		return *c.epss
	}
	slices.SortFunc(cves, func(a, b *shodanCVE) int {
		if a.verified != b.verified {
			if a.verified {
				return -1
			}
			return 1
		}
		return cmp.Or(cmp.Compare(epss(b), epss(a)), strings.Compare(b.id, a.id))
	})

	var sb strings.Builder
	inferred := len(cves) - verified
	fmt.Fprintf(&sb, "\n### CVEs: %d verified by Shodan, %d inferred from the versions in banners\n", verified, inferred)
	if inferred > 0 {
		sb.WriteString("An inferred CVE may be a false positive: a distribution often fixes one without changing the " +
			"version a banner shows.\n")
	}
	kevUnavailable := false
	for _, cve := range cves[:min(len(cves), maxShodanCVEs)] {
		fmt.Fprintf(&sb, "- %s", cve.id)
		if cve.verified {
			sb.WriteString(", verified")
		} else {
			sb.WriteString(", inferred")
		}
		if cve.cvss != nil {
			// As CVSS scores are written, with one decimal
			fmt.Fprintf(&sb, ", CVSS %s", strconv.FormatFloat(*cve.cvss, 'f', 1, 64))
		}
		if cve.epss != nil {
			fmt.Fprintf(&sb, ", EPSS %s", strconv.FormatFloat(*cve.epss, 'f', -1, 64))
		}
		// Shodan leaves out whether a CVE is being exploited, which CISA's catalogue says
		if !kevUnavailable {
			entry, err := knownExploited(ctx, cve.id)
			switch {
			case err != nil:
				log.Info().Ctx(ctx).Err(err).Msg("Failed to read CISA's catalogue of exploited CVEs for a Shodan host")
				kevUnavailable = true
			case entry != nil:
				sb.WriteString(", in CISA's catalogue of exploited vulnerabilities")
			}
		}
		sb.WriteString("\n")
	}
	if len(cves) > maxShodanCVEs {
		fmt.Fprintf(&sb, "And %d more. ", len(cves)-maxShodanCVEs)
	}
	sb.WriteString("Ask software_info with kind advisory for a CVE's details.\n\n")
	return sb.String()
}

// shodanText makes text from a host fit on one line: without control characters or runs of spaces, and cut to
// maxRunes
func shodanText(s string, maxRunes int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	return cutLine(strings.Join(strings.Fields(s), " "), maxRunes)
}

// shodanCount counts the hosts in Shodan's records that match a query, with the top values of its facets
func shodanCount(ctx context.Context, query, facets string) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", errors.New("query is required for count: a Shodan search query, such as port:22 country:FI")
	}
	if strings.TrimSpace(facets) == "" {
		facets = shodanDefaultFacets
	}
	requested, err := parseShodanFacets(ctx, facets)
	if err != nil {
		return "", err
	}
	key := query + "\x00" + strings.Join(requested, ",")
	if cached, ok := shodanCounts.get(key); ok {
		return cached, nil
	}

	var answer struct {
		Total  int64 `json:"total"`
		Facets map[string][]struct {
			Count int64           `json:"count"`
			Value json.RawMessage `json:"value"`
		} `json:"facets"`
	}
	params := url.Values{"query": {query}}
	if len(requested) > 0 {
		params.Set("facets", strings.Join(requested, ","))
	}
	if err := shodanGet(ctx, "/shodan/host/count", params, 0, &answer); err != nil {
		return "", fmt.Errorf("failed to count Shodan's hosts: %w", err)
	}
	if answer.Total == 0 {
		// Shodan answers a malformed query, such as port:http, with no hosts rather than an error
		return fmt.Sprintf("No hosts in Shodan's records match %q. Shodan doesn't say when a query is malformed, so if "+
			"that's unexpected, check its syntax: a filter is written name:value, such as port:22, country:FI or "+
			"product:nginx.", query), nil
	}

	var sb strings.Builder
	// Facet values, such as titles and organizations, are written by whoever runs the hosts
	sb.WriteString(webfetch.UntrustedLabel + "\n")
	fmt.Fprintf(&sb, "**Hosts in Shodan's records matching %q: %d**\n", query, answer.Total)
	for _, facet := range requested {
		name, _, _ := strings.Cut(facet, ":")
		fmt.Fprintf(&sb, "\n### By %s\n", name)
		values := answer.Facets[name]
		if len(values) == 0 {
			sb.WriteString("No values.\n")
			continue
		}
		for _, value := range values {
			var text string
			if err := json.Unmarshal(value.Value, &text); err != nil {
				text = string(value.Value)
			}
			text = shodanText(text, maxShodanTitleRunes)
			if name == "vuln" {
				text = strings.ToUpper(text)
			}
			fmt.Fprintf(&sb, "- %s: %d\n", text, value.Count)
		}
	}
	sb.WriteString("\n" + shodanCredit)
	result := sb.String()
	shodanCounts.put(key, result)
	return result, nil
}

// parseShodanFacets reads the facets a count asks for, as name or name:count, and checks their names against
// Shodan's list, since Shodan drops a facet it doesn't know without a word
func parseShodanFacets(ctx context.Context, facets string) ([]string, error) {
	var requested []string
	for _, facet := range strings.Split(facets, ",") {
		facet = strings.ToLower(strings.TrimSpace(facet))
		if facet == "" {
			continue
		}
		name, countText, hasCount := strings.Cut(facet, ":")
		count := 0
		if hasCount {
			n, err := strconv.Atoi(strings.TrimSpace(countText))
			if err != nil || n < 1 {
				return nil, fmt.Errorf("facet %q: the count after the colon must be a whole number from 1 to %d",
					facet, maxShodanFacetValues)
			}
			count = min(n, maxShodanFacetValues)
		}
		if slices.ContainsFunc(requested, func(r string) bool { return strings.HasPrefix(r+":", name+":") }) {
			continue
		}
		if count > 0 {
			requested = append(requested, fmt.Sprintf("%s:%d", name, count))
		} else {
			requested = append(requested, name)
		}
	}
	if len(requested) > maxShodanFacets {
		return nil, fmt.Errorf("at most %d facets can be asked for at once, not %d", maxShodanFacets, len(requested))
	}

	known, err := shodanFacetList(ctx)
	if err != nil {
		// The count is still worth having: a facet Shodan doesn't know only goes missing from it
		log.Info().Ctx(ctx).Err(err).Msg("Failed to read Shodan's facets, so a count's facets go unchecked")
		return requested, nil
	}
	for _, facet := range requested {
		name, _, _ := strings.Cut(facet, ":")
		if !slices.Contains(known, name) {
			return nil, fmt.Errorf("no Shodan facet is called %q. Its facets include country, city, org, isp, asn, port, "+
				"product, version, os, vuln, tag, ssl.version, http.title and http.component", name)
		}
	}
	return requested, nil
}

// shodanFacetList gives the names of Shodan's facets, read once a day
func shodanFacetList(ctx context.Context) ([]string, error) {
	if names, ok := shodanFacetNames.get("facets"); ok {
		return names, nil
	}
	var names []string
	if err := shodanGet(ctx, "/shodan/host/search/facets", nil, 0, &names); err != nil {
		return nil, err
	}
	shodanFacetNames.put("facets", names)
	return names, nil
}

// shodanQueryCredits gives how many query credits the account has left this month, read at most once a minute. Only
// that number is read: the rest of what Shodan says of the account goes nowhere.
func shodanQueryCredits(ctx context.Context) (int, error) {
	if credits, ok := shodanCredits.get("credits"); ok {
		return credits, nil
	}
	var info struct {
		QueryCredits int `json:"query_credits"`
	}
	if err := shodanGet(ctx, "/api-info", nil, 0, &info); err != nil {
		return 0, err
	}
	metrics.RecordShodanQueryCredits(info.QueryCredits)
	shodanCredits.put("credits", info.QueryCredits)
	return info.QueryCredits, nil
}

// shodanTrendsAnswer is what Trends answers: the hosts that matched each month, and each month's values of a facet
type shodanTrendsAnswer struct {
	Total   int64               `json:"total"`
	Matches []shodanTrendsMonth `json:"matches"`
	Facets  map[string][]struct {
		Month  string              `json:"key"`
		Values []shodanTrendsValue `json:"values"`
	} `json:"facets"`
}

// shodanTrendsMonth is how many hosts matched in a month
type shodanTrendsMonth struct {
	Month string `json:"month"`
	Count int64  `json:"count"`
}

// shodanTrendsValue is one of a facet's values in a month, and how many hosts had it
type shodanTrendsValue struct {
	Count int64           `json:"count"`
	Value json.RawMessage `json:"value"`
}

// shodanTrends gives how many hosts matched a query each month, from Shodan's Trends, with one facet's top values. A
// search Shodan hasn't kept spends one of the account's monthly query credits, so it's made only while more than
// shodanCreditReserve are left.
func shodanTrends(ctx context.Context, query, facets string) (string, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return "", errors.New("query is required for trends: a Shodan search query, such as port:3389 country:FI")
	}
	var facet string
	if strings.TrimSpace(facets) != "" {
		requested, err := parseShodanFacets(ctx, facets)
		if err != nil {
			return "", err
		}
		if len(requested) > 1 {
			return "", fmt.Errorf("trends takes one facet, not %d", len(requested))
		}
		if len(requested) == 1 {
			facet, _, _ = strings.Cut(requested[0], ":")
		}
	}
	key := query + "\x00" + facet
	if cached, ok := shodanTrendsResults.get(key); ok {
		return cached, nil
	}

	shodanTrendsMu.Lock()
	defer shodanTrendsMu.Unlock()
	// Another call may have made the same search while this one waited
	if cached, ok := shodanTrendsResults.get(key); ok {
		return cached, nil
	}
	credits, err := shodanQueryCredits(ctx)
	if err != nil {
		return "", fmt.Errorf("failed to read how much of the monthly allowance is left: %w", err)
	}
	if credits <= shodanCreditReserve {
		log.Info().Ctx(ctx).Msg("Refused a Shodan Trends search, as the month's allowance is down to its reserve")
		return "Shodan's Trends can't be searched now: the bot's monthly allowance of Shodan searches is used up " +
			"until it renews at the start of next month. Counting the hosts that match now (kind count) costs nothing " +
			"and still works.", nil
	}

	var answer shodanTrendsAnswer
	params := url.Values{"query": {query}}
	if facet != "" {
		params.Set("facets", facet)
	}
	err = shodanGetFrom(ctx, shodanTrendsClient, shodanTrendsAPI, params, maxShodanTrendsBytes, &answer)
	// The search may have spent a credit, so the next one reads how many are left again
	shodanCredits.clear()
	var refused *statusError
	if errors.As(err, &refused) && refused.Code == http.StatusBadRequest {
		return "", fmt.Errorf("the Trends search was refused by Shodan, which said: %s", refused.Excerpt)
	}
	if err != nil {
		return "", fmt.Errorf("failed to search Shodan's Trends: %w", err)
	}
	// A month is written as 2017-06; anything else can't be placed in a year
	answer.Matches = slices.DeleteFunc(answer.Matches, func(m shodanTrendsMonth) bool {
		_, err := time.Parse("2006-01", m.Month)
		return err != nil
	})
	if answer.Total == 0 || len(answer.Matches) == 0 {
		return fmt.Sprintf("No hosts in Shodan's Trends have ever matched %q. Shodan doesn't say when a query is "+
			"malformed, so if that's unexpected, check its syntax: a filter is written name:value, such as port:22 or "+
			"country:FI.", query), nil
	}

	result := formatShodanTrends(query, facet, answer)
	shodanTrendsResults.put(key, result)
	return result, nil
}

// formatShodanTrends writes Trends' answer out: each year's monthly average and range, the last 12 months, and a
// facet's top values in the latest whole month, with a year earlier's
func formatShodanTrends(query, facet string, answer shodanTrendsAnswer) string {
	months := answer.Matches
	partial := months[len(months)-1].Month == shodanNow().UTC().Format("2006-01")

	var sb strings.Builder
	// Facet values, such as organizations, are written by whoever runs the hosts
	sb.WriteString(webfetch.UntrustedLabel + "\n")
	fmt.Fprintf(&sb, "**Hosts in Shodan's records matching %q, month by month** (Shodan's Trends, %s to %s)\n",
		query, months[0].Month, months[len(months)-1].Month)

	sb.WriteString("\n### Each year: hosts a month on average, and the fewest and most\n")
	for start := 0; start < len(months); {
		year := months[start].Month[:4]
		end := start
		var sum, fewest, most int64 = 0, months[start].Count, months[start].Count
		for end < len(months) && months[end].Month[:4] == year {
			// A partial month would drag its year's figures down
			if !(partial && end == len(months)-1) {
				sum += months[end].Count
				fewest, most = min(fewest, months[end].Count), max(most, months[end].Count)
			}
			end++
		}
		whole := end - start
		if partial && end == len(months) {
			whole--
		}
		if whole > 0 {
			fmt.Fprintf(&sb, "- %s: %d (%d–%d)", year, sum/int64(whole), fewest, most)
			if whole < 12 {
				fmt.Fprintf(&sb, ", from %d months", whole)
			}
			sb.WriteString("\n")
		}
		start = end
	}

	sb.WriteString("\n### The last 12 months\n")
	for i, month := range months[max(0, len(months)-12):] {
		fmt.Fprintf(&sb, "- %s: %d", month.Month, month.Count)
		if partial && i == min(len(months), 12)-1 {
			sb.WriteString(", so far: the month isn't over")
		}
		sb.WriteString("\n")
	}

	if values := answer.Facets[facet]; facet != "" && len(values) > 0 {
		latest := len(values) - 1
		if partial && latest > 0 {
			latest--
		}
		yearEarlier := ""
		if t, err := time.Parse("2006-01", values[latest].Month); err == nil {
			yearEarlier = t.AddDate(-1, 0, 0).Format("2006-01")
		}
		before := map[string]int64{}
		for _, month := range values {
			if month.Month == yearEarlier {
				for _, v := range month.Values {
					before[string(v.Value)] = v.Count
				}
			}
		}
		top := slices.Clone(values[latest].Values)
		slices.SortStableFunc(top, func(a, b shodanTrendsValue) int { return cmp.Compare(b.Count, a.Count) })
		fmt.Fprintf(&sb, "\n### By %s in %s, with %s for comparison\n", facet, values[latest].Month, yearEarlier)
		for _, v := range top[:min(len(top), maxShodanTrendsValues)] {
			var text string
			if err := json.Unmarshal(v.Value, &text); err != nil {
				text = string(v.Value)
			}
			text = shodanText(text, maxShodanTitleRunes)
			if facet == "vuln" {
				text = strings.ToUpper(text)
			}
			fmt.Fprintf(&sb, "- %s: %d (%d a year earlier)\n", text, v.Count, before[string(v.Value)])
		}
	}
	sb.WriteString("\n" + shodanCredit)
	return sb.String()
}
