package llmtools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/netip"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/miekg/dns"
	"github.com/rs/zerolog/log"
	"golang.org/x/net/publicsuffix"
)

// dnsTimeout bounds a whole DNS lookup, every record type included
const dnsTimeout = 10 * time.Second

// dnsResolver is the resolver lookups ask, as host:port: SIIKABOT_DNS_RESOLVER, a variable so tests can give it a
// DNS server of their own
var dnsResolver = func() string { return config.DNSResolver }

// dnsTypes are the record types the tool looks up, by the name the model asks with
var dnsTypes = map[string]uint16{
	"A": dns.TypeA, "AAAA": dns.TypeAAAA, "CNAME": dns.TypeCNAME, "MX": dns.TypeMX, "NS": dns.TypeNS,
	"TXT": dns.TypeTXT, "SOA": dns.TypeSOA, "CAA": dns.TypeCAA, "SRV": dns.TypeSRV, "PTR": dns.TypePTR,
	"DS": dns.TypeDS, "HTTPS": dns.TypeHTTPS,
}

// dnsAllTypes are the types ALL looks up. SRV needs a service's name, such as _matrix-fed._tcp.example.org, PTR an
// address, and DS is asked of the parent zone, so they're asked for by name.
var dnsAllTypes = []string{"A", "AAAA", "CNAME", "MX", "NS", "TXT", "SOA", "CAA", "HTTPS"}

// DNSToolDefinition looks up DNS records from a public resolver
var DNSToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "dns_lookup",
		Description: "Look up a public domain name's DNS records, or an IP address's reverse DNS name, from a public " +
			"resolver. Each answer gives its records with their TTLs, the response code (such as NXDOMAIN for a name " +
			"that doesn't exist) and whether the resolver validated it with DNSSEC.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"domain": {
					"type": "string",
					"description": "The name to look up, such as example.com or _matrix-fed._tcp.example.org, or an IP address for its PTR record"
				},
				"record_type": {
					"type": "string",
					"enum": ["A", "AAAA", "CNAME", "MX", "NS", "TXT", "SOA", "CAA", "SRV", "PTR", "DS", "HTTPS", "ALL"],
					"description": "The record type. ALL (the default) asks for A, AAAA, CNAME, MX, NS, TXT, SOA, CAA and HTTPS."
				}
			},
			"required": ["domain"]
		}`),
	},
	Handler:          handleDNSToolCall,
	ValidityDuration: 5 * time.Minute,
}

// handleDNSToolCall handles DNS lookup tool calls
func handleDNSToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Domain     string `json:"domain"`
		RecordType string `json:"record_type"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received DNS lookup tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse DNS tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}

	domain := strings.TrimSuffix(strings.TrimSpace(args.Domain), ".")
	if domain == "" {
		return "", fmt.Errorf("domain is required")
	}
	recordType := strings.ToUpper(strings.TrimSpace(args.RecordType))
	if recordType == "" {
		recordType = "ALL"
	}
	types := []string{recordType}
	if recordType == "ALL" {
		types = dnsAllTypes
	} else if _, ok := dnsTypes[recordType]; !ok {
		return "", fmt.Errorf("invalid record type: %s (valid types: A, AAAA, CNAME, MX, NS, TXT, SOA, CAA, SRV, PTR, DS, HTTPS, ALL)", recordType)
	}

	// A lookup reaches whoever runs the name's DNS, so it's a way to send data out, like a fetch
	if !webfetch.ProvenanceFrom(ctx).AllowsName(domain) {
		log.Info().Ctx(ctx).Str("domain", domain).Msg("Refused a DNS lookup of a name the turn hasn't seen")
		return webfetch.DeniedNameMessage, nil
	}

	// An address is looked up as its reverse name, for its PTR record
	name := domain
	if addr, err := netip.ParseAddr(domain); err == nil {
		addr = addr.Unmap()
		if !addr.IsGlobalUnicast() || addr.IsPrivate() {
			log.Info().Ctx(ctx).Str("address", domain).Msg("Refused a reverse DNS lookup of an address that isn't public")
			return fmt.Sprintf("%s isn't a public address. This tool looks up only public names and addresses, and "+
				"never the bot's own network's.", domain), nil
		}
		reverse, err := dns.ReverseAddr(addr.String())
		if err != nil {
			return "", fmt.Errorf("failed to make the reverse name of %s: %w", domain, err)
		}
		name, types = strings.TrimSuffix(reverse, "."), []string{"PTR"}
	} else if !isPublicDomain(domain) {
		log.Info().Ctx(ctx).Str("domain", domain).Msg("Refused a DNS lookup of a name that isn't public")
		return fmt.Sprintf("%s isn't a public domain name. This tool looks up only names under a public suffix, "+
			"such as .com or .fi, and never the bot's own network's names.", domain), nil
	}

	log.Debug().Ctx(ctx).Str("domain", name).Strs("record_types", types).Msg("Performing DNS lookup")

	ctx, cancel := context.WithTimeout(ctx, dnsTimeout)
	defer cancel()
	resolver := dnsResolver()
	answers := make([]dnsAnswer, len(types))
	var wg sync.WaitGroup
	for i, t := range types {
		wg.Add(1)
		go func() {
			defer wg.Done()
			answers[i] = askDNS(ctx, resolver, name, t)
		}()
	}
	wg.Wait()

	var sb strings.Builder
	fmt.Fprintf(&sb, "**DNS lookup of %s**, asked from the resolver at %s\n\n", name, resolver)
	// Whoever runs the domain writes its records, TXT records especially
	sb.WriteString(webfetch.UntrustedLabel + "\n")
	for _, answer := range answers {
		sb.WriteString("\n" + answer.String())
	}

	result := strings.TrimSuffix(sb.String(), "\n")
	log.Debug().Ctx(ctx).Str("domain", name).Str("record_type", recordType).Int("response_length", len(result)).Msg("DNS lookup completed")
	return result, nil
}

// dnsAnswer is what the resolver answered for one record type
type dnsAnswer struct {
	recordType string
	// name is the name asked about, fully qualified
	name      string
	err       error
	rcode     int
	validated bool
	records   []dns.RR
}

// askDNS asks the resolver for a name's records of one type, over UDP, and over TCP when the answer doesn't fit
func askDNS(ctx context.Context, resolver, name, recordType string) dnsAnswer {
	query := new(dns.Msg)
	query.SetQuestion(dns.Fqdn(name), dnsTypes[recordType])
	query.RecursionDesired = true
	// Asks the resolver to say whether it validated the answer with DNSSEC, without the signatures themselves
	query.AuthenticatedData = true
	query.SetEdns0(4096, false)

	answer := dnsAnswer{recordType: recordType, name: dns.Fqdn(name)}
	client := &dns.Client{Net: "udp", Timeout: dnsTimeout}
	resp, _, err := client.ExchangeContext(ctx, query, resolver)
	if err == nil && resp.Truncated {
		client.Net = "tcp"
		resp, _, err = client.ExchangeContext(ctx, query, resolver)
	}
	if err != nil {
		log.Debug().Ctx(ctx).Err(err).Str("domain", name).Str("record_type", recordType).Msg("A DNS query failed")
		answer.err = err
		return answer
	}
	answer.rcode = resp.Rcode
	answer.validated = resp.AuthenticatedData
	answer.records = resp.Answer
	return answer
}

// String writes an answer out: its records, or why there are none
func (a dnsAnswer) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "**%s**: ", a.recordType)
	if a.err != nil {
		fmt.Fprintf(&sb, "the lookup failed: %v\n", a.err)
		return sb.String()
	}
	rcode := dns.RcodeToString[a.rcode]
	switch {
	case a.rcode == dns.RcodeNameError:
		sb.WriteString("NXDOMAIN, the name doesn't exist")
	case a.rcode != dns.RcodeSuccess:
		sb.WriteString(rcode + ", the resolver couldn't answer")
	case len(a.records) == 0:
		sb.WriteString("NOERROR, no records of this type")
	default:
		sb.WriteString("NOERROR")
	}
	if a.validated {
		sb.WriteString(", validated with DNSSEC")
	}
	sb.WriteString("\n")
	for _, rr := range a.records {
		fmt.Fprintf(&sb, "%s (TTL %d)\n", dnsRecordText(rr, a.recordType, a.name), rr.Header().Ttl)
	}
	return sb.String()
}

// dnsRecordText writes a record's data. A record of another name or type than the one asked for, such as the
// CNAME an alias's A records come through and the A records of its target, says its name and type.
func dnsRecordText(rr dns.RR, asked, name string) string {
	var text string
	switch r := rr.(type) {
	case *dns.A:
		text = r.A.String()
	case *dns.AAAA:
		text = r.AAAA.String()
	case *dns.CNAME:
		text = r.Target
	case *dns.MX:
		text = fmt.Sprintf("%d %s", r.Preference, r.Mx)
	case *dns.NS:
		text = r.Ns
	case *dns.PTR:
		text = r.Ptr
	case *dns.TXT:
		quoted := make([]string, len(r.Txt))
		for i, t := range r.Txt {
			quoted[i] = fmt.Sprintf("%q", t)
		}
		text = strings.Join(quoted, " ")
	case *dns.SOA:
		text = fmt.Sprintf("primary %s, contact %s, serial %d, refresh %d, retry %d, expire %d, negative TTL %d",
			r.Ns, r.Mbox, r.Serial, r.Refresh, r.Retry, r.Expire, r.Minttl)
	case *dns.CAA:
		text = fmt.Sprintf("%d %s %q", r.Flag, r.Tag, r.Value)
	case *dns.SRV:
		text = fmt.Sprintf("priority %d, weight %d, port %d, %s", r.Priority, r.Weight, r.Port, r.Target)
	default:
		// DS, HTTPS and others are written as their zone-file data
		text = strings.TrimSpace(strings.TrimPrefix(rr.String(), rr.Header().String()))
	}
	if typ := dns.TypeToString[rr.Header().Rrtype]; typ != asked || !strings.EqualFold(rr.Header().Name, name) {
		return fmt.Sprintf("%s %s %s", rr.Header().Name, typ, text)
	}
	return text
}

// isPublicDomain reports whether a name is under a public suffix, such as .com, .fi or github.io. Anything
// else, such as a single word, .internal or .local, can only be one of the bot's own network's names, which the
// resolver the bot uses would give away.
func isPublicDomain(domain string) bool {
	domain = strings.ToLower(strings.TrimSuffix(domain, "."))
	if domain == "" {
		return false
	}
	if _, err := netip.ParseAddr(domain); err == nil {
		return false
	}
	suffix, icann := publicsuffix.PublicSuffix(domain)
	if suffix == "home.arpa" || strings.HasSuffix(suffix, ".home.arpa") {
		// Reserved for home networks, though ICANN manages .arpa
		return false
	}
	return icann || strings.Contains(suffix, ".")
}
