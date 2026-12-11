package llmtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog/log"
)

// PapersToolDefinition finds research papers: preprints on arXiv, and published work by its DOI through Crossref.
// Abstracts are written by their authors, so its results are untrusted.
var PapersToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "papers",
		Description: "Find research papers. Kinds: search: by topic or title, in arXiv's preprints (physics, maths, " +
			"computer science and more) or in Crossref's published works across every field. paper: one paper in " +
			"full, by its arXiv ID or DOI: authors, date, venue, abstract, citations and links. To read a paper " +
			"itself, read its PDF link with get_web_content.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": {"type": "string", "enum": ["search", "paper"]},
				"query": {"type": "string", "description": "search: what to look for"},
				"source": {"type": "string", "enum": ["arxiv", "crossref"], "description": "search: arxiv (default) or crossref"},
				"sort": {"type": "string", "enum": ["relevance", "date"], "description": "search: by relevance (default) or newest first"},
				"page": {"type": "integer", "description": "search: the page of results (default 1)"},
				"id": {"type": "string", "description": "paper: an arXiv ID such as 1706.03762, or a DOI such as 10.1145/3442188.3445922, or a link to either"}
			},
			"required": ["kind"]
		}`),
	},
	Handler:          handlePapersToolCall,
	ValidityDuration: 1 * time.Hour,
}

const (
	arxivAPI    = "https://export.arxiv.org/api/query"
	crossrefAPI = "https://api.crossref.org/works"
	// papersPage is how many papers a page of search results has
	papersPage = 6
	// maxAbstract is how much of an abstract search results show, in characters, and maxFullAbstract how much a
	// paper's own result does, in bytes
	maxAbstract     = 250
	maxFullAbstract = 3000
	// maxAuthors is how many authors search results name, and maxFullAuthors how many a paper's own result does:
	// a collaboration's paper can have thousands
	maxAuthors     = 4
	maxFullAuthors = 30
)

// arxivID and doiID are what an arXiv ID and a DOI look like, alone or in a link
var (
	arxivID = regexp.MustCompile(`(?i)(?:arxiv\.org/(?:abs|pdf)/|arxiv:)?(\d{4}\.\d{4,5}(?:v\d+)?|[a-z-]+(?:\.[a-z]{2})?/\d{7}(?:v\d+)?)(?:\.pdf)?$`)
	doiID   = regexp.MustCompile(`(?i)(?:doi\.org/|doi:)?(10\.\d{4,9}/\S+)$`)
	// arxivDOI is the DOI arXiv gives a preprint, which DataCite registers rather than Crossref
	arxivDOI = regexp.MustCompile(`(?i)^10\.48550/arxiv\.(.+)$`)
)

func init() {
	for _, kind := range []string{"search", "paper"} {
		for _, source := range []string{"arxiv", "crossref"} {
			metrics.InitializePapers(kind, source)
		}
	}
}

// arxivInterval is how far apart the bot asks arXiv, which asks for no more than a request every 3 seconds. A
// variable so tests can shorten it.
var arxivInterval = 3 * time.Second

// arxivLast is when the bot last asked arXiv
var arxivLast = struct {
	sync.Mutex
	at time.Time
}{}

// waitForArxiv waits until the bot may ask arXiv again
func waitForArxiv(ctx context.Context) error {
	arxivLast.Lock()
	wait := time.Until(arxivLast.at.Add(arxivInterval))
	arxivLast.at = time.Now().Add(max(wait, 0))
	arxivLast.Unlock()
	if wait <= 0 {
		return nil
	}
	select {
	case <-time.After(wait):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func handlePapersToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Kind   string `json:"kind"`
		Query  string `json:"query"`
		Source string `json:"source"`
		Sort   string `json:"sort"`
		Page   int    `json:"page"`
		ID     string `json:"id"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received papers tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse papers tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	kind := strings.ToLower(strings.TrimSpace(args.Kind))
	var result, source string
	var err error
	switch kind {
	case "search":
		query := strings.TrimSpace(args.Query)
		if query == "" {
			return "", errors.New("query is required for search")
		}
		page := max(args.Page, 1)
		if args.Source == "crossref" {
			source = "crossref"
			result, err = crossrefSearch(ctx, query, args.Sort == "date", page)
		} else {
			source = "arxiv"
			result, err = arxivSearch(ctx, query, args.Sort == "date", page)
		}
	case "paper":
		id := strings.TrimSpace(args.ID)
		doi := doiID.FindStringSubmatch(id)
		if doi != nil {
			if m := arxivDOI.FindStringSubmatch(doi[1]); m != nil {
				id = m[1]
				doi = nil
			}
		}
		if doi != nil {
			source = "crossref"
			result, err = crossrefPaper(ctx, doi[1])
		} else if m := arxivID.FindStringSubmatch(id); m != nil {
			source = "arxiv"
			result, err = arxivPaper(ctx, m[1])
		} else {
			return "", fmt.Errorf("id %q isn't an arXiv ID or a DOI", args.ID)
		}
	default:
		return "", fmt.Errorf("unknown kind %q: use search or paper", args.Kind)
	}
	metrics.RecordPapers(kind, source, err == nil)
	return result, err
}

// arxivFeed is arXiv's answer, an Atom feed
type arxivFeed struct {
	TotalResults int          `xml:"totalResults"`
	Entries      []arxivEntry `xml:"entry"`
}

type arxivEntry struct {
	ID        string `xml:"id"`
	Title     string `xml:"title"`
	Summary   string `xml:"summary"`
	Published string `xml:"published"`
	Updated   string `xml:"updated"`
	Authors   []struct {
		Name string `xml:"name"`
	} `xml:"author"`
	Links []struct {
		Href  string `xml:"href,attr"`
		Title string `xml:"title,attr"`
		Rel   string `xml:"rel,attr"`
	} `xml:"link"`
	Categories []struct {
		Term string `xml:"term,attr"`
	} `xml:"category"`
	DOI        string `xml:"doi"`
	JournalRef string `xml:"journal_ref"`
	Comment    string `xml:"comment"`
}

// arxivShortID is an entry's arXiv ID, from its abstract's URL
func (e arxivEntry) arxivShortID() string {
	return strings.TrimPrefix(strings.TrimPrefix(e.ID, "http://arxiv.org/abs/"), "https://arxiv.org/abs/")
}

// pdf is an entry's PDF link
func (e arxivEntry) pdf() string {
	for _, link := range e.Links {
		if link.Title == "pdf" {
			return link.Href
		}
	}
	return ""
}

// authorList names a paper's first most authors
func authorList(names []string, most int) string {
	if len(names) == 0 {
		return "unknown authors"
	}
	if len(names) > most {
		return strings.Join(names[:most], ", ") + fmt.Sprintf(" and %d more", len(names)-most)
	}
	return strings.Join(names, ", ")
}

// arxivQuery is a search query in arXiv's syntax: every word, anywhere in a paper's record, unless the query uses
// arXiv's own fields, such as ti: or au:
func arxivQuery(query string) string {
	if strings.Contains(query, ":") {
		return query
	}
	var terms []string
	for _, word := range strings.Fields(query) {
		terms = append(terms, "all:"+word)
	}
	return strings.Join(terms, " AND ")
}

// oneLine is a text with its line breaks and runs of spaces made single spaces
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// getArxiv asks arXiv, no more often than it asks
func getArxiv(ctx context.Context, params url.Values) (*arxivFeed, error) {
	if err := waitForArxiv(ctx); err != nil {
		return nil, err
	}
	var feed arxivFeed
	if err := getXML(ctx, arxivAPI+"?"+params.Encode(), fetchOptions{}, &feed); err != nil {
		return nil, fmt.Errorf("failed to ask arXiv: %w", err)
	}
	return &feed, nil
}

// arxivSearch searches arXiv's preprints
func arxivSearch(ctx context.Context, query string, newest bool, page int) (string, error) {
	params := url.Values{"search_query": {arxivQuery(query)}, "start": {strconv.Itoa((page - 1) * papersPage)},
		"max_results": {strconv.Itoa(papersPage)}, "sortBy": {"relevance"}}
	if newest {
		params.Set("sortBy", "submittedDate")
		params.Set("sortOrder", "descending")
	}
	feed, err := getArxiv(ctx, params)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "arXiv preprints matching %q: %d, page %d\n", query, feed.TotalResults, page)
	if len(feed.Entries) == 0 {
		sb.WriteString("\nNothing found.")
		return sb.String(), nil
	}
	for i, entry := range feed.Entries {
		var authors []string
		for _, a := range entry.Authors {
			authors = append(authors, a.Name)
		}
		fmt.Fprintf(&sb, "\n%d. %s\n   %s, %s, arXiv %s\n   %s\n   %s\n", (page-1)*papersPage+i+1, oneLine(entry.Title),
			authorList(authors, maxAuthors), shortDate(entry.Published), entry.arxivShortID(), cutLine(oneLine(entry.Summary), maxAbstract),
			entry.ID)
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// arxivPaper gives one arXiv paper in full
func arxivPaper(ctx context.Context, id string) (string, error) {
	feed, err := getArxiv(ctx, url.Values{"id_list": {id}})
	if err != nil {
		return "", err
	}
	if len(feed.Entries) == 0 || feed.Entries[0].Title == "" || strings.Contains(feed.Entries[0].ID, "/api/errors") {
		return fmt.Sprintf("arXiv has no paper %s.", id), nil
	}
	entry := feed.Entries[0]
	var authors []string
	for _, a := range entry.Authors {
		authors = append(authors, a.Name)
	}
	var categories []string
	for _, c := range entry.Categories {
		categories = append(categories, c.Term)
	}
	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "## %s\n%s\n", oneLine(entry.Title), authorList(authors, maxFullAuthors))
	fmt.Fprintf(&sb, "arXiv %s, submitted %s, last revised %s\n", entry.arxivShortID(), shortDate(entry.Published), shortDate(entry.Updated))
	if len(categories) > 0 {
		fmt.Fprintf(&sb, "Categories: %s\n", strings.Join(categories, ", "))
	}
	if entry.JournalRef != "" {
		fmt.Fprintf(&sb, "Published in: %s\n", oneLine(entry.JournalRef))
	}
	if entry.DOI != "" {
		fmt.Fprintf(&sb, "DOI: %s\n", entry.DOI)
	}
	if entry.Comment != "" {
		fmt.Fprintf(&sb, "Comment: %s\n", oneLine(entry.Comment))
	}
	fmt.Fprintf(&sb, "Abstract page: %s\nPDF: %s\n\n%s", entry.ID, entry.pdf(), oneLine(entry.Summary))
	return sb.String(), nil
}

// crossrefWork is a work as Crossref gives one
type crossrefWork struct {
	DOI            string   `json:"DOI"`
	Title          []string `json:"title"`
	ContainerTitle []string `json:"container-title"`
	Type           string   `json:"type"`
	URL            string   `json:"URL"`
	Publisher      string   `json:"publisher"`
	Abstract       string   `json:"abstract"`
	Citations      int      `json:"is-referenced-by-count"`
	References     int      `json:"references-count"`
	Author         []struct {
		Given  string `json:"given"`
		Family string `json:"family"`
		Name   string `json:"name"`
	} `json:"author"`
	Published struct {
		DateParts [][]int `json:"date-parts"`
	} `json:"published"`
}

// authors names a work's authors
func (w crossrefWork) authors() []string {
	var names []string
	for _, a := range w.Author {
		name := strings.TrimSpace(a.Given + " " + a.Family)
		if name == "" {
			name = a.Name
		}
		names = append(names, name)
	}
	return names
}

// date is when a work was published, as precisely as Crossref knows
func (w crossrefWork) date() string {
	if len(w.Published.DateParts) == 0 || len(w.Published.DateParts[0]) == 0 {
		return "date unknown"
	}
	parts := w.Published.DateParts[0]
	switch len(parts) {
	case 1:
		return strconv.Itoa(parts[0])
	case 2:
		return fmt.Sprintf("%d-%02d", parts[0], parts[1])
	}
	return fmt.Sprintf("%d-%02d-%02d", parts[0], parts[1], parts[2])
}

// crossrefSearch searches Crossref's published works
func crossrefSearch(ctx context.Context, query string, newest bool, page int) (string, error) {
	params := url.Values{"query.bibliographic": {query}, "rows": {strconv.Itoa(papersPage)},
		"offset": {strconv.Itoa((page - 1) * papersPage)},
		"select": {"DOI,title,author,container-title,published,is-referenced-by-count,type,URL"}}
	if newest {
		params.Set("sort", "published")
		params.Set("order", "desc")
	}
	var result struct {
		Message struct {
			TotalResults int            `json:"total-results"`
			Items        []crossrefWork `json:"items"`
		} `json:"message"`
	}
	if err := getJSON(ctx, crossrefAPI+"?"+params.Encode(), fetchOptions{}, &result); err != nil {
		return "", fmt.Errorf("failed to search Crossref: %w", err)
	}
	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "Crossref works matching %q: %d, page %d\n", query, result.Message.TotalResults, page)
	if len(result.Message.Items) == 0 {
		sb.WriteString("\nNothing found.")
		return sb.String(), nil
	}
	for i, work := range result.Message.Items {
		title := "untitled"
		if len(work.Title) > 0 {
			title = oneLine(work.Title[0])
		}
		fmt.Fprintf(&sb, "\n%d. %s\n   %s, %s", (page-1)*papersPage+i+1, title, authorList(work.authors(), maxAuthors), work.date())
		if len(work.ContainerTitle) > 0 {
			fmt.Fprintf(&sb, ", in %s", oneLine(work.ContainerTitle[0]))
		}
		fmt.Fprintf(&sb, " (%s), cited %d times\n   %s\n", strings.ReplaceAll(work.Type, "-", " "), work.Citations, work.URL)
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// jatsTags are the tags of the JATS XML some abstracts come in
var jatsTags = regexp.MustCompile(`<[^>]+>`)

// crossrefPaper gives one published work in full, by its DOI
func crossrefPaper(ctx context.Context, doi string) (string, error) {
	var result struct {
		Message crossrefWork `json:"message"`
	}
	err := getJSON(ctx, crossrefAPI+"/"+url.PathEscape(doi), fetchOptions{}, &result)
	switch {
	case statusCode(err) == http.StatusNotFound:
		return fmt.Sprintf("Crossref has no work with the DOI %s.", doi), nil
	case err != nil:
		return "", fmt.Errorf("failed to ask Crossref: %w", err)
	}
	work := result.Message
	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	title := "Untitled"
	if len(work.Title) > 0 {
		title = oneLine(work.Title[0])
	}
	fmt.Fprintf(&sb, "## %s\n%s\n", title, authorList(work.authors(), maxFullAuthors))
	fmt.Fprintf(&sb, "Published %s", work.date())
	if len(work.ContainerTitle) > 0 {
		fmt.Fprintf(&sb, " in %s", oneLine(work.ContainerTitle[0]))
	}
	if work.Publisher != "" {
		fmt.Fprintf(&sb, " (%s)", work.Publisher)
	}
	fmt.Fprintf(&sb, ", a %s\nDOI: %s\nCited %d times, citing %d works (as Crossref counts)\nLink: %s\n",
		strings.ReplaceAll(work.Type, "-", " "), work.DOI, work.Citations, work.References, work.URL)
	// A JATS abstract is often headed by its title, Abstract
	abstract := oneLine(jatsTags.ReplaceAllString(work.Abstract, " "))
	if rest, ok := strings.CutPrefix(abstract, "Abstract "); ok {
		abstract = rest
	}
	if abstract != "" {
		if cut, ok := cutText(abstract, maxFullAbstract); ok {
			abstract = cut + " …"
		}
		sb.WriteString("\n" + abstract)
	} else {
		sb.WriteString("\nCrossref has no abstract for it.")
	}
	return sb.String(), nil
}
