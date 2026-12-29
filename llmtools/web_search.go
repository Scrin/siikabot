package llmtools

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog/log"
)

// WebSearchToolDefinition returns the tool definition for the web search tool
var WebSearchToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "web_search",
		Description: "Search the web. Use this tool to find up-to-date information about topics, definitions, or facts that you might not know about, " +
			"and to find the URL of a page instead of guessing it. site:example.org and \"quoted phrases\" work. Results unrelated to the query mean nothing was found. " +
			"Snippets are short and can be out of date: when the details matter, read the page with get_web_content.",
		Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"query": {
						"type": "string",
						"description": "The search query to look up on the web. Be specific and concise for better results."
					}
				},
				"required": ["query"]
			}`),
	},
	Handler: handleWebSearchToolCall,
}

const (
	// maxSearchResults is how many results a search lists
	maxSearchResults = 10
	// maxSearchBytes is the most a search's results take, which keeps them under the 4 KB later turns replay
	maxSearchBytes = 4000
	// maxSearchTitleBytes, maxSnippetBytes and maxShownQueryBytes are where a result's title, its snippet and the
	// query above the results are cut
	maxSearchTitleBytes = 150
	maxSnippetBytes     = 300
	maxShownQueryBytes  = 200
)

// searxngResponse is what SearXNG answers a search with
type searxngResponse struct {
	Results []searxngResult `json:"results"`
	// Unresponsive holds the engines that failed, each as its name and the reason. An engine that answered with no
	// results isn't named anywhere.
	Unresponsive [][]string `json:"unresponsive_engines"`
}

type searxngResult struct {
	URL     string   `json:"url"`
	Title   string   `json:"title"`
	Content string   `json:"content"`
	Engines []string `json:"engines"`
	Score   float64  `json:"score"`
}

// handleWebSearchToolCall handles web search tool calls
func handleWebSearchToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Query string `json:"query"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received web search tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}

	query := cleanSearchQuery(args.Query)
	if query == "" {
		return "The query has no words to search for.", nil
	}

	found, err := searchSearXNG(ctx, query)
	if err != nil {
		return "", err
	}
	results, hidden := usableSearchResults(found.Results)
	failed := failedEngines(found.Unresponsive)
	if len(results) == 0 {
		// Which engines answered with nothing isn't known, so a search without results counts as failed as soon as
		// one engine failed: the model would otherwise tell people that something doesn't exist
		for _, engine := range hidden {
			failed = append(failed, engine+" (no usable addresses)")
		}
		if len(failed) > 0 {
			log.Error().Ctx(ctx).Str("query", query).Strs("failed_engines", failed).Msg("Web search found nothing, with engines failing")
			return "", &searchError{problem: "web search isn't working right now: " + strings.Join(failed, ", ") +
				" failed, and no other engine found anything."}
		}
		log.Info().Ctx(ctx).Str("query", query).Msg("No results found for web search query")
		return "No results. Try other or fewer words.", nil
	}
	if len(failed) > 0 {
		// The model isn't told: SearXNG has engines that often fail, and the others' results are what matters
		log.Info().Ctx(ctx).Str("query", query).Strs("failed_engines", failed).Int("result_count", len(results)).
			Msg("Some engines failed in a web search")
	}
	return formatSearchResults(query, results), nil
}

// cleanSearchQuery takes the commands of SearXNG's own query syntax out of a query, which it otherwise finds in any
// word: "!!w" sends the search to Wikipedia's site, ":de" makes it German and "<3" sets a timeout. The first
// characters of such a word come off, which search engines ignore anyway. A word such as "!=" is no command and stays.
func cleanSearchQuery(query string) string {
	// SearXNG splits words at control characters too
	words := strings.FieldsFunc(query, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) })
	for i, word := range words {
		bare := strings.TrimLeft(word, "!:<")
		if first, _ := utf8.DecodeRuneInString(bare); unicode.IsLetter(first) || unicode.IsDigit(first) {
			words[i] = bare
		}
	}
	return strings.Join(words, " ")
}

// searchSearXNG searches with the bot's SearXNG. Every error is a *searchError.
func searchSearXNG(ctx context.Context, query string) (*searxngResponse, error) {
	log.Debug().Ctx(ctx).Str("query", query).Msg("Fetching web search results")

	login := base64.StdEncoding.EncodeToString([]byte(config.SearXNGUser + ":" + config.SearXNGPassword))
	var found searxngResponse
	err := getJSON(ctx, config.SearXNGURL+"/search?"+url.Values{"q": {query}, "format": {"json"}}.Encode(),
		fetchOptions{Header: http.Header{"Authorization": {"Basic " + login}}, Client: searxngClient}, &found)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("query", query).Msg("Web search failed")
		return nil, newSearchError(err)
	}
	return &found, nil
}

// searchError is a search that failed. Its text is for the model, so it says what went wrong and what to do about it,
// without SearXNG's address, which the errors it's made from name.
type searchError struct {
	problem string
	// retry says that searching again may help
	retry bool
	cause error
}

func (e *searchError) Error() string {
	advice := " Searching again right away is unlikely to help. Work around it with "
	if e.retry {
		advice = " One more try may help. If it doesn't, work around it with "
	}
	return e.problem + advice + "another tool or a page whose URL you already have, or tell the person that web search isn't working."
}

func (e *searchError) Unwrap() error { return e.cause }

// newSearchError explains why SearXNG couldn't be asked, or didn't answer as it should
func newSearchError(err error) *searchError {
	var network net.Error
	var syntax *json.SyntaxError
	var mistyped *json.UnmarshalTypeError
	var tooLarge *tooLargeError
	status := statusCode(err)
	switch {
	case status == http.StatusUnauthorized:
		return &searchError{problem: "the search service refused the bot's login.", cause: err}
	case status >= 300 && status <= 399:
		return &searchError{problem: "the search service answered with a redirect.", cause: err}
	case status != 0:
		return &searchError{problem: fmt.Sprintf("the search service answered with HTTP %d.", status), cause: err}
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return &searchError{problem: "the search service took too long to answer.", retry: true, cause: err}
	case errors.As(err, &syntax), errors.As(err, &mistyped), errors.As(err, &tooLarge):
		return &searchError{problem: "the search service answered with something that can't be read.", cause: err}
	default:
		return &searchError{problem: "the search service can't be reached.", cause: err}
	}
}

// failedEngines lists the engines that failed, each with the reason
func failedEngines(unresponsive [][]string) []string {
	failed := make([]string, 0, len(unresponsive))
	for _, engine := range unresponsive {
		switch len(engine) {
		case 0:
		case 1:
			failed = append(failed, engine[0])
		default:
			failed = append(failed, fmt.Sprintf("%s (%s)", engine[0], engine[1]))
		}
	}
	return failed
}

// usableSearchResults returns the results that lead somewhere, the best first, and the engines that gave the ones
// that don't. SearXNG's own order isn't always by score. Some search engines hide a result's address behind a
// redirect of their own, which reaches the bot as a URL without a host.
func usableSearchResults(results []searxngResult) (usable []searxngResult, hidden []string) {
	for _, result := range results {
		u, err := url.Parse(result.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !strings.Contains(u.Hostname(), ".") {
			for _, engine := range result.Engines {
				if !slices.Contains(hidden, engine) {
					hidden = append(hidden, engine)
				}
			}
			continue
		}
		usable = append(usable, result)
	}
	slices.SortStableFunc(usable, func(a, b searxngResult) int { return cmp.Compare(b.Score, a.Score) })
	return usable, hidden
}

// formatSearchResults lists the best results that fit, under the untrusted label
func formatSearchResults(query string, results []searxngResult) string {
	var out strings.Builder
	out.WriteString("Web search results for: " + searchText(query, maxShownQueryBytes) + "\n" + webfetch.UntrustedLabel + "\n")
	listed := 0
	for _, result := range results {
		entry := fmt.Sprintf("\n%d. %s\n%s\n", listed+1, searchText(result.Title, maxSearchTitleBytes), result.URL)
		if snippet := searchText(result.Content, maxSnippetBytes); snippet != "" {
			entry += snippet + "\n"
		}
		if out.Len()+len(entry) > maxSearchBytes {
			continue
		}
		out.WriteString(entry)
		if listed++; listed == maxSearchResults {
			break
		}
	}
	return out.String()
}

// searchText puts text on one line, so it can't pass for another result, and cuts it to maxBytes
func searchText(text string, maxBytes int) string {
	cut, shortened := cutText(strings.Join(strings.Fields(text), " "), maxBytes)
	if shortened {
		cut += "…"
	}
	return cut
}
