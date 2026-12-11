package llmtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog/log"
)

// HackerNewsToolDefinition reads the discussions of Hacker News, and of Lobsters. Everything there is written by
// its users, so its results are untrusted.
var HackerNewsToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "hacker_news",
		Description: "Read the technical discussions of Hacker News, or of Lobsters. Kinds: search: Hacker News's " +
			"stories or comments (Lobsters has no search here). front_page: the stories on the front page now. " +
			"item: a story and its whole discussion, in parts. Each story links to its discussion and to the page " +
			"it's about, which get_web_content can read.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"kind": {"type": "string", "enum": ["search", "front_page", "item"]},
				"site": {"type": "string", "enum": ["hn", "lobsters"], "description": "hn (default) or lobsters"},
				"query": {"type": "string", "description": "search: what to look for"},
				"type": {"type": "string", "enum": ["stories", "comments"], "description": "search: stories (default) or comments"},
				"sort": {"type": "string", "enum": ["relevance", "date"], "description": "search: by relevance (default) or newest first"},
				"days": {"type": "integer", "description": "search: only the last so many days"},
				"page": {"type": "integer", "description": "search: the page of results (default 1)"},
				"id": {"type": "string", "description": "item: the story's ID or its discussion's URL, such as 42358269 on Hacker News or dghvwf on Lobsters"},
				"offset": {"type": "integer", "description": "item: where to read a long discussion on from, as its previous part says"}
			},
			"required": ["kind"]
		}`),
	},
	Handler:          handleHackerNewsToolCall,
	ValidityDuration: 15 * time.Minute,
}

const (
	hnSearchAPI  = "https://hn.algolia.com/api/v1/"
	hnDiscussion = "https://news.ycombinator.com/item?id="
	lobsters     = "https://lobste.rs/"
	hnPageSize   = 10
	// maxFrontPage is how many of a front page's stories are listed, which keeps the list under the 4 KB later turns
	// replay
	maxFrontPage  = 15
	maxHNBytes    = 8 << 20
	maxHNSnippet  = 200
	maxStoryTitle = 200
)

// hnItemID and lobstersID are what a story's ID looks like on each site, alone or in its discussion's URL
var (
	hnItemID   = regexp.MustCompile(`^(?:https?://news\.ycombinator\.com/item\?id=)?(\d+)$`)
	lobstersID = regexp.MustCompile(`^(?:https?://lobste\.rs/s/)?([a-z0-9]{6})(?:/.*)?$`)
)

type hackerNewsArgs struct {
	Kind   string `json:"kind"`
	Site   string `json:"site"`
	Query  string `json:"query"`
	Type   string `json:"type"`
	Sort   string `json:"sort"`
	Days   int    `json:"days"`
	Page   int    `json:"page"`
	ID     string `json:"id"`
	Offset int    `json:"offset"`
}

func init() {
	for _, site := range []string{"hn", "lobsters"} {
		for _, kind := range []string{"search", "front_page", "item"} {
			metrics.InitializeHackerNews(site, kind)
		}
	}
}

func handleHackerNewsToolCall(ctx context.Context, arguments string) (string, error) {
	var args hackerNewsArgs

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received Hacker News tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse Hacker News tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	site := strings.ToLower(strings.TrimSpace(args.Site))
	if site == "" {
		site = "hn"
	}
	if site != "hn" && site != "lobsters" {
		return "", fmt.Errorf("unknown site %q: use hn or lobsters", args.Site)
	}
	partBytes := 4096
	if chatConfig, ok := ctx.Value("chat_config").(db.ChatConfig); ok {
		partBytes = chatConfig.WebPartBytes
	}

	var result string
	var err error
	switch kind := strings.ToLower(strings.TrimSpace(args.Kind)); {
	case kind == "search" && site == "lobsters":
		return "Lobsters can't be searched here: search Hacker News, or search the web for site:lobste.rs.", nil
	case kind == "search":
		result, err = hnSearch(ctx, args)
	case kind == "front_page" && site == "lobsters":
		result, err = lobstersFrontPage(ctx)
	case kind == "front_page":
		result, err = hnFrontPage(ctx)
	case kind == "item" && site == "lobsters":
		result, err = lobstersItem(ctx, args.ID, args.Offset, partBytes)
	case kind == "item":
		result, err = hnItem(ctx, args.ID, args.Offset, partBytes)
	default:
		return "", fmt.Errorf("unknown kind %q: use search, front_page or item", args.Kind)
	}
	metrics.RecordHackerNews(site, strings.ToLower(strings.TrimSpace(args.Kind)), err == nil)
	return result, err
}

// hnHit is a story or comment as Hacker News's search finds it
type hnHit struct {
	ObjectID    string `json:"objectID"`
	Title       string `json:"title"`
	URL         string `json:"url"`
	Author      string `json:"author"`
	Points      int    `json:"points"`
	NumComments int    `json:"num_comments"`
	CreatedAtI  int64  `json:"created_at_i"`
	CommentText string `json:"comment_text"`
	StoryID     int    `json:"story_id"`
	StoryTitle  string `json:"story_title"`
}

// writeStory writes a story as a list shows it: its title and figures, its discussion and its page
func writeStory(sb *strings.Builder, n int, title, discussion, link, author string, points, comments int, at time.Time) {
	fmt.Fprintf(sb, "\n%d. %s\n   %d points, %s, by %s, %s\n   Discussion: %s\n", n, cutLine(title, maxStoryTitle), points,
		countOf(comments, "comment", "comments"), author, at.In(botLocation()).Format("2006-01-02"), discussion)
	if link != "" {
		fmt.Fprintf(sb, "   Link: %s\n", link)
	}
}

// hnSearch searches Hacker News's stories or comments
func hnSearch(ctx context.Context, args hackerNewsArgs) (string, error) {
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", errors.New("query is required for search")
	}
	tag := "story"
	if args.Type == "comments" {
		tag = "comment"
	}
	endpoint := "search"
	if args.Sort == "date" {
		endpoint = "search_by_date"
	}
	page := max(args.Page, 1)
	params := url.Values{"query": {query}, "tags": {tag}, "hitsPerPage": {strconv.Itoa(hnPageSize)},
		"page": {strconv.Itoa(page - 1)}}
	if endpoint == "search_by_date" {
		// Newest first, a near miss would outrank the real matches: "starlark" would find Starlink
		params.Set("typoTolerance", "false")
	}
	if args.Days > 0 {
		params.Set("numericFilters", fmt.Sprintf("created_at_i>%d", time.Now().Add(-time.Duration(args.Days)*24*time.Hour).Unix()))
	}
	var results struct {
		Hits    []hnHit `json:"hits"`
		NbHits  int     `json:"nbHits"`
		NbPages int     `json:"nbPages"`
	}
	if err := getJSON(ctx, hnSearchAPI+endpoint+"?"+params.Encode(), fetchOptions{MaxBytes: maxHNBytes}, &results); err != nil {
		return "", fmt.Errorf("failed to search Hacker News: %w", err)
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "Hacker News %s matching %q: %d, page %d of %d\n", map[string]string{"story": "stories", "comment": "comments"}[tag],
		query, results.NbHits, page, max(results.NbPages, 1))
	if len(results.Hits) == 0 {
		sb.WriteString("\nNothing found.")
		return sb.String(), nil
	}
	for i, hit := range results.Hits {
		n := (page-1)*hnPageSize + i + 1
		at := time.Unix(hit.CreatedAtI, 0)
		if tag == "story" {
			writeStory(&sb, n, hit.Title, hnDiscussion+hit.ObjectID, hit.URL, hit.Author, hit.Points, hit.NumComments, at)
			continue
		}
		fmt.Fprintf(&sb, "\n%d. %s on %q, %s\n   %s\n   %s\n", n, hit.Author, cutLine(hit.StoryTitle, 100),
			at.In(botLocation()).Format("2006-01-02"), cutLine(htmlText(hit.CommentText), maxHNSnippet), hnDiscussion+hit.ObjectID)
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// hnFrontPage lists the stories on Hacker News's front page
func hnFrontPage(ctx context.Context) (string, error) {
	var results struct {
		Hits []hnHit `json:"hits"`
	}
	params := url.Values{"tags": {"front_page"}, "hitsPerPage": {strconv.Itoa(maxFrontPage)}}
	if err := getJSON(ctx, hnSearchAPI+"search?"+params.Encode(), fetchOptions{MaxBytes: maxHNBytes}, &results); err != nil {
		return "", fmt.Errorf("failed to read Hacker News's front page: %w", err)
	}
	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\nHacker News's front page now\n")
	for i, hit := range results.Hits[:min(len(results.Hits), maxFrontPage)] {
		writeStory(&sb, i+1, hit.Title, hnDiscussion+hit.ObjectID, hit.URL, hit.Author, hit.Points, hit.NumComments,
			time.Unix(hit.CreatedAtI, 0))
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// hnNode is a story or comment as Hacker News's item API gives it, with its replies
type hnNode struct {
	ID        int       `json:"id"`
	Type      string    `json:"type"`
	Title     string    `json:"title"`
	URL       string    `json:"url"`
	Author    string    `json:"author"`
	Points    *int      `json:"points"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"created_at"`
	Children  []hnNode  `json:"children"`
}

// hnItem gives a story, or a comment, with its whole discussion, in parts
func hnItem(ctx context.Context, id string, offset, partBytes int) (string, error) {
	m := hnItemID.FindStringSubmatch(strings.TrimSpace(id))
	if m == nil {
		return "", fmt.Errorf("id %q isn't a Hacker News item's ID or discussion URL", id)
	}
	return longText(ctx, "hn "+m[1], offset, partBytes, func() (string, error) {
		var item hnNode
		err := getJSON(ctx, hnSearchAPI+"items/"+m[1], fetchOptions{MaxBytes: maxHNBytes}, &item)
		switch {
		case statusCode(err) == http.StatusNotFound:
			return fmt.Sprintf("Hacker News has no item %s.", m[1]), nil
		case err != nil:
			return "", fmt.Errorf("failed to read the item from Hacker News: %w", err)
		}
		var sb strings.Builder
		title := item.Title
		if title == "" {
			title = "A " + item.Type + " by " + item.Author
		}
		fmt.Fprintf(&sb, "## %s\n", title)
		if item.Points != nil {
			fmt.Fprintf(&sb, "%d points, ", *item.Points)
		}
		fmt.Fprintf(&sb, "by %s, %s\nDiscussion: %s%d\n", item.Author, item.CreatedAt.In(botLocation()).Format("2006-01-02 15:04"),
			hnDiscussion, item.ID)
		if item.URL != "" {
			fmt.Fprintf(&sb, "Link: %s\n", item.URL)
		}
		if text := htmlText(item.Text); text != "" {
			sb.WriteString("\n" + text + "\n")
		}
		comments := countHN(item.Children)
		fmt.Fprintf(&sb, "\n### %s\n", countOf(comments, "comment", "comments"))
		writeHNThread(&sb, item.Children, 0)
		return strings.TrimSuffix(sb.String(), "\n"), nil
	})
}

// countHN counts the comments in a thread
func countHN(nodes []hnNode) int {
	n := 0
	for _, node := range nodes {
		if node.Author != "" {
			n++
		}
		n += countHN(node.Children)
	}
	return n
}

// writeHNThread writes a thread of comments, each reply indented under the comment it answers. A deleted comment's
// replies are kept.
func writeHNThread(sb *strings.Builder, nodes []hnNode, depth int) {
	for _, node := range nodes {
		if node.Author != "" {
			writeComment(sb, depth, node.Author, node.CreatedAt, htmlText(node.Text))
		}
		writeHNThread(sb, node.Children, depth+1)
	}
}

// writeComment writes one comment of a thread, indented by its depth
func writeComment(sb *strings.Builder, depth int, author string, at time.Time, text string) {
	indent := strings.Repeat("  ", min(depth, 8))
	fmt.Fprintf(sb, "\n%s%s, %s:\n", indent, author, at.In(botLocation()).Format("2006-01-02 15:04"))
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			sb.WriteString(indent + line + "\n")
		}
	}
}

// htmlTags and htmlLinks are what Hacker News's text has of HTML
var (
	htmlLinks     = regexp.MustCompile(`(?is)<a\s[^>]*href="([^"]*)"[^>]*>.*?</a>`)
	htmlBreaks    = regexp.MustCompile(`(?i)<p>|<br\s*/?>`)
	htmlTagsOther = regexp.MustCompile(`<[^>]*>`)
)

// htmlText turns a comment's HTML into text: paragraphs as lines, links as their addresses
func htmlText(s string) string {
	s = htmlLinks.ReplaceAllString(s, "$1")
	s = htmlBreaks.ReplaceAllString(s, "\n")
	s = htmlTagsOther.ReplaceAllString(s, "")
	return strings.TrimSpace(html.UnescapeString(s))
}

// lobstersStory is a story as Lobsters gives one
type lobstersStory struct {
	ShortID         string    `json:"short_id"`
	Title           string    `json:"title"`
	URL             string    `json:"url"`
	Score           int       `json:"score"`
	CommentCount    int       `json:"comment_count"`
	CreatedAt       time.Time `json:"created_at"`
	SubmitterUser   string    `json:"submitter_user"`
	Tags            []string  `json:"tags"`
	CommentsURL     string    `json:"comments_url"`
	DescriptionText string    `json:"description_plain"`
	Comments        []struct {
		CommentPlain   string    `json:"comment_plain"`
		Depth          int       `json:"depth"`
		CommentingUser string    `json:"commenting_user"`
		CreatedAt      time.Time `json:"created_at"`
	} `json:"comments"`
}

// lobstersFrontPage lists the stories on Lobsters's front page
func lobstersFrontPage(ctx context.Context) (string, error) {
	var stories []lobstersStory
	if err := getJSON(ctx, lobsters+"hottest.json", fetchOptions{MaxBytes: maxHNBytes}, &stories); err != nil {
		return "", fmt.Errorf("failed to read Lobsters's front page: %w", err)
	}
	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\nLobsters's front page now\n")
	for i, s := range stories[:min(len(stories), maxFrontPage)] {
		title := s.Title
		if len(s.Tags) > 0 {
			title += " [" + strings.Join(s.Tags, ", ") + "]"
		}
		writeStory(&sb, i+1, title, s.CommentsURL, s.URL, s.SubmitterUser, s.Score, s.CommentCount, s.CreatedAt)
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// lobstersItem gives a Lobsters story with its whole discussion, in parts
func lobstersItem(ctx context.Context, id string, offset, partBytes int) (string, error) {
	m := lobstersID.FindStringSubmatch(strings.TrimSpace(id))
	if m == nil {
		return "", fmt.Errorf("id %q isn't a Lobsters story's ID or discussion URL", id)
	}
	return longText(ctx, "lobsters "+m[1], offset, partBytes, func() (string, error) {
		var story lobstersStory
		err := getJSON(ctx, lobsters+"s/"+m[1]+".json", fetchOptions{MaxBytes: maxHNBytes}, &story)
		switch {
		case statusCode(err) == http.StatusNotFound:
			return fmt.Sprintf("Lobsters has no story %s.", m[1]), nil
		case err != nil:
			return "", fmt.Errorf("failed to read the story from Lobsters: %w", err)
		}
		var sb strings.Builder
		fmt.Fprintf(&sb, "## %s\n%d points, by %s, %s", story.Title, story.Score, story.SubmitterUser,
			story.CreatedAt.In(botLocation()).Format("2006-01-02 15:04"))
		if len(story.Tags) > 0 {
			fmt.Fprintf(&sb, ", tagged %s", strings.Join(story.Tags, ", "))
		}
		fmt.Fprintf(&sb, "\nDiscussion: %s\n", story.CommentsURL)
		if story.URL != "" {
			fmt.Fprintf(&sb, "Link: %s\n", story.URL)
		}
		if text := strings.TrimSpace(story.DescriptionText); text != "" {
			sb.WriteString("\n" + text + "\n")
		}
		fmt.Fprintf(&sb, "\n### %s\n", countOf(len(story.Comments), "comment", "comments"))
		for _, c := range story.Comments {
			writeComment(&sb, c.Depth, c.CommentingUser, c.CreatedAt, c.CommentPlain)
		}
		return strings.TrimSuffix(sb.String(), "\n"), nil
	})
}
