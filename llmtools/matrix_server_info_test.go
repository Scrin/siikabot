package llmtools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Scrin/siikabot/webfetch"
)

// The Matrix server tool, against a homeserver of the test's own: every connection goes to it, whatever host it
// was for, and DNS to the fake DNS server, which has an SRV record for _matrix-fed._tcp.example.com

// matrixServer serves the parts of a homeserver discovery reads, for every host, delegating the hosts in
// delegations with .well-known
func matrixServer(delegations map[string]string) *httptest.Server {
	return httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/matrix/server":
			delegation, ok := delegations[r.Host]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprintf(w, `{"m.server":%q}`, delegation)
		case "/.well-known/matrix/client":
			fmt.Fprint(w, `{"m.homeserver":{"base_url":"https://matrix-client.example.com"}}`)
		case "/_matrix/federation/v1/version":
			fmt.Fprint(w, `{"server":{"name":"Synapse","version":"1.165.0"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

// A server that delegates with .well-known is reached where it says, and its certificate must be for that name
func TestMatrixServerWithWellKnown(t *testing.T) {
	useFakeDNS(t)
	server := matrixServer(map[string]string{"example.com": "example.com:443"})
	defer server.Close()
	dialled := useInspectedServer(t, server)

	result := call(t, handleMatrixServerInfoToolCall, `{"kind":"server","server":"@alice:example.com"}`)
	if !strings.HasPrefix(result, webfetch.UntrustedLabel) {
		t.Errorf("the result isn't under the untrusted label:\n%s", result)
	}
	assertContains(t, result, "**Matrix server example.com**", "/.well-known/matrix/server delegates it to example.com:443",
		"Federation reaches it at: example.com:443", "Certificate: valid for example.com", "Software: Synapse 1.165.0",
		"Client .well-known: homeserver https://matrix-client.example.com")
	if (*dialled)[len(*dialled)-1] != "example.com:443" {
		t.Errorf("the federation API was asked at %q", *dialled)
	}
}

// A server without .well-known is found by its SRV record, or on port 8448, and a certificate for another name
// is reported as what breaks federation
func TestMatrixServerWithSRV(t *testing.T) {
	useFakeDNS(t)
	server := matrixServer(nil)
	defer server.Close()
	dialled := useInspectedServer(t, server)

	result := call(t, handleMatrixServerInfoToolCall, `{"kind":"server","server":"example.com"}`)
	assertContains(t, result, "No /.well-known/matrix/server", "an SRV record points to matrix.example.com:8448",
		"Federation reaches it at: matrix.example.com:8448", "Software: Synapse 1.165.0")
	if (*dialled)[len(*dialled)-1] != "matrix.example.com:8448" {
		t.Errorf("the federation API was asked at %q", *dialled)
	}

	// httptest's certificate is for example.com only
	other := call(t, handleMatrixServerInfoToolCall, `{"kind":"server","server":"other.example.org"}`)
	assertContains(t, other, "No SRV record, so port 8448", "Federation reaches it at: other.example.org:8448",
		"Certificate: not valid for other.example.org: the certificate isn't for this name")
}

func TestMatrixServerRefuses(t *testing.T) {
	for arguments, want := range map[string]string{
		`{"kind":"server","server":"synapse.lan"}`: "isn't a public domain name",
		`{"kind":"server","server":"10.0.0.2"}`:    "isn't a public address",
	} {
		assertContains(t, call(t, handleMatrixServerInfoToolCall, arguments), want)
	}
	if result, err := handleMatrixServerInfoToolCall(restrictedTurn(), `{"kind":"server","server":"exfil.attacker.example"}`); err != nil ||
		result != webfetch.DeniedNameMessage {
		t.Errorf("a server the turn hasn't seen gave %q, %v", result, err)
	}
}

// room looks at the servers of the turn's own members, most members first, and doesn't ask a server that isn't
// public. Their names come from the room, so a turn restricted by the provenance rule still asks them.
func TestMatrixRoomServers(t *testing.T) {
	useFakeDNS(t)
	server := matrixServer(map[string]string{"example.com": "example.com:443"})
	defer server.Close()
	useInspectedServer(t, server)

	members := []RoomMember{{UserID: "@alice:example.com", Name: "Alice"}, {UserID: "@bob:example.com", Name: "Bob"},
		{UserID: "@siikabot:example.com", Name: "SiikaBot", IsBot: true}, {UserID: "@carol:synapse.lan", Name: "Carol"},
		{UserID: "@dave:other.example.org", Name: "Dave"}}
	ctx := context.WithValue(restrictedTurn(), "room_members", members)
	result, err := handleMatrixServerInfoToolCall(ctx, `{"kind":"room"}`)
	if err != nil {
		t.Fatalf("room failed: %v", err)
	}
	assertContains(t, result, webfetch.UntrustedLabel, "**The servers of this room's 5 members**: 3",
		"\nexample.com (3 members): Synapse 1.165.0\n", "\nother.example.org (1 member): Synapse 1.165.0, but its certificate isn't valid",
		"\nsynapse.lan (1 member): it isn't a public host, so it wasn't asked")
	if strings.Index(result, "example.com (3") > strings.Index(result, "other.example.org") {
		t.Errorf("the servers aren't in order of members:\n%s", result)
	}

	if _, err := handleMatrixServerInfoToolCall(context.Background(), `{"kind":"room"}`); err == nil {
		t.Error("room without the turn's members gave no error")
	}
}
