package matrix

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	"github.com/rs/zerolog/log"
	"maunium.net/go/mautrix"
)

// roundTripper is an http.RoundTripper made of a function
type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Whose message someone reacted to is looked up without a trace or a log line that says which message it was,
// while other lookups are traced
func TestEventSenderLeavesNoTraceOfTheEvent(t *testing.T) {
	homeserver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "missing") {
			w.WriteHeader(http.StatusNotFound)
			w.Write([]byte(`{"errcode":"M_NOT_FOUND","error":"Event not found"}`))
			return
		}
		w.Write([]byte(`{"type":"m.room.message","event_id":"$reacted","sender":"@bob:example.org","content":{"msgtype":"m.text","body":"hi"}}`))
	}))
	t.Cleanup(homeserver.Close)
	testClient, err := mautrix.NewClient(homeserver.URL, "", "")
	if err != nil {
		t.Fatal(err)
	}
	var traced []string
	testClient.Client.Transport = roundTripper(func(r *http.Request) (*http.Response, error) {
		if isTraced(r) {
			traced = append(traced, r.URL.Path)
		}
		return http.DefaultTransport.RoundTrip(r)
	})
	previousClient, previousLogger := client, log.Logger
	var logged bytes.Buffer
	client, log.Logger = testClient, zerolog.New(&logged)
	t.Cleanup(func() { client, log.Logger = previousClient, previousLogger })
	ctx := context.Background()

	if sender, err := EventSender(ctx, "!room:example.org", "$reacted"); err != nil || sender != "@bob:example.org" {
		t.Errorf("EventSender() = %q, %v", sender, err)
	}
	if _, err := EventSender(ctx, "!room:example.org", "$missing"); err == nil {
		t.Error("a missing event has a sender")
	}
	if len(traced) != 0 || strings.Contains(logged.String(), "$missing") {
		t.Errorf("the lookups were traced as %v, and logged as %s", traced, logged.String())
	}

	if _, err := FetchMessage(ctx, "!room:example.org", "$reacted"); err != nil || len(traced) != 1 {
		t.Errorf("fetching a message was traced as %v, %v", traced, err)
	}
}
