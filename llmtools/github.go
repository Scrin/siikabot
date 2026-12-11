package llmtools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/db"
	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/metrics"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog/log"
)

// The actions of the GitHub tool
const (
	gitHubActionRepo     = "repo"
	gitHubActionIssue    = "issue"
	gitHubActionSearch   = "search"
	gitHubActionReleases = "releases"
	gitHubActionFile     = "file"
	gitHubActionCommits  = "commits"
	gitHubActionPRFiles  = "pr_files"
	gitHubActionChecks   = "checks"
)

var gitHubActions = []string{gitHubActionRepo, gitHubActionIssue, gitHubActionSearch, gitHubActionReleases,
	gitHubActionFile, gitHubActionCommits, gitHubActionPRFiles, gitHubActionChecks}

// GitHubToolDefinition reads public GitHub: repositories, issues and pull requests, releases, files and commits,
// and searches it. Everything on GitHub is written by its users, so its results are untrusted.
var GitHubToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "github",
		Description: "Read public GitHub, and search it. Actions: " +
			"repo: a repository's details and latest release. " +
			"issue: an issue or pull request, with its description and every comment. " +
			"search: issues and pull requests, code, or repositories, in GitHub's search syntax, 10 results a page. " +
			"releases: the latest releases, or with tag, that release's notes. " +
			"file: a file with line numbers, 200 lines at a time, or a directory's entries. " +
			"commits: recent commits, or with sha, one commit's message and changed files. " +
			"pr_files: a pull request's changed files, or with path, that file's diff. " +
			"checks: the CI checks and statuses of a pull request (number), or of a branch, tag or commit (ref). " +
			"A long result comes in parts: the end of each part says which offset to call again with.",
		Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"action": {"type": "string", "enum": ["repo", "issue", "search", "releases", "file", "commits", "pr_files", "checks"]},
					"repo": {"type": "string", "description": "owner/name, such as golang/go. Every action but search"},
					"number": {"type": "integer", "description": "issue, pr_files and checks: the issue's or pull request's number"},
					"query": {"type": "string", "description": "search: the query, with qualifiers such as repo:owner/name, is:open or language:go"},
					"type": {"type": "string", "enum": ["issues", "code", "repositories"], "description": "search: what to search (default issues, which includes pull requests)"},
					"sort": {"type": "string", "enum": ["updated", "created", "comments", "stars"], "description": "search: the order, best match when left out. comments is for issues, stars for repositories"},
					"page": {"type": "integer", "description": "search: the page of results (default 1)"},
					"tag": {"type": "string", "description": "releases: a release's tag, for its notes"},
					"path": {"type": "string", "description": "file: the file or directory, from the repository's root. commits: only commits touching it. pr_files: the file to show the diff of"},
					"ref": {"type": "string", "description": "file, commits and checks: a branch, tag or commit (default: the default branch)"},
					"sha": {"type": "string", "description": "commits: one commit, by its sha"},
					"start_line": {"type": "integer", "description": "file: the first line to show (default 1)"},
					"end_line": {"type": "integer", "description": "file: the last line to show"},
					"offset": {"type": "integer", "description": "Where to read a long result on from, as its previous part says"}
				},
				"required": ["action"]
			}`),
	},
	Handler:          handleGitHubToolCall,
	ValidityDuration: 10 * time.Minute,
}

func init() {
	for _, action := range gitHubActions {
		metrics.InitializeGitHubAction(action)
	}
}

const (
	// gitHubAPI is where GitHub's REST API is
	gitHubAPI = "https://api.github.com"
	// gitHubAPIVersion is the version of the API the tool is written for
	gitHubAPIVersion = "2026-03-10"
	// maxGitHubResponseBytes is the most read of one answer. A page of 100 comments can be large.
	maxGitHubResponseBytes = 8 << 20
	// maxGitHubCommentPages is how many pages of 100 comments an issue is read to
	maxGitHubCommentPages = 10
	// gitHubSearchPageSize is how many results a page of search results has. GitHub gives at most the first 1000.
	gitHubSearchPageSize = 10
	// maxGitHubListed is how many releases, commits or directory entries a list shows
	maxGitHubListed = 20
	// gitHubTextTTL is how long a long text is kept, so its later parts are read from the same text without
	// asking GitHub again
	gitHubTextTTL = 5 * time.Minute
	// maxGitHubTexts is how many long texts are kept
	maxGitHubTexts = 20
)

// gitHubRepoName is what a repository's owner/name looks like
var gitHubRepoName = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// gitHubArgs are the tool's arguments
type gitHubArgs struct {
	Action    string `json:"action"`
	Repo      string `json:"repo"`
	Number    int    `json:"number"`
	Query     string `json:"query"`
	Type      string `json:"type"`
	Sort      string `json:"sort"`
	Page      int    `json:"page"`
	Tag       string `json:"tag"`
	Path      string `json:"path"`
	Ref       string `json:"ref"`
	SHA       string `json:"sha"`
	StartLine int    `json:"start_line"`
	EndLine   int    `json:"end_line"`
	Offset    int    `json:"offset"`
}

func handleGitHubToolCall(ctx context.Context, arguments string) (string, error) {
	var args gitHubArgs

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received GitHub tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	// Long texts come in parts of the size the turn runs with
	chatConfig, ok := ctx.Value("chat_config").(db.ChatConfig)
	if !ok {
		return "", errors.New("chat configuration not found in context")
	}

	action := strings.ToLower(strings.TrimSpace(args.Action))
	if !slices.Contains(gitHubActions, action) {
		return "", fmt.Errorf("unknown action %q: use one of %s", args.Action, strings.Join(gitHubActions, ", "))
	}
	args.Repo = strings.Trim(strings.TrimSpace(args.Repo), "/")
	if action != gitHubActionSearch && !gitHubRepoName.MatchString(args.Repo) {
		return "", fmt.Errorf("repo must be owner/name, such as golang/go, not %q", args.Repo)
	}

	var result string
	var err error
	switch action {
	case gitHubActionRepo:
		result, err = gitHubRepo(ctx, args.Repo)
	case gitHubActionIssue:
		result, err = gitHubIssue(ctx, args.Repo, args.Number, args.Offset, chatConfig.WebPartBytes)
	case gitHubActionSearch:
		result, err = gitHubSearch(ctx, args)
	case gitHubActionReleases:
		result, err = gitHubReleases(ctx, args.Repo, args.Tag, args.Offset, chatConfig.WebPartBytes)
	case gitHubActionFile:
		result, err = gitHubFile(ctx, args.Repo, args.Path, args.Ref, args.StartLine, args.EndLine)
	case gitHubActionPRFiles:
		result, err = gitHubPRFiles(ctx, args.Repo, args.Number, args.Path, args.Offset, chatConfig.WebPartBytes)
	case gitHubActionChecks:
		result, err = gitHubChecks(ctx, args.Repo, args.Number, args.Ref)
	case gitHubActionCommits:
		result, err = gitHubCommits(ctx, args, chatConfig.WebPartBytes)
	}
	if err != nil {
		result, err = gitHubMiss(err)
	}
	metrics.RecordGitHubAction(action, err == nil)
	return result, err
}

// gitHubGet asks GitHub's API for a path and decodes its JSON into v
func gitHubGet(ctx context.Context, path string, query url.Values, accept string, v any) error {
	u := gitHubAPI + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	if accept == "" {
		accept = "application/vnd.github+json"
	}
	header := http.Header{"Accept": {accept}, "X-GitHub-Api-Version": {gitHubAPIVersion}}
	if config.GitHubToken != "" {
		header.Set("Authorization", "Bearer "+config.GitHubToken)
	}
	resp, err := fetch(ctx, u, fetchOptions{Header: header, MaxBytes: maxGitHubResponseBytes})
	if err != nil {
		return err
	}
	if err := json.Unmarshal(resp.Body, v); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("path", path).Msg("Failed to parse GitHub's answer")
		return fmt.Errorf("failed to parse GitHub's answer for %s: %w", path, err)
	}
	return nil
}

// gitHubMiss turns the answers a question can cause into explanations for the model: something that doesn't
// exist or isn't public, a search GitHub can't run, and the rate limit. Any other error stays an error.
func gitHubMiss(err error) (string, error) {
	var status *statusError
	if !errors.As(err, &status) {
		return "", err
	}
	switch {
	case status.Code == http.StatusNotFound:
		return "GitHub has nothing there. The bot reads public repositories only, so a private one looks missing " +
			"too. Check the repository's name, the number or the path, or find it with search.", nil
	case status.Code == http.StatusTooManyRequests ||
		(status.Code == http.StatusForbidden && (status.Header.Get("X-Ratelimit-Remaining") == "0" || status.Header.Get("Retry-After") != "")):
		return "GitHub is limiting how often the bot may ask" + gitHubResetTime(status.Header) + ". Don't retry " +
			"before then; answer from what you have, and say that GitHub couldn't be asked.", nil
	case status.Code == http.StatusUnprocessableEntity || status.Code == http.StatusConflict:
		// GitHub explains what it couldn't do, often repeating the query, which the room may have written
		return fmt.Sprintf("GitHub couldn't do that (HTTP %d).\n%s\n%s", status.Code, webfetch.UntrustedLabel,
			gitHubErrorMessage(status.Excerpt)), nil
	case status.Code == http.StatusUnavailableForLegalReasons:
		return "GitHub has blocked this for legal reasons.", nil
	}
	return "", err
}

// gitHubResetTime says when GitHub's rate limit resets, from an answer's headers, as " until 15:04 MST"
func gitHubResetTime(header http.Header) string {
	if seconds, err := strconv.Atoi(header.Get("Retry-After")); err == nil {
		return " for " + countOf(seconds, "second", "seconds")
	}
	if reset, err := strconv.ParseInt(header.Get("X-Ratelimit-Reset"), 10, 64); err == nil {
		return " until " + time.Unix(reset, 0).In(botLocation()).Format("15:04 MST")
	}
	return ""
}

// gitHubErrorMessage is the message of one of GitHub's error answers
func gitHubErrorMessage(body string) string {
	var parsed struct {
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil || parsed.Message == "" {
		return body
	}
	messages := []string{parsed.Message}
	for _, e := range parsed.Errors {
		if e.Message != "" {
			messages = append(messages, e.Message)
		}
	}
	return strings.Join(messages, ": ")
}

// gitHubTime shows a time from GitHub in the bot's time zone
func gitHubTime(t time.Time) string {
	return t.In(botLocation()).Format("2006-01-02 15:04 MST")
}

// gitHubDate shows a day from GitHub in the bot's time zone
func gitHubDate(t time.Time) string {
	return t.In(botLocation()).Format("2006-01-02")
}

// gitHubUser is a user as GitHub gives one
type gitHubUser struct {
	Login string `json:"login"`
}

// gitHubTexts keeps the long texts read lately, so a later part of one is cut from the same text
var gitHubTexts = struct {
	sync.Mutex
	texts map[string]gitHubText
}{texts: map[string]gitHubText{}}

type gitHubText struct {
	text    string
	expires time.Time
}

// gitHubLongText gives a part of a long text, reading the text with read unless it was read lately
func gitHubLongText(ctx context.Context, key string, offset, partBytes int, read func() (string, error)) (string, error) {
	now := time.Now()
	gitHubTexts.Lock()
	cached, found := gitHubTexts.texts[key]
	gitHubTexts.Unlock()
	text := cached.text
	if !found || now.After(cached.expires) {
		var err error
		if text, err = read(); err != nil {
			return "", err
		}
		gitHubTexts.Lock()
		for k, t := range gitHubTexts.texts {
			if now.After(t.expires) {
				delete(gitHubTexts.texts, k)
			}
		}
		if len(gitHubTexts.texts) >= maxGitHubTexts {
			// The one closest to expiring goes
			oldest := ""
			for k, t := range gitHubTexts.texts {
				if oldest == "" || t.expires.Before(gitHubTexts.texts[oldest].expires) {
					oldest = k
				}
			}
			delete(gitHubTexts.texts, oldest)
		}
		gitHubTexts.texts[key] = gitHubText{text: text, expires: now.Add(gitHubTextTTL)}
		gitHubTexts.Unlock()
	} else {
		log.Debug().Ctx(ctx).Str("key", key).Msg("Using a GitHub text read lately")
	}
	return webfetch.UntrustedLabel + "\n\n" + webfetch.Part(text, offset, partBytes), nil
}

// gitHubRepo gives a repository's details and its latest release
func gitHubRepo(ctx context.Context, repo string) (string, error) {
	var r struct {
		FullName    string    `json:"full_name"`
		Description string    `json:"description"`
		HTMLURL     string    `json:"html_url"`
		Homepage    string    `json:"homepage"`
		Language    string    `json:"language"`
		Stars       int       `json:"stargazers_count"`
		Forks       int       `json:"forks_count"`
		OpenIssues  int       `json:"open_issues_count"`
		Branch      string    `json:"default_branch"`
		PushedAt    time.Time `json:"pushed_at"`
		CreatedAt   time.Time `json:"created_at"`
		Archived    bool      `json:"archived"`
		Topics      []string  `json:"topics"`
		License     *struct {
			SPDXID string `json:"spdx_id"`
			Name   string `json:"name"`
		} `json:"license"`
		Parent *struct {
			FullName string `json:"full_name"`
		} `json:"parent"`
	}
	if err := gitHubGet(ctx, "/repos/"+repo, nil, "", &r); err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "## %s\n", r.FullName)
	if r.Description != "" {
		sb.WriteString(r.Description + "\n")
	}
	fmt.Fprintf(&sb, "\nURL: %s\n", r.HTMLURL)
	if r.Homepage != "" {
		fmt.Fprintf(&sb, "Homepage: %s\n", r.Homepage)
	}
	var facts []string
	if r.Language != "" {
		facts = append(facts, "Language: "+r.Language)
	}
	if r.License != nil {
		license := r.License.SPDXID
		if license == "" || license == "NOASSERTION" {
			license = r.License.Name
		}
		facts = append(facts, "License: "+license)
	}
	facts = append(facts, fmt.Sprintf("Stars: %d", r.Stars), fmt.Sprintf("Forks: %d", r.Forks),
		fmt.Sprintf("Open issues and pull requests: %d", r.OpenIssues))
	sb.WriteString(strings.Join(facts, " | ") + "\n")
	fmt.Fprintf(&sb, "Default branch: %s | Last push: %s | Created: %s\n", r.Branch, gitHubDate(r.PushedAt), gitHubDate(r.CreatedAt))
	if r.Archived {
		sb.WriteString("Archived: read-only, no longer maintained here\n")
	}
	if r.Parent != nil {
		fmt.Fprintf(&sb, "Fork of %s\n", r.Parent.FullName)
	}
	if len(r.Topics) > 0 {
		fmt.Fprintf(&sb, "Topics: %s\n", strings.Join(r.Topics, ", "))
	}

	var release struct {
		TagName     string    `json:"tag_name"`
		Name        string    `json:"name"`
		PublishedAt time.Time `json:"published_at"`
		HTMLURL     string    `json:"html_url"`
	}
	switch err := gitHubGet(ctx, "/repos/"+repo+"/releases/latest", nil, "", &release); {
	case statusCode(err) == http.StatusNotFound:
		sb.WriteString("Latest release: none\n")
	case err != nil:
		log.Warn().Ctx(ctx).Err(err).Str("repo", repo).Msg("Failed to get a repository's latest release")
	default:
		fmt.Fprintf(&sb, "Latest release: %s", release.TagName)
		if release.Name != "" && release.Name != release.TagName {
			fmt.Fprintf(&sb, " (%s)", release.Name)
		}
		fmt.Fprintf(&sb, ", %s, %s\n", gitHubDate(release.PublishedAt), release.HTMLURL)
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// gitHubIssue gives an issue or pull request with its description and every comment, in parts
func gitHubIssue(ctx context.Context, repo string, number, offset, partBytes int) (string, error) {
	if number <= 0 {
		return "", errors.New("number is required for issue: the issue's or pull request's number")
	}
	key := fmt.Sprintf("issue %s#%d", repo, number)
	return gitHubLongText(ctx, key, offset, partBytes, func() (string, error) {
		return readGitHubIssue(ctx, repo, number)
	})
}

// readGitHubIssue reads an issue or pull request, with its comments, into one text
func readGitHubIssue(ctx context.Context, repo string, number int) (string, error) {
	var issue struct {
		Number      int        `json:"number"`
		Title       string     `json:"title"`
		State       string     `json:"state"`
		StateReason string     `json:"state_reason"`
		HTMLURL     string     `json:"html_url"`
		Body        string     `json:"body"`
		User        gitHubUser `json:"user"`
		CreatedAt   time.Time  `json:"created_at"`
		UpdatedAt   time.Time  `json:"updated_at"`
		ClosedAt    *time.Time `json:"closed_at"`
		Comments    int        `json:"comments"`
		Locked      bool       `json:"locked"`
		Labels      []struct {
			Name string `json:"name"`
		} `json:"labels"`
		Assignees []gitHubUser `json:"assignees"`
		Milestone *struct {
			Title string `json:"title"`
		} `json:"milestone"`
		PullRequest *struct{} `json:"pull_request"`
	}
	path := fmt.Sprintf("/repos/%s/issues/%d", repo, number)
	if err := gitHubGet(ctx, path, nil, "", &issue); err != nil {
		return "", err
	}

	var sb strings.Builder
	kind := "Issue"
	if issue.PullRequest != nil {
		kind = "Pull request"
	}
	fmt.Fprintf(&sb, "## %s %s#%d: %s\n", kind, repo, issue.Number, issue.Title)
	state := issue.State
	if issue.StateReason != "" && issue.State == "closed" {
		state += " (" + strings.ReplaceAll(issue.StateReason, "_", " ") + ")"
	}
	if issue.PullRequest != nil {
		var pull struct {
			Draft          bool        `json:"draft"`
			Merged         bool        `json:"merged"`
			MergedAt       *time.Time  `json:"merged_at"`
			MergedBy       *gitHubUser `json:"merged_by"`
			Additions      int         `json:"additions"`
			Deletions      int         `json:"deletions"`
			ChangedFiles   int         `json:"changed_files"`
			Commits        int         `json:"commits"`
			ReviewComments int         `json:"review_comments"`
			Base           struct {
				Label string `json:"label"`
			} `json:"base"`
			Head struct {
				Label string `json:"label"`
			} `json:"head"`
		}
		if err := gitHubGet(ctx, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), nil, "", &pull); err != nil {
			return "", err
		}
		switch {
		case pull.Merged && pull.MergedAt != nil:
			state = "merged on " + gitHubTime(*pull.MergedAt)
			if pull.MergedBy != nil {
				state += " by " + pull.MergedBy.Login
			}
		case pull.Draft:
			state += ", draft"
		}
		fmt.Fprintf(&sb, "State: %s\n", state)
		fmt.Fprintf(&sb, "Branches: %s ← %s | %s, +%d −%d in %s | %s on the code, which aren't shown\n",
			pull.Base.Label, pull.Head.Label, countOf(pull.Commits, "commit", "commits"), pull.Additions, pull.Deletions,
			countOf(pull.ChangedFiles, "file", "files"), countOf(pull.ReviewComments, "review comment", "review comments"))
	} else {
		fmt.Fprintf(&sb, "State: %s\n", state)
	}
	fmt.Fprintf(&sb, "Opened by %s on %s | Updated %s", issue.User.Login, gitHubTime(issue.CreatedAt), gitHubTime(issue.UpdatedAt))
	if issue.ClosedAt != nil {
		fmt.Fprintf(&sb, " | Closed %s", gitHubTime(*issue.ClosedAt))
	}
	sb.WriteString("\n")
	var facts []string
	if len(issue.Labels) > 0 {
		var labels []string
		for _, label := range issue.Labels {
			labels = append(labels, label.Name)
		}
		facts = append(facts, "Labels: "+strings.Join(labels, ", "))
	}
	if len(issue.Assignees) > 0 {
		var assignees []string
		for _, assignee := range issue.Assignees {
			assignees = append(assignees, assignee.Login)
		}
		facts = append(facts, "Assignees: "+strings.Join(assignees, ", "))
	}
	if issue.Milestone != nil {
		facts = append(facts, "Milestone: "+issue.Milestone.Title)
	}
	if issue.Locked {
		facts = append(facts, "Locked")
	}
	if len(facts) > 0 {
		sb.WriteString(strings.Join(facts, " | ") + "\n")
	}
	fmt.Fprintf(&sb, "URL: %s\n\n### Description\n", issue.HTMLURL)
	if strings.TrimSpace(issue.Body) == "" {
		sb.WriteString("(none)\n")
	} else {
		sb.WriteString(strings.TrimSpace(issue.Body) + "\n")
	}

	if issue.Comments == 0 {
		sb.WriteString("\n### Comments\nNone.")
		return sb.String(), nil
	}
	var comments []struct {
		User      gitHubUser `json:"user"`
		CreatedAt time.Time  `json:"created_at"`
		Body      string     `json:"body"`
	}
	for page := 1; page <= maxGitHubCommentPages; page++ {
		var batch []struct {
			User      gitHubUser `json:"user"`
			CreatedAt time.Time  `json:"created_at"`
			Body      string     `json:"body"`
		}
		query := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
		if err := gitHubGet(ctx, path+"/comments", query, "", &batch); err != nil {
			return "", err
		}
		comments = append(comments, batch...)
		if len(batch) < 100 {
			break
		}
	}
	fmt.Fprintf(&sb, "\n### Comments (%d)\n", issue.Comments)
	if issue.Comments > len(comments) {
		fmt.Fprintf(&sb, "Only the first %d are shown here; the rest are on the issue's page.\n", len(comments))
	}
	for i, comment := range comments {
		fmt.Fprintf(&sb, "\n#### %d. %s on %s\n%s\n", i+1, comment.User.Login, gitHubTime(comment.CreatedAt),
			strings.TrimSpace(comment.Body))
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// gitHubSearch searches issues and pull requests, code, or repositories
func gitHubSearch(ctx context.Context, args gitHubArgs) (string, error) {
	query := strings.TrimSpace(args.Query)
	if query == "" {
		return "", errors.New("query is required for search")
	}
	kind := strings.ToLower(strings.TrimSpace(args.Type))
	if kind == "" {
		kind = "issues"
	}
	sorts := map[string][]string{"issues": {"updated", "created", "comments"}, "code": nil, "repositories": {"updated", "stars"}}
	allowed, ok := sorts[kind]
	if !ok {
		return "", fmt.Errorf("unknown search type %q: use issues, code or repositories", args.Type)
	}
	page := max(args.Page, 1)
	if page*gitHubSearchPageSize > 1000 {
		return "GitHub gives only the first 1000 results of a search. Narrow the query instead of reading further.", nil
	}
	params := url.Values{"q": {query}, "per_page": {strconv.Itoa(gitHubSearchPageSize)}, "page": {strconv.Itoa(page)}}
	order := "best match"
	sortNote := ""
	if s := strings.ToLower(strings.TrimSpace(args.Sort)); s != "" {
		if slices.Contains(allowed, s) {
			params.Set("sort", s)
			params.Set("order", "desc")
			order = "most " + s
			if s == "updated" || s == "created" {
				order = "most recently " + s
			}
		} else {
			sortNote = fmt.Sprintf(" (sorting by %s doesn't apply to %s, so the order is best match)", s, kind)
		}
	}

	accept := ""
	if kind == "code" {
		accept = "application/vnd.github.text-match+json"
	}
	var results struct {
		TotalCount        int               `json:"total_count"`
		IncompleteResults bool              `json:"incomplete_results"`
		Items             []json.RawMessage `json:"items"`
	}
	if err := gitHubGet(ctx, "/search/"+kind, params, accept, &results); err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	pages := (min(results.TotalCount, 1000) + gitHubSearchPageSize - 1) / gitHubSearchPageSize
	fmt.Fprintf(&sb, "GitHub search of %s for: %s\n%s, page %d of %d, by %s%s\n", kind, query,
		countOf(results.TotalCount, "result", "results"), page, max(pages, 1), order, sortNote)
	if results.IncompleteResults {
		sb.WriteString("GitHub stopped searching before it had looked everywhere, so there may be more.\n")
	}
	if len(results.Items) == 0 {
		sb.WriteString("\nNothing found.")
		return sb.String(), nil
	}
	for i, raw := range results.Items {
		n := (page-1)*gitHubSearchPageSize + i + 1
		sb.WriteString("\n")
		switch kind {
		case "issues":
			var item struct {
				Number        int        `json:"number"`
				Title         string     `json:"title"`
				State         string     `json:"state"`
				HTMLURL       string     `json:"html_url"`
				User          gitHubUser `json:"user"`
				UpdatedAt     time.Time  `json:"updated_at"`
				Comments      int        `json:"comments"`
				RepositoryURL string     `json:"repository_url"`
				PullRequest   *struct{}  `json:"pull_request"`
			}
			_ = json.Unmarshal(raw, &item)
			kindName := "issue"
			if item.PullRequest != nil {
				kindName = "pull request"
			}
			fmt.Fprintf(&sb, "%d. %s#%d [%s, %s] %s\n   by %s, updated %s, %s: %s\n", n,
				strings.TrimPrefix(item.RepositoryURL, gitHubAPI+"/repos/"), item.Number, kindName, item.State, item.Title,
				item.User.Login, gitHubDate(item.UpdatedAt), countOf(item.Comments, "comment", "comments"), item.HTMLURL)
		case "code":
			var item struct {
				Path       string `json:"path"`
				HTMLURL    string `json:"html_url"`
				Repository struct {
					FullName string `json:"full_name"`
				} `json:"repository"`
				TextMatches []struct {
					Fragment string `json:"fragment"`
				} `json:"text_matches"`
			}
			_ = json.Unmarshal(raw, &item)
			fmt.Fprintf(&sb, "%d. %s: %s\n   %s\n", n, item.Repository.FullName, item.Path, item.HTMLURL)
			if len(item.TextMatches) > 0 {
				fragment := strings.Join(strings.Fields(item.TextMatches[0].Fragment), " ")
				fmt.Fprintf(&sb, "   …%s…\n", cutLine(fragment, 200))
			}
		case "repositories":
			var item struct {
				FullName    string    `json:"full_name"`
				Description string    `json:"description"`
				HTMLURL     string    `json:"html_url"`
				Stars       int       `json:"stargazers_count"`
				Language    string    `json:"language"`
				PushedAt    time.Time `json:"pushed_at"`
				Archived    bool      `json:"archived"`
			}
			_ = json.Unmarshal(raw, &item)
			fmt.Fprintf(&sb, "%d. %s: %s\n   %d stars", n, item.FullName, cutLine(item.Description, 200), item.Stars)
			if item.Language != "" {
				fmt.Fprintf(&sb, ", %s", item.Language)
			}
			fmt.Fprintf(&sb, ", last push %s", gitHubDate(item.PushedAt))
			if item.Archived {
				sb.WriteString(", archived")
			}
			fmt.Fprintf(&sb, ": %s\n", item.HTMLURL)
		}
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// gitHubRelease is a release as GitHub gives one
type gitHubRelease struct {
	TagName     string     `json:"tag_name"`
	Name        string     `json:"name"`
	HTMLURL     string     `json:"html_url"`
	Body        string     `json:"body"`
	Prerelease  bool       `json:"prerelease"`
	PublishedAt time.Time  `json:"published_at"`
	Author      gitHubUser `json:"author"`
}

// gitHubReleases lists the latest releases, or gives one release's notes in parts
func gitHubReleases(ctx context.Context, repo, tag string, offset, partBytes int) (string, error) {
	if tag = strings.TrimSpace(tag); tag != "" {
		key := "release " + repo + "@" + tag
		return gitHubLongText(ctx, key, offset, partBytes, func() (string, error) {
			var release gitHubRelease
			if err := gitHubGet(ctx, "/repos/"+repo+"/releases/tags/"+url.PathEscape(tag), nil, "", &release); err != nil {
				return "", err
			}
			var sb strings.Builder
			fmt.Fprintf(&sb, "## %s %s", repo, release.TagName)
			if release.Name != "" && release.Name != release.TagName {
				fmt.Fprintf(&sb, ": %s", release.Name)
			}
			fmt.Fprintf(&sb, "\nPublished %s by %s", gitHubTime(release.PublishedAt), release.Author.Login)
			if release.Prerelease {
				sb.WriteString(", a pre-release")
			}
			fmt.Fprintf(&sb, "\nURL: %s\n\n", release.HTMLURL)
			if strings.TrimSpace(release.Body) == "" {
				sb.WriteString("The release has no notes.")
			} else {
				sb.WriteString(strings.TrimSpace(release.Body))
			}
			return sb.String(), nil
		})
	}

	var releases []gitHubRelease
	query := url.Values{"per_page": {strconv.Itoa(maxGitHubListed)}}
	if err := gitHubGet(ctx, "/repos/"+repo+"/releases", query, "", &releases); err != nil {
		return "", err
	}
	if len(releases) == 0 {
		return repo + " has no releases on GitHub. Its tags may still be listed on its page.", nil
	}
	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "The latest releases of %s, newest first. Ask with a tag for a release's notes.\n", repo)
	for _, release := range releases {
		fmt.Fprintf(&sb, "\n- %s", release.TagName)
		if release.Name != "" && release.Name != release.TagName {
			fmt.Fprintf(&sb, " (%s)", release.Name)
		}
		fmt.Fprintf(&sb, ", %s", gitHubDate(release.PublishedAt))
		if release.Prerelease {
			sb.WriteString(", pre-release")
		}
		fmt.Fprintf(&sb, ": %s", release.HTMLURL)
	}
	return sb.String(), nil
}

// gitHubFile gives a file with line numbers, or lists a directory
func gitHubFile(ctx context.Context, repo, path, ref string, startLine, endLine int) (string, error) {
	path = strings.Trim(strings.TrimSpace(path), "/")
	var segments []string
	if path != "" {
		for _, segment := range strings.Split(path, "/") {
			if segment == "" || segment == "." || segment == ".." {
				return "", fmt.Errorf("path %q isn't a path from the repository's root", path)
			}
			segments = append(segments, url.PathEscape(segment))
		}
	}
	var query url.Values
	if ref = strings.TrimSpace(ref); ref != "" {
		query = url.Values{"ref": {ref}}
	}
	var raw json.RawMessage
	if err := gitHubGet(ctx, "/repos/"+repo+"/contents/"+strings.Join(segments, "/"), query, "", &raw); err != nil {
		return "", err
	}
	at := ""
	if ref != "" {
		at = " at " + ref
	}

	if strings.HasPrefix(strings.TrimSpace(string(raw)), "[") {
		var entries []struct {
			Name string `json:"name"`
			Type string `json:"type"`
			Size int    `json:"size"`
		}
		if err := json.Unmarshal(raw, &entries); err != nil {
			return "", fmt.Errorf("failed to parse a directory of %s: %w", repo, err)
		}
		slices.SortStableFunc(entries, func(a, b struct {
			Name string `json:"name"`
			Type string `json:"type"`
			Size int    `json:"size"`
		}) int {
			// Directories first
			if (a.Type == "dir") != (b.Type == "dir") {
				if a.Type == "dir" {
					return -1
				}
				return 1
			}
			return 0
		})
		var sb strings.Builder
		sb.WriteString(webfetch.UntrustedLabel + "\n\n")
		where := path
		if where == "" {
			where = "the root"
		}
		fmt.Fprintf(&sb, "%s in %s of %s%s:\n", countOf(len(entries), "entry", "entries"), where, repo, at)
		const maxEntries = 200
		for i, entry := range entries {
			if i == maxEntries {
				fmt.Fprintf(&sb, "(and %d more)\n", len(entries)-i)
				break
			}
			switch entry.Type {
			case "dir":
				fmt.Fprintf(&sb, "%s/\n", entry.Name)
			case "file":
				fmt.Fprintf(&sb, "%s (%d bytes)\n", entry.Name, entry.Size)
			default:
				fmt.Fprintf(&sb, "%s (%s)\n", entry.Name, entry.Type)
			}
		}
		return strings.TrimSuffix(sb.String(), "\n"), nil
	}

	var file struct {
		Type     string `json:"type"`
		Path     string `json:"path"`
		Size     int    `json:"size"`
		Encoding string `json:"encoding"`
		Content  string `json:"content"`
		HTMLURL  string `json:"html_url"`
		Target   string `json:"target"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return "", fmt.Errorf("failed to parse a file of %s: %w", repo, err)
	}
	switch {
	case file.Type == "symlink":
		return fmt.Sprintf("%s in %s is a symbolic link to %s.", file.Path, repo, file.Target), nil
	case file.Type == "submodule":
		return fmt.Sprintf("%s in %s is a submodule, another repository: read it there.", file.Path, repo), nil
	case file.Type != "file":
		return fmt.Sprintf("%s in %s is a %s, which this tool can't read.", file.Path, repo, file.Type), nil
	case file.Encoding != "base64":
		return fmt.Sprintf("%s in %s is %d bytes, more than GitHub's API gives the bot. Its page: %s", file.Path,
			repo, file.Size, file.HTMLURL), nil
	}
	content, err := base64.StdEncoding.DecodeString(strings.ReplaceAll(file.Content, "\n", ""))
	if err != nil {
		return "", fmt.Errorf("failed to decode %s in %s: %w", file.Path, repo, err)
	}
	if slices.Contains(content, 0) {
		return fmt.Sprintf("%s in %s is a binary file of %d bytes, which this tool can't show. Its page: %s",
			file.Path, repo, file.Size, file.HTMLURL), nil
	}

	text := strings.TrimSuffix(strings.ReplaceAll(string(content), "\r\n", "\n"), "\n")
	if text == "" {
		return fmt.Sprintf("%s in %s%s is empty.", file.Path, repo, at), nil
	}
	lines := strings.Split(text, "\n")
	total := len(lines)
	start := max(startLine, 1)
	if start > total {
		return fmt.Sprintf("%s in %s has only %s.", file.Path, repo, countOf(total, "line", "lines")), nil
	}
	end := start + maxSourceReadLines - 1
	if endLine > 0 {
		end = min(end, endLine)
	}
	end = min(end, total)

	var body strings.Builder
	last := start - 1
	for i := start; i <= end; i++ {
		line := fmt.Sprintf("%d: %s\n", i, cutLine(lines[i-1], maxSourceReadRunes))
		if i > start && body.Len()+len(line) > maxSourceReadBytes {
			break
		}
		body.WriteString(line)
		last = i
	}
	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "%s in %s%s, lines %d-%d of %d (%s#L%d-L%d)\n\n", file.Path, repo, at, start, last, total,
		file.HTMLURL, start, last)
	sb.WriteString(body.String())
	if last < total && (endLine <= 0 || last < endLine) {
		fmt.Fprintf(&sb, "\n%s more: read on with start_line %d.", countOf(total-last, "line", "lines"), last+1)
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// gitHubCommits lists recent commits, or gives one commit's message and changed files in parts
func gitHubCommits(ctx context.Context, args gitHubArgs, partBytes int) (string, error) {
	repo := args.Repo
	if sha := strings.TrimSpace(args.SHA); sha != "" {
		key := "commit " + repo + "@" + sha
		return gitHubLongText(ctx, key, args.Offset, partBytes, func() (string, error) {
			return readGitHubCommit(ctx, repo, sha)
		})
	}

	query := url.Values{"per_page": {strconv.Itoa(maxGitHubListed)}}
	if ref := strings.TrimSpace(args.Ref); ref != "" {
		query.Set("sha", ref)
	}
	path := strings.Trim(strings.TrimSpace(args.Path), "/")
	if path != "" {
		query.Set("path", path)
	}
	var commits []gitHubCommit
	if err := gitHubGet(ctx, "/repos/"+repo+"/commits", query, "", &commits); err != nil {
		return "", err
	}
	if len(commits) == 0 {
		return fmt.Sprintf("No commits found in %s for that branch or path.", repo), nil
	}
	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "The latest commits of %s", repo)
	if ref := query.Get("sha"); ref != "" {
		fmt.Fprintf(&sb, " on %s", ref)
	}
	if path != "" {
		fmt.Fprintf(&sb, " touching %s", path)
	}
	sb.WriteString(", newest first. Ask with a sha for a commit's message and files.\n")
	for _, commit := range commits {
		subject, _, _ := strings.Cut(commit.Commit.Message, "\n")
		fmt.Fprintf(&sb, "\n%s %s %s: %s", shortSHA(commit.SHA), gitHubDate(commit.Commit.Author.Date), commit.author(), subject)
	}
	return sb.String(), nil
}

// gitHubCommit is a commit as GitHub gives one
type gitHubCommit struct {
	SHA     string `json:"sha"`
	HTMLURL string `json:"html_url"`
	Commit  struct {
		Message string `json:"message"`
		Author  struct {
			Name string    `json:"name"`
			Date time.Time `json:"date"`
		} `json:"author"`
	} `json:"commit"`
	Author  *gitHubUser `json:"author"`
	Parents []struct {
		SHA string `json:"sha"`
	} `json:"parents"`
	Stats *struct {
		Additions int `json:"additions"`
		Deletions int `json:"deletions"`
	} `json:"stats"`
	Files []struct {
		Filename         string `json:"filename"`
		Status           string `json:"status"`
		Additions        int    `json:"additions"`
		Deletions        int    `json:"deletions"`
		PreviousFilename string `json:"previous_filename"`
	} `json:"files"`
}

// author is who wrote a commit: their GitHub login when GitHub knows them, and the name in the commit otherwise
func (c gitHubCommit) author() string {
	if c.Author != nil && c.Author.Login != "" {
		return c.Author.Login
	}
	return c.Commit.Author.Name
}

// shortSHA is the first seven characters of a sha, as git shows it
func shortSHA(sha string) string {
	return sha[:min(len(sha), 7)]
}

// readGitHubCommit reads one commit, its message and its changed files, into one text
func readGitHubCommit(ctx context.Context, repo, sha string) (string, error) {
	var commit gitHubCommit
	if err := gitHubGet(ctx, "/repos/"+repo+"/commits/"+url.PathEscape(sha), nil, "", &commit); err != nil {
		return "", err
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "## Commit %s in %s\nBy %s on %s", commit.SHA, repo, commit.author(), gitHubTime(commit.Commit.Author.Date))
	if len(commit.Parents) > 1 {
		sb.WriteString(", a merge")
	}
	fmt.Fprintf(&sb, "\nURL: %s\n\n%s\n", commit.HTMLURL, strings.TrimSpace(commit.Commit.Message))
	if commit.Stats != nil {
		fmt.Fprintf(&sb, "\n### Changed files: %d, +%d −%d\n", len(commit.Files), commit.Stats.Additions, commit.Stats.Deletions)
	}
	for _, file := range commit.Files {
		fmt.Fprintf(&sb, "%s %s +%d −%d", file.Status, file.Filename, file.Additions, file.Deletions)
		if file.PreviousFilename != "" {
			fmt.Fprintf(&sb, " (from %s)", file.PreviousFilename)
		}
		sb.WriteString("\n")
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

const (
	// maxGitHubFilePages is how many pages of 100 changed files a pull request is read to
	maxGitHubFilePages = 10
	// maxGitHubCheckPages is how many pages of 100 check runs a commit is read to. A page can be megabytes: each run
	// carries its output.
	maxGitHubCheckPages = 3
	// maxListedChecks is how many checks that didn't pass are listed by name
	maxListedChecks = 20
)

// gitHubPRFile is a pull request's changed file as GitHub gives one
type gitHubPRFile struct {
	Filename         string `json:"filename"`
	Status           string `json:"status"`
	Additions        int    `json:"additions"`
	Deletions        int    `json:"deletions"`
	Patch            string `json:"patch"`
	PreviousFilename string `json:"previous_filename"`
}

// gitHubPRFiles lists a pull request's changed files, or gives one file's diff, in parts
func gitHubPRFiles(ctx context.Context, repo string, number int, path string, offset, partBytes int) (string, error) {
	if number <= 0 {
		return "", errors.New("number is required for pr_files: the pull request's number")
	}
	path = strings.Trim(strings.TrimSpace(path), "/")
	key := fmt.Sprintf("pr_files %s#%d %s", repo, number, path)
	return gitHubLongText(ctx, key, offset, partBytes, func() (string, error) {
		var files []gitHubPRFile
		for page := 1; page <= maxGitHubFilePages; page++ {
			var batch []gitHubPRFile
			query := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
			if err := gitHubGet(ctx, fmt.Sprintf("/repos/%s/pulls/%d/files", repo, number), query, "", &batch); err != nil {
				return "", err
			}
			files = append(files, batch...)
			if len(batch) < 100 {
				break
			}
		}

		var sb strings.Builder
		if path != "" {
			for _, file := range files {
				if file.Filename != path && file.PreviousFilename != path {
					continue
				}
				fmt.Fprintf(&sb, "## %s in %s#%d: %s, +%d −%d\n\n", file.Filename, repo, number, file.Status, file.Additions, file.Deletions)
				if file.Patch == "" {
					sb.WriteString("GitHub gives no diff for it: it's binary, or too large.")
				} else {
					sb.WriteString("```diff\n" + file.Patch + "\n```")
				}
				return sb.String(), nil
			}
			return fmt.Sprintf("%s#%d doesn't change %s. Ask without a path for the files it changes.", repo, number, path), nil
		}
		var additions, deletions int
		for _, file := range files {
			additions, deletions = additions+file.Additions, deletions+file.Deletions
		}
		fmt.Fprintf(&sb, "## Files changed in %s#%d: %d, +%d −%d\n", repo, number, len(files), additions, deletions)
		if len(files) == maxGitHubFilePages*100 {
			sb.WriteString("These are the first 1000; GitHub may have more.\n")
		}
		sb.WriteString("Ask with a path for a file's diff.\n\n")
		for _, file := range files {
			fmt.Fprintf(&sb, "%s %s +%d −%d", file.Status, file.Filename, file.Additions, file.Deletions)
			if file.PreviousFilename != "" {
				fmt.Fprintf(&sb, " (from %s)", file.PreviousFilename)
			}
			sb.WriteString("\n")
		}
		return strings.TrimSuffix(sb.String(), "\n"), nil
	})
}

// gitHubChecks gives the CI checks and statuses of a pull request's head, or of a ref: how many passed, and which
// didn't
func gitHubChecks(ctx context.Context, repo string, number int, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	what := ref
	if number > 0 {
		var pull struct {
			Head struct {
				SHA string `json:"sha"`
			} `json:"head"`
		}
		if err := gitHubGet(ctx, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), nil, "", &pull); err != nil {
			return "", err
		}
		ref, what = pull.Head.SHA, fmt.Sprintf("#%d's head commit %s", number, shortSHA(pull.Head.SHA))
	}
	if ref == "" {
		return "", errors.New("checks needs a pull request's number, or a ref: a branch, tag or commit")
	}

	type checkRun struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		HTMLURL    string `json:"html_url"`
		App        struct {
			Name string `json:"name"`
		} `json:"app"`
	}
	var runs []checkRun
	total := 0
	for page := 1; page <= maxGitHubCheckPages; page++ {
		var batch struct {
			TotalCount int        `json:"total_count"`
			CheckRuns  []checkRun `json:"check_runs"`
		}
		query := url.Values{"per_page": {"100"}, "page": {strconv.Itoa(page)}}
		if err := gitHubGet(ctx, "/repos/"+repo+"/commits/"+url.PathEscape(ref)+"/check-runs", query, "", &batch); err != nil {
			return "", err
		}
		total = batch.TotalCount
		runs = append(runs, batch.CheckRuns...)
		if len(runs) >= total || len(batch.CheckRuns) < 100 {
			break
		}
	}
	var status struct {
		State    string `json:"state"`
		Statuses []struct {
			Context     string `json:"context"`
			State       string `json:"state"`
			Description string `json:"description"`
			TargetURL   string `json:"target_url"`
		} `json:"statuses"`
	}
	if err := gitHubGet(ctx, "/repos/"+repo+"/commits/"+url.PathEscape(ref)+"/status", nil, "", &status); err != nil {
		return "", err
	}

	var sb strings.Builder
	sb.WriteString(webfetch.UntrustedLabel + "\n\n")
	fmt.Fprintf(&sb, "## Checks of %s %s\n", repo, what)
	if total == 0 && len(status.Statuses) == 0 {
		sb.WriteString("No checks or statuses have been reported for it.")
		return sb.String(), nil
	}

	// A run that hasn't finished counts by its status, one that has by its conclusion
	counts := map[string]int{}
	var notPassed []checkRun
	for _, run := range runs {
		outcome := run.Conclusion
		if run.Status != "completed" {
			outcome = strings.ReplaceAll(run.Status, "_", " ")
		}
		counts[outcome]++
		if outcome != "success" && outcome != "skipped" && outcome != "neutral" {
			notPassed = append(notPassed, run)
		}
	}
	if total > 0 {
		outcomes := make([]string, 0, len(counts))
		for outcome := range counts {
			outcomes = append(outcomes, outcome)
		}
		sort.Slice(outcomes, func(i, j int) bool {
			if counts[outcomes[i]] != counts[outcomes[j]] {
				return counts[outcomes[i]] > counts[outcomes[j]]
			}
			return outcomes[i] < outcomes[j]
		})
		var parts []string
		for _, outcome := range outcomes {
			parts = append(parts, fmt.Sprintf("%d %s", counts[outcome], outcome))
		}
		fmt.Fprintf(&sb, "Check runs: %d, of them %s", total, strings.Join(parts, ", "))
		if len(runs) < total {
			fmt.Fprintf(&sb, " (counting the first %d)", len(runs))
		}
		sb.WriteString("\n")
		for i, run := range notPassed {
			if i == maxListedChecks {
				fmt.Fprintf(&sb, "And %d more that didn't pass.\n", len(notPassed)-i)
				break
			}
			outcome := run.Conclusion
			if run.Status != "completed" {
				outcome = strings.ReplaceAll(run.Status, "_", " ")
			}
			fmt.Fprintf(&sb, "- %s (%s): %s, %s\n", run.Name, run.App.Name, outcome, run.HTMLURL)
		}
	}
	if len(status.Statuses) > 0 {
		fmt.Fprintf(&sb, "Statuses, combined %s:\n", status.State)
		for _, s := range status.Statuses {
			fmt.Fprintf(&sb, "- %s: %s", s.Context, s.State)
			if s.Description != "" {
				fmt.Fprintf(&sb, " (%s)", cutLine(s.Description, 100))
			}
			if s.TargetURL != "" {
				fmt.Fprintf(&sb, ", %s", s.TargetURL)
			}
			sb.WriteString("\n")
		}
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}
