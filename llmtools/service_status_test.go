package llmtools

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

// The service status tool, against GitHub's and Cloudflare's status pages as they answered on 2026-12-11
// (testdata/statuspage, Cloudflare's trimmed to fewer of its operational data centres)

// statusPage serves a status page's captured answers
func statusPage(t *testing.T, service string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var file string
		switch r.URL.Path {
		case "/api/v2/summary.json":
			file = "testdata/statuspage/" + service + "-summary.json"
		case "/api/v2/incidents.json":
			file = "testdata/statuspage/" + service + "-incidents.json"
		default:
			t.Errorf("%s's status page was asked for %s", service, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
}

func useStatusPages(t *testing.T) {
	useTimezone(t, "Europe/Helsinki")
	useFakeInternet(t, map[string]http.HandlerFunc{
		"www.githubstatus.com":     statusPage(t, "github"),
		"www.cloudflarestatus.com": statusPage(t, "cloudflare"),
	})
}

func TestServiceStatusWhenAllIsWell(t *testing.T) {
	useStatusPages(t)

	result := call(t, handleServiceStatusToolCall, `{"service":"github"}`)
	assertContains(t, result, "## GitHub status: All Systems Operational", "From https://www.githubstatus.com, updated 2026-12-11 18:04 EET",
		"None: every component is operational.", "### Active incidents\nNone.", "### Maintenance\nNone in progress or scheduled.")
	if strings.Contains(result, "resolved incidents") {
		t.Errorf("past incidents were listed without being asked for:\n%s", result)
	}

	past := call(t, handleServiceStatusToolCall, `{"service":"github","include_past_incidents":true}`)
	assertContains(t, past, "### Latest resolved incidents", "#### Incident with Copilot", "Status: Resolved", "Latest update (")
	if n := strings.Count(past, "\n#### "); n != maxPastIncidents {
		t.Errorf("%d past incidents listed, want %d", n, maxPastIncidents)
	}
}

// Cloudflare lists each data centre as a component. A region with many of them down is counted rather than
// listed, so the result stays short, and the ones in a region can be listed by name.
func TestServiceStatusOfAServiceWithManyComponents(t *testing.T) {
	useStatusPages(t)

	result := call(t, handleServiceStatusToolCall, `{"service":"cloudflare"}`)
	assertContains(t, result, "## Cloudflare status: Partially Degraded Service",
		"- Cloudflare Sites and Services / Workers: Degraded Performance",
		"- Middle East / Erbil, Iraq - (EBL): Under Maintenance",
		"- Asia: 19 partial outage, 19 under maintenance",
		"- Europe: 5 under maintenance, 2 partial outage",
		"Ask with component to list the ones in a group by name.",
		"#### Changes to Cloudflare Workers are not producing Event Subscription events", "Status: Identified | Impact: Minor",
		"- Scheduled: HKG (Hong Kong) on 2026-12-11, 2026-12-11 20:00 EET to 2026-12-12 00:00 EET",
		"- And 3 more scheduled later.")
	if len(result) > 4096 {
		t.Errorf("the result is %d bytes, more than later turns replay whole", len(result))
	}

	helsinki := call(t, handleServiceStatusToolCall, `{"service":"cloudflare","component":"hel"}`)
	assertContains(t, helsinki, `### Components matching "hel"`, "- Europe / Helsinki, Finland - (HEL): Under Maintenance")
	assertContains(t, call(t, handleServiceStatusToolCall, `{"service":"cloudflare","component":"Atlantis"}`), "None.")
}

func TestServiceStatusOfAnUnknownService(t *testing.T) {
	if _, err := handleServiceStatusToolCall(t.Context(), `{"service":"myspace"}`); err == nil ||
		!strings.Contains(err.Error(), "cloudflare, github") {
		t.Errorf("an unknown service gave %v", err)
	}
}
