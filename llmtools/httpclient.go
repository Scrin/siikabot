package llmtools

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/testhooks"
	"github.com/Scrin/siikabot/webfetch"
	"github.com/rs/zerolog/log"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
)

// toolHTTPTimeout bounds an outbound call made by a tool. Tools run inside a chat turn that has its
// own deadline, so a slow upstream must not be allowed to consume the whole budget.
const toolHTTPTimeout = 10 * time.Second

// httpClient is shared by every tool that makes an outbound request.
//
// Previously each tool constructed its own, which meant instrumenting them would have been a dozen
// identical edits and any new tool would silently start out untraced. One client also makes the
// timeout consistent by construction rather than by everyone remembering the same number.
var httpClient = &http.Client{
	Timeout:   toolHTTPTimeout,
	Transport: testhooks.Transport(otelhttp.NewTransport(http.DefaultTransport)),
}

// slowHTTPClient is the shared client with more time, for an API that's slow to answer: Shodan's CVEDB took 12
// seconds for one version's CVEs
var slowHTTPClient = &http.Client{
	Timeout:   45 * time.Second,
	Transport: testhooks.Transport(otelhttp.NewTransport(http.DefaultTransport)),
}

// searxngClient is for the bot's SearXNG, and never follows a redirect. SearXNG redirects a query that holds one of
// its commands to a site the query names, with the query in the URL. A redirect is a *statusError instead, and what
// was searched for goes nowhere else.
var searxngClient = &http.Client{
	Timeout:       toolHTTPTimeout,
	Transport:     testhooks.Transport(otelhttp.NewTransport(http.DefaultTransport)),
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// guardedHTTPClient is for requests to hosts a stranger can choose, such as a registrar's RDAP server, which a
// registry's record names. Like web fetches, it connects only to public addresses, checked as it connects, so
// redirects are covered too, and it ignores proxy settings, which would hide the real destination.
var guardedHTTPClient = &http.Client{
	Timeout: toolHTTPTimeout,
	Transport: testhooks.Transport(otelhttp.NewTransport(&http.Transport{
		Proxy:               nil,
		DialContext:         webfetch.GuardedDialer(toolHTTPTimeout).DialContext,
		ForceAttemptHTTP2:   true,
		TLSHandshakeTimeout: toolHTTPTimeout,
	})),
	CheckRedirect: func(_ *http.Request, via []*http.Request) error {
		if len(via) >= 5 {
			return errors.New("too many redirects")
		}
		return nil
	},
}

// defaultMaxResponseBytes is the most of a response a tool reads, unless it asks for another limit
const defaultMaxResponseBytes = 2 << 20

// maxErrorExcerptBytes is how much of an error response's body a statusError keeps. APIs often explain in it
// what was wrong.
const maxErrorExcerptBytes = 500

// toolUserAgent is the User-Agent every tool sends. Wikipedia and RIPEstat ask the clients of their APIs to say
// who they are, and this names only the bot's public repository.
func toolUserAgent() string {
	return "SiikaBot/1.0 (Matrix bot; +" + config.SourceURL + ")"
}

// fetched is a response a tool has read
type fetched struct {
	Status int
	Header http.Header
	Body   []byte
}

// statusError is a response that isn't 2xx. A tool turns the ones its question can cause, such as a 404, into
// an explanation for the model.
type statusError struct {
	URL    string
	Code   int
	Header http.Header
	// Excerpt is the start of the response's body. The server wrote it, so it isn't part of the error's text,
	// which reaches the model: a tool that shows it puts it under the untrusted label.
	Excerpt string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("%s answered with HTTP %d", e.URL, e.Code)
}

// tooLargeError is a response larger than the most a tool reads of it. A tool can ask again for less, as shodan
// asks for a host's shortened record.
type tooLargeError struct {
	Host     string
	MaxBytes int64
}

func (e *tooLargeError) Error() string {
	return fmt.Sprintf("the response from %s is larger than %d bytes", e.Host, e.MaxBytes)
}

// statusCode returns the HTTP status of a statusError, or 0 for any other error
func statusCode(err error) int {
	var status *statusError
	if errors.As(err, &status) {
		return status.Code
	}
	return 0
}

// fetchOptions are what a request needs beyond its URL
type fetchOptions struct {
	// Method is the request's method, GET unless it says otherwise
	Method string
	// Body is the request's body, for a POST
	Body []byte
	// Header is sent with the request, besides the User-Agent
	Header http.Header
	// MaxBytes is the most of the body read. A larger body is an error. Zero means defaultMaxResponseBytes.
	MaxBytes int64
	// Client is the client to send the request with, or nil for the shared one
	Client *http.Client
}

// fetch GETs a URL as a tool does, or sends what options say: with the tools' User-Agent, reading at most so much
// of the body. A response that isn't 2xx is a *statusError, which a tool can tell apart from a failure to reach the
// host.
func fetch(ctx context.Context, url string, options fetchOptions) (*fetched, error) {
	method := options.Method
	if method == "" {
		method = http.MethodGet
	}
	var requestBody io.Reader
	if options.Body != nil {
		requestBody = bytes.NewReader(options.Body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, requestBody)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("url", url).Msg("Failed to create a tool's request")
		return nil, fmt.Errorf("failed to create the request: %w", err)
	}
	for name, values := range options.Header {
		for _, value := range values {
			req.Header.Add(name, value)
		}
	}
	req.Header.Set("User-Agent", toolUserAgent())

	client := options.Client
	if client == nil {
		client = httpClient
	}
	resp, err := client.Do(req)
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("url", url).Msg("Failed to make a tool's request")
		return nil, fmt.Errorf("failed to reach %s: %w", req.URL.Host, err)
	}
	defer resp.Body.Close()

	maxBytes := options.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxResponseBytes
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Str("url", url).Int("status_code", resp.StatusCode).Msg("Failed to read a tool's response")
		return nil, fmt.Errorf("failed to read the response from %s: %w", req.URL.Host, err)
	}
	if int64(len(body)) > maxBytes {
		log.Error().Ctx(ctx).Str("url", url).Int64("max_bytes", maxBytes).Msg("A tool's response was too large")
		return nil, &tooLargeError{Host: req.URL.Host, MaxBytes: maxBytes}
	}

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		excerpt, _ := cutText(strings.TrimSpace(string(body)), maxErrorExcerptBytes)
		log.Debug().Ctx(ctx).Str("url", url).Int("status_code", resp.StatusCode).Str("excerpt", excerpt).
			Msg("A tool's request was answered with an error status")
		return nil, &statusError{URL: url, Code: resp.StatusCode, Header: resp.Header, Excerpt: excerpt}
	}
	return &fetched{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

// getJSON GETs a URL and decodes its JSON into v
func getJSON(ctx context.Context, url string, options fetchOptions, v any) error {
	if options.Header == nil {
		options.Header = http.Header{}
	}
	if options.Header.Get("Accept") == "" {
		options.Header.Set("Accept", "application/json")
	}
	resp, err := fetch(ctx, url, options)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(resp.Body, v); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("url", url).Int("body_bytes", len(resp.Body)).Msg("Failed to parse a tool's JSON response")
		return fmt.Errorf("failed to parse the response from %s: %w", url, err)
	}
	return nil
}

// getXML GETs a URL and decodes its XML into v
func getXML(ctx context.Context, url string, options fetchOptions, v any) error {
	resp, err := fetch(ctx, url, options)
	if err != nil {
		return err
	}
	if err := xml.Unmarshal(resp.Body, v); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("url", url).Int("body_bytes", len(resp.Body)).Msg("Failed to parse a tool's XML response")
		return fmt.Errorf("failed to parse the response from %s: %w", url, err)
	}
	return nil
}

// cutText cuts s to at most maxBytes bytes, never inside a character, and says whether it cut anything
func cutText(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	if maxBytes <= 0 {
		return "", true
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}
