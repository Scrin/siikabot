//go:build e2e

package e2e

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
)

// shodanTestKey is the bot's Shodan key in the tests
const shodanTestKey = "e2e-shodan-key"

// Shodan takes the account's key only in the URL, so the bot adds it beneath its tracing. Shodan gets it, and nothing
// else does: not the model, and not the bot's log.
func TestShodanKeyStaysWithShodan(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	e.net.Handle(t, "api.shodan.io", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/shodan/host/192.0.2.44" {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error": "No information available for that IP."}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ip_str": "192.0.2.44", "org": "Example Org", "ports": [22],
			"last_update": "2026-12-11T20:07:43.257382", "data": [{"port": 22, "transport": "tcp", "product": "OpenSSH",
			"version": "9.6", "timestamp": "2026-12-11T20:07:43.257382", "data": "SSH-2.0-OpenSSH_9.6\r\n",
			"_shodan": {"module": "ssh"}}]}`)
	}))

	e.Model.Script(t, room.ID.String(), toolThenAnswer("shodan", `{"kind":"host","host":"192.0.2.44"}`, "looked it up"))
	room.WaitForBotMessage(t, alice.Ask(t, room, "what does Shodan know of 192.0.2.44?"), bodyContains("looked it up"))

	asked := e.net.Requests("api.shodan.io")
	if len(asked) != 1 {
		t.Fatalf("Shodan was asked %d times, not once", len(asked))
	}
	u, err := url.Parse(asked[0].URL)
	if err != nil || u.Path != "/shodan/host/192.0.2.44" || u.Query().Get("key") != shodanTestKey {
		t.Errorf("Shodan was asked for %s", asked[0].URL)
	}
	if result := toolResult(e, room.ID.String(), "call-1"); !strings.Contains(result, "- 22/tcp OpenSSH 9.6") ||
		!strings.Contains(result, "Source: Shodan") {
		t.Errorf("the model was given:\n%s", result)
	}

	requests, err := json.Marshal(e.Model.Requests(room.ID.String()))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(requests), shodanTestKey) {
		t.Error("the model was shown the key")
	}
	botLog, err := os.ReadFile(e.botLog)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(botLog), shodanTestKey) {
		t.Error("the bot's log holds the key")
	}
}
