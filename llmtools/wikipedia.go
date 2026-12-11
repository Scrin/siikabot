package llmtools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog/log"
)

// WikipediaToolDefinition returns the tool definition for the Wikipedia tool
var WikipediaToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "wikipedia_summary",
		Description: "Get the summary of a Wikipedia article, with its URL. When no article has the title, or the title " +
			"has several meanings, you get the closest articles to ask again with. For more than the summary, read the " +
			"article's URL with get_web_content.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"query": {
					"type": "string",
					"description": "The article's title or topic, such as 'Albert Einstein' or 'Python (programming language)'"
				},
				"language": {
					"type": "string",
					"description": "Wikipedia language code (default: 'en'), such as 'fi', 'sv', 'de' or 'simple'"
				}
			},
			"required": ["query"]
		}`),
	},
	Handler:          handleWikipediaToolCall,
	ValidityDuration: 1 * time.Hour,
}

// maxWikipediaCandidates is how many articles are offered when the title doesn't find one
const maxWikipediaCandidates = 6

// wikipediaSummaryResponse represents the Wikipedia REST API summary response
type wikipediaSummaryResponse struct {
	Type         string `json:"type"`
	Title        string `json:"title"`
	DisplayTitle string `json:"displaytitle"`
	Extract      string `json:"extract"`
	Description  string `json:"description"`
	ContentURLs  struct {
		Desktop struct {
			Page string `json:"page"`
		} `json:"desktop"`
	} `json:"content_urls"`
}

// handleWikipediaToolCall handles Wikipedia summary tool calls
func handleWikipediaToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Query    string `json:"query"`
		Language string `json:"language"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received Wikipedia tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse Wikipedia tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}

	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", fmt.Errorf("query is required")
	}

	// Default to English Wikipedia
	lang := strings.ToLower(strings.TrimSpace(args.Language))
	if lang == "" {
		lang = "en"
	}

	// The code becomes the host's first label, so it may hold nothing that would change the host
	if !wikipediaLanguage.MatchString(lang) {
		return "", fmt.Errorf("invalid language code '%s', use codes like 'en', 'fi', 'de' or 'simple'", lang)
	}

	log.Debug().Ctx(ctx).Str("query", query).Str("language", lang).Msg("Fetching Wikipedia summary")

	// A title that redirects, such as "Python programming", is summarised as the article it leads to
	var summary wikipediaSummaryResponse
	summaryURL := fmt.Sprintf("https://%s.wikipedia.org/api/rest_v1/page/summary/%s", lang,
		url.PathEscape(strings.ReplaceAll(query, " ", "_")))
	err := getJSON(ctx, summaryURL, fetchOptions{}, &summary)
	switch code := statusCode(err); {
	case code == http.StatusNotFound:
		return wikipediaCandidates(ctx, query, lang, fmt.Sprintf("No %s Wikipedia article is titled %q.", lang, query))
	case err != nil:
		return "", fmt.Errorf("failed to fetch the Wikipedia summary: %w", err)
	case summary.Type == "disambiguation":
		return wikipediaCandidates(ctx, query, lang, fmt.Sprintf("%q has several meanings on %s Wikipedia.", summary.Title, lang))
	}

	log.Debug().Ctx(ctx).Str("title", summary.Title).Int("extract_length", len(summary.Extract)).Msg("Successfully fetched Wikipedia summary")
	return formatWikipediaSummary(&summary), nil
}

// wikipediaLanguage is what a Wikipedia language code looks like, such as "fi", "simple" or "zh-min-nan"
var wikipediaLanguage = regexp.MustCompile(`^[a-z]{2,12}(-[a-z]{2,10})*$`)

// wikipediaPage is an article as Wikipedia's search finds it
type wikipediaPage struct {
	Key         string `json:"key"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// searchWikipedia finds the articles closest to a query
func searchWikipedia(ctx context.Context, query, lang string) ([]wikipediaPage, error) {
	var results struct {
		Pages []wikipediaPage `json:"pages"`
	}
	params := url.Values{"q": {query}, "limit": {fmt.Sprint(maxWikipediaCandidates + 2)}}
	searchURL := fmt.Sprintf("https://%s.wikipedia.org/w/rest.php/v1/search/page?%s", lang, params.Encode())
	if err := getJSON(ctx, searchURL, fetchOptions{}, &results); err != nil {
		return nil, fmt.Errorf("failed to search Wikipedia: %w", err)
	}
	return results.Pages, nil
}

// wikipediaSuggestion is the spelling Wikipedia's search suggests for a query that finds nothing, such as
// "python programming" for "Pythn programing", or "" when it has none
func wikipediaSuggestion(ctx context.Context, query, lang string) string {
	var result struct {
		Query struct {
			SearchInfo struct {
				Suggestion string `json:"suggestion"`
			} `json:"searchinfo"`
		} `json:"query"`
	}
	params := url.Values{"action": {"query"}, "list": {"search"}, "srsearch": {query}, "srinfo": {"suggestion"},
		"srprop": {""}, "srlimit": {"1"}, "format": {"json"}}
	apiURL := fmt.Sprintf("https://%s.wikipedia.org/w/api.php?%s", lang, params.Encode())
	if err := getJSON(ctx, apiURL, fetchOptions{}, &result); err != nil {
		log.Info().Ctx(ctx).Err(err).Str("query", query).Msg("Failed to ask Wikipedia for a spelling suggestion")
		return ""
	}
	return result.Query.SearchInfo.Suggestion
}

// wikipediaCandidates searches Wikipedia for the articles closest to a query that didn't find one, for the model to
// ask again with. Disambiguation pages aren't among them: they're what led here. When the search finds nothing,
// it searches again with the spelling Wikipedia suggests.
func wikipediaCandidates(ctx context.Context, query, lang, why string) (string, error) {
	pages, err := searchWikipedia(ctx, query, lang)
	if err != nil {
		return "", err
	}
	suggested := ""
	if len(pages) == 0 {
		if suggestion := wikipediaSuggestion(ctx, query, lang); suggestion != "" && !strings.EqualFold(suggestion, query) {
			if pages, err = searchWikipedia(ctx, suggestion, lang); err != nil {
				return "", err
			}
			suggested = suggestion
		}
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n" + why + "\n")
	if suggested != "" && len(pages) > 0 {
		fmt.Fprintf(&sb, "Wikipedia suggests the spelling %q.\n", suggested)
	}
	listed := 0
	for _, page := range pages {
		if listed == maxWikipediaCandidates || page.Description == "Topics referred to by the same term" ||
			strings.EqualFold(page.Title, query) {
			continue
		}
		if listed == 0 {
			sb.WriteString("The closest articles, to ask again with one's title:\n")
		}
		listed++
		fmt.Fprintf(&sb, "- %s", page.Title)
		if page.Description != "" {
			fmt.Fprintf(&sb, ": %s", page.Description)
		}
		sb.WriteString("\n")
	}
	if listed == 0 {
		sb.WriteString("Searching found no articles either. Check the spelling, or try another language.\n")
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// formatWikipediaSummary formats the Wikipedia summary for display
func formatWikipediaSummary(summary *wikipediaSummaryResponse) string {
	var sb strings.Builder

	// Anyone can edit Wikipedia
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	sb.WriteString(fmt.Sprintf("**%s**\n\n", summary.Title))

	if summary.Description != "" {
		sb.WriteString(fmt.Sprintf("*%s*\n\n", summary.Description))
	}

	if summary.Extract != "" {
		sb.WriteString(summary.Extract)
		sb.WriteString("\n\n")
	}

	if summary.ContentURLs.Desktop.Page != "" {
		sb.WriteString(fmt.Sprintf("Read more: %s\n", summary.ContentURLs.Desktop.Page))
	}

	return strings.TrimSuffix(sb.String(), "\n")
}
