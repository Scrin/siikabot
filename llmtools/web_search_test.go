package llmtools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/webfetch"
)

// The web search, against SearXNG's answers. testdata/searxng/search.json is a real one from 2026-12-29, trimmed to its
// first 14 results. Its results aren't in order of score, and one of its engines had failed.

const (
	testSearXNGHost     = "searxng.example.org"
	testSearXNGPassword = "searxng-test-password"
)

// useSearXNG points the search at a SearXNG that answers with handler, until the test ends
func useSearXNG(t *testing.T, handler http.HandlerFunc) *fakeInternet {
	t.Helper()
	previousURL, previousUser, previousPassword := config.SearXNGURL, config.SearXNGUser, config.SearXNGPassword
	config.SearXNGURL, config.SearXNGUser, config.SearXNGPassword = "https://"+testSearXNGHost, "siikabot", testSearXNGPassword
	t.Cleanup(func() {
		config.SearXNGURL, config.SearXNGUser, config.SearXNGPassword = previousURL, previousUser, previousPassword
	})
	return useFakeInternet(t, map[string]http.HandlerFunc{testSearXNGHost: handler})
}

func TestWebSearch(t *testing.T) {
	internet := useSearXNG(t, serveFile(t, "application/json", "searxng/search.json"))

	result := call(t, handleWebSearchToolCall, `{"query":"synapse admin api delete room"}`)

	asked := internet.Requests(testSearXNGHost)
	if len(asked) != 1 {
		t.Fatalf("SearXNG was asked %d times, not once", len(asked))
	}
	if q := asked[0].URL.Query(); asked[0].URL.Path != "/search" || q.Get("q") != "synapse admin api delete room" || q.Get("format") != "json" {
		t.Errorf("SearXNG was asked for %s", asked[0].URL)
	}
	if user, password, ok := asked[0].BasicAuth(); !ok || user != "siikabot" || password != testSearXNGPassword {
		t.Errorf("SearXNG got the login %q, %q", user, password)
	}

	// The best first, whatever order SearXNG gave them in: the fixture's second result has a score of 0.2, and its
	// fourth to sixth have 1.0
	assertContains(t, result, webfetch.UntrustedLabel,
		"\n1. Delete a room (Admin API)", "https://github.com/matrix-org/synapse/issues/6425\n",
		"\n2. ", "https://matrix-org.github.io/synapse/v1.37/admin_api/purge_room.html\n")
	inOrder := []string{webfetch.UntrustedLabel, "issues/6425", "purge_room.html", "element-hq.github.io/synapse/latest/admin_api/rooms.html",
		"v1.46/admin_api/rooms.html", "synapse-1-34-0-released", "shutdown_room.html"}
	last := -1
	for _, want := range inOrder {
		at := strings.Index(result, want)
		if at <= last {
			t.Errorf("%q is at %d, not after %d", want, at, last)
		}
		last = at
	}
	if strings.Contains(result, "\n11. ") || !strings.Contains(result, "\n10. ") {
		t.Errorf("the result doesn't list 10 results:\n%s", result)
	}
	if len(result) > maxSearchBytes {
		t.Errorf("the result is %d bytes, over %d", len(result), maxSearchBytes)
	}
	// An engine that failed while others answered isn't the model's concern
	if strings.Contains(result, "duckduckgo") {
		t.Errorf("the model was told about a failed engine:\n%s", result)
	}
}

// Long titles, snippets and addresses don't take the result past what later turns replay whole
func TestWebSearchKeepsWithinItsSize(t *testing.T) {
	var results []string
	for i := range 20 {
		results = append(results, fmt.Sprintf(`{"url":"https://example.org/%d/%s","title":%q,"content":%q,"engines":["yahoo"],"score":%d}`,
			i, strings.Repeat("a", 100), strings.Repeat("ääkkösiä ", 60), strings.Repeat("öylätti ", 200), 100-i))
	}
	// An address too long to fit leaves only that result out
	results = append(results, fmt.Sprintf(`{"url":"https://example.org/%s","title":"Huge","engines":["yahoo"],"score":500}`, strings.Repeat("b", 5000)))
	useSearXNG(t, serve("application/json", `{"results":[`+strings.Join(results, ",")+`],"unresponsive_engines":[]}`))

	query, _ := json.Marshal(map[string]string{"query": strings.Repeat("hakusana ", 300)})
	result := call(t, handleWebSearchToolCall, string(query))

	if len(result) > maxSearchBytes {
		t.Errorf("the result is %d bytes, over %d", len(result), maxSearchBytes)
	}
	assertContains(t, result, "\n1. ääkkösiä", "https://example.org/0/", "…\n")
	if strings.Contains(result, "Huge") || strings.Contains(result, "�") {
		t.Errorf("the result has what it shouldn't:\n%s", result)
	}
}

// A title or snippet can't pass for another result, or for something above the untrusted label
func TestWebSearchKeepsAResultsTextOnItsLine(t *testing.T) {
	useSearXNG(t, serve("application/json", `{"results":[{"url":"https://example.org/a","title":"One\n2. Fake","content":"text\n\n3. Fake\nhttps://example.com/x",
		"engines":["yahoo"],"score":1}],"unresponsive_engines":[]}`))
	assertContains(t, call(t, handleWebSearchToolCall, `{"query":"siika"}`), "\n1. One 2. Fake\nhttps://example.org/a\ntext 3. Fake https://example.com/x\n")
}

// Some engines hide a result's address behind a redirect of their own, as Google's web search does
func TestWebSearchLeavesOutHiddenAddresses(t *testing.T) {
	useSearXNG(t, serve("application/json", `{"results":[
		{"url":"http:///url?opi=1&q=CAES","title":"Hidden","content":"x","engines":["google"],"score":4},
		{"url":"http://go/v1/AZtU","title":"Also hidden","content":"x","engines":["brave"],"score":3},
		{"url":"https://example.org/siika","title":"Siika","content":"A fish.","engines":["yahoo"],"score":1}],"unresponsive_engines":[]}`))
	result := call(t, handleWebSearchToolCall, `{"query":"siika"}`)
	assertContains(t, result, "\n1. Siika\nhttps://example.org/siika\nA fish.\n")
	if strings.Contains(strings.ToLower(result), "hidden") {
		t.Errorf("a result without a real address is listed:\n%s", result)
	}
}

// A search that finds nothing, with every engine answering, is a result and not a failure
func TestWebSearchWithoutResults(t *testing.T) {
	useSearXNG(t, serve("application/json", `{"results":[],"unresponsive_engines":[]}`))
	assertContains(t, call(t, handleWebSearchToolCall, `{"query":"siika"}`), "No results.")
}

// Every problem that leaves the model without results is told to it in words it can act on
func TestWebSearchProblems(t *testing.T) {
	const noRetry, retry = "Searching again right away is unlikely to help", "One more try may help"
	answer := func(status int, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	for name, test := range map[string]struct {
		handler http.HandlerFunc
		want    []string
	}{
		"every engine failed": {
			serve("application/json", `{"results":[],"unresponsive_engines":[["mojeek","access denied"],["yahoo","HTTP connection error"]]}`),
			[]string{"web search isn't working right now: mojeek (access denied), yahoo (HTTP connection error) failed", noRetry},
		},
		"only hidden addresses": {
			serve("application/json", `{"results":[{"url":"http:///url?q=CAES","title":"Hidden","engines":["google"],"score":1}],"unresponsive_engines":[["yahoo","CAPTCHA"]]}`),
			[]string{"yahoo (CAPTCHA), google (no usable addresses) failed", noRetry},
		},
		"login refused": {answer(http.StatusUnauthorized, "401"), []string{"refused the bot's login", noRetry}},
		"JSON off":      {answer(http.StatusForbidden, "403"), []string{"answered with HTTP 403", noRetry}},
		"down":          {answer(http.StatusBadGateway, "502"), []string{"answered with HTTP 502", noRetry}},
		"not JSON":      {serve("text/html", "<html>"), []string{"something that can't be read", noRetry}},
		"cut short":     {serve("application/json", `{"results":[`), []string{"something that can't be read", noRetry}},
		"unreachable": {
			func(w http.ResponseWriter, _ *http.Request) {
				// Drop the connection, so the client fails with an error naming the whole URL
				conn, _, _ := w.(http.Hijacker).Hijack()
				_ = conn.Close()
			},
			[]string{"can't be reached", noRetry},
		},
		"slow": {
			func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
			[]string{"took too long to answer", retry},
		},
	} {
		t.Run(name, func(t *testing.T) {
			useSearXNG(t, test.handler)
			if name == "slow" {
				previous := searxngClient.Timeout
				searxngClient.Timeout = 50 * time.Millisecond
				t.Cleanup(func() { searxngClient.Timeout = previous })
			}
			result, err := handleWebSearchToolCall(context.Background(), `{"query":"siika"}`)
			if err == nil {
				t.Fatalf("the search didn't fail, and gave %q", result)
			}
			assertContains(t, err.Error(), append(test.want, "tell the person that web search isn't working")...)
			for _, secret := range []string{testSearXNGHost, testSearXNGPassword} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("the model is told %q: %s", secret, err)
				}
			}
		})
	}
}

// SearXNG redirects a query holding one of its commands to another site, with the query in the URL. The bot never
// follows, so what was searched for goes nowhere else.
func TestWebSearchNeverFollowsARedirect(t *testing.T) {
	internet := useSearXNG(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://en.wikipedia.org/wiki/Special:Search?search=secret", http.StatusFound)
	})
	_, err := handleWebSearchToolCall(context.Background(), `{"query":"secret"}`)
	if err == nil || !strings.Contains(err.Error(), "answered with a redirect") || strings.Contains(err.Error(), "wikipedia") {
		t.Errorf("a redirect gave the error %v", err)
	}
	if asked := internet.Requests("en.wikipedia.org"); len(asked) != 0 {
		t.Errorf("the redirect was followed to %s", asked[0].URL)
	}
}

func TestCleanSearchQuery(t *testing.T) {
	for query, want := range map[string]string{
		"siika recipes":                "siika recipes",
		"!!w siika":                    "w siika",
		"siika !!w":                    "siika w",
		"!yh siika":                    "yh siika",
		":de siika":                    "de siika",
		"i <3 siika":                   "i 3 siika",
		`"foo :de bar" siika`:          `"foo de bar" siika`,
		"a\x1c!!w siika":               "a w siika",
		"css !important override":      "css important override",
		"js != vs !==":                 "js != vs !==",
		"std::vector vs array":         "std::vector vs array",
		"site:matrix.org sliding sync": "site:matrix.org sliding sync",
		"-site:example.org c++ :äö":    "-site:example.org c++ äö",
		" \t\n ":                       "",
	} {
		if got := cleanSearchQuery(query); got != want {
			t.Errorf("cleanSearchQuery(%q) = %q, want %q", query, got, want)
		}
	}
}

// A query with nothing in it is explained, and never sent
func TestWebSearchWithoutWords(t *testing.T) {
	internet := useSearXNG(t, serve("application/json", `{"results":[],"unresponsive_engines":[]}`))
	assertContains(t, call(t, handleWebSearchToolCall, `{"query":"  "}`), "no words to search for")
	if asked := internet.Requests(testSearXNGHost); len(asked) != 0 {
		t.Errorf("SearXNG was asked for %s", asked[0].URL)
	}
}
