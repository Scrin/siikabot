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

	"github.com/Scrin/siikabot/testutil/fakenet"
)

// The SearXNG the bot searches the web with in the tests, and its login
const (
	searxngTestHost     = "searxng.example.org"
	searxngTestUser     = "e2e-searxng-user"
	searxngTestPassword = "e2e-searxng-password"
)

// The bot searches the web with SearXNG, and reads a page it found there, whose address nobody in the room gave it.
// SearXNG gets the bot's login, and neither the model nor the bot's log does.
func TestWebSearchAndReadingWhatItFound(t *testing.T) {
	e := setUp(t)
	t.Parallel()
	alice := e.User(t, "alice")
	room := e.Room(t, alice, nil)
	found := marker(t, "smoked-over-alder")
	e.net.Handle(t, searxngTestHost, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"query": "smoked siika", "results": [
			{"url": "https://whitefish.example.net/smoking", "title": "Smoking whitefish", "content": "How to smoke it.",
				"engines": ["yahoo"], "score": 1.0}],
			"answers": [], "suggestions": [], "unresponsive_engines": [["duckduckgo", "access denied"]]}`)
	}))
	e.net.Handle(t, "whitefish.example.net", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<html><head><title>Smoking whitefish</title></head><body><article><h1>Smoking whitefish</h1><p>"+
			strings.Repeat("Salt the fish well, and let it rest before it goes into the smoker. ", 10)+
			"The best siika is "+found+".</p></article></body></html>")
	}))

	e.Model.Script(t, room.ID.String(), func(req fakenet.ModelRequest) fakenet.Reply {
		switch len(req.TurnToolResults()) {
		case 0:
			return fakenet.CallTool("call-1", "web_search", `{"query":"smoked siika"}`)
		case 1:
			return fakenet.CallTool("call-2", "get_web_content", `{"url":"https://whitefish.example.net/smoking"}`)
		default:
			return fakenet.Answer("read about it")
		}
	})
	room.WaitForBotMessage(t, alice.Ask(t, room, "how is siika smoked?"), bodyContains("read about it"))

	asked := e.net.Requests(searxngTestHost)
	if len(asked) != 1 {
		t.Fatalf("SearXNG was asked %d times, not once", len(asked))
	}
	u, err := url.Parse(asked[0].URL)
	if err != nil || u.Path != "/search" || u.Query().Get("q") != "smoked siika" || u.Query().Get("format") != "json" {
		t.Errorf("SearXNG was asked for %s", asked[0].URL)
	}
	login := http.Request{Header: asked[0].Header}
	if user, password, ok := login.BasicAuth(); !ok || user != searxngTestUser || password != searxngTestPassword {
		t.Errorf("SearXNG got the login %q, %q", user, password)
	}
	if result := toolResult(e, room.ID.String(), "call-1"); !strings.Contains(result, "1. Smoking whitefish\nhttps://whitefish.example.net/smoking\n") ||
		strings.Contains(result, "duckduckgo") {
		t.Errorf("the search gave the model:\n%s", result)
	}
	if page := toolResult(e, room.ID.String(), "call-2"); !strings.Contains(page, found) {
		t.Errorf("reading the page it found gave the model:\n%s", page)
	}

	requests, err := json.Marshal(e.Model.Requests(room.ID.String()))
	if err != nil {
		t.Fatal(err)
	}
	botLog, err := os.ReadFile(e.botLog)
	if err != nil {
		t.Fatal(err)
	}
	for where, text := range map[string]string{"the model's requests": string(requests), "the bot's log": string(botLog)} {
		if strings.Contains(text, searxngTestPassword) {
			t.Errorf("the password is in %s", where)
		}
	}
}
