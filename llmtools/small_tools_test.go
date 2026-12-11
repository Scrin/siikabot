package llmtools

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/Scrin/siikabot/webfetch"
)

// The news, exchange rate and Wikipedia tools, against answers captured on 2026-12-11

// serveFile answers with a captured answer from testdata
func serveFile(t *testing.T, contentType, name string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		body, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write(body)
	}
}

func TestNewsHeadlines(t *testing.T) {
	useTimezone(t, "Europe/Helsinki")
	net := useFakeInternet(t, map[string]http.HandlerFunc{"yle.fi": func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/rss/uutiset/paauutiset":
			serveFile(t, "application/rss+xml", "yle/paauutiset.xml")(w, r)
		case "/rss/uutiset/tuoreimmat":
			serveFile(t, "application/rss+xml", "yle/tuoreimmat.xml")(w, r)
		case "/rss/news":
			serveFile(t, "application/rss+xml", "yle/news.xml")(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}})

	for feed, want := range map[string]string{
		"":        "Yle Uutiset's main headlines, in Finnish: the 12 latest stories",
		"main":    "Yle Uutiset's main headlines, in Finnish",
		"latest":  "Yle Uutiset's latest news, in Finnish: the 12 latest stories",
		"english": "Yle News, in English: the 12 latest stories",
	} {
		result := call(t, handleNewsToolCall, `{"feed":"`+feed+`"}`)
		assertContains(t, result, want, "\n1. ", "\n12. ", "https://yle.fi/a/")
		if strings.Contains(result, "\n13. ") {
			t.Errorf("the %q feed lists more than 12 stories", feed)
		}
		if len(result) > 4096 {
			t.Errorf("the %q feed is %d bytes, more than later turns replay whole", feed, len(result))
		}
	}
	// A story's lead comes with it
	assertContains(t, call(t, handleNewsToolCall, `{"feed":"english"}`), "This week in Finland, 11 December 2026",
		"   Finland's latest military aid package to Ukraine")
	if n := len(net.Requests("yle.fi")); n != 5 {
		t.Errorf("Yle was asked %d times, want 5", n)
	}
	assertContains(t, call(t, handleNewsToolCall, `{}`), "main headlines")
	if _, err := handleNewsToolCall(context.Background(), `{"feed":"sports"}`); err == nil {
		t.Error("an unknown feed gave no error")
	}
}

func useECB(t *testing.T) *fakeInternet {
	return useFakeInternet(t, map[string]http.HandlerFunc{"www.ecb.europa.eu": func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/stats/eurofxref/eurofxref-daily.xml":
			serveFile(t, "text/xml", "ecb/eurofxref-daily.xml")(w, r)
		case "/stats/eurofxref/eurofxref-hist-90d.xml":
			serveFile(t, "text/xml", "ecb/eurofxref-hist-90d.xml")(w, r)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}})
}

func TestExchangeRates(t *testing.T) {
	net := useECB(t)

	// The daily file of 2026-12-11 has 1 EUR = 1.082 USD and 0.83505 GBP
	all := call(t, handleExchangeRatesToolCall, `{}`)
	assertContains(t, all, "**The ECB's reference rates of 2026-12-11**", "1 EUR = 1.0820 USD", "1 EUR = 174.4200 JPY")
	assertContains(t, call(t, handleExchangeRatesToolCall, `{"to":"usd"}`), "1 EUR = 1.0820 USD")
	assertContains(t, call(t, handleExchangeRatesToolCall, `{"from":"USD","to":"EUR","amount":100}`), "100 USD = 92.42 EUR")
	cross := call(t, handleExchangeRatesToolCall, `{"from":"USD","to":"GBP, EUR","amount":50}`)
	assertContains(t, cross, "worked out through the euro", "50 USD = 38.59 GBP", "50 USD = 46.21 EUR")
	if strings.Contains(cross, "JPY") {
		t.Errorf("asking for GBP and EUR listed JPY too:\n%s", cross)
	}
	if n := len(net.Requests("www.ecb.europa.eu")); n != 1 {
		t.Errorf("the ECB was asked %d times, want once: its rates are kept", n)
	}

	assertContains(t, call(t, handleExchangeRatesToolCall, `{"to":"BTC"}`), `The ECB has no rate for "BTC"`, "USD")
	if _, err := handleExchangeRatesToolCall(context.Background(), `{"date":"last friday"}`); err == nil {
		t.Error("a date the tool can't read gave no error")
	}
}

// A past day's rates come from the 90 days' file, a weekend's from the working day before
func TestExchangeRatesOfADay(t *testing.T) {
	useECB(t)

	assertContains(t, call(t, handleExchangeRatesToolCall, `{"date":"2026-12-10","to":"USD"}`), "of 2026-12-10**", "1 EUR = ")
	assertContains(t, call(t, handleExchangeRatesToolCall, `{"date":"2026-12-06","to":"USD"}`),
		"of 2026-12-04**", "The ECB published no rates on 2026-12-06, Sunday: these are from 2026-12-04")
	assertContains(t, call(t, handleExchangeRatesToolCall, `{"date":"2026-01-01"}`), "from 2026-09-14 on, the last 90 days")
}

func useWikipedia(t *testing.T) *fakeInternet {
	return useFakeInternet(t, map[string]http.HandlerFunc{"en.wikipedia.org": func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/rest_v1/page/summary/Python_programming":
			serveFile(t, "application/json", "wikipedia/summary-python-programming.json")(w, r)
		case r.URL.Path == "/api/rest_v1/page/summary/Mercury":
			serveFile(t, "application/json", "wikipedia/summary-mercury.json")(w, r)
		case r.URL.Path == "/w/rest.php/v1/search/page" && r.URL.Query().Get("q") == "Mercury":
			serveFile(t, "application/json", "wikipedia/search-mercury.json")(w, r)
		case r.URL.Path == "/w/rest.php/v1/search/page" && r.URL.Query().Get("q") == "python programming":
			serveFile(t, "application/json", "wikipedia/search-python-programming.json")(w, r)
		case r.URL.Path == "/w/api.php" && r.URL.Query().Get("srsearch") == "Pythn programing":
			serveFile(t, "application/json", "wikipedia/suggest-pythn.json")(w, r)
		case r.URL.Path == "/w/api.php":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"batchcomplete":"","query":{"searchinfo":{},"search":[]}}`))
		case r.URL.Path == "/w/rest.php/v1/search/page":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pages":[]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"type":"https://mediawiki.org/wiki/HyperSwitch/errors/not_found","title":"Not found."}`))
		}
	}})
}

// A title that redirects is summarised as the article it leads to
func TestWikipediaSummary(t *testing.T) {
	net := useWikipedia(t)

	result := call(t, handleWikipediaToolCall, `{"query":"Python programming"}`)
	assertContains(t, result, webfetch.UntrustedLabel, "**Python (programming language)**", "Python is a high-level",
		"Read more: https://en.wikipedia.org/wiki/Python_(programming_language)")
	if r := net.Requests("en.wikipedia.org"); len(r) != 1 || r[0].URL.Path != "/api/rest_v1/page/summary/Python_programming" {
		t.Errorf("Wikipedia was asked %v", r)
	}
}

// A title with several meanings lists the real articles, not made-up titles, and a title that finds nothing lists
// the closest ones
func TestWikipediaCandidates(t *testing.T) {
	useWikipedia(t)

	mercury := call(t, handleWikipediaToolCall, `{"query":"Mercury"}`)
	assertContains(t, mercury, `"Mercury" has several meanings on en Wikipedia.`, "- Mercury (planet): First planet from the Sun",
		"- Mercury (element): Chemical element with atomic number 80 (Hg)", "- Freddie Mercury")
	if strings.Contains(mercury, "- Mercury: Topics referred to") || strings.Contains(mercury, "(band)") {
		t.Errorf("the candidates include the disambiguation page or made-up titles:\n%s", mercury)
	}

	// Wikipedia's search finds nothing for a misspelling, but suggests a spelling, which it finds articles for
	assertContains(t, call(t, handleWikipediaToolCall, `{"query":"Pythn programing"}`), `No en Wikipedia article is titled "Pythn programing".`,
		`Wikipedia suggests the spelling "python programming".`, "- Python (programming language): General-purpose programming language")
	assertContains(t, call(t, handleWikipediaToolCall, `{"query":"Xyzzy plugh"}`), "Searching found no articles either")
}
