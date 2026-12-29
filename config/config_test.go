package config

import (
	"strings"
	"testing"
)

// requiredVars is every environment variable loadConfig refuses to start without.
//
// Kept as an explicit list rather than derived from the code, so that removing a validation check
// fails this test instead of silently weakening startup.
var requiredVars = []string{
	"SIIKABOT_HOMESERVER_URL",
	"SIIKABOT_USER_ID",
	"SIIKABOT_PASSWORD",
	"SIIKABOT_HOOK_SECRET",
	"SIIKABOT_ADMIN",
	"SIIKABOT_LLM_BASE_URL",
	"SIIKABOT_LLM_API_KEY",
	"SIIKABOT_POSTGRES_CONNECTION_STRING",
	"SIIKABOT_PICKLE_KEY",
	"SIIKABOT_TIMEZONE",
	"SIIKABOT_SEARXNG_URL",
	"SIIKABOT_SEARXNG_USER",
	"SIIKABOT_SEARXNG_PASSWORD",
	"SIIKABOT_ALERTMANAGER_USER",
	"SIIKABOT_ALERTMANAGER_PASSWORD",
	"SIIKABOT_TEMPO_ENDPOINT",
	"SIIKABOT_TEMPO_USER",
	"SIIKABOT_TEMPO_PASSWORD",
	"SIIKABOT_SOURCE_URL",
	"SIIKABOT_FRONTEND_URL",
	"SIIKABOT_GITHUB_TOKEN",
	"SIIKABOT_SHODAN_API_KEY",
}

// urlVars are the required variables that are validated as URLs, with a valid placeholder for each
var urlVars = map[string]string{
	"SIIKABOT_LLM_BASE_URL":   "https://llm.example.org/v1",
	"SIIKABOT_TEMPO_ENDPOINT": "https://tempo.example.org:443",
	"SIIKABOT_SOURCE_URL":     "https://git.example.org/siikabot",
	"SIIKABOT_FRONTEND_URL":   "https://siikabot.example.org/",
	"SIIKABOT_SEARXNG_URL":    "https://searxng.example.org/",
}

// setAllRequired populates every required variable with a placeholder, restored by t.Setenv
func setAllRequired(t *testing.T) {
	t.Helper()
	for _, name := range requiredVars {
		t.Setenv(name, "test-value")
	}
	// These are validated as URLs, so a placeholder will not do for them
	for name, value := range urlVars {
		t.Setenv(name, value)
	}
}

// TestTempoEndpointMustBeAURL guards the shape of the endpoint rather than merely its presence.
//
// The OTLP exporter treats an endpoint it cannot parse as a reason to fall back to localhost:4317,
// and a bare "host:port" parses without error but yields no host at all. Either way the bot runs with
// tracing that appears configured and exports nowhere, so the value is rejected here at boot instead.
func TestTempoEndpointMustBeAURL(t *testing.T) {
	rejected := map[string]string{
		"no scheme":       "tempo.example.org:443",
		"scheme only":     "https://",
		"wrong scheme":    "grpc://tempo.example.org:443",
		"host only":       "tempo.example.org",
		"unparseable":     "https://tempo.example.org:port",
		"leading garbage": "://tempo.example.org",
	}

	for name, endpoint := range rejected {
		t.Run(name, func(t *testing.T) {
			setAllRequired(t)
			t.Setenv("SIIKABOT_TEMPO_ENDPOINT", endpoint)

			err := loadConfig()
			if err == nil {
				t.Fatalf("%q was accepted as a Tempo endpoint", endpoint)
			}
			if !strings.Contains(err.Error(), "SIIKABOT_TEMPO_ENDPOINT") {
				t.Errorf("error should name the variable, got: %v", err)
			}
		})
	}
}

// TestTempoEndpointAcceptsValidURLs verifies plaintext endpoints stay usable, since a local Tempo
// without TLS is the ordinary way to try this out
func TestTempoEndpointAcceptsValidURLs(t *testing.T) {
	for _, endpoint := range []string{
		"https://tempo.example.org:443",
		"https://tempo.example.org",
		"http://localhost:4317",
	} {
		t.Run(endpoint, func(t *testing.T) {
			setAllRequired(t)
			t.Setenv("SIIKABOT_TEMPO_ENDPOINT", endpoint)

			if err := loadConfig(); err != nil {
				t.Fatalf("%q should be a valid endpoint, got: %v", endpoint, err)
			}
		})
	}
}

// TestAddressesMustBeURLs guards the shape of the source, frontend and SearXNG addresses. The chat
// model gives the first two out as links, reads the bot's source code from the repository, and searches
// the web with SearXNG, so a value that is not a URL fails at boot rather than in a conversation.
func TestAddressesMustBeURLs(t *testing.T) {
	rejected := map[string]string{
		"no scheme":    "github.com/owner/siikabot",
		"wrong scheme": "git@github.com:owner/siikabot.git",
		"scheme only":  "https://",
		"unparseable":  "https://example.org:port",
	}

	for _, name := range []string{"SIIKABOT_SOURCE_URL", "SIIKABOT_FRONTEND_URL", "SIIKABOT_SEARXNG_URL"} {
		for kind, value := range rejected {
			t.Run(name+"/"+kind, func(t *testing.T) {
				setAllRequired(t)
				t.Setenv(name, value)

				err := loadConfig()
				if err == nil {
					t.Fatalf("%q was accepted as %s", value, name)
				}
				if !strings.Contains(err.Error(), name) {
					t.Errorf("error should name the variable, got: %v", err)
				}
			})
		}
	}
}

func TestLoadConfigSucceedsWhenEverythingIsSet(t *testing.T) {
	setAllRequired(t)

	if err := loadConfig(); err != nil {
		t.Fatalf("expected a complete configuration to load, got: %v", err)
	}
	if SourceURL != urlVars["SIIKABOT_SOURCE_URL"] || FrontendURL != urlVars["SIIKABOT_FRONTEND_URL"] {
		t.Errorf("the source and frontend URLs were loaded as %q and %q", SourceURL, FrontendURL)
	}
	if SearXNGURL != "https://searxng.example.org" {
		t.Errorf("SearXNG's URL was loaded as %q, want it without its trailing slash", SearXNGURL)
	}
}

// TestLoadConfigRejectsEachMissingVariable is the guard that matters: every required variable must
// fail startup by name when absent, so a misconfigured deployment stops at boot rather than running
// in a degraded state nobody notices.
func TestLoadConfigRejectsEachMissingVariable(t *testing.T) {
	for _, missing := range requiredVars {
		t.Run(missing, func(t *testing.T) {
			setAllRequired(t)
			t.Setenv(missing, "")

			err := loadConfig()
			if err == nil {
				t.Fatalf("%s was missing but the configuration loaded anyway", missing)
			}
			if !strings.Contains(err.Error(), missing) {
				t.Errorf("error should name the missing variable, got: %v", err)
			}
		})
	}
}

// TestLLMBaseURLMustBeAURL guards the shape of the model API's address, so a value that isn't a URL
// fails at boot rather than in the first conversation
func TestLLMBaseURLMustBeAURL(t *testing.T) {
	rejected := map[string]string{
		"no scheme":    "llm.example.org/v1",
		"host:port":    "llm.example.org:8080",
		"wrong scheme": "grpc://llm.example.org/v1",
		"scheme only":  "https://",
		"unparseable":  "https://llm.example.org:port/v1",
	}

	for kind, value := range rejected {
		t.Run(kind, func(t *testing.T) {
			setAllRequired(t)
			t.Setenv("SIIKABOT_LLM_BASE_URL", value)

			err := loadConfig()
			if err == nil {
				t.Fatalf("%q was accepted as the model API's base URL", value)
			}
			if !strings.Contains(err.Error(), "SIIKABOT_LLM_BASE_URL") {
				t.Errorf("error should name the variable, got: %v", err)
			}
		})
	}
}

// TestLLMBaseURLLosesItsTrailingSlash verifies the base URL is kept without a trailing slash, so the
// client can append a path to it either way it was written
func TestLLMBaseURLLosesItsTrailingSlash(t *testing.T) {
	for _, value := range []string{"http://aigw:8080/v1", "http://aigw:8080/v1/"} {
		t.Run(value, func(t *testing.T) {
			setAllRequired(t)
			t.Setenv("SIIKABOT_LLM_BASE_URL", value)

			if err := loadConfig(); err != nil {
				t.Fatalf("%q should be a valid base URL, got: %v", value, err)
			}
			if LLMBaseURL != "http://aigw:8080/v1" {
				t.Errorf("LLMBaseURL = %q, want it without the trailing slash", LLMBaseURL)
			}
		})
	}
}

// TestConsoleOutputIsOptional verifies the one genuinely optional setting stays optional
func TestConsoleOutputIsOptional(t *testing.T) {
	setAllRequired(t)

	t.Setenv("SIIKABOT_CONSOLE_OUTPUT", "")
	if err := loadConfig(); err != nil {
		t.Fatalf("console output should be optional, got: %v", err)
	}
	if ConsoleOutput {
		t.Error("expected console output to default to false")
	}

	t.Setenv("SIIKABOT_CONSOLE_OUTPUT", "true")
	if err := loadConfig(); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ConsoleOutput {
		t.Error(`expected "true" to enable console output`)
	}
}

// The DNS resolver is optional, and when it's set, it's an IP address with an optional port
func TestDNSResolver(t *testing.T) {
	setAllRequired(t)
	t.Setenv("SIIKABOT_DNS_RESOLVER", "")
	if err := loadConfig(); err != nil || DNSResolver != "1.1.1.1:53" {
		t.Errorf("without SIIKABOT_DNS_RESOLVER: %q, %v; want 1.1.1.1:53", DNSResolver, err)
	}
	for value, want := range map[string]string{
		"9.9.9.9": "9.9.9.9:53", "127.0.0.1:5353": "127.0.0.1:5353", "2606:4700:4700::1111": "[2606:4700:4700::1111]:53",
		"[2606:4700:4700::1111]:853": "[2606:4700:4700::1111]:853",
	} {
		t.Setenv("SIIKABOT_DNS_RESOLVER", value)
		if err := loadConfig(); err != nil || DNSResolver != want {
			t.Errorf("SIIKABOT_DNS_RESOLVER=%s: %q, %v; want %s", value, DNSResolver, err, want)
		}
	}
	for _, value := range []string{"dns.google", "1.1.1.1:dns", "https://1.1.1.1/dns-query"} {
		t.Setenv("SIIKABOT_DNS_RESOLVER", value)
		if err := loadConfig(); err == nil || !strings.Contains(err.Error(), "SIIKABOT_DNS_RESOLVER") {
			t.Errorf("SIIKABOT_DNS_RESOLVER=%s gave %v, want an error naming it", value, err)
		}
	}
}
