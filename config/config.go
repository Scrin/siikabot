package config

import (
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"strings"

	"github.com/joho/godotenv"
)

func LoadEnv() (err error) {
	godotenv.Load()
	return loadConfig()
}

var (
	// HTTPAddr is where the HTTP server listens, :8080 unless SIIKABOT_HTTP_ADDR says otherwise
	HTTPAddr = ":8080"
	// DNSResolver is the resolver the dns_lookup tool asks, as ip:port: 1.1.1.1:53 unless SIIKABOT_DNS_RESOLVER
	// says otherwise
	DNSResolver   = "1.1.1.1:53"
	HomeserverURL = ""
	UserID        = ""
	Password      = ""
	HookSecret    = ""
	Admin         = ""
	// LLMBaseURL is the base URL of the OpenAI-compatible API the chat model is called through, ending in
	// /v1 as OpenAI's own does, without a trailing slash. LLMAPIKey is sent to it as a bearer token.
	LLMBaseURL               = ""
	LLMAPIKey                = ""
	PostgresConnectionString = ""
	PickleKey                = ""
	ConsoleOutput            = false
	Timezone                 = ""
	AlertmanagerUser         = ""
	AlertmanagerPassword     = ""
	TempoEndpoint            = ""
	TempoUser                = ""
	TempoPassword            = ""
	SourceURL                = ""
	FrontendURL              = ""
	// SearXNGURL is the base URL of the SearXNG the web_search tool searches with, without a trailing slash.
	// SearXNGUser and SearXNGPassword are its login, sent as basic auth.
	SearXNGURL      = ""
	SearXNGUser     = ""
	SearXNGPassword = ""
	// GitHubToken is a token for GitHub's API, which the github tool reads public GitHub with. It needs no
	// permissions: it raises the rate limit from 60 requests an hour to 5000, and lets the tool search code.
	GitHubToken = ""
	// ShodanAPIKey is the key of a Shodan account, which the shodan tool looks hosts up and counts them with. The tool
	// only queries: it never reads or changes the account's own monitoring, alerts or scans.
	ShodanAPIKey = ""
)

func loadConfig() error {
	HomeserverURL = os.Getenv("SIIKABOT_HOMESERVER_URL")
	UserID = os.Getenv("SIIKABOT_USER_ID")
	Password = os.Getenv("SIIKABOT_PASSWORD")
	HookSecret = os.Getenv("SIIKABOT_HOOK_SECRET")
	Admin = os.Getenv("SIIKABOT_ADMIN")
	LLMBaseURL = strings.TrimRight(os.Getenv("SIIKABOT_LLM_BASE_URL"), "/")
	LLMAPIKey = os.Getenv("SIIKABOT_LLM_API_KEY")
	PostgresConnectionString = os.Getenv("SIIKABOT_POSTGRES_CONNECTION_STRING")
	PickleKey = os.Getenv("SIIKABOT_PICKLE_KEY")
	ConsoleOutput = os.Getenv("SIIKABOT_CONSOLE_OUTPUT") == "true"
	Timezone = os.Getenv("SIIKABOT_TIMEZONE")
	SearXNGURL = strings.TrimRight(os.Getenv("SIIKABOT_SEARXNG_URL"), "/")
	SearXNGUser = os.Getenv("SIIKABOT_SEARXNG_USER")
	SearXNGPassword = os.Getenv("SIIKABOT_SEARXNG_PASSWORD")
	AlertmanagerUser = os.Getenv("SIIKABOT_ALERTMANAGER_USER")
	AlertmanagerPassword = os.Getenv("SIIKABOT_ALERTMANAGER_PASSWORD")
	TempoEndpoint = os.Getenv("SIIKABOT_TEMPO_ENDPOINT")
	TempoUser = os.Getenv("SIIKABOT_TEMPO_USER")
	TempoPassword = os.Getenv("SIIKABOT_TEMPO_PASSWORD")
	SourceURL = os.Getenv("SIIKABOT_SOURCE_URL")
	FrontendURL = os.Getenv("SIIKABOT_FRONTEND_URL")
	GitHubToken = os.Getenv("SIIKABOT_GITHUB_TOKEN")
	ShodanAPIKey = os.Getenv("SIIKABOT_SHODAN_API_KEY")
	if resolver := os.Getenv("SIIKABOT_DNS_RESOLVER"); resolver != "" {
		DNSResolver = resolver
	} else {
		DNSResolver = "1.1.1.1:53"
	}
	HTTPAddr = os.Getenv("SIIKABOT_HTTP_ADDR")
	if HTTPAddr == "" {
		HTTPAddr = ":8080"
	}

	if HomeserverURL == "" {
		return fmt.Errorf("SIIKABOT_HOMESERVER_URL is not set")
	}
	if UserID == "" {
		return fmt.Errorf("SIIKABOT_USER_ID is not set")
	}
	if Password == "" {
		return fmt.Errorf("SIIKABOT_PASSWORD is not set")
	}
	if HookSecret == "" {
		return fmt.Errorf("SIIKABOT_HOOK_SECRET is not set")
	}
	if Admin == "" {
		return fmt.Errorf("SIIKABOT_ADMIN is not set")
	}
	if LLMBaseURL == "" {
		return fmt.Errorf("SIIKABOT_LLM_BASE_URL is not set")
	}
	// Checked here rather than left to the first chat turn, which would fail with a confusing error
	if err := checkHTTPURL("SIIKABOT_LLM_BASE_URL", LLMBaseURL); err != nil {
		return err
	}
	if LLMAPIKey == "" {
		return fmt.Errorf("SIIKABOT_LLM_API_KEY is not set")
	}
	if PostgresConnectionString == "" {
		return fmt.Errorf("SIIKABOT_POSTGRES_CONNECTION_STRING is not set")
	}
	if PickleKey == "" {
		return fmt.Errorf("SIIKABOT_PICKLE_KEY is not set")
	}
	if Timezone == "" {
		return fmt.Errorf("SIIKABOT_TIMEZONE is not set")
	}
	if SearXNGURL == "" {
		return fmt.Errorf("SIIKABOT_SEARXNG_URL is not set")
	}
	if err := checkHTTPURL("SIIKABOT_SEARXNG_URL", SearXNGURL); err != nil {
		return err
	}
	if SearXNGUser == "" {
		return fmt.Errorf("SIIKABOT_SEARXNG_USER is not set")
	}
	if SearXNGPassword == "" {
		return fmt.Errorf("SIIKABOT_SEARXNG_PASSWORD is not set")
	}
	if AlertmanagerUser == "" {
		return fmt.Errorf("SIIKABOT_ALERTMANAGER_USER is not set")
	}
	if AlertmanagerPassword == "" {
		return fmt.Errorf("SIIKABOT_ALERTMANAGER_PASSWORD is not set")
	}
	// Tracing is always on, so these are required like everything else. A deployment missing them
	// fails at boot rather than running indefinitely with no traces and no indication of why.
	if TempoEndpoint == "" {
		return fmt.Errorf("SIIKABOT_TEMPO_ENDPOINT is not set")
	}
	// Validated here rather than left to the exporter, which treats an unparseable endpoint as a
	// reason to silently fall back to localhost:4317. The alternative is a confusing DNS error at
	// runtime instead of a clear one now.
	if err := checkHTTPURL("SIIKABOT_TEMPO_ENDPOINT", TempoEndpoint); err != nil {
		return err
	}
	if TempoUser == "" {
		return fmt.Errorf("SIIKABOT_TEMPO_USER is not set")
	}
	if TempoPassword == "" {
		return fmt.Errorf("SIIKABOT_TEMPO_PASSWORD is not set")
	}
	// Where the bot's source code and web dashboard are. The chat model gives them as links, and
	// reads the bot's own source code from the repository.
	if SourceURL == "" {
		return fmt.Errorf("SIIKABOT_SOURCE_URL is not set")
	}
	if err := checkHTTPURL("SIIKABOT_SOURCE_URL", SourceURL); err != nil {
		return err
	}
	if FrontendURL == "" {
		return fmt.Errorf("SIIKABOT_FRONTEND_URL is not set")
	}
	if err := checkHTTPURL("SIIKABOT_FRONTEND_URL", FrontendURL); err != nil {
		return err
	}
	if GitHubToken == "" {
		return fmt.Errorf("SIIKABOT_GITHUB_TOKEN is not set")
	}
	if ShodanAPIKey == "" {
		return fmt.Errorf("SIIKABOT_SHODAN_API_KEY is not set")
	}
	resolver, err := checkDNSResolver(DNSResolver)
	if err != nil {
		return fmt.Errorf("SIIKABOT_DNS_RESOLVER: %w", err)
	}
	DNSResolver = resolver
	return nil
}

// checkDNSResolver reads a resolver's address: an IP address, with a port when it isn't 53. An address rather
// than a name, so that looking up the resolver doesn't depend on another resolver.
func checkDNSResolver(value string) (string, error) {
	if addrPort, err := netip.ParseAddrPort(value); err == nil {
		return addrPort.String(), nil
	}
	if addr, err := netip.ParseAddr(value); err == nil {
		return netip.AddrPortFrom(addr, 53).String(), nil
	}
	return "", fmt.Errorf("%q isn't an IP address with an optional port, such as 1.1.1.1 or 1.1.1.1:53", value)
}

// checkHTTPURL checks that a variable holds an http:// or https:// URL with a host. url.Parse is
// permissive enough that a bare "host:port" parses without error but yields no host, so the scheme
// and host are checked explicitly.
func checkHTTPURL(name, value string) error {
	parsed, err := url.Parse(value)
	if err != nil {
		return fmt.Errorf("%s is not a valid URL: %w", name, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("%s must start with http:// or https://, got %q", name, value)
	}
	if parsed.Host == "" {
		return fmt.Errorf("%s has no host: %q", name, value)
	}
	return nil
}
