package llmtools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/likexian/whois"
	"github.com/rs/zerolog/log"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

// WhoisToolDefinition looks up who holds a domain name, an IP address or an AS number. It asks RDAP, the
// registries' JSON successor to WHOIS, and falls back to WHOIS for the domains whose registry has no RDAP. For an
// address or AS number, it adds how the Internet routes it, from RIPEstat.
var WhoisToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "whois_lookup",
		Description: "Look up who holds a domain name, an IP address or an AS number, from the registries' records " +
			"(RDAP, or WHOIS where a registry has no RDAP). A domain gets its registrar, status, dates, nameservers, " +
			"DNSSEC and abuse contact. An address or AS number gets its network, holder and abuse contact, and how " +
			"it's routed: the announced prefix, its origin AS and RPKI validity.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"query": {
					"type": "string",
					"description": "A domain name, an IP address or an AS number, such as example.com, 1.1.1.1 or AS13335"
				},
				"offset": {
					"type": "integer",
					"description": "Where to read a long WHOIS record on from, as its previous part says"
				}
			},
			"required": ["query"]
		}`),
	},
	Handler:          handleWhoisToolCall,
	ValidityDuration: 1 * time.Hour,
}

const (
	// rdapBootstrap is where IANA says which RDAP server serves which domains, addresses and AS numbers
	rdapBootstrap = "https://data.iana.org/rdap/"
	// rdapBootstrapTTL is how long the bootstrap files are kept. IANA changes them rarely.
	rdapBootstrapTTL = 24 * time.Hour
	// ripestat is RIPEstat's data API, which tells how the Internet routes an address or AS number
	ripestat = "https://stat.ripe.net/data/"
	// maxRDAPBytes is the most read of one RDAP answer
	maxRDAPBytes = 1 << 20
	// maxRDAPNameservers is how many nameservers a domain's record lists
	maxRDAPNameservers = 8
)

// asNumber is what an AS number looks like in a query
var asNumber = regexp.MustCompile(`^(?i)(?:AS)?(\d{1,10})$`)

func handleWhoisToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Query  string `json:"query"`
		Offset int    `json:"offset"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received whois tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse whois tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}

	query := strings.TrimSuffix(strings.TrimSpace(args.Query), ".")
	if query == "" {
		return "", fmt.Errorf("query is required")
	}

	// A query reaches the registries for the name, and through their links and referrals, servers that whoever
	// holds the name or address can choose. So it's a way to send data out, like a fetch.
	if !webfetch.ProvenanceFrom(ctx).AllowsName(query) {
		log.Info().Ctx(ctx).Str("query", query).Msg("Refused a WHOIS lookup of a name the turn hasn't seen")
		return webfetch.DeniedNameMessage, nil
	}

	if m := asNumber.FindStringSubmatch(query); m != nil {
		n, err := strconv.ParseUint(m[1], 10, 32)
		if err != nil {
			return fmt.Sprintf("%s isn't an AS number: they go up to 4294967295.", query), nil
		}
		return lookUpASN(ctx, uint32(n))
	}
	if addr, err := netip.ParseAddr(query); err == nil {
		return lookUpAddress(ctx, addr.Unmap())
	}
	partBytes := 0
	if chatConfig, ok := ctx.Value("chat_config").(db.ChatConfig); ok {
		partBytes = chatConfig.WebPartBytes
	}
	return lookUpDomain(ctx, query, args.Offset, partBytes)
}

// rdapBootstraps are IANA's bootstrap files, by name, as read lately
var rdapBootstraps = struct {
	sync.Mutex
	files map[string]rdapBootstrapFile
}{files: map[string]rdapBootstrapFile{}}

type rdapBootstrapFile struct {
	// services pairs the domains, address blocks or AS number ranges a server serves with the server's URLs
	services [][2][]string
	read     time.Time
}

// rdapServices reads one of IANA's bootstrap files: dns, ipv4, ipv6 or asn
func rdapServices(ctx context.Context, name string) ([][2][]string, error) {
	rdapBootstraps.Lock()
	cached, found := rdapBootstraps.files[name]
	rdapBootstraps.Unlock()
	if found && time.Since(cached.read) < rdapBootstrapTTL {
		return cached.services, nil
	}
	var file struct {
		Services [][2][]string `json:"services"`
	}
	if err := getJSON(ctx, rdapBootstrap+name+".json", fetchOptions{}, &file); err != nil {
		return nil, fmt.Errorf("failed to read IANA's RDAP bootstrap for %s: %w", name, err)
	}
	rdapBootstraps.Lock()
	rdapBootstraps.files[name] = rdapBootstrapFile{services: file.Services, read: time.Now()}
	rdapBootstraps.Unlock()
	return file.Services, nil
}

// rdapServer picks a server's URL, the HTTPS one when it has one, ending in a slash
func rdapServer(urls []string) string {
	chosen := ""
	for _, u := range urls {
		if strings.HasPrefix(u, "https://") {
			chosen = u
			break
		}
		if chosen == "" {
			chosen = u
		}
	}
	if chosen != "" && !strings.HasSuffix(chosen, "/") {
		chosen += "/"
	}
	return chosen
}

// rdapRecord is the part of an RDAP answer the tool reads, whatever it's about
type rdapRecord struct {
	Handle       string       `json:"handle"`
	LDHName      string       `json:"ldhName"`
	Name         string       `json:"name"`
	Type         string       `json:"type"`
	Country      string       `json:"country"`
	StartAddress string       `json:"startAddress"`
	EndAddress   string       `json:"endAddress"`
	StartAutnum  *uint32      `json:"startAutnum"`
	EndAutnum    *uint32      `json:"endAutnum"`
	Status       []string     `json:"status"`
	Events       []rdapEvent  `json:"events"`
	Entities     []rdapEntity `json:"entities"`
	Nameservers  []struct {
		LDHName string `json:"ldhName"`
	} `json:"nameservers"`
	SecureDNS *struct {
		DelegationSigned *bool `json:"delegationSigned"`
	} `json:"secureDNS"`
	Links []struct {
		Rel  string `json:"rel"`
		Href string `json:"href"`
		Type string `json:"type"`
	} `json:"links"`
	CIDRs []struct {
		V4Prefix string `json:"v4prefix"`
		V6Prefix string `json:"v6prefix"`
		Length   int    `json:"length"`
	} `json:"cidr0_cidrs"`
}

type rdapEvent struct {
	Action string `json:"eventAction"`
	Date   string `json:"eventDate"`
}

type rdapEntity struct {
	Handle   string          `json:"handle"`
	Roles    []string        `json:"roles"`
	VCard    json.RawMessage `json:"vcardArray"`
	Entities []rdapEntity    `json:"entities"`
}

// vcard reads an entity's name, organisation and email from its jCard
func (e rdapEntity) vcard() (name, org, email string) {
	var card []json.RawMessage
	if json.Unmarshal(e.VCard, &card) != nil || len(card) < 2 {
		return "", "", ""
	}
	var properties [][]json.RawMessage
	if json.Unmarshal(card[1], &properties) != nil {
		return "", "", ""
	}
	for _, property := range properties {
		if len(property) < 4 {
			continue
		}
		var key, value string
		_ = json.Unmarshal(property[0], &key)
		if json.Unmarshal(property[3], &value) != nil {
			continue
		}
		switch key {
		case "fn":
			name = value
		case "org":
			org = value
		case "email":
			email = value
		}
	}
	return name, org, email
}

// label names an entity by its organisation or name, with its email, leaving out what's redacted
func (e rdapEntity) label() string {
	name, org, email := e.vcard()
	who := org
	if who == "" || redacted(who) {
		who = name
	}
	if redacted(who) {
		who = ""
	}
	if email != "" && !redacted(email) {
		if who == "" {
			return email
		}
		return who + " <" + email + ">"
	}
	return who
}

// redacted says whether a field was withheld, as registrars do with registrants' details
func redacted(value string) bool {
	upper := strings.ToUpper(value)
	return strings.Contains(upper, "REDACTED") || strings.Contains(upper, "PRIVACY") || strings.Contains(upper, "WITHHELD")
}

// withRole finds the entities with a role, those within entities included
func withRole(entities []rdapEntity, role string) []rdapEntity {
	var found []rdapEntity
	for _, e := range entities {
		for _, r := range e.Roles {
			if r == role {
				found = append(found, e)
				break
			}
		}
		found = append(found, withRole(e.Entities, role)...)
	}
	return found
}

// firstLabel is the label of the first entity with a role that has one
func firstLabel(entities []rdapEntity, role string) string {
	for _, e := range withRole(entities, role) {
		if label := e.label(); label != "" {
			return label
		}
	}
	return ""
}

// event finds when something happened to a record, as a date
func (r rdapRecord) event(action string) string {
	for _, e := range r.Events {
		if strings.EqualFold(e.Action, action) {
			// The date as the registry wrote it, in its own offset
			if t, err := time.Parse(time.RFC3339, e.Date); err == nil {
				return t.Format("2006-01-02")
			}
			return e.Date
		}
	}
	return ""
}

// getRDAP reads an RDAP record. A registrar's server, which the registry names, is reached through the guarded
// client, since its address is anyone's choice.
func getRDAP(ctx context.Context, url string, client *http.Client) (rdapRecord, error) {
	var record rdapRecord
	err := getJSON(ctx, url, fetchOptions{
		Header:   http.Header{"Accept": {"application/rdap+json, application/json"}},
		MaxBytes: maxRDAPBytes,
		Client:   client,
	}, &record)
	return record, err
}

// lookUpDomain looks a domain up in its registry's RDAP, and its registrar's, or in WHOIS when the registry has
// no RDAP
func lookUpDomain(ctx context.Context, query string, offset, partBytes int) (string, error) {
	name, err := idna.Lookup.ToASCII(strings.ToLower(query))
	if err != nil {
		return fmt.Sprintf("%q isn't a domain name, an IP address or an AS number.", query), nil
	}
	// Registries hold registered domains, not the names under them
	registered, err := publicsuffix.EffectiveTLDPlusOne(name)
	if err != nil {
		return fmt.Sprintf("%s isn't a domain anyone can register: it's a public suffix, or not under one.", name), nil
	}

	services, err := rdapServices(ctx, "dns")
	if err != nil {
		return "", err
	}
	server := ""
	longest := 0
	for _, service := range services {
		for _, suffix := range service[0] {
			suffix = strings.ToLower(suffix)
			if (registered == suffix || strings.HasSuffix(registered, "."+suffix)) && len(suffix) > longest {
				server, longest = rdapServer(service[1]), len(suffix)
			}
		}
	}
	if server == "" {
		log.Debug().Ctx(ctx).Str("domain", registered).Msg("The domain's registry has no RDAP, so asking WHOIS")
		return lookUpWhois(ctx, registered, offset, partBytes)
	}

	record, err := getRDAP(ctx, server+"domain/"+url.PathEscape(registered), nil)
	switch code := statusCode(err); {
	case code == http.StatusNotFound:
		return fmt.Sprintf("%s isn't registered: its registry has no record of it.", registered), nil
	case err != nil:
		return "", fmt.Errorf("failed to look %s up in its registry: %w", registered, err)
	}

	// The registrar's own record has the details the registry doesn't keep, such as the registrant
	var registrar *rdapRecord
	for _, link := range record.Links {
		if link.Rel == "related" && strings.Contains(link.Type, "rdap") && strings.HasPrefix(link.Href, "https://") {
			r, err := getRDAP(ctx, link.Href, guardedHTTPClient)
			if err != nil {
				log.Info().Ctx(ctx).Err(err).Str("domain", registered).Msg("Failed to read the registrar's RDAP record, going on without it")
			} else {
				registrar = &r
			}
			break
		}
	}
	return formatDomainRecord(name, registered, record, registrar), nil
}

// formatDomainRecord writes a domain's records out for the model
func formatDomainRecord(asked, registered string, record rdapRecord, registrar *rdapRecord) string {
	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "**RDAP record of %s**\n", registered)
	if asked != registered {
		fmt.Fprintf(&sb, "(%s is under %s, the registered domain)\n", asked, registered)
	}
	both := record.Entities
	if registrar != nil {
		both = append(append([]rdapEntity(nil), record.Entities...), registrar.Entities...)
	}
	if name := firstLabel(both, "registrar"); name != "" {
		fmt.Fprintf(&sb, "Registrar: %s\n", name)
	}
	if registrant := firstLabel(both, "registrant"); registrant != "" {
		fmt.Fprintf(&sb, "Registrant: %s\n", registrant)
	} else {
		sb.WriteString("Registrant: not public\n")
	}
	if len(record.Status) > 0 {
		fmt.Fprintf(&sb, "Status: %s\n", strings.Join(record.Status, ", "))
	}
	var dates []string
	for _, e := range []struct{ label, action string }{{"Registered", "registration"}, {"Expires", "expiration"}, {"Changed", "last changed"}} {
		if date := record.event(e.action); date != "" {
			dates = append(dates, e.label+" "+date)
		}
	}
	if len(dates) > 0 {
		sb.WriteString(strings.Join(dates, " | ") + "\n")
	}
	if len(record.Nameservers) > 0 {
		var names []string
		for i, ns := range record.Nameservers {
			if i == maxRDAPNameservers {
				names = append(names, fmt.Sprintf("and %d more", len(record.Nameservers)-i))
				break
			}
			names = append(names, strings.ToLower(ns.LDHName))
		}
		fmt.Fprintf(&sb, "Nameservers: %s\n", strings.Join(names, ", "))
	}
	if record.SecureDNS != nil && record.SecureDNS.DelegationSigned != nil {
		if *record.SecureDNS.DelegationSigned {
			sb.WriteString("DNSSEC: signed\n")
		} else {
			sb.WriteString("DNSSEC: not signed\n")
		}
	}
	if abuse := firstLabel(both, "abuse"); abuse != "" {
		fmt.Fprintf(&sb, "Abuse contact: %s\n", abuse)
	}
	return strings.TrimSuffix(sb.String(), "\n")
}

// lookUpAddress looks an IP address up in its regional registry's RDAP, and in RIPEstat for how it's routed
func lookUpAddress(ctx context.Context, addr netip.Addr) (string, error) {
	if !addr.IsGlobalUnicast() || addr.IsPrivate() {
		return fmt.Sprintf("%s isn't a public address, so no registry holds it.", addr), nil
	}
	file := "ipv4"
	if addr.Is6() {
		file = "ipv6"
	}
	services, err := rdapServices(ctx, file)
	if err != nil {
		return "", err
	}
	server, bits := "", -1
	for _, service := range services {
		for _, block := range service[0] {
			prefix, err := netip.ParsePrefix(block)
			if err == nil && prefix.Contains(addr) && prefix.Bits() > bits {
				server, bits = rdapServer(service[1]), prefix.Bits()
			}
		}
	}
	if server == "" {
		return fmt.Sprintf("No regional registry is listed for %s.", addr), nil
	}
	record, err := getRDAP(ctx, server+"ip/"+addr.String(), nil)
	switch code := statusCode(err); {
	case code == http.StatusNotFound:
		return fmt.Sprintf("The registry has no record of %s.", addr), nil
	case err != nil:
		return "", fmt.Errorf("failed to look %s up in its registry: %w", addr, err)
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "**RDAP record of %s**\n", addr)
	network := record.StartAddress + " - " + record.EndAddress
	var cidrs []string
	for _, c := range record.CIDRs {
		if c.V4Prefix != "" {
			cidrs = append(cidrs, fmt.Sprintf("%s/%d", c.V4Prefix, c.Length))
		} else if c.V6Prefix != "" {
			cidrs = append(cidrs, fmt.Sprintf("%s/%d", c.V6Prefix, c.Length))
		}
	}
	if len(cidrs) > 0 {
		network = strings.Join(cidrs, ", ")
	}
	fmt.Fprintf(&sb, "Network: %s (%s)", network, record.Name)
	if record.Type != "" {
		fmt.Fprintf(&sb, ", %s", strings.ToLower(record.Type))
	}
	sb.WriteString("\n")
	writeHolder(&sb, record)
	sb.WriteString(routingOfAddress(ctx, addr))
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// writeHolder writes who holds a network or AS number, where, since when, and their abuse contact
func writeHolder(sb *strings.Builder, record rdapRecord) {
	if holder := firstLabel(record.Entities, "registrant"); holder != "" {
		fmt.Fprintf(sb, "Holder: %s\n", holder)
	}
	if record.Country != "" {
		fmt.Fprintf(sb, "Country: %s\n", record.Country)
	}
	if registered := record.event("registration"); registered != "" {
		fmt.Fprintf(sb, "Registered: %s\n", registered)
	}
	if abuse := firstLabel(record.Entities, "abuse"); abuse != "" {
		fmt.Fprintf(sb, "Abuse contact: %s\n", abuse)
	}
}

// lookUpASN looks an AS number up in its regional registry's RDAP, and in RIPEstat for whether it's announced
func lookUpASN(ctx context.Context, n uint32) (string, error) {
	services, err := rdapServices(ctx, "asn")
	if err != nil {
		return "", err
	}
	server := ""
	for _, service := range services {
		for _, span := range service[0] {
			first, last, _ := strings.Cut(span, "-")
			if last == "" {
				last = first
			}
			lo, err1 := strconv.ParseUint(first, 10, 32)
			hi, err2 := strconv.ParseUint(last, 10, 32)
			if err1 == nil && err2 == nil && uint64(n) >= lo && uint64(n) <= hi {
				server = rdapServer(service[1])
			}
		}
	}
	if server == "" {
		return fmt.Sprintf("No regional registry is listed for AS%d: it may be reserved or unallocated.", n), nil
	}
	record, err := getRDAP(ctx, server+"autnum/"+strconv.FormatUint(uint64(n), 10), nil)
	switch code := statusCode(err); {
	case code == http.StatusNotFound:
		return fmt.Sprintf("The registry has no record of AS%d.", n), nil
	case err != nil:
		return "", fmt.Errorf("failed to look AS%d up in its registry: %w", n, err)
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "**RDAP record of AS%d**\nName: %s\n", n, record.Name)
	writeHolder(&sb, record)

	var overview struct {
		Data struct {
			Holder    string `json:"holder"`
			Announced bool   `json:"announced"`
		} `json:"data"`
	}
	params := url.Values{"resource": {fmt.Sprintf("AS%d", n)}, "sourceapp": {"siikabot"}}
	if err := getJSON(ctx, ripestat+"as-overview/data.json?"+params.Encode(), fetchOptions{}, &overview); err != nil {
		log.Info().Ctx(ctx).Err(err).Uint32("asn", n).Msg("Failed to ask RIPEstat about an AS number")
		sb.WriteString("Routing: RIPEstat couldn't be asked.\n")
	} else if overview.Data.Announced {
		sb.WriteString("Routing: announced on the Internet, as RIPEstat sees it.\n")
	} else {
		sb.WriteString("Routing: not announced on the Internet, as RIPEstat sees it.\n")
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// routingOfAddress tells how the Internet routes an address, from RIPEstat: the prefix announced for it, its
// origin AS, RPKI validity and visibility. RIPEstat is a best-effort extra, so a failure is said, not an error.
func routingOfAddress(ctx context.Context, addr netip.Addr) string {
	var overview struct {
		Data struct {
			Resource  string `json:"resource"`
			Announced bool   `json:"announced"`
			ASNs      []struct {
				ASN    uint32 `json:"asn"`
				Holder string `json:"holder"`
			} `json:"asns"`
		} `json:"data"`
	}
	params := url.Values{"resource": {addr.String()}, "sourceapp": {"siikabot"}}
	if err := getJSON(ctx, ripestat+"prefix-overview/data.json?"+params.Encode(), fetchOptions{}, &overview); err != nil {
		log.Info().Ctx(ctx).Err(err).Str("address", addr.String()).Msg("Failed to ask RIPEstat about an address")
		return "Routing: RIPEstat couldn't be asked.\n"
	}
	if !overview.Data.Announced || len(overview.Data.ASNs) == 0 {
		return "Routing: no prefix covering it is announced on the Internet, as RIPEstat sees it.\n"
	}
	prefix := overview.Data.Resource

	var sb strings.Builder
	for _, origin := range overview.Data.ASNs {
		fmt.Fprintf(&sb, "Routing: %s is announced by AS%d (%s)", prefix, origin.ASN, origin.Holder)
		var rpki struct {
			Data struct {
				Status string `json:"status"`
			} `json:"data"`
		}
		params := url.Values{"resource": {fmt.Sprintf("AS%d", origin.ASN)}, "prefix": {prefix}, "sourceapp": {"siikabot"}}
		if err := getJSON(ctx, ripestat+"rpki-validation/data.json?"+params.Encode(), fetchOptions{}, &rpki); err == nil && rpki.Data.Status != "" {
			fmt.Fprintf(&sb, ", RPKI %s", strings.ReplaceAll(rpki.Data.Status, "_", " "))
		}
		sb.WriteString("\n")
	}

	var status struct {
		Data struct {
			FirstSeen *struct {
				Origin string `json:"origin"`
				Time   string `json:"time"`
			} `json:"first_seen"`
			Visibility struct {
				V4 struct {
					Seeing int `json:"ris_peers_seeing"`
					Total  int `json:"total_ris_peers"`
				} `json:"v4"`
				V6 struct {
					Seeing int `json:"ris_peers_seeing"`
					Total  int `json:"total_ris_peers"`
				} `json:"v6"`
			} `json:"visibility"`
		} `json:"data"`
	}
	params = url.Values{"resource": {prefix}, "sourceapp": {"siikabot"}}
	if err := getJSON(ctx, ripestat+"routing-status/data.json?"+params.Encode(), fetchOptions{}, &status); err == nil {
		visibility := status.Data.Visibility.V4
		if addr.Is6() {
			visibility = status.Data.Visibility.V6
		}
		if visibility.Total > 0 {
			fmt.Fprintf(&sb, "Seen by %d of RIPE's %d route collectors' peers", visibility.Seeing, visibility.Total)
			if first := status.Data.FirstSeen; first != nil && len(first.Time) >= 10 {
				fmt.Fprintf(&sb, ", first seen %s from AS%s", first.Time[:10], first.Origin)
			}
			sb.WriteString("\n")
		}
	}
	return sb.String()
}

// lookUpWhois asks WHOIS about a domain whose registry has no RDAP. The record is raw text, given in parts.
func lookUpWhois(ctx context.Context, domain string, offset, partBytes int) (string, error) {
	result, err := newWhoisClient(ctx).Whois(domain)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("query", domain).Msg("Failed to perform WHOIS lookup")
		return "", fmt.Errorf("WHOIS lookup failed: %w", err)
	}
	if partBytes <= 0 {
		partBytes = 4096
	}
	log.Debug().Ctx(ctx).Str("query", domain).Int("response_length", len(result)).Msg("WHOIS lookup completed")
	// Whoever holds the name writes much of its record
	return fmt.Sprintf("%s\n\n**WHOIS record of %s** (its registry has no RDAP)\n\n%s", webfetch.UntrustedLabel, domain,
		webfetch.Part(strings.TrimSpace(result), offset, partBytes)), nil
}

const (
	// whoisPort is the port whois servers answer on. Referrals can name any port, and the bot connects to
	// no other.
	whoisPort = "43"
	// whoisTimeout bounds each connection of a lookup: the first, and the referral after it
	whoisTimeout = 10 * time.Second
	// maxWhoisResponseBytes is the most read from one whois server
	maxWhoisResponseBytes = 256 * 1024
)

// newWhoisClient makes a whois client for one lookup. The client follows referrals, and a record's holder can
// choose where some of them point, so it connects only to public addresses on the whois port, reads only so
// much, and gives up when the turn does.
func newWhoisClient(ctx context.Context) *whois.Client {
	return whois.NewClient().
		SetDialer(whoisDialer{ctx: ctx}).
		SetTimeout(whoisTimeout)
}

// dialWhois connects to a whois server once whoisDialer has checked its port: on a public address only. A variable
// so tests can connect to a whois server of their own.
var dialWhois = func(ctx context.Context, network, address string) (net.Conn, error) {
	return webfetch.GuardedDialer(whoisTimeout).DialContext(ctx, network, address)
}

// whoisDialer connects a whois client to whois servers (newWhoisClient)
type whoisDialer struct {
	ctx context.Context
}

// Dial connects to a whois server on a public address and the whois port
func (d whoisDialer) Dial(network, address string) (net.Conn, error) {
	_, port, err := net.SplitHostPort(address)
	if err != nil {
		return nil, err
	}
	if port != whoisPort {
		return nil, fmt.Errorf("whois servers are reached on port %s only, not %s", whoisPort, port)
	}
	conn, err := dialWhois(d.ctx, network, address)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(d.ctx, func() { conn.Close() })
	return &limitedConn{Conn: conn, remaining: maxWhoisResponseBytes, stop: stop}, nil
}

// limitedConn is a connection that reads at most so many bytes, and stops closing itself when the turn ends
// once it's closed
type limitedConn struct {
	net.Conn
	remaining int
	stop      func() bool
}

func (c *limitedConn) Read(b []byte) (int, error) {
	if c.remaining <= 0 {
		return 0, io.EOF
	}
	if len(b) > c.remaining {
		b = b[:c.remaining]
	}
	n, err := c.Conn.Read(b)
	c.remaining -= n
	return n, err
}

func (c *limitedConn) Close() error {
	c.stop()
	return c.Conn.Close()
}
