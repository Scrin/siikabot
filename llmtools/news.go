package llmtools

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/Scrin/siikabot/llm"
	"github.com/rs/zerolog/log"
)

// newsFeeds are Yle's feeds the tool reads, by the name the model asks with
var newsFeeds = map[string]struct{ url, name string }{
	"main":    {"https://yle.fi/rss/uutiset/paauutiset", "Yle Uutiset's main headlines, in Finnish"},
	"latest":  {"https://yle.fi/rss/uutiset/tuoreimmat", "Yle Uutiset's latest news, in Finnish"},
	"english": {"https://yle.fi/rss/news", "Yle News, in English"},
}

// NewsToolDefinition returns the tool definition for the news headlines tool
var NewsToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name:        "get_news_headlines",
		Description: "Get the latest news headlines from Yle, the Finnish Broadcasting Company, with each story's lead and link.",
		Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"feed": {
						"type": "string",
						"enum": ["main", "latest", "english"],
						"description": "main (the default): the main headlines, in Finnish. latest: the latest news, in Finnish. english: Yle News, in English."
					}
				}
			}`),
	},
	Handler:          handleNewsToolCall,
	ValidityDuration: 15 * time.Minute,
	Trusted:          true,
}

const (
	// maxNewsItems is how many stories the tool lists, which keeps the result under the 4 KB later turns replay
	maxNewsItems = 12
	// maxLeadRunes is where a story's lead is cut
	maxLeadRunes = 150
	// maxNewsCategories is how many of a story's categories are shown
	maxNewsCategories = 2
)

// htmlTag is a tag in a feed's text, which some feeds have
var htmlTag = regexp.MustCompile(`<[^>]*>`)

// handleNewsToolCall handles news headlines tool calls
func handleNewsToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Feed string `json:"feed"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received news headlines tool call")

	if arguments != "" {
		if err := json.Unmarshal([]byte(arguments), &args); err != nil {
			log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse news tool arguments")
			return "", fmt.Errorf("failed to parse arguments: %w", err)
		}
	}
	name := strings.ToLower(strings.TrimSpace(args.Feed))
	if name == "" {
		name = "main"
	}
	feed, ok := newsFeeds[name]
	if !ok {
		return "", fmt.Errorf("unknown feed %q: use main, latest or english", args.Feed)
	}

	headlines, err := getNewsHeadlines(ctx, feed.url)
	if err != nil {
		return "", err
	}
	return formatNewsHeadlines(feed.name, headlines), nil
}

// RSSFeed represents the RSS feed structure
type RSSFeed struct {
	XMLName xml.Name `xml:"rss"`
	Channel struct {
		Title       string    `xml:"title"`
		Description string    `xml:"description"`
		Link        string    `xml:"link"`
		Items       []RSSItem `xml:"item"`
	} `xml:"channel"`
}

// RSSItem represents a single item in the RSS feed
type RSSItem struct {
	Title       string   `xml:"title"`
	Link        string   `xml:"link"`
	Description string   `xml:"description"`
	PubDate     string   `xml:"pubDate"`
	Categories  []string `xml:"category"`
}

// NewsHeadline represents a processed news headline
type NewsHeadline struct {
	Title      string
	Lead       string
	Link       string
	Categories []string
	PubDate    time.Time
}

// getNewsHeadlines reads a feed's stories
func getNewsHeadlines(ctx context.Context, feedURL string) ([]NewsHeadline, error) {
	log.Debug().Ctx(ctx).Str("url", feedURL).Msg("Fetching news headlines")

	var feed RSSFeed
	options := fetchOptions{Header: http.Header{"Accept": {"application/rss+xml, application/xml"}}}
	if err := getXML(ctx, feedURL, options, &feed); err != nil {
		return nil, fmt.Errorf("failed to read the news feed: %w", err)
	}

	headlines := make([]NewsHeadline, 0, len(feed.Channel.Items))
	for _, item := range feed.Channel.Items {
		pubDate, err := time.Parse(time.RFC1123Z, item.PubDate)
		if err != nil {
			pubDate, _ = time.Parse(time.RFC1123, item.PubDate)
		}
		lead := strings.Join(strings.Fields(html.UnescapeString(htmlTag.ReplaceAllString(item.Description, " "))), " ")
		headlines = append(headlines, NewsHeadline{
			Title:      strings.TrimSpace(item.Title),
			Lead:       lead,
			Link:       strings.TrimSpace(item.Link),
			Categories: item.Categories,
			PubDate:    pubDate,
		})
	}
	return headlines, nil
}

// formatNewsHeadlines formats the news headlines into a readable string
func formatNewsHeadlines(feedName string, headlines []NewsHeadline) string {
	if len(headlines) == 0 {
		return "The feed has no stories right now."
	}

	var sb strings.Builder
	shown := min(len(headlines), maxNewsItems)
	fmt.Fprintf(&sb, "%s: the %d latest stories\n", feedName, shown)
	for i, headline := range headlines[:shown] {
		fmt.Fprintf(&sb, "\n%d. %s", i+1, headline.Title)
		if len(headline.Categories) > 0 {
			categories := headline.Categories[:min(len(headline.Categories), maxNewsCategories)]
			fmt.Fprintf(&sb, " [%s]", strings.Join(categories, ", "))
		}
		sb.WriteString("\n")
		if headline.Lead != "" {
			fmt.Fprintf(&sb, "   %s\n", cutLine(headline.Lead, maxLeadRunes))
		}
		if !headline.PubDate.IsZero() {
			fmt.Fprintf(&sb, "   %s | ", headline.PubDate.In(botLocation()).Format("2006-01-02 15:04"))
		} else {
			sb.WriteString("   ")
		}
		sb.WriteString(headline.Link + "\n")
	}
	return strings.TrimSuffix(sb.String(), "\n")
}
