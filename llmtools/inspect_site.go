package llmtools

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/testhooks"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// InspectSiteToolDefinition inspects a website from the outside: its TLS and certificates, how it answers over
// HTTP, and the certificates issued for it. It connects to hosts the model names, so it checks the provenance
// rule and connects through the fetch guard. What servers send is theirs to choose, so its results are untrusted.
var InspectSiteToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "inspect_site",
		Description: "Inspect a website from the outside, as a sysadmin would. Kinds: tls: its TLS connection and " +
			"certificate chain: version, cipher, ALPN, each certificate's names, issuer and expiry, and whether the " +
			"chain is valid. http: how a URL answers: each redirect, the final status and protocol, the timings, and " +
			"the headers that matter for security, caching and the server; not the page itself. certificates: the " +
			"valid certificates issued for a domain and its subdomains, from Certificate Transparency logs, with the " +
			"names they cover.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": {"type": "string", "enum": ["tls", "http", "certificates"]},
				"host": {"type": "string", "description": "tls: the host, with a port when it isn't 443, such as example.com or mail.example.com:993. certificates: the domain"},
				"url": {"type": "string", "description": "http: the URL to request"}
			},
			"required": ["kind"]
		}`),
	},
	Handler:          handleInspectSiteToolCall,
	ValidityDuration: 5 * time.Minute,
}

const (
	inspectTimeout = 10 * time.Second
	// maxInspectRedirects is how many redirects http follows
	maxInspectRedirects = 10
	// maxListedNames is how many of a certificate's names, or a domain's, are listed
	maxListedNames = 12
	// maxListedIssuances is how many of a domain's latest certificates are listed
	maxListedIssuances = 10
	certSpotterAPI     = "https://api.certspotter.com/v1/issuances"
	// certSpotterPage is how many certificates a page of Cert Spotter's has, and maxCertSpotterPages how many pages
	// are read. Cert Spotter limits how often the bot may ask without a key.
	certSpotterPage     = 100
	maxCertSpotterPages = 4
)

// inspectPorts are the ports tls connects to: those TLS is served on. It's not for scanning other ports.
var inspectPorts = map[string]bool{"443": true, "8443": true, "853": true, "465": true, "993": true, "995": true,
	"636": true, "5061": true, "8448": true, "6697": true}

func init() {
	for _, kind := range []string{"tls", "http", "certificates"} {
		metrics.InitializeInspectSite(kind)
	}
}

func handleInspectSiteToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Kind string `json:"kind"`
		Host string `json:"host"`
		URL  string `json:"url"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received inspect site tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse inspect site tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	var result string
	var err error
	switch kind {
	case "tls":
		result, err = inspectTLS(ctx, args.Host)
	case "http":
		result, err = inspectHTTP(ctx, args.URL)
	case "certificates":
		result, err = inspectCertificates(ctx, args.Host)
	default:
		return "", fmt.Errorf("unknown kind %q: use tls, http or certificates", args.Kind)
	}
	metrics.RecordInspectSite(kind, err == nil)
	return result, err
}

// toolResolver resolves names with the resolver dns_lookup asks (SIIKABOT_DNS_RESOLVER), rather than the
// system's, which knows the bot's own network's names
func toolResolver() *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: dnsTimeout}).DialContext(ctx, network, dnsResolver())
	}}
}

// inspectDial connects to a host the model named: to public addresses only, resolving names with toolResolver. A
// variable so tests can connect to servers of their own.
var inspectDial = func(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := webfetch.GuardedDialer(inspectTimeout)
	dialer.Resolver = toolResolver()
	return dialer.DialContext(ctx, network, address)
}

// inspectRoots are the roots certificates are verified against: the system's, unless a test gives its own
var inspectRoots *x509.CertPool

// checkInspectedHost checks that a host may be inspected: a public name the turn has seen, or a public address
func checkInspectedHost(ctx context.Context, host string) string {
	if !webfetch.ProvenanceFrom(ctx).AllowsName(host) {
		log.Info().Ctx(ctx).Str("host", host).Msg("Refused to inspect a host the turn hasn't seen")
		return webfetch.DeniedNameMessage
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if !addr.IsGlobalUnicast() || addr.IsPrivate() {
			return fmt.Sprintf("%s isn't a public address. This tool inspects only public hosts.", host)
		}
		return ""
	}
	if !isPublicDomain(host) {
		return fmt.Sprintf("%s isn't a public domain name. This tool inspects only public hosts, under a public "+
			"suffix such as .com or .fi.", host)
	}
	return ""
}

// inspectTLS connects to a host and reports its TLS connection and certificate chain
func inspectTLS(ctx context.Context, hostPort string) (string, error) {
	hostPort = strings.TrimSpace(hostPort)
	if hostPort == "" {
		return "", errors.New("host is required for tls")
	}
	if strings.Contains(hostPort, "://") {
		if u, err := url.Parse(hostPort); err == nil {
			hostPort = u.Host
		}
	}
	host, port, err := net.SplitHostPort(hostPort)
	if err != nil {
		host, port = strings.Trim(hostPort, "[]"), "443"
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if !inspectPorts[port] {
		return fmt.Sprintf("Port %s isn't one TLS is commonly served on, so the tool won't connect to it. It connects to "+
			"443, 8443, 853, 465, 993, 995, 636, 5061, 6697 and 8448.", port), nil
	}
	if refusal := checkInspectedHost(ctx, host); refusal != "" {
		return refusal, nil
	}

	ctx, cancel := context.WithTimeout(ctx, inspectTimeout)
	defer cancel()
	start := time.Now()
	conn, err := inspectDial(ctx, "tcp", net.JoinHostPort(host, port))
	if err != nil {
		return fmt.Sprintf("The bot couldn't connect to %s: %v", net.JoinHostPort(host, port), err), nil
	}
	defer conn.Close()
	connected := time.Since(start)

	// The chain is verified after the handshake, so a chain that isn't valid is still shown, with why
	serverName := host
	if _, err := netip.ParseAddr(host); err == nil {
		serverName = ""
	}
	client := tls.Client(conn, &tls.Config{ServerName: serverName, InsecureSkipVerify: true, NextProtos: []string{"h2", "http/1.1"}})
	if err := client.HandshakeContext(ctx); err != nil {
		return fmt.Sprintf("%s accepted the connection, but the TLS handshake failed: %v", net.JoinHostPort(host, port), err), nil
	}
	state := client.ConnectionState()
	handshake := time.Since(start) - connected

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "**TLS of %s** (%s, connected in %s, handshake %s)\n", net.JoinHostPort(host, port),
		conn.RemoteAddr(), connected.Round(time.Millisecond), handshake.Round(time.Millisecond))
	fmt.Fprintf(&sb, "Version: %s | Cipher: %s | ALPN: %s | OCSP stapled: %v\n", tls.VersionName(state.Version),
		tls.CipherSuiteName(state.CipherSuite), orNone(state.NegotiatedProtocol), len(state.OCSPResponse) > 0)

	if len(state.PeerCertificates) == 0 {
		sb.WriteString("The server sent no certificate.")
		return sb.String(), nil
	}
	intermediates := x509.NewCertPool()
	for _, cert := range state.PeerCertificates[1:] {
		intermediates.AddCert(cert)
	}
	leaf := state.PeerCertificates[0]
	_, verifyErr := leaf.Verify(x509.VerifyOptions{DNSName: host, Intermediates: intermediates, Roots: inspectRoots})
	if verifyErr != nil {
		fmt.Fprintf(&sb, "Valid: no, %s\n", certificateProblemText(verifyErr))
	} else {
		fmt.Fprintf(&sb, "Valid: yes, for %s, chaining to a trusted root\n", host)
	}

	now := time.Now()
	for i, cert := range state.PeerCertificates {
		role := "Leaf"
		if i > 0 {
			role = fmt.Sprintf("Intermediate %d", i)
		}
		fmt.Fprintf(&sb, "\n%s: %s\n", role, cert.Subject.String())
		if names := cert.DNSNames; len(names) > 0 {
			listed := names[:min(len(names), maxListedNames)]
			fmt.Fprintf(&sb, "  Names: %s", strings.Join(listed, ", "))
			if len(names) > len(listed) {
				fmt.Fprintf(&sb, " and %d more", len(names)-len(listed))
			}
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "  Issuer: %s\n", cert.Issuer.String())
		days := int(cert.NotAfter.Sub(now).Hours() / 24)
		fmt.Fprintf(&sb, "  Valid %s to %s (%s), %s, signed with %s\n", cert.NotBefore.Format("2006-01-02"),
			cert.NotAfter.Format("2006-01-02"), daysLeft(days), publicKeyText(cert), cert.SignatureAlgorithm)
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// orNone is a value, or "none" when it's empty
func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

// daysLeft says how long a certificate has left
func daysLeft(days int) string {
	if days < 0 {
		return fmt.Sprintf("expired %d days ago", -days)
	}
	return fmt.Sprintf("%d days left", days)
}

// publicKeyText names a certificate's key: its algorithm and size
func publicKeyText(cert *x509.Certificate) string {
	switch key := cert.PublicKey.(type) {
	case *rsa.PublicKey:
		return fmt.Sprintf("RSA %d key", key.N.BitLen())
	case *ecdsa.PublicKey:
		return fmt.Sprintf("ECDSA %s key", key.Curve.Params().Name)
	case ed25519.PublicKey:
		return "Ed25519 key"
	}
	return cert.PublicKeyAlgorithm.String() + " key"
}

// certificateProblemText says why a chain isn't valid
func certificateProblemText(err error) string {
	var hostErr x509.HostnameError
	var authErr x509.UnknownAuthorityError
	var invalidErr x509.CertificateInvalidError
	switch {
	case errors.As(err, &hostErr):
		return "the certificate isn't for this name: " + err.Error()
	case errors.As(err, &authErr):
		return "the chain doesn't lead to a trusted root (self-signed, or an intermediate is missing): " + err.Error()
	case errors.As(err, &invalidErr) && invalidErr.Reason == x509.Expired:
		return "a certificate has expired or isn't valid yet: " + err.Error()
	}
	return err.Error()
}

// inspectedHeaders are the response headers http shows: those that matter for security, caching and the server
var inspectedHeaders = []string{
	"Server", "Content-Type", "Content-Length", "Cache-Control", "Age", "Expires", "ETag", "Last-Modified", "Vary",
	"Strict-Transport-Security", "Content-Security-Policy", "X-Frame-Options", "X-Content-Type-Options",
	"Referrer-Policy", "Permissions-Policy", "Cross-Origin-Opener-Policy", "Access-Control-Allow-Origin",
	"Alt-Svc", "Via", "X-Cache", "CF-Cache-Status", "CF-Ray", "X-Served-By", "X-Powered-By", "Set-Cookie",
}

// inspectHTTP requests a URL, following its redirects one by one, and reports how each step answered, with the
// final answer's headers and timings
func inspectHTTP(ctx context.Context, rawURL string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return "", fmt.Errorf("url must be an http:// or https:// URL, not %q", rawURL)
	}
	if !webfetch.ProvenanceFrom(ctx).Allows(u) {
		log.Info().Ctx(ctx).Str("url", u.String()).Msg("Refused to inspect a URL the turn hasn't seen")
		return "This URL hasn't appeared in the conversation or in a tool result. Once a turn has read content from " +
			"the web, the bot requests only URLs it has seen, so that content can't make it send what the room said " +
			"to addresses of its own. Ask the user for the URL instead.", nil
	}
	if refusal := checkInspectedHost(ctx, strings.ToLower(u.Hostname())); refusal != "" {
		return refusal, nil
	}

	transport := &http.Transport{Proxy: nil, DialContext: inspectDial, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: inspectTimeout, DisableCompression: true, TLSClientConfig: &tls.Config{RootCAs: inspectRoots}}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   inspectTimeout,
		Transport: testhooks.Transport(otelhttp.NewTransport(transport)),
		// Each redirect is a step of its own, to be shown
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "**HTTP of %s**\n", u)
	current := u
	for hop := 0; ; hop++ {
		var dnsStart, connectStart, tlsStart, sent time.Time
		var dnsTook, connectTook, tlsTook time.Duration
		trace := &httptrace.ClientTrace{
			DNSStart:          func(httptrace.DNSStartInfo) { dnsStart = time.Now() },
			DNSDone:           func(httptrace.DNSDoneInfo) { dnsTook = time.Since(dnsStart) },
			ConnectStart:      func(string, string) { connectStart = time.Now() },
			ConnectDone:       func(string, string, error) { connectTook = time.Since(connectStart) },
			TLSHandshakeStart: func() { tlsStart = time.Now() },
			TLSHandshakeDone:  func(tls.ConnectionState, error) { tlsTook = time.Since(tlsStart) },
			WroteRequest:      func(httptrace.WroteRequestInfo) { sent = time.Now() },
		}
		req, err := http.NewRequestWithContext(httptrace.WithClientTrace(ctx, trace), http.MethodGet, current.String(), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("User-Agent", toolUserAgent())
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			fmt.Fprintf(&sb, "\n%s: no answer: %v", current, err)
			return sb.String(), nil
		}
		firstByte := time.Since(sent)
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		took := time.Since(start)

		location := resp.Header.Get("Location")
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && location != "" {
			next, err := current.Parse(location)
			if err != nil {
				fmt.Fprintf(&sb, "\n%s: %s, to %q, which isn't a URL", current, resp.Status, location)
				return sb.String(), nil
			}
			fmt.Fprintf(&sb, "\n%s: %s → %s (%s)", current, resp.Status, next, took.Round(time.Millisecond))
			if hop+1 == maxInspectRedirects {
				fmt.Fprintf(&sb, "\nStopped after %d redirects.", maxInspectRedirects)
				return sb.String(), nil
			}
			current = next
			continue
		}

		fmt.Fprintf(&sb, "\n%s: %s, %s\n", current, resp.Status, resp.Proto)
		var timings []string
		for _, t := range []struct {
			name string
			took time.Duration
		}{{"DNS", dnsTook}, {"connect", connectTook}, {"TLS", tlsTook}, {"first byte", firstByte}, {"in all", took}} {
			if t.took > 0 {
				timings = append(timings, fmt.Sprintf("%s %s", t.name, t.took.Round(time.Millisecond)))
			}
		}
		fmt.Fprintf(&sb, "Timings: %s\n", strings.Join(timings, ", "))
		if resp.TLS != nil {
			fmt.Fprintf(&sb, "TLS: %s, %s\n", tls.VersionName(resp.TLS.Version), tls.CipherSuiteName(resp.TLS.CipherSuite))
		}
		sb.WriteString("Headers:\n")
		shown := 0
		for _, name := range inspectedHeaders {
			values := resp.Header.Values(name)
			if len(values) == 0 {
				continue
			}
			shown++
			if name == "Set-Cookie" {
				// Cookies are named only: their values are the server's business
				var cookies []string
				for _, v := range values {
					cookieName, _, _ := strings.Cut(v, "=")
					cookies = append(cookies, cookieName)
				}
				fmt.Fprintf(&sb, "  Set-Cookie: %s\n", strings.Join(cookies, ", "))
				continue
			}
			fmt.Fprintf(&sb, "  %s: %s\n", name, cutLine(strings.Join(values, ", "), 200))
		}
		if shown == 0 {
			sb.WriteString("  None of those that matter for security, caching or the server.\n")
		}
		var missing []string
		if u.Scheme == "https" || current.Scheme == "https" {
			for _, name := range []string{"Strict-Transport-Security", "Content-Security-Policy", "X-Content-Type-Options"} {
				if resp.Header.Get(name) == "" {
					missing = append(missing, name)
				}
			}
		}
		if len(missing) > 0 {
			fmt.Fprintf(&sb, "Not sent: %s\n", strings.Join(missing, ", "))
		}
		return strings.TrimSuffix(sb.String(), "\n"), nil
	}
}

// inspectCertificates lists the valid certificates issued for a domain and its subdomains, from Cert Spotter's
// index of the Certificate Transparency logs. The domain goes to Cert Spotter, not to the domain itself.
func inspectCertificates(ctx context.Context, domain string) (string, error) {
	domain = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	if domain == "" {
		return "", errors.New("host is required for certificates: the domain")
	}
	if !isPublicDomain(domain) {
		return fmt.Sprintf("%s isn't a public domain name.", domain), nil
	}
	type issuance struct {
		ID        string   `json:"id"`
		DNSNames  []string `json:"dns_names"`
		NotBefore string   `json:"not_before"`
		NotAfter  string   `json:"not_after"`
		Revoked   bool     `json:"revoked"`
		Issuer    struct {
			FriendlyName string `json:"friendly_name"`
			Name         string `json:"name"`
		} `json:"issuer"`
	}
	// Cert Spotter lists the oldest first, a page at a time, so the latest are on the last pages
	var issuances []issuance
	more := false
	for page := 0; page < maxCertSpotterPages; page++ {
		params := url.Values{"domain": {domain}, "include_subdomains": {"true"}, "expand": {"dns_names", "issuer"}}
		if len(issuances) > 0 {
			params.Set("after", issuances[len(issuances)-1].ID)
		}
		var batch []issuance
		err := getJSON(ctx, certSpotterAPI+"?"+params.Encode(), fetchOptions{MaxBytes: 8 << 20}, &batch)
		switch code := statusCode(err); {
		case code == http.StatusTooManyRequests && len(issuances) == 0:
			return "Cert Spotter is limiting how often the bot may ask. Try again in a while.", nil
		case code == http.StatusTooManyRequests:
			// What was read so far is still worth showing
			more = true
		case code == http.StatusBadRequest:
			return fmt.Sprintf("Cert Spotter can't look up %s: it takes a registered domain or a name under one.", domain), nil
		case err != nil:
			return "", fmt.Errorf("failed to ask Cert Spotter: %w", err)
		}
		issuances = append(issuances, batch...)
		if err != nil || len(batch) < certSpotterPage {
			break
		}
		more = page == maxCertSpotterPages-1
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	if len(issuances) == 0 {
		fmt.Fprintf(&sb, "No valid certificates for %s or its subdomains are in the Certificate Transparency logs.", domain)
		return sb.String(), nil
	}
	count := strconv.Itoa(len(issuances))
	if more {
		count = "at least " + count
	}
	fmt.Fprintf(&sb, "**Valid certificates for %s and its subdomains** (Certificate Transparency logs, via Cert Spotter): %s\n",
		domain, count)

	names := map[string]bool{}
	issuers := map[string]int{}
	revoked := 0
	for _, issuance := range issuances {
		for _, name := range issuance.DNSNames {
			names[name] = true
		}
		issuer := issuance.Issuer.FriendlyName
		if issuer == "" {
			issuer = issuance.Issuer.Name
		}
		issuers[issuer]++
		if issuance.Revoked {
			revoked++
		}
	}
	var issuerList []string
	for issuer, n := range issuers {
		issuerList = append(issuerList, fmt.Sprintf("%s (%d)", issuer, n))
	}
	sort.Strings(issuerList)
	fmt.Fprintf(&sb, "Issuers: %s\n", strings.Join(issuerList, ", "))
	if revoked > 0 {
		fmt.Fprintf(&sb, "Revoked: %d\n", revoked)
	}
	nameList := make([]string, 0, len(names))
	for name := range names {
		nameList = append(nameList, name)
	}
	sort.Strings(nameList)
	const maxDomainNames = 40
	fmt.Fprintf(&sb, "Names (%d): %s", len(nameList), strings.Join(nameList[:min(len(nameList), maxDomainNames)], ", "))
	if len(nameList) > maxDomainNames {
		fmt.Fprintf(&sb, " and %d more", len(nameList)-maxDomainNames)
	}
	if more {
		sb.WriteString("\n\nThe latest issued among these, though there are more:\n")
	} else {
		sb.WriteString("\n\nThe latest issued:\n")
	}
	sort.Slice(issuances, func(i, j int) bool { return issuances[i].NotBefore > issuances[j].NotBefore })
	for _, issuance := range issuances[:min(len(issuances), maxListedIssuances)] {
		listed := issuance.DNSNames[:min(len(issuance.DNSNames), 4)]
		more := ""
		if len(issuance.DNSNames) > len(listed) {
			more = fmt.Sprintf(" and %d more", len(issuance.DNSNames)-len(listed))
		}
		issuer := issuance.Issuer.FriendlyName
		if issuer == "" {
			issuer = issuance.Issuer.Name
		}
		fmt.Fprintf(&sb, "- %s%s: %s, %s to %s\n", strings.Join(listed, ", "), more, issuer, shortDate(issuance.NotBefore),
			shortDate(issuance.NotAfter))
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}
