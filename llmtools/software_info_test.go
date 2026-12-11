package llmtools

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Scrin/siikabot/webfetch"
)

// The software tool, against deps.dev, OSV, CISA, FIRST and endoflife.date as they answered on 2026-12-11
// (testdata/software, the long lists trimmed)

// softwareServices serves the captured answers, and a 404 for anything else. It records OSV's queries.
func softwareServices(t *testing.T, osvQueries *[]string) map[string]http.HandlerFunc {
	file := func(name string) http.HandlerFunc { return serveFile(t, "application/json", "software/"+name) }
	notFound := func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"code":5,"message":"not found"}`))
	}
	return map[string]http.HandlerFunc{
		"api.deps.dev": func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.EscapedPath() {
			case "/v3/systems/NPM/packages/react":
				file("depsdev-npm-react.json")(w, r)
			case "/v3/systems/NPM/packages/react/versions/19.3.1":
				file("depsdev-npm-react-19.3.1.json")(w, r)
			case "/v3/systems/NPM/packages/react/versions/16.0.0":
				file("depsdev-npm-react-16.0.0.json")(w, r)
			default:
				notFound(w, r)
			}
		},
		"api.osv.dev": func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/v1/query":
				body, _ := io.ReadAll(r.Body)
				*osvQueries = append(*osvQueries, string(body))
				if strings.Contains(string(body), `"lodash"`) && strings.Contains(string(body), `"4.17.15"`) {
					file("osv-query-lodash-4.17.15.json")(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			case r.URL.Path == "/v1/vulns/GHSA-jfh8-c2jp-5v3q":
				file("osv-GHSA-jfh8-c2jp-5v3q.json")(w, r)
			case r.URL.Path == "/v1/vulns/CVE-2021-44228":
				file("osv-CVE-2021-44228.json")(w, r)
			default:
				notFound(w, r)
			}
		},
		"www.cisa.gov": file("kev.json"),
		"api.first.org": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("cve") == "CVE-2021-44228" {
				file("epss-CVE-2021-44228.json")(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"OK","data":[]}`))
		},
		"endoflife.date": func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/api/v1/products":
				file("eol-products.json")(w, r)
			case "/api/v1/products/python":
				file("eol-python.json")(w, r)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		},
	}
}

func callSoftware(t *testing.T, arguments string) string {
	t.Helper()
	return call(t, handleSoftwareInfoToolCall, arguments)
}

func TestSoftwarePackage(t *testing.T) {
	var queries []string
	useFakeInternet(t, softwareServices(t, &queries))

	result := callSoftware(t, `{"kind":"package","system":"npm","name":"react"}`)
	if !strings.HasPrefix(result, webfetch.UntrustedLabel) {
		t.Errorf("the package isn't under the untrusted label:\n%s", result)
	}
	assertContains(t, result, "## npm package react", "Default version: 19.3.1, published 2026-10-14", "### Version 19.3.1",
		"Licenses: MIT", "Source repository: github.com/react/react", "Advisories: none known to deps.dev",
		"### Latest releases\n19.3.1 (2026-10-14)\n19.3.0 ", "pre-releases")
	// The latest releases are by version, not by when they came out: a backport of an older line comes later
	if i, j := strings.Index(result, "\n19.3.1 "), strings.Index(result, "\n19.1.10 "); i < 0 || j < 0 || j < i {
		t.Errorf("the latest releases aren't in version order:\n%s", result)
	}
	if strings.Contains(result, "0.0.0-") {
		t.Errorf("pre-releases are listed among the latest releases:\n%s", result)
	}

	assertContains(t, callSoftware(t, `{"kind":"package","system":"npm","name":"react","version":"16.0.0"}`),
		"### Version 16.0.0, published 2017-09-26", "homepage: https://facebook.github.io/react/")
	assertContains(t, callSoftware(t, `{"kind":"package","system":"npm","name":"react","version":"99.0.0"}`), "There's no version 99.0.0.")
	assertContains(t, callSoftware(t, `{"kind":"package","system":"npm","name":"no-such-package"}`), "deps.dev has no npm package called no-such-package")
}

func TestSoftwareVulnerabilities(t *testing.T) {
	var queries []string
	useFakeInternet(t, softwareServices(t, &queries))

	result := callSoftware(t, `{"kind":"vulnerabilities","system":"npm","name":"lodash","version":"4.17.15"}`)
	assertContains(t, result, webfetch.UntrustedLabel, "advisories affect npm lodash 4.17.15 (OSV)",
		"- GHSA-35jh-r3h4-6jhm (CVE-2021-23337): Command Injection in lodash", "Severity: high", "Fixed in: 4.17.21")
	if len(queries) != 1 || !strings.Contains(queries[0], `"ecosystem":"npm"`) {
		t.Errorf("OSV was asked %q", queries)
	}
	assertContains(t, callSoftware(t, `{"kind":"vulnerabilities","system":"pypi","name":"requests","version":"2.32.0"}`),
		"OSV knows no advisories affecting pypi requests 2.32.0")
	if !strings.Contains(queries[1], `"ecosystem":"PyPI"`) {
		t.Errorf("OSV was asked %q for a PyPI package", queries[1])
	}
	if _, err := handleSoftwareInfoToolCall(context.Background(), `{"kind":"vulnerabilities","system":"npm","name":"lodash"}`); err == nil {
		t.Error("vulnerabilities without a version gave no error")
	}
}

// An advisory comes with whether it's being exploited, from CISA, and how likely it is to be, from EPSS, by its CVE
func TestSoftwareAdvisory(t *testing.T) {
	var queries []string
	net := useFakeInternet(t, softwareServices(t, &queries))

	result := callSoftware(t, `{"kind":"advisory","id":"GHSA-jfh8-c2jp-5v3q"}`)
	assertContains(t, result, webfetch.UntrustedLabel, "## GHSA-jfh8-c2jp-5v3q: Remote code injection in Log4j", "Aliases: CVE-2021-44228",
		"Severity: critical, CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:C/C:H/I:H/A:H",
		"Exploited: CVE-2021-44228 is in CISA's Known Exploited Vulnerabilities catalogue since 2021-12-10",
		"known ransomware use: known", "EPSS: probability 0.99999 of exploitation in the next 30 days, percentile 1 (2026-12-11)",
		"- Maven org.apache.logging.log4j:log4j-core: from 2.0-beta9, fixed in 2.3.1", "### Details")

	cve := callSoftware(t, `{"kind":"advisory","id":"CVE-2021-44228"}`)
	assertContains(t, cve, "## CVE-2021-44228", "Aliases: GHSA-jfh8-c2jp-5v3q")
	// The CVE's record names no packages, so there's no empty heading for them
	if strings.Contains(cve, "### Affected\n\n") || strings.HasSuffix(strings.TrimSpace(strings.Split(cve, "### References")[0]), "### Affected") {
		t.Errorf("a record without packages has an empty heading for them:\n%s", cve)
	}
	// CISA's catalogue is read once a day, not for each advisory
	if n := len(net.Requests("www.cisa.gov")); n != 1 {
		t.Errorf("CISA's catalogue was read %d times", n)
	}
	assertContains(t, callSoftware(t, `{"kind":"advisory","id":"GHSA-0000-0000-0000"}`), "OSV has no advisory GHSA-0000-0000-0000")

	// A long advisory comes in parts
	first, err := handleSoftwareInfoToolCall(withPartSize(1024), `{"kind":"advisory","id":"GHSA-jfh8-c2jp-5v3q"}`)
	if err != nil || !strings.Contains(first, "Call again with offset=") {
		t.Errorf("a long advisory in small parts gave %v:\n%s", err, first)
	}
}

func TestSoftwareEOL(t *testing.T) {
	var queries []string
	useFakeInternet(t, softwareServices(t, &queries))

	result := callSoftware(t, `{"kind":"eol","product":"Python"}`)
	assertContains(t, result, "## Python release cycles (endoflife.date)",
		"3.15: released 2026-10-09, latest 3.15.3 (2026-12-08), active support until 2028-10-09, end of life 2031-10-31, maintained",
		"3.10: released 2021-10-04, latest 3.10.22 (2026-10-01), active support until 2023-04-05, end of life since 2026-10-01",
		"older cycles: ask with cycle for one")
	one := callSoftware(t, `{"kind":"eol","product":"python","cycle":"3.10"}`)
	if strings.Count(one, "\n3.") != 1 {
		t.Errorf("asking for one cycle gave:\n%s", one)
	}
	assertContains(t, callSoftware(t, `{"kind":"eol","product":"python","cycle":"2.0"}`), `There's no cycle "2.0". The latest are: 3.15`)
	assertContains(t, callSoftware(t, `{"kind":"eol","product":"pythn"}`), `endoflife.date has no product called "pythn".`)
	assertContains(t, callSoftware(t, `{"kind":"eol","product":"debia"}`), "Similar: debian.")
}

func TestSoftwareArguments(t *testing.T) {
	for _, arguments := range []string{
		`{"kind":"licence"}`,
		`{"kind":"package","system":"rubygems","name":"rails"}`,
		`{"kind":"package","system":"npm"}`,
		`{"kind":"advisory"}`,
		`{"kind":"eol"}`,
	} {
		if _, err := handleSoftwareInfoToolCall(context.Background(), arguments); err == nil {
			t.Errorf("software_info(%s) gave no error", arguments)
		}
	}
}

func TestCompareVersions(t *testing.T) {
	for _, test := range []struct {
		a, b string
		want int
	}{
		{"1.10.0", "1.9.0", 1}, {"19.3.1", "19.1.10", 1}, {"v1.2.3", "v1.2.3", 0}, {"2.0", "2.0.1", -1},
		{"2.32.0", "2.4.0", 1}, {"1.0.1", "1.0.final", 1},
	} {
		if got := compareVersions(test.a, test.b); (got > 0) != (test.want > 0) || (got < 0) != (test.want < 0) {
			t.Errorf("compareVersions(%q, %q) = %d, want the sign of %d", test.a, test.b, got, test.want)
		}
	}
	for version, pre := range map[string]bool{
		"19.3.1": false, "0.0.0-experimental-1": true, "2.0b1": true, "3.0.0rc2": true, "1.0.0.dev1": true,
		"2.32.3": false, "1.2.3.post1": false, "v0.0.0-20240101-abcdef": true, "5.0-SNAPSHOT": true,
	} {
		if got := preRelease.MatchString(strings.TrimPrefix(version, "v")); got != pre {
			t.Errorf("preRelease(%q) = %v, want %v", version, got, pre)
		}
	}
}
