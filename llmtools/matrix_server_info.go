package llmtools

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/testhooks"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/miekg/dns"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// MatrixServerInfoToolDefinition looks into Matrix homeservers: how one is found for federation and what it runs,
// or the servers of the room a turn happens in. It connects to servers a stranger can name, through the fetch
// guard, and servers report their own software, so its results are untrusted.
var MatrixServerInfoToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "matrix_server_info",
		Description: "Look into Matrix homeservers. Kinds: server: how a server is found for federation (its " +
			".well-known delegation, SRV records and port), whether its certificate is valid for that, the software " +
			"and version it runs, and its client .well-known: what you'd check when federation with it is broken. " +
			"room: the servers the members of this room are on, with the software each runs.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": {"type": "string", "enum": ["server", "room"]},
				"server": {"type": "string", "description": "server: the server's name, as in user IDs, such as matrix.org"}
			},
			"required": ["kind"]
		}`),
	},
	Handler:          handleMatrixServerInfoToolCall,
	ValidityDuration: 10 * time.Minute,
}

const (
	matrixTimeout = 10 * time.Second
	// maxRoomServers is how many of a room's servers room looks at
	maxRoomServers = 30
	// roomServerLookups is how many servers room looks at at once
	roomServerLookups = 6
	// maxWellKnownBytes is the most read of a .well-known file or a version
	maxWellKnownBytes = 64 << 10
)

func init() {
	for _, kind := range []string{"server", "room"} {
		metrics.InitializeMatrixServerInfo(kind)
	}
}

func handleMatrixServerInfoToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Kind   string `json:"kind"`
		Server string `json:"server"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received Matrix server info tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse Matrix server info tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	switch strings.ToLower(strings.TrimSpace(args.Kind)) {
	case "server":
		name := strings.ToLower(strings.TrimSpace(args.Server))
		name = strings.TrimPrefix(strings.TrimPrefix(name, "https://"), "http://")
		if strings.HasPrefix(name, "@") {
			// A user ID, such as @alice:example.org, names its server after its first colon
			if i := strings.Index(name, ":"); i >= 0 {
				name = name[i+1:]
			}
		}
		if name == "" {
			return "", errors.New("server is required: the server's name, such as matrix.org")
		}
		host, _, err := net.SplitHostPort(name)
		if err != nil {
			host = name
		}
		if refusal := checkInspectedHost(ctx, host); refusal != "" {
			return refusal, nil
		}
		report := discoverMatrixServer(ctx, name)
		metrics.RecordMatrixServerInfo("server", true)
		var sb strings.Builder
		sb.WriteString(webfetch.UntrustedLabel + "\n\n")
		sb.WriteString(report.String())
		return strings.TrimSuffix(sb.String(), "\n"), nil
	case "room":
		result, err := matrixRoomServers(ctx)
		metrics.RecordMatrixServerInfo("room", err == nil)
		return result, err
	default:
		return "", fmt.Errorf("unknown kind %q: use server or room", args.Kind)
	}
}

// matrixServerReport is what discovering a server found
type matrixServerReport struct {
	name string
	// steps say how the server was found, in order
	steps []string
	// target is where federation reaches the server, as host:port
	target string
	// certificate says whether the target's certificate is valid for the name it should be
	certificate string
	software    string
	version     string
	// problem is why the server couldn't be reached, if it couldn't
	problem string
	// client is the client .well-known's homeserver, if it has one
	client string
}

func (r matrixServerReport) String() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "**Matrix server %s**\n", r.name)
	for _, step := range r.steps {
		fmt.Fprintf(&sb, "- %s\n", step)
	}
	if r.target != "" {
		fmt.Fprintf(&sb, "Federation reaches it at: %s\n", r.target)
	}
	if r.certificate != "" {
		fmt.Fprintf(&sb, "Certificate: %s\n", r.certificate)
	}
	if r.software != "" {
		fmt.Fprintf(&sb, "Software: %s %s\n", r.software, r.version)
	}
	if r.problem != "" {
		fmt.Fprintf(&sb, "Problem: %s\n", r.problem)
	}
	if r.client != "" {
		fmt.Fprintf(&sb, "Client .well-known: homeserver %s\n", r.client)
	} else {
		sb.WriteString("Client .well-known: none\n")
	}
	return sb.String()
}

// matrixClient is the HTTP client for servers' .well-known files: it connects to public addresses only. Its
// connections aren't kept, since the next server asked is another.
func matrixClient() *http.Client {
	transport := &http.Transport{Proxy: nil, DialContext: inspectDial, TLSHandshakeTimeout: matrixTimeout,
		TLSClientConfig: &tls.Config{RootCAs: inspectRoots}, DisableKeepAlives: true}
	return &http.Client{Timeout: matrixTimeout, Transport: testhooks.Transport(otelhttp.NewTransport(transport)),
		CheckRedirect: func(_ *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			return nil
		}}
}

// getMatrixJSON reads a small JSON document from a server
func getMatrixJSON(ctx context.Context, client *http.Client, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", toolUserAgent())
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxWellKnownBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}

// discoverMatrixServer finds a server for federation as the Matrix spec says, and asks it what it runs:
//  1. a name with a port, or an IP address, is reached as it is
//  2. else /.well-known/matrix/server can delegate it to another host and port
//  3. else an SRV record, _matrix-fed._tcp (or the older _matrix._tcp), can
//  4. else the name is reached on port 8448
func discoverMatrixServer(ctx context.Context, name string) matrixServerReport {
	ctx, cancel := context.WithTimeout(ctx, 2*matrixTimeout)
	defer cancel()
	report := matrixServerReport{name: name}
	client := matrixClient()

	// The name the target's certificate has to be valid for, and the address connected to
	host, port, hasPort := name, "8448", false
	if h, p, err := net.SplitHostPort(name); err == nil {
		host, port, hasPort = h, p, true
	}

	// Clients find the server through its name's own HTTPS, whatever port federation uses
	var wellKnownClient struct {
		Homeserver struct {
			BaseURL string `json:"base_url"`
		} `json:"m.homeserver"`
	}
	if err := getMatrixJSON(ctx, client, "https://"+host+"/.well-known/matrix/client", &wellKnownClient); err == nil {
		report.client = wellKnownClient.Homeserver.BaseURL
	}
	certName, address := host, net.JoinHostPort(host, port)
	_, isIP := netip.ParseAddr(host)

	switch {
	case hasPort || isIP == nil:
		report.steps = append(report.steps, "Its name has a port or is an address, so it's reached as it is")
	default:
		var wellKnown struct {
			Server string `json:"m.server"`
		}
		err := getMatrixJSON(ctx, client, "https://"+host+"/.well-known/matrix/server", &wellKnown)
		switch {
		case err == nil && wellKnown.Server != "":
			report.steps = append(report.steps, fmt.Sprintf("/.well-known/matrix/server delegates it to %s", wellKnown.Server))
			delegated := wellKnown.Server
			if h, p, err := net.SplitHostPort(delegated); err == nil {
				certName, address = h, net.JoinHostPort(h, p)
			} else if srv := matrixSRV(ctx, delegated); srv != "" {
				report.steps = append(report.steps, fmt.Sprintf("an SRV record of %s points to %s", delegated, srv))
				certName, address = delegated, srv
			} else {
				certName, address = delegated, net.JoinHostPort(delegated, "8448")
			}
		default:
			if err != nil {
				report.steps = append(report.steps, fmt.Sprintf("No /.well-known/matrix/server (%s)", cutLine(err.Error(), 120)))
			} else {
				report.steps = append(report.steps, "/.well-known/matrix/server names no server")
			}
			if srv := matrixSRV(ctx, host); srv != "" {
				report.steps = append(report.steps, fmt.Sprintf("an SRV record points to %s", srv))
				address = srv
			} else {
				report.steps = append(report.steps, "No SRV record, so port 8448")
			}
		}
	}
	report.target = address

	// The federation API, over TLS that must be valid for certName, connecting to address
	addrHost, addrPort, _ := net.SplitHostPort(address)
	var verifyProblem string
	transport := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return inspectDial(ctx, network, net.JoinHostPort(addrHost, addrPort))
		},
		TLSClientConfig: &tls.Config{ServerName: certName, InsecureSkipVerify: true,
			// The chain is checked here, so an invalid one is reported rather than ending the request
			VerifyConnection: func(state tls.ConnectionState) error {
				intermediates := x509.NewCertPool()
				for _, cert := range state.PeerCertificates[1:] {
					intermediates.AddCert(cert)
				}
				opts := x509.VerifyOptions{DNSName: certName, Intermediates: intermediates, Roots: inspectRoots}
				if _, err := state.PeerCertificates[0].Verify(opts); err != nil {
					verifyProblem = certificateProblemText(err)
				}
				return nil
			}},
		TLSHandshakeTimeout: matrixTimeout,
		DisableKeepAlives:   true,
	}
	versionClient := &http.Client{Timeout: matrixTimeout, Transport: testhooks.Transport(otelhttp.NewTransport(transport)),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var version struct {
		Server struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"server"`
	}
	if err := getMatrixJSON(ctx, versionClient, "https://"+net.JoinHostPort(certName, addrPort)+"/_matrix/federation/v1/version", &version); err != nil {
		// The request's own URL would only repeat the target
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		report.problem = fmt.Sprintf("its federation API didn't answer: %s", cutLine(err.Error(), 200))
	} else {
		report.software, report.version = version.Server.Name, version.Server.Version
	}
	switch {
	case verifyProblem != "":
		report.certificate = fmt.Sprintf("not valid for %s: %s. Other servers refuse to federate with it.", certName, verifyProblem)
	case report.problem == "":
		report.certificate = fmt.Sprintf("valid for %s", certName)
	}
	return report
}

// matrixSRV finds a server's federation SRV record, the current or the older, as host:port
func matrixSRV(ctx context.Context, host string) string {
	if !isPublicDomain(host) {
		return ""
	}
	for _, prefix := range []string{"_matrix-fed._tcp.", "_matrix._tcp."} {
		answer := askDNS(ctx, dnsResolver(), prefix+host, "SRV")
		for _, rr := range answer.records {
			if srv, ok := rr.(*dns.SRV); ok {
				return net.JoinHostPort(strings.TrimSuffix(srv.Target, "."), strconv.Itoa(int(srv.Port)))
			}
		}
	}
	return ""
}

// matrixRoomServers lists the servers of the room the turn happens in, with what each runs. The members are the
// turn's, as find_room_members gets them, never a room the model names: the members of a room are its metadata,
// which only its own turns see. Their servers are the room's, not names the model chose, so the provenance rule
// doesn't hold them back.
func matrixRoomServers(ctx context.Context) (string, error) {
	members, ok := ctx.Value("room_members").([]RoomMember)
	if !ok {
		log.Error().Ctx(ctx).Msg("No room members in the tool context")
		return "", errors.New("the members of this room aren't known")
	}
	counts := map[string]int{}
	for _, member := range members {
		if i := strings.Index(member.UserID, ":"); i >= 0 {
			counts[member.UserID[i+1:]]++
		}
	}
	servers := make([]string, 0, len(counts))
	for server := range counts {
		servers = append(servers, server)
	}
	sort.Slice(servers, func(i, j int) bool {
		if counts[servers[i]] != counts[servers[j]] {
			return counts[servers[i]] > counts[servers[j]]
		}
		return servers[i] < servers[j]
	})
	looked := servers[:min(len(servers), maxRoomServers)]

	reports := make([]matrixServerReport, len(looked))
	sem := make(chan struct{}, roomServerLookups)
	var wg sync.WaitGroup
	for i, server := range looked {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			host, _, err := net.SplitHostPort(server)
			if err != nil {
				host = server
			}
			if refusal := checkInspectedHost(context.Background(), host); refusal != "" {
				reports[i] = matrixServerReport{name: server, problem: "it isn't a public host, so it wasn't asked"}
				return
			}
			reports[i] = discoverMatrixServer(ctx, server)
		}()
	}
	wg.Wait()

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "**The servers of this room's %s**: %d\n", countOf(len(members), "member", "members"), len(servers))
	if len(servers) > len(looked) {
		fmt.Fprintf(&sb, "The %d with the most members were asked.\n", len(looked))
	}
	for i, report := range reports {
		fmt.Fprintf(&sb, "\n%s (%s): ", report.name, countOf(counts[looked[i]], "member", "members"))
		switch {
		case report.software != "":
			fmt.Fprintf(&sb, "%s %s", report.software, report.version)
			if strings.HasPrefix(report.certificate, "not valid") {
				sb.WriteString(", but its certificate isn't valid")
			}
		default:
			sb.WriteString(report.problem)
		}
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}
