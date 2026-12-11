package llmtools

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Scrin/siikabot/webfetch"
)

// The papers tool, against arXiv and Crossref as they answered on 2026-12-11 (testdata/papers)

// scholarly serves the captured answers, recording arXiv's queries and when they came
func scholarly(t *testing.T, arxivAsked *[]time.Time) map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"export.arxiv.org": func(w http.ResponseWriter, r *http.Request) {
			*arxivAsked = append(*arxivAsked, time.Now())
			switch {
			case strings.HasPrefix(r.URL.Query().Get("id_list"), "1706.03762"):
				serveFile(t, "application/atom+xml", "papers/arxiv-1706.03762.xml")(w, r)
			case r.URL.Query().Get("id_list") != "":
				serveFile(t, "application/atom+xml", "papers/arxiv-missing.xml")(w, r)
			default:
				serveFile(t, "application/atom+xml", "papers/arxiv-search-rag.xml")(w, r)
			}
		},
		"api.crossref.org": func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/works":
				serveFile(t, "application/json", "papers/crossref-search.json")(w, r)
			case "/works/10.1145/3442188.3445922":
				serveFile(t, "application/json", "papers/crossref-10.1145-3442188.3445922.json")(w, r)
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte("Resource not found."))
			}
		},
	}
}

func TestPapersSearch(t *testing.T) {
	var arxivAsked []time.Time
	useFakeInternet(t, scholarly(t, &arxivAsked))
	arxivLast.Lock()
	arxivLast.at = time.Time{}
	arxivLast.Unlock()

	arxiv := call(t, handlePapersToolCall, `{"kind":"search","query":"retrieval augmented generation"}`)
	assertContains(t, arxiv, webfetch.UntrustedLabel, `arXiv preprints matching "retrieval augmented generation"`, "\n1. ",
		"http://arxiv.org/abs/")
	crossref := call(t, handlePapersToolCall, `{"kind":"search","source":"crossref","query":"stochastic parrots"}`)
	assertContains(t, crossref, `Crossref works matching "stochastic parrots"`,
		"1. On the Dangers of Stochastic Parrots\n   Emily M. Bender, Timnit Gebru, Angelina McMillan-Major, Shmargaret Shmitchell, 2021-03",
		"in Proceedings of the 2021 ACM Conference on Fairness, Accountability, and Transparency (proceedings article)",
		"https://doi.org/10.1145/3442188.3445922")
	if _, err := handlePapersToolCall(context.Background(), `{"kind":"search"}`); err == nil {
		t.Error("a search without a query gave no error")
	}
}

func TestPapersPaper(t *testing.T) {
	var arxivAsked []time.Time
	useFakeInternet(t, scholarly(t, &arxivAsked))
	previous := arxivInterval
	arxivInterval = 300 * time.Millisecond
	t.Cleanup(func() { arxivInterval = previous })

	for _, id := range []string{"1706.03762", "arXiv:1706.03762", "https://arxiv.org/abs/1706.03762v7", "https://arxiv.org/pdf/1706.03762"} {
		result := call(t, handlePapersToolCall, `{"kind":"paper","id":"`+id+`"}`)
		assertContains(t, result, webfetch.UntrustedLabel, "## Attention Is All You Need\nAshish Vaswani, Noam Shazeer",
			"arXiv 1706.03762v7, submitted 2017-06-12", "PDF: https://arxiv.org/pdf/1706.03762v7", "The dominant sequence transduction")
	}
	// arXiv asks for a request every 3 seconds at most
	for i := 1; i < len(arxivAsked); i++ {
		if gap := arxivAsked[i].Sub(arxivAsked[i-1]); gap < arxivInterval-100*time.Millisecond {
			t.Errorf("arXiv was asked twice within %s", gap)
		}
	}
	assertContains(t, call(t, handlePapersToolCall, `{"kind":"paper","id":"2501.99999"}`), "arXiv has no paper 2501.99999.")
	// arXiv's own DOIs are DataCite's, so they're read from arXiv
	assertContains(t, call(t, handlePapersToolCall, `{"kind":"paper","id":"https://doi.org/10.48550/arXiv.1706.03762"}`),
		"## Attention Is All You Need")

	doi := call(t, handlePapersToolCall, `{"kind":"paper","id":"https://doi.org/10.1145/3442188.3445922"}`)
	assertContains(t, doi, "## On the Dangers of Stochastic Parrots", "Published 2021-03",
		"(ACM), a proceedings article", "DOI: 10.1145/3442188.3445922", "Cited 7012 times")
	assertContains(t, call(t, handlePapersToolCall, `{"kind":"paper","id":"10.9999/nothing"}`), "Crossref has no work with the DOI 10.9999/nothing.")
	if _, err := handlePapersToolCall(context.Background(), `{"kind":"paper","id":"not an id"}`); err == nil {
		t.Error("an ID that's neither gave no error")
	}
}

// A search finds papers with every word, unless it uses arXiv's own fields
func TestArxivQuery(t *testing.T) {
	for query, want := range map[string]string{
		"speculative decoding":          "all:speculative AND all:decoding",
		"ti:transformer AND au:vaswani": "ti:transformer AND au:vaswani",
	} {
		if got := arxivQuery(query); got != want {
			t.Errorf("arxivQuery(%q) = %q, want %q", query, got, want)
		}
	}
}
