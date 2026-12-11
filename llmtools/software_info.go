package llmtools

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog/log"
)

// The kinds of the software tool
const (
	softwareKindPackage         = "package"
	softwareKindVulnerabilities = "vulnerabilities"
	softwareKindAdvisory        = "advisory"
	softwareKindEOL             = "eol"
	// softwareKindProductVulnerabilities is for software that isn't a package, such as nginx or OpenSSH
	softwareKindProductVulnerabilities = "product_vulnerabilities"
)

var softwareKinds = []string{softwareKindPackage, softwareKindVulnerabilities, softwareKindAdvisory, softwareKindEOL,
	softwareKindProductVulnerabilities}

// SoftwareInfoToolDefinition looks up facts about software that models get wrong from memory, since they change:
// versions, advisories and end-of-life dates. Package metadata and advisories are written by strangers, so its
// results are untrusted.
var SoftwareInfoToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "software_info",
		Description: "Look up facts about software that change, rather than answering from memory. Kinds: " +
			"package: a package's default and latest versions, licenses, links, and the advisories known for a " +
			"version (deps.dev). vulnerabilities: the advisories affecting a version of a package, with the versions " +
			"that fix them (OSV). advisory: an advisory in full, whether it's being exploited (CISA's Known " +
			"Exploited Vulnerabilities catalogue) and how likely it is to be (EPSS). eol: a product's release " +
			"cycles, with their support and end-of-life dates (endoflife.date). product_vulnerabilities: the CVEs " +
			"of a version of software that isn't a package, such as nginx or OpenSSH, the likeliest to be exploited " +
			"first (Shodan's CVEDB).",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": {"type": "string", "enum": ["package", "vulnerabilities", "advisory", "eol", "product_vulnerabilities"]},
				"system": {"type": "string", "enum": ["npm", "pypi", "go", "cargo", "maven", "nuget"], "description": "package and vulnerabilities: the package's ecosystem"},
				"name": {"type": "string", "description": "package and vulnerabilities: the package, such as react, requests, golang.org/x/net or org.apache.logging.log4j:log4j-core"},
				"version": {"type": "string", "description": "package: a version to detail (default: the registry's default). vulnerabilities and product_vulnerabilities: the version to check (required)"},
				"id": {"type": "string", "description": "advisory: its ID, such as CVE-2021-44228, GHSA-jfh8-c2jp-5v3q, GO-2022-0229 or PYSEC-2021-1"},
				"product": {"type": "string", "description": "eol: the product, such as python, debian, nodejs or postgresql. product_vulnerabilities: its CPE name, such as nginx, openssh, http_server (Apache httpd) or exchange_server"},
				"vendor": {"type": "string", "description": "product_vulnerabilities: its CPE vendor, when several have the version"},
				"cycle": {"type": "string", "description": "eol: one release cycle, such as 3.12 (default: the latest ones)"},
				"offset": {"type": "integer", "description": "advisory: where to read a long advisory on from, as its previous part says"}
			},
			"required": ["kind"]
		}`),
	},
	Handler:          handleSoftwareInfoToolCall,
	ValidityDuration: 1 * time.Hour,
}

func init() {
	for _, kind := range softwareKinds {
		metrics.InitializeSoftwareInfoKind(kind)
	}
}

const (
	depsDev     = "https://api.deps.dev/v3/systems/"
	osvAPI      = "https://api.osv.dev/v1/"
	kevCatalog  = "https://www.cisa.gov/sites/default/files/feeds/known_exploited_vulnerabilities.json"
	epssAPI     = "https://api.first.org/data/v1/epss"
	endOfLife   = "https://endoflife.date/api/v1/products"
	softwareTTL = 24 * time.Hour
	// maxSoftwareBytes is the most read of an answer. A popular package's versions are hundreds of kilobytes,
	// and CISA's catalogue is about 2 MB.
	maxSoftwareBytes = 8 << 20
	// maxListedVersions is how many of a package's latest releases are listed
	maxListedVersions = 10
	// maxListedAdvisories is how many advisories of a version are listed
	maxListedAdvisories = 20
	// maxListedCycles is how many of a product's release cycles are listed
	maxListedCycles = 10
	// maxAdvisoryReferences is how many of an advisory's references are listed
	maxAdvisoryReferences = 8
)

// softwareSystems are the ecosystems, by the name the model asks with: deps.dev's name and OSV's
var softwareSystems = map[string]struct{ depsDev, osv string }{
	"npm":   {"NPM", "npm"},
	"pypi":  {"PYPI", "PyPI"},
	"go":    {"GO", "Go"},
	"cargo": {"CARGO", "crates.io"},
	"maven": {"MAVEN", "Maven"},
	"nuget": {"NUGET", "NuGet"},
}

type softwareArgs struct {
	Kind    string `json:"kind"`
	System  string `json:"system"`
	Name    string `json:"name"`
	Version string `json:"version"`
	ID      string `json:"id"`
	Product string `json:"product"`
	Vendor  string `json:"vendor"`
	Cycle   string `json:"cycle"`
	Offset  int    `json:"offset"`
}

func handleSoftwareInfoToolCall(ctx context.Context, arguments string) (string, error) {
	var args softwareArgs

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received software info tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse software info tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	if !slices.Contains(softwareKinds, kind) {
		return "", fmt.Errorf("unknown kind %q: use one of %s", args.Kind, strings.Join(softwareKinds, ", "))
	}

	var result string
	var err error
	switch kind {
	case softwareKindPackage:
		result, err = softwarePackage(ctx, args)
	case softwareKindVulnerabilities:
		result, err = softwareVulnerabilities(ctx, args)
	case softwareKindAdvisory:
		partBytes := 4096
		if chatConfig, ok := ctx.Value("chat_config").(db.ChatConfig); ok {
			partBytes = chatConfig.WebPartBytes
		}
		result, err = softwareAdvisory(ctx, strings.TrimSpace(args.ID), args.Offset, partBytes)
	case softwareKindEOL:
		result, err = softwareEOL(ctx, args.Product, args.Cycle)
	case softwareKindProductVulnerabilities:
		result, err = productVulnerabilities(ctx, args)
	}
	metrics.RecordSoftwareInfo(kind, err == nil)
	return result, err
}

// softwareSystem checks a package's ecosystem and name
func softwareSystem(args softwareArgs) (string, string, error) {
	system := strings.ToLower(strings.TrimSpace(args.System))
	if _, ok := softwareSystems[system]; !ok {
		return "", "", fmt.Errorf("unknown system %q: use npm, pypi, go, cargo, maven or nuget", args.System)
	}
	name := strings.TrimSpace(args.Name)
	if name == "" {
		return "", "", errors.New("name is required: the package's name")
	}
	return system, name, nil
}

// depsDevVersion is a version as deps.dev lists it
type depsDevVersion struct {
	VersionKey struct {
		Version string `json:"version"`
	} `json:"versionKey"`
	PublishedAt      time.Time `json:"publishedAt"`
	IsDefault        bool      `json:"isDefault"`
	IsDeprecated     bool      `json:"isDeprecated"`
	DeprecatedReason string    `json:"deprecatedReason"`
}

// preRelease is what a pre-release version looks like in any of the ecosystems: 1.0.0-rc.1, 2.0b1, 3.0.0.dev1
var preRelease = regexp.MustCompile(`(?i)-|\d(a|b|rc|alpha|beta|pre|dev|preview|snapshot)\.?\d*$|\.dev\d*$`)

// softwarePackage gives a package's versions, and a version's licenses, links and advisories
func softwarePackage(ctx context.Context, args softwareArgs) (string, error) {
	system, name, err := softwareSystem(args)
	if err != nil {
		return "", err
	}
	base := depsDev + softwareSystems[system].depsDev + "/packages/" + url.PathEscape(name)
	var pkg struct {
		Versions []depsDevVersion `json:"versions"`
	}
	err = getJSON(ctx, base, fetchOptions{MaxBytes: maxSoftwareBytes}, &pkg)
	switch {
	case statusCode(err) == http.StatusNotFound:
		return fmt.Sprintf("deps.dev has no %s package called %s. Check the name: Go modules go by their path, and Maven "+
			"packages as group:artifact.", system, name), nil
	case err != nil:
		return "", fmt.Errorf("failed to read the package from deps.dev: %w", err)
	}

	var stable []depsDevVersion
	var detailed *depsDevVersion
	preReleases := 0
	for i, v := range pkg.Versions {
		if v.IsDefault && args.Version == "" {
			detailed = &pkg.Versions[i]
		}
		if args.Version != "" && v.VersionKey.Version == strings.TrimSpace(args.Version) {
			detailed = &pkg.Versions[i]
		}
		if preRelease.MatchString(strings.TrimPrefix(v.VersionKey.Version, "v")) {
			preReleases++
		} else {
			stable = append(stable, v)
		}
	}
	sort.Slice(stable, func(i, j int) bool {
		return compareVersions(stable[i].VersionKey.Version, stable[j].VersionKey.Version) > 0
	})

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "## %s package %s\n", system, name)
	for _, v := range pkg.Versions {
		if v.IsDefault {
			fmt.Fprintf(&sb, "Default version: %s, published %s\n", v.VersionKey.Version, v.PublishedAt.Format("2006-01-02"))
		}
	}
	if args.Version != "" && detailed == nil {
		fmt.Fprintf(&sb, "There's no version %s.\n", args.Version)
	}
	if detailed != nil {
		var version struct {
			Licenses     []string `json:"licenses"`
			AdvisoryKeys []struct {
				ID string `json:"id"`
			} `json:"advisoryKeys"`
			Links []struct {
				Label string `json:"label"`
				URL   string `json:"url"`
			} `json:"links"`
			RelatedProjects []struct {
				ProjectKey struct {
					ID string `json:"id"`
				} `json:"projectKey"`
				RelationType string `json:"relationType"`
			} `json:"relatedProjects"`
		}
		v := detailed.VersionKey.Version
		if err := getJSON(ctx, base+"/versions/"+url.PathEscape(v), fetchOptions{}, &version); err != nil {
			return "", fmt.Errorf("failed to read version %s from deps.dev: %w", v, err)
		}
		fmt.Fprintf(&sb, "\n### Version %s, published %s\n", v, detailed.PublishedAt.Format("2006-01-02"))
		if detailed.IsDeprecated {
			fmt.Fprintf(&sb, "Deprecated: %s\n", strings.TrimSpace(detailed.DeprecatedReason))
		}
		if len(version.Licenses) > 0 {
			fmt.Fprintf(&sb, "Licenses: %s\n", strings.Join(version.Licenses, ", "))
		}
		for _, project := range version.RelatedProjects {
			if project.RelationType == "SOURCE_REPO" {
				fmt.Fprintf(&sb, "Source repository: %s\n", project.ProjectKey.ID)
				break
			}
		}
		for _, link := range version.Links {
			if link.Label != "ORIGIN" {
				fmt.Fprintf(&sb, "%s: %s\n", strings.ToLower(strings.ReplaceAll(link.Label, "_", " ")), link.URL)
			}
		}
		if len(version.AdvisoryKeys) == 0 {
			sb.WriteString("Advisories: none known to deps.dev\n")
		} else {
			var ids []string
			for _, key := range version.AdvisoryKeys {
				ids = append(ids, key.ID)
			}
			fmt.Fprintf(&sb, "Advisories: %s. Ask with kind advisory for one's details.\n", strings.Join(ids, ", "))
		}
	}

	fmt.Fprintf(&sb, "\n### Latest releases\n")
	for i, v := range stable {
		if i == maxListedVersions {
			break
		}
		fmt.Fprintf(&sb, "%s (%s)", v.VersionKey.Version, v.PublishedAt.Format("2006-01-02"))
		if v.IsDeprecated {
			sb.WriteString(", deprecated")
		}
		sb.WriteString("\n")
	}
	fmt.Fprintf(&sb, "%s in all, %d of them pre-releases\n", countOf(len(pkg.Versions), "version", "versions"), preReleases)
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// compareVersions orders versions as people read them, number by number: 1.10 after 1.9. It works for semantic
// versions, Python's and Maven's alike, well enough to find the latest.
func compareVersions(a, b string) int {
	pa, pb := versionParts(a), versionParts(b)
	for i := 0; i < len(pa) && i < len(pb); i++ {
		na, errA := strconv.Atoi(pa[i])
		nb, errB := strconv.Atoi(pb[i])
		switch {
		case errA == nil && errB == nil && na != nb:
			if na < nb {
				return -1
			}
			return 1
		case (errA == nil) != (errB == nil):
			// A number comes after a word: 1.0.1 after 1.0.final
			if errA == nil {
				return 1
			}
			return -1
		case errA != nil && pa[i] != pb[i]:
			return strings.Compare(pa[i], pb[i])
		}
	}
	return len(pa) - len(pb)
}

// versionParts splits a version into its numbers and words
func versionParts(v string) []string {
	return strings.FieldsFunc(strings.TrimPrefix(v, "v"), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

// osvAdvisory is an advisory as OSV gives one
type osvAdvisory struct {
	ID        string   `json:"id"`
	Summary   string   `json:"summary"`
	Details   string   `json:"details"`
	Aliases   []string `json:"aliases"`
	Published string   `json:"published"`
	Modified  string   `json:"modified"`
	Withdrawn string   `json:"withdrawn"`
	Severity  []struct {
		Type  string `json:"type"`
		Score string `json:"score"`
	} `json:"severity"`
	Affected []struct {
		Package struct {
			Name      string `json:"name"`
			Ecosystem string `json:"ecosystem"`
		} `json:"package"`
		Ranges []struct {
			Type   string `json:"type"`
			Events []struct {
				Introduced   string `json:"introduced"`
				Fixed        string `json:"fixed"`
				LastAffected string `json:"last_affected"`
			} `json:"events"`
		} `json:"ranges"`
	} `json:"affected"`
	References []struct {
		Type string `json:"type"`
		URL  string `json:"url"`
	} `json:"references"`
	DatabaseSpecific struct {
		Severity string `json:"severity"`
	} `json:"database_specific"`
}

// fixedIn is the versions that fix an advisory for a package, by OSV's ranges
func (a osvAdvisory) fixedIn(ecosystem, name string) []string {
	var fixed []string
	for _, affected := range a.Affected {
		if !strings.EqualFold(affected.Package.Ecosystem, ecosystem) || affected.Package.Name != name {
			continue
		}
		for _, r := range affected.Ranges {
			for _, e := range r.Events {
				if e.Fixed != "" && r.Type != "GIT" && !slices.Contains(fixed, e.Fixed) {
					fixed = append(fixed, e.Fixed)
				}
			}
		}
	}
	return fixed
}

// severity is an advisory's severity: its database's word for it, and its CVSS vectors
func (a osvAdvisory) severity() string {
	var parts []string
	if a.DatabaseSpecific.Severity != "" {
		parts = append(parts, strings.ToLower(a.DatabaseSpecific.Severity))
	}
	for _, s := range a.Severity {
		parts = append(parts, s.Score)
	}
	return strings.Join(parts, ", ")
}

// softwareVulnerabilities gives the advisories affecting a version of a package, from OSV
func softwareVulnerabilities(ctx context.Context, args softwareArgs) (string, error) {
	system, name, err := softwareSystem(args)
	if err != nil {
		return "", err
	}
	version := strings.TrimSpace(args.Version)
	if version == "" {
		return "", errors.New("version is required for vulnerabilities: the version to check")
	}
	ecosystem := softwareSystems[system].osv
	query, _ := json.Marshal(map[string]any{"package": map[string]string{"name": name, "ecosystem": ecosystem}, "version": version})
	resp, err := fetch(ctx, osvAPI+"query", fetchOptions{Method: http.MethodPost, Body: query,
		Header: http.Header{"Content-Type": {"application/json"}, "Accept": {"application/json"}}, MaxBytes: maxSoftwareBytes})
	if err != nil {
		return "", fmt.Errorf("failed to ask OSV: %w", err)
	}
	var result struct {
		Vulns []osvAdvisory `json:"vulns"`
	}
	if err := json.Unmarshal(resp.Body, &result); err != nil {
		return "", fmt.Errorf("failed to parse OSV's answer: %w", err)
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	if len(result.Vulns) == 0 {
		fmt.Fprintf(&sb, "OSV knows no advisories affecting %s %s %s. Check that the version exists: OSV doesn't say "+
			"when it doesn't.", system, name, version)
		return sb.String(), nil
	}
	fmt.Fprintf(&sb, "%s affect %s %s %s (OSV). Ask with kind advisory for one's details.\n", countOf(len(result.Vulns),
		"advisory", "advisories"), system, name, version)
	for i, v := range result.Vulns {
		if i == maxListedAdvisories {
			fmt.Fprintf(&sb, "\nAnd %d more.", len(result.Vulns)-i)
			break
		}
		fmt.Fprintf(&sb, "\n- %s", v.ID)
		if len(v.Aliases) > 0 {
			fmt.Fprintf(&sb, " (%s)", strings.Join(v.Aliases, ", "))
		}
		if v.Summary != "" {
			fmt.Fprintf(&sb, ": %s", cutLine(v.Summary, 120))
		}
		if severity := v.severity(); severity != "" {
			fmt.Fprintf(&sb, "\n  Severity: %s", severity)
		}
		if fixed := v.fixedIn(ecosystem, name); len(fixed) > 0 {
			fmt.Fprintf(&sb, "\n  Fixed in: %s", strings.Join(fixed, ", "))
		} else {
			sb.WriteString("\n  No fixed version known")
		}
	}
	return sb.String(), nil
}

// kevCache is CISA's Known Exploited Vulnerabilities catalogue, by CVE, as read lately
var kevCache = struct {
	sync.Mutex
	entries map[string]kevEntry
	read    time.Time
}{}

type kevEntry struct {
	CVEID          string `json:"cveID"`
	Name           string `json:"vulnerabilityName"`
	DateAdded      string `json:"dateAdded"`
	DueDate        string `json:"dueDate"`
	RansomwareUse  string `json:"knownRansomwareCampaignUse"`
	VendorProject  string `json:"vendorProject"`
	Product        string `json:"product"`
	RequiredAction string `json:"requiredAction"`
}

// knownExploited looks a CVE up in CISA's catalogue, reading the catalogue once a day
func knownExploited(ctx context.Context, cve string) (*kevEntry, error) {
	kevCache.Lock()
	defer kevCache.Unlock()
	if kevCache.entries == nil || time.Since(kevCache.read) > softwareTTL {
		var catalog struct {
			Vulnerabilities []kevEntry `json:"vulnerabilities"`
		}
		if err := getJSON(ctx, kevCatalog, fetchOptions{MaxBytes: maxSoftwareBytes}, &catalog); err != nil {
			return nil, err
		}
		kevCache.entries = make(map[string]kevEntry, len(catalog.Vulnerabilities))
		for _, entry := range catalog.Vulnerabilities {
			kevCache.entries[entry.CVEID] = entry
		}
		kevCache.read = time.Now()
	}
	if entry, ok := kevCache.entries[cve]; ok {
		return &entry, nil
	}
	return nil, nil
}

// cveID is what a CVE's ID looks like
var cveID = regexp.MustCompile(`^CVE-\d{4}-\d{4,}$`)

// softwareAdvisory gives an advisory in full, in parts, with whether and how likely it's exploited
func softwareAdvisory(ctx context.Context, id string, offset, partBytes int) (string, error) {
	if id == "" {
		return "", errors.New("id is required for advisory: such as CVE-2021-44228 or GHSA-jfh8-c2jp-5v3q")
	}
	var advisory osvAdvisory
	err := getJSON(ctx, osvAPI+"vulns/"+url.PathEscape(id), fetchOptions{MaxBytes: maxSoftwareBytes}, &advisory)
	switch {
	case statusCode(err) == http.StatusNotFound:
		return fmt.Sprintf("OSV has no advisory %s. Check the ID; OSV has CVE, GHSA, GO, PYSEC and RUSTSEC advisories, among others.", id), nil
	case err != nil:
		return "", fmt.Errorf("failed to read the advisory from OSV: %w", err)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "## %s", advisory.ID)
	if advisory.Summary != "" {
		fmt.Fprintf(&sb, ": %s", advisory.Summary)
	}
	sb.WriteString("\n")
	if len(advisory.Aliases) > 0 {
		fmt.Fprintf(&sb, "Aliases: %s\n", strings.Join(advisory.Aliases, ", "))
	}
	fmt.Fprintf(&sb, "Published %s, modified %s", shortDate(advisory.Published), shortDate(advisory.Modified))
	if advisory.Withdrawn != "" {
		fmt.Fprintf(&sb, ", withdrawn %s", shortDate(advisory.Withdrawn))
	}
	sb.WriteString("\n")
	if severity := advisory.severity(); severity != "" {
		fmt.Fprintf(&sb, "Severity: %s\n", severity)
	}

	// Exploitation is known by CVE
	var cves []string
	for _, candidate := range append([]string{advisory.ID}, advisory.Aliases...) {
		if cveID.MatchString(candidate) && !slices.Contains(cves, candidate) {
			cves = append(cves, candidate)
		}
	}
	for _, cve := range cves {
		entry, err := knownExploited(ctx, cve)
		switch {
		case err != nil:
			log.Info().Ctx(ctx).Err(err).Str("cve", cve).Msg("Failed to read CISA's Known Exploited Vulnerabilities catalogue")
			fmt.Fprintf(&sb, "Exploited: CISA's catalogue couldn't be read\n")
		case entry == nil:
			fmt.Fprintf(&sb, "Exploited: %s isn't in CISA's Known Exploited Vulnerabilities catalogue\n", cve)
		default:
			fmt.Fprintf(&sb, "Exploited: %s is in CISA's Known Exploited Vulnerabilities catalogue since %s (%s), with a "+
				"deadline of %s for US agencies; known ransomware use: %s\n", cve, entry.DateAdded, entry.Name, entry.DueDate,
				strings.ToLower(entry.RansomwareUse))
		}
		var epss struct {
			Data []struct {
				EPSS       string `json:"epss"`
				Percentile string `json:"percentile"`
				Date       string `json:"date"`
			} `json:"data"`
		}
		if err := getJSON(ctx, epssAPI+"?cve="+url.QueryEscape(cve), fetchOptions{}, &epss); err != nil {
			log.Info().Ctx(ctx).Err(err).Str("cve", cve).Msg("Failed to read EPSS")
		} else if len(epss.Data) > 0 {
			// As EPSS publishes them: a probability, and its percentile among all CVEs
			p, _ := strconv.ParseFloat(epss.Data[0].EPSS, 64)
			pct, _ := strconv.ParseFloat(epss.Data[0].Percentile, 64)
			fmt.Fprintf(&sb, "EPSS: probability %s of exploitation in the next 30 days, percentile %s (%s)\n",
				strconv.FormatFloat(p, 'f', -1, 64), strconv.FormatFloat(pct, 'f', -1, 64), epss.Data[0].Date)
		}
	}

	// A CVE's record often names no packages, so the heading comes only with some
	var affectedLines []string
	for _, affected := range advisory.Affected {
		if affected.Package.Name == "" {
			continue
		}
		var spans []string
		for _, r := range affected.Ranges {
			if r.Type == "GIT" {
				continue
			}
			span := ""
			for _, e := range r.Events {
				switch {
				case e.Introduced != "":
					span = "from " + e.Introduced
				case e.Fixed != "":
					spans = append(spans, span+", fixed in "+e.Fixed)
					span = ""
				case e.LastAffected != "":
					spans = append(spans, span+", through "+e.LastAffected)
					span = ""
				}
			}
			if span != "" {
				spans = append(spans, span+", not fixed")
			}
		}
		affectedLines = append(affectedLines, fmt.Sprintf("- %s %s: %s\n", affected.Package.Ecosystem,
			affected.Package.Name, strings.Join(spans, "; ")))
	}
	if len(affectedLines) > 0 {
		sb.WriteString("\n### Affected\n" + strings.Join(affectedLines, ""))
	}
	if len(advisory.References) > 0 {
		sb.WriteString("\n### References\n")
		for i, ref := range advisory.References {
			if i == maxAdvisoryReferences {
				fmt.Fprintf(&sb, "And %d more.\n", len(advisory.References)-i)
				break
			}
			fmt.Fprintf(&sb, "- %s: %s\n", strings.ToLower(ref.Type), ref.URL)
		}
	}
	if details := strings.TrimSpace(advisory.Details); details != "" {
		sb.WriteString("\n### Details\n" + details)
	}
	return webfetch.UntrustedLabel + "\n\n" + webfetch.Part(strings.TrimSpace(sb.String()), offset, partBytes), nil
}

// shortDate is the date of an RFC 3339 time, or the text as it is
func shortDate(value string) string {
	if t, err := time.Parse(time.RFC3339, value); err == nil {
		return t.Format("2006-01-02")
	}
	return value
}

// eolProducts is endoflife.date's list of products, as read lately
var eolProducts = struct {
	sync.Mutex
	products []eolProduct
	read     time.Time
}{}

type eolProduct struct {
	Name    string   `json:"name"`
	Label   string   `json:"label"`
	Aliases []string `json:"aliases"`
}

// softwareEOL gives a product's release cycles from endoflife.date
func softwareEOL(ctx context.Context, product, cycle string) (string, error) {
	product = strings.ToLower(strings.TrimSpace(product))
	if product == "" {
		return "", errors.New("product is required for eol: such as python or debian")
	}

	eolProducts.Lock()
	if eolProducts.products == nil || time.Since(eolProducts.read) > softwareTTL {
		var list struct {
			Result []eolProduct `json:"result"`
		}
		if err := getJSON(ctx, endOfLife, fetchOptions{}, &list); err != nil {
			eolProducts.Unlock()
			return "", fmt.Errorf("failed to read endoflife.date's products: %w", err)
		}
		eolProducts.products, eolProducts.read = list.Result, time.Now()
	}
	products := eolProducts.products
	eolProducts.Unlock()

	// A product is found by its name, an alias or its label
	name := ""
	var similar []string
	for _, p := range products {
		if p.Name == product || slices.Contains(p.Aliases, product) || strings.EqualFold(p.Label, product) {
			name = p.Name
			break
		}
		if strings.Contains(p.Name, product) || strings.Contains(strings.ToLower(p.Label), product) || strings.Contains(product, p.Name) {
			similar = append(similar, p.Name)
		}
	}
	if name == "" {
		if len(similar) == 0 {
			return fmt.Sprintf("endoflife.date has no product called %q.", product), nil
		}
		return fmt.Sprintf("endoflife.date has no product called %q. Similar: %s.", product,
			strings.Join(similar[:min(len(similar), 10)], ", ")), nil
	}

	var result struct {
		Result struct {
			Label    string `json:"label"`
			Releases []struct {
				Name        string `json:"name"`
				Label       string `json:"label"`
				ReleaseDate string `json:"releaseDate"`
				IsLTS       bool   `json:"isLts"`
				EOASFrom    string `json:"eoasFrom"`
				IsEOL       bool   `json:"isEol"`
				EOLFrom     string `json:"eolFrom"`
				Maintained  bool   `json:"isMaintained"`
				Latest      *struct {
					Name string `json:"name"`
					Date string `json:"date"`
				} `json:"latest"`
			} `json:"releases"`
		} `json:"result"`
	}
	if err := getJSON(ctx, endOfLife+"/"+url.PathEscape(name), fetchOptions{}, &result); err != nil {
		return "", fmt.Errorf("failed to read %s from endoflife.date: %w", name, err)
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "## %s release cycles (endoflife.date)\n", result.Result.Label)
	cycle = strings.TrimSpace(cycle)
	listed := 0
	for _, r := range result.Result.Releases {
		if cycle != "" && r.Name != cycle && !strings.EqualFold(r.Label, cycle) {
			continue
		}
		if cycle == "" && listed == maxListedCycles {
			fmt.Fprintf(&sb, "\nAnd %d older cycles: ask with cycle for one.", len(result.Result.Releases)-listed)
			break
		}
		listed++
		fmt.Fprintf(&sb, "\n%s: released %s", r.Label, r.ReleaseDate)
		if r.IsLTS {
			sb.WriteString(", LTS")
		}
		if r.Latest != nil {
			fmt.Fprintf(&sb, ", latest %s", r.Latest.Name)
			if r.Latest.Date != "" {
				fmt.Fprintf(&sb, " (%s)", r.Latest.Date)
			}
		}
		if r.EOASFrom != "" {
			fmt.Fprintf(&sb, ", active support until %s", r.EOASFrom)
		}
		switch {
		case r.IsEOL && r.EOLFrom != "":
			fmt.Fprintf(&sb, ", end of life since %s", r.EOLFrom)
		case r.IsEOL:
			sb.WriteString(", end of life")
		case r.EOLFrom != "":
			fmt.Fprintf(&sb, ", end of life %s", r.EOLFrom)
		}
		switch {
		case r.Maintained && r.IsEOL:
			sb.WriteString(", though still maintained in extended support")
		case r.Maintained:
			sb.WriteString(", maintained")
		}
	}
	if listed == 0 {
		var cycles []string
		for _, r := range result.Result.Releases[:min(len(result.Result.Releases), 15)] {
			cycles = append(cycles, r.Name)
		}
		fmt.Fprintf(&sb, "\nThere's no cycle %q. The latest are: %s.", cycle, strings.Join(cycles, ", "))
	}
	return sb.String(), nil
}

const (
	cvedbAPI = "https://cvedb.shodan.io/"
	// maxProductCVEs is how many of a version's CVEs are listed
	maxProductCVEs = 15
	// maxCVESummaryRunes is how much of a CVE's summary is listed, which keeps the list under the 4 KB that later
	// turns replay
	maxCVESummaryRunes = 110
	// maxNearVersions is how many versions are suggested for one CVEDB doesn't have
	maxNearVersions = 10
)

var (
	// cvedbCPEs holds products' CPEs, by product. CVEDB says they keep for five days.
	cvedbCPEs = &shodanCache[[]string]{ttl: softwareTTL}
	// cvedbCVEs holds the results for versions' CVEs, by CPE
	cvedbCVEs = &shodanCache[string]{ttl: time.Hour}
)

// cvedbCPE is a product's CPE, such as cpe:2.3:a:apache:http_server:2.4.49, with its vendor and version
type cvedbCPE struct {
	cpe, vendor, version string
}

// cvedbCVE is a CVE as CVEDB lists it
type cvedbCVE struct {
	ID          string   `json:"cve_id"`
	CVSS        *float64 `json:"cvss"`
	CVSSVersion *float64 `json:"cvss_version"`
	EPSS        *float64 `json:"epss"`
	KEV         bool     `json:"kev"`
	Published   string   `json:"published_time"`
	Summary     string   `json:"summary"`
}

// productVulnerabilities gives the CVEs of a version of software that isn't a package, from Shodan's CVEDB, which
// knows products by their CPE names
func productVulnerabilities(ctx context.Context, args softwareArgs) (string, error) {
	product := strings.ToLower(strings.Join(strings.Fields(args.Product), "_"))
	version := strings.TrimSpace(args.Version)
	vendor := strings.ToLower(strings.TrimSpace(args.Vendor))
	if product == "" {
		return "", errors.New("product is required for product_vulnerabilities: its CPE name, such as nginx, openssh or http_server")
	}
	if version == "" {
		return "", errors.New("version is required for product_vulnerabilities: CVEDB lists CVEs by version")
	}

	cpes, miss, err := cvedbProductCPEs(ctx, product)
	if err != nil || miss != "" {
		return miss, err
	}
	cpe, miss := cvedbChooseCPE(product, version, vendor, cpes)
	if miss != "" {
		return miss, nil
	}
	result, err := cvedbVersionCVEs(ctx, product, cpe)
	if err != nil || strings.EqualFold(cpe.version, version) {
		return result, err
	}
	// The version was asked for with a suffix CVEDB leaves out, such as OpenSSH's portable p1
	note := fmt.Sprintf("Shodan's CVEDB lists %s %s as %s, so these are the CVEs of %s.\n", product, version,
		cpe.version, cpe.version)
	if rest, ok := strings.CutPrefix(result, webfetch.UntrustedLabel+"\n\n"); ok {
		return webfetch.UntrustedLabel + "\n\n" + note + rest, nil
	}
	return note + result, nil
}

// cvedbVersionCVEs gives the CVEs of a version of a product, as CVEDB lists them for its CPE
func cvedbVersionCVEs(ctx context.Context, product string, cpe cvedbCPE) (string, error) {
	if cached, ok := cvedbCVEs.get(cpe.cpe); ok {
		return cached, nil
	}

	// The whole list, sorted here: CVEDB's own sorting is slow, and its count of a version's CVEs timed out
	var answer struct {
		CVEs []cvedbCVE `json:"cves"`
	}
	err := getJSON(ctx, cvedbAPI+"cves?"+url.Values{"cpe23": {cpe.cpe}}.Encode(),
		fetchOptions{Client: slowHTTPClient, MaxBytes: maxSoftwareBytes}, &answer)
	if err != nil && statusCode(err) != http.StatusNotFound {
		return "", fmt.Errorf("failed to ask Shodan's CVEDB: %w", err)
	}
	if len(answer.CVEs) == 0 {
		return fmt.Sprintf("Shodan's CVEDB knows no CVEs of %s %s %s.", cpe.vendor, product, cpe.version), nil
	}
	cves := answer.CVEs
	epss := func(c cvedbCVE) float64 {
		if c.EPSS == nil {
			return -1
		}
		return *c.EPSS
	}
	slices.SortStableFunc(cves, func(a, b cvedbCVE) int {
		return cmp.Or(cmp.Compare(epss(b), epss(a)), strings.Compare(b.Published, a.Published))
	})

	var sb strings.Builder
	// Summaries are written by whoever reported the CVE
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "**CVEs of %s %s %s in Shodan's CVEDB: %d**, the likeliest to be exploited first (EPSS):\n",
		cpe.vendor, product, cpe.version, len(cves))
	for _, cve := range cves[:min(len(cves), maxProductCVEs)] {
		fmt.Fprintf(&sb, "- %s", cve.ID)
		if published, err := time.Parse("2006-01-02T15:04:05", cve.Published); err == nil {
			fmt.Fprintf(&sb, " (%s)", published.Format("2006-01-02"))
		}
		var figures []string
		if cve.CVSS != nil {
			score := "CVSS " + strconv.FormatFloat(*cve.CVSS, 'f', 1, 64)
			if cve.CVSSVersion != nil {
				score += " (v" + strconv.FormatFloat(*cve.CVSSVersion, 'f', 1, 64) + ")"
			}
			figures = append(figures, score)
		}
		if cve.EPSS != nil {
			figures = append(figures, "EPSS "+strconv.FormatFloat(*cve.EPSS, 'f', -1, 64))
		}
		if cve.KEV {
			figures = append(figures, "in CISA's catalogue of exploited vulnerabilities")
		}
		if len(figures) > 0 {
			sb.WriteString(": " + strings.Join(figures, ", "))
		}
		if summary := shodanText(cve.Summary, maxCVESummaryRunes); summary != "" {
			sb.WriteString(". " + summary)
		}
		sb.WriteString("\n")
	}
	if len(cves) > maxProductCVEs {
		fmt.Fprintf(&sb, "And %d more. ", len(cves)-maxProductCVEs)
	}
	sb.WriteString("Ask with kind advisory for one's details.\n\nSource: Shodan's CVEDB (cvedb.shodan.io).")
	result := sb.String()
	cvedbCVEs.put(cpe.cpe, result)
	return result, nil
}

// cvedbProductCPEs gives a product's CPEs, one for each of its versions, read once a day. A product CVEDB doesn't
// know is explained.
func cvedbProductCPEs(ctx context.Context, product string) ([]cvedbCPE, string, error) {
	cpes, ok := cvedbCPEs.get(product)
	if !ok {
		var answer struct {
			CPEs []string `json:"cpes"`
		}
		err := getJSON(ctx, cvedbAPI+"cpes?"+url.Values{"product": {product}}.Encode(),
			fetchOptions{Client: slowHTTPClient, MaxBytes: maxSoftwareBytes}, &answer)
		if err != nil && statusCode(err) != http.StatusNotFound {
			return nil, "", fmt.Errorf("failed to ask Shodan's CVEDB: %w", err)
		}
		cpes = answer.CPEs
		cvedbCPEs.put(product, cpes)
	}
	var parsed []cvedbCPE
	for _, cpe := range cpes {
		// cpe:2.3:part:vendor:product:version
		fields := strings.SplitN(cpe, ":", 7)
		if len(fields) < 6 || fields[4] != product {
			continue
		}
		parsed = append(parsed, cvedbCPE{cpe: cpe, vendor: fields[3], version: fields[5]})
	}
	if len(parsed) == 0 {
		return nil, fmt.Sprintf("Shodan's CVEDB knows no product called %s. It knows products by their CPE names, "+
			"such as http_server for Apache httpd, exchange_server for Microsoft Exchange, or openssh.", product), nil
	}
	return parsed, "", nil
}

// cvedbChooseCPE finds the CPE of a version of a product. A vendor is needed only when several have the version; a
// version or vendor that isn't there is explained, with the ones that are. A version with a suffix CVEDB leaves out,
// such as OpenSSH's portable 8.9p1 or a distribution's 1.18.0-1ubuntu1, is the version it lists: 8.9 or 1.18.0.
func cvedbChooseCPE(product, version, vendor string, cpes []cvedbCPE) (cvedbCPE, string) {
	var vendors []string
	for _, cpe := range cpes {
		if !slices.Contains(vendors, cpe.vendor) {
			vendors = append(vendors, cpe.vendor)
		}
	}
	slices.Sort(vendors)
	if vendor != "" && !slices.Contains(vendors, vendor) {
		return cvedbCPE{}, fmt.Sprintf("No vendor called %s makes %s in Shodan's CVEDB. Its vendors are %s.",
			vendor, product, strings.Join(vendors, ", "))
	}

	var matches []cvedbCPE
	var withVersion []string
	collect := func(listed string) {
		for _, cpe := range cpes {
			if strings.EqualFold(cpe.version, listed) && (vendor == "" || cpe.vendor == vendor) {
				matches = append(matches, cpe)
				if !slices.Contains(withVersion, cpe.vendor) {
					withVersion = append(withVersion, cpe.vendor)
				}
			}
		}
	}
	collect(version)
	if len(matches) == 0 {
		longest := ""
		for _, cpe := range cpes {
			if (vendor == "" || cpe.vendor == vendor) && versionWithSuffix(version, cpe.version) &&
				len(cpe.version) > len(longest) {
				longest = cpe.version
			}
		}
		if longest != "" {
			collect(longest)
		}
	}
	switch {
	case len(withVersion) > 1:
		slices.Sort(withVersion)
		return cvedbCPE{}, fmt.Sprintf("Several vendors make a product called %s with a version %s in Shodan's CVEDB: "+
			"%s. Ask again with the vendor.", product, version, strings.Join(withVersion, ", "))
	case len(matches) > 0:
		return matches[0], ""
	}

	// The nearest versions, newest first among equally near ones, one for each branch, such as 1.17, so that a
	// branch's many releases don't crowd out the others
	var versions []string
	for _, cpe := range cpes {
		if (vendor == "" || cpe.vendor == vendor) && !slices.Contains(versions, cpe.version) {
			versions = append(versions, cpe.version)
		}
	}
	slices.SortStableFunc(versions, func(a, b string) int {
		sharedA, gapA := versionNearness(version, a)
		sharedB, gapB := versionNearness(version, b)
		return cmp.Or(cmp.Compare(sharedB, sharedA), cmp.Compare(gapA, gapB), compareVersions(b, a))
	})
	var near, branches []string
	for _, v := range versions {
		shared, _ := versionNearness(version, v)
		parts := versionParts(v)
		branch := strings.Join(parts[:min(shared+1, len(parts))], ".")
		if slices.Contains(branches, branch) {
			continue
		}
		branches = append(branches, branch)
		near = append(near, v)
		if len(near) == maxNearVersions {
			break
		}
	}
	return cvedbCPE{}, fmt.Sprintf("Shodan's CVEDB has no version %s of %s. The versions nearest it, nearest first, are %s. CVEDB "+
		"writes versions as the product's CPEs do, such as 1.18.0 rather than 1.18.", version, product,
		strings.Join(near, ", "))
}

// versionNearness says how near a version is to the one asked for: how many of their leading parts are the same,
// such as 1 and 18 in 1.18 and 1.18.0, and how far apart the first part that differs is, as numbers when both are.
// So the versions nearest 1.18 are 1.18.0, then 1.17 and 1.19, and only then 1.1.
func versionNearness(asked, version string) (shared int, gap int) {
	a, b := versionParts(asked), versionParts(version)
	for shared < len(a) && shared < len(b) && strings.EqualFold(a[shared], b[shared]) {
		shared++
	}
	if shared == len(a) || shared == len(b) {
		return shared, 0
	}
	x, errX := strconv.Atoi(a[shared])
	y, errY := strconv.Atoi(b[shared])
	if errX != nil || errY != nil {
		return shared, math.MaxInt
	}
	return shared, max(x-y, y-x)
}

// versionWithSuffix reports whether a version is a listed one followed by a suffix of its own: 8.9p1 is 8.9, and
// 1.18.0-1ubuntu1 is 1.18.0, but 8.9.1 and 8.91 are other versions than 8.9
func versionWithSuffix(asked, listed string) bool {
	if listed == "" || len(asked) <= len(listed) || !strings.EqualFold(asked[:len(listed)], listed) {
		return false
	}
	next := asked[len(listed)]
	return next != '.' && (next < '0' || next > '9')
}
