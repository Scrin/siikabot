package fakenet

import (
	"net"
	"strings"
	"sync"

	"github.com/miekg/dns"
)

// dnsServer is the stand-in's DNS server, which the bot's DNS lookups are pointed at (SIIKABOT_DNS_RESOLVER), on UDP
// and TCP at the same address. Every name it's asked about doesn't exist, and it records the names asked for.
type dnsServer struct {
	udp, tcp *dns.Server
	addr     string

	mu    sync.Mutex
	asked []string
}

// startDNS starts the DNS server on a free port of loopback, UDP and TCP alike
func startDNS() *dnsServer {
	s := &dnsServer{}
	for {
		conn, err := net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			panic("fakenet: can't listen for DNS on UDP: " + err.Error())
		}
		listener, err := net.Listen("tcp", conn.LocalAddr().String())
		if err != nil {
			// The port is taken on TCP: try another
			conn.Close()
			continue
		}
		s.addr = conn.LocalAddr().String()
		s.udp = &dns.Server{PacketConn: conn, Handler: s}
		s.tcp = &dns.Server{Listener: listener, Handler: s}
		break
	}
	go func() { _ = s.udp.ActivateAndServe() }()
	go func() { _ = s.tcp.ActivateAndServe() }()
	return s
}

func (s *dnsServer) ServeDNS(w dns.ResponseWriter, query *dns.Msg) {
	resp := new(dns.Msg)
	resp.SetReply(query)
	resp.Rcode = dns.RcodeNameError
	if len(query.Question) > 0 {
		s.mu.Lock()
		s.asked = append(s.asked, strings.ToLower(query.Question[0].Name))
		s.mu.Unlock()
	}
	_ = w.WriteMsg(resp)
}

func (s *dnsServer) close() {
	_ = s.udp.Shutdown()
	_ = s.tcp.Shutdown()
}

// DNSAddr is the address of the stand-in's DNS server, as host:port
func (n *Net) DNSAddr() string {
	return n.dns.addr
}

// DNSQueries returns the names the bot asked the stand-in's DNS server about, fully qualified
func (n *Net) DNSQueries() []string {
	n.dns.mu.Lock()
	defer n.dns.mu.Unlock()
	return append([]string(nil), n.dns.asked...)
}
