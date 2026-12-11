package llmtools

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Scrin/siikabot/webfetch"
)

// The Hacker News tool, against Hacker News's search API and Lobsters as they answered on 2026-12-11
// (testdata/hn, the discussion trimmed to its first 12 threads)

// discussions serves the captured answers, and records the searches
func discussions(t *testing.T, searches *[]string) map[string]http.HandlerFunc {
	file := func(name string) http.HandlerFunc { return serveFile(t, "application/json", "hn/"+name) }
	return map[string]http.HandlerFunc{
		"hn.algolia.com": func(w http.ResponseWriter, r *http.Request) {
			query := r.URL.Query()
			switch {
			case r.URL.Path == "/api/v1/items/50848787":
				file("hn-item.json")(w, r)
			case strings.HasPrefix(r.URL.Path, "/api/v1/items/"):
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"status":404,"error":"Not Found"}`))
			case query.Get("tags") == "front_page":
				file("hn-front-page.json")(w, r)
			case query.Get("tags") == "comment":
				*searches = append(*searches, r.URL.Path+"?"+r.URL.RawQuery)
				file("hn-comments-starlark.json")(w, r)
			default:
				*searches = append(*searches, r.URL.Path+"?"+r.URL.RawQuery)
				file("hn-search-starlark.json")(w, r)
			}
		},
		"lobste.rs": func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/hottest.json":
				file("lobsters-hottest.json")(w, r)
			case "/s/dghvwf.json":
				file("lobsters-story.json")(w, r)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		},
	}
}

func TestHackerNewsSearch(t *testing.T) {
	useTimezone(t, "Europe/Helsinki")
	var searches []string
	useFakeInternet(t, discussions(t, &searches))

	stories := call(t, handleHackerNewsToolCall, `{"kind":"search","query":"starlark"}`)
	assertContains(t, stories, webfetch.UntrustedLabel, `Hacker News stories matching "starlark": 2896, page 1 of 100`,
		"1. The Starlark Programming Language\n   136 points, 121 comments, by laurentlb, 2024-12-08",
		"Discussion: https://news.ycombinator.com/item?id=42358269", "Link: https://starlark-lang.org/")

	comments := call(t, handleHackerNewsToolCall, `{"kind":"search","query":"starlark","type":"comments","sort":"date","days":30,"page":2}`)
	assertContains(t, comments, `Hacker News comments matching "starlark"`, `11. astralkraft on "NamiOS: Declarative, Opinionated and Polished Linux", 2026-12-08`,
		"https://news.ycombinator.com/item?id=50802648")
	if strings.Contains(comments, "<p>") {
		t.Errorf("a comment's HTML is shown as it is:\n%s", comments)
	}
	if len(searches) != 2 || !strings.HasPrefix(searches[1], "/api/v1/search_by_date?") || !strings.Contains(searches[1], "numericFilters=created_at_i") ||
		!strings.Contains(searches[1], "page=1") || !strings.Contains(searches[1], "typoTolerance=false") ||
		strings.Contains(searches[0], "typoTolerance") {
		t.Errorf("Hacker News was searched with %q", searches)
	}

	assertContains(t, call(t, handleHackerNewsToolCall, `{"kind":"search","site":"lobsters","query":"rust"}`), "Lobsters can't be searched here")
	if _, err := handleHackerNewsToolCall(context.Background(), `{"kind":"search"}`); err == nil {
		t.Error("a search without a query gave no error")
	}
}

func TestHackerNewsFrontPages(t *testing.T) {
	var searches []string
	useFakeInternet(t, discussions(t, &searches))

	hn := call(t, handleHackerNewsToolCall, `{"kind":"front_page"}`)
	assertContains(t, hn, "Hacker News's front page now", "1. Is your son an open source AI hacker?\n   994 points",
		"Discussion: https://news.ycombinator.com/item?id=50848787", "\n15. ")
	if strings.Contains(hn, "\n16. ") || len(hn) > 4096 {
		t.Errorf("the front page lists more than 15 stories, or takes %d bytes", len(hn))
	}
	lobsters := call(t, handleHackerNewsToolCall, `{"kind":"front_page","site":"lobsters"}`)
	assertContains(t, lobsters, "Lobsters's front page now", "1. jank is being renamed to ClojureNative [c++, clojure, compilers, lisp, plt]",
		"Discussion: https://lobste.rs/s/dghvwf/jank_is_being_renamed_clojurenative", "Link: https://jank-lang.org/blog/2026-12-11-clojurenative/")
	if strings.Contains(lobsters, "\n16. ") || len(lobsters) > 4096 {
		t.Errorf("Lobsters's front page lists more than 15 stories, or takes %d bytes", len(lobsters))
	}
}

// A discussion comes as a thread, each reply indented under the comment it answers, and in parts
func TestHackerNewsItem(t *testing.T) {
	useTimezone(t, "Europe/Helsinki")
	var searches []string
	useFakeInternet(t, discussions(t, &searches))

	item := call(t, handleHackerNewsToolCall, `{"kind":"item","id":"https://news.ycombinator.com/item?id=50848787"}`)
	assertContains(t, item, webfetch.UntrustedLabel, "## Is your son an open source AI hacker?", "998 points, by lxe",
		"Discussion: https://news.ycombinator.com/item?id=50848787", "\nfuthey, 2026-12-11 07:38:\nParody of: https://web.archive.org/")
	if !strings.Contains(item, "\n  ") {
		t.Errorf("no reply is indented under its comment:\n%s", item[:min(len(item), 2000)])
	}
	parts, err := handleHackerNewsToolCall(withPartSize(2048), `{"kind":"item","id":"50848787"}`)
	if err != nil || !strings.Contains(parts, "Call again with offset=") {
		t.Errorf("a long discussion in small parts gave %v", err)
	}
	assertContains(t, call(t, handleHackerNewsToolCall, `{"kind":"item","id":"1"}`), "Hacker News has no item 1.")

	lobsters := call(t, handleHackerNewsToolCall, `{"kind":"item","site":"lobsters","id":"https://lobste.rs/s/dghvwf/jank_is_being_renamed_clojurenative"}`)
	assertContains(t, lobsters, "## jank is being renamed to ClojureNative", "tagged c++, clojure", "\nmplant, ", "Aww... I really liked the name")
	if _, err := handleHackerNewsToolCall(context.Background(), `{"kind":"item","id":"not an id"}`); err == nil {
		t.Error("an item that isn't an ID gave no error")
	}
}

func TestHTMLText(t *testing.T) {
	got := htmlText(`First<p>Second &amp; <i>third</i>: <a href="https:&#x2F;&#x2F;example.com&#x2F;x" rel="nofollow">https:&#x2F;&#x2F;example.com&#x2F;...</a>`)
	if want := "First\nSecond & third: https://example.com/x"; got != want {
		t.Errorf("htmlText() = %q, want %q", got, want)
	}
}
