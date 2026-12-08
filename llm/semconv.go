package llm

import "strings"

// Span attribute names for generative AI calls.
//
// Defined here rather than taken from a semconv module on purpose: the GenAI conventions are still
// marked Development upstream and moved repositories in 2026. The names are those of the conventions
// that aigw follows on its own spans (v0.1.0), so a query by model or token count reads the bot's
// spans and the gateway's alike.
const (
	attrOperationName     = "gen_ai.operation.name"
	attrProviderName      = "gen_ai.provider.name"
	attrRequestModel      = "gen_ai.request.model"
	attrResponseModel     = "gen_ai.response.model"
	attrInputTokens       = "gen_ai.usage.input_tokens"
	attrOutputTokens      = "gen_ai.usage.output_tokens"
	attrCachedInputTokens = "gen_ai.usage.cache_read.input_tokens"
	attrFinishReason      = "gen_ai.response.finish_reasons"

	// Ours, namespaced because the conventions have no equivalent. The conventions don't define cost
	// attributes yet, and aigw records its own under aigw.cost.* on its span.
	attrAttempt      = "siikabot.gen_ai.attempt"
	attrCost         = "siikabot.gen_ai.cost"
	attrCostCurrency = "siikabot.gen_ai.cost_currency"
)

// operationChat is the only GenAI operation this bot performs
const operationChat = "chat"

// providerFromModel derives the provider from a model id such as "deepseek/deepseek-v4-pro": its
// first segment, which names the backend aigw routes the request to.
//
// aigw's backends are named after their providers, as Cloudflare's were, so the prefix is the
// provider. Calls then break down by provider in Tempo's span metrics, which use
// gen_ai.provider.name as a dimension. aigw writes the same name on its own spans when a backend
// sets provider, and "openai", the API it speaks, when it doesn't.
func providerFromModel(model string) string {
	if provider, _, found := strings.Cut(model, "/"); found {
		return provider
	}
	return model
}
