package llmtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Scrin/siikabot/calculate"
	"github.com/Scrin/siikabot/config"
	"github.com/Scrin/siikabot/llm"
	"github.com/Scrin/siikabot/metrics"
	"github.com/rs/zerolog/log"
)

// maxCalculationOutput is how much of what a program printed, and of its value, the model gets
const maxCalculationOutput = 4000

// CalculateToolDefinition runs a short Starlark program, so the model works things out exactly rather than in its
// head. A program runs in a child process with limits of its own (package calculate).
//
// Its results are computed from its arguments alone, so they count as what the model wrote (WrittenByModel): a URL
// the model has a program put together never counts as one it has seen.
var CalculateToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "calculate",
		Description: "Run a short program in Starlark, a dialect of Python, to work something out exactly: arithmetic, " +
			"statistics, dates and times, unit conversions, subnets, hashes and encodings. Use it rather than " +
			"working such things out yourself. You get the value of the program's last line, and what it prints. " +
			"Unlike Python: no ** (use pow), no imports, classes or exceptions; integers are exact at any size; / " +
			"gives a float, // an integer. Modules: math, time (time.now() is the current time), json. Functions: " +
			"sum, pow, round, divmod; digest(algorithm, text) with md5, sha1, sha256 or sha512; base64_encode, " +
			"base64_decode, hex_encode, hex_decode; ip_network(cidr), with network, first, last, size, prefix and " +
			"netmask; ip_in_network(address, cidr).",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"code": {
					"type": "string",
					"description": "The program"
				}
			},
			"required": ["code"]
		}`),
	},
	Handler:          handleCalculateToolCall,
	ValidityDuration: 1 * time.Hour,
	Trusted:          true,
	WrittenByModel:   true,
}

func init() {
	for _, outcome := range []string{calculate.OutcomeOK, calculate.OutcomeError, calculate.OutcomeStepLimit,
		calculate.OutcomeMemoryLimit, calculate.OutcomeTimeLimit, calculate.OutcomeBusy} {
		metrics.InitializeCalculation(outcome)
	}
}

func handleCalculateToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Code string `json:"code"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received calculate tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse calculate tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	if strings.TrimSpace(args.Code) == "" {
		return "", errors.New("code is required")
	}

	start := time.Now()
	resp, err := calculate.Run(ctx, calculate.Request{Code: args.Code, Now: start, Zone: config.Timezone})
	if err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("Failed to run a calculation")
		return "", err
	}
	metrics.RecordCalculation(resp.Outcome, time.Since(start).Seconds())
	log.Debug().Ctx(ctx).Str("outcome", resp.Outcome).Dur("duration", time.Since(start)).Msg("Ran a calculation")

	// A program that fails is the model's to fix, like a compiler's message, so it's a result rather than an error
	var sb strings.Builder
	if resp.Printed != "" {
		printed, cut := cutText(resp.Printed, maxCalculationOutput)
		sb.WriteString("Printed:\n" + strings.TrimSuffix(printed, "\n"))
		if cut {
			sb.WriteString("\n[cut short]")
		}
		sb.WriteString("\n\n")
	}
	switch resp.Outcome {
	case calculate.OutcomeOK:
		if resp.Value == "" {
			if resp.Printed == "" {
				sb.WriteString("The program ran, but its last line has no value and it printed nothing.")
			}
		} else {
			value, cut := cutText(resp.Value, maxCalculationOutput)
			sb.WriteString("Result: " + value)
			if cut {
				sb.WriteString(" [cut short]")
			}
		}
	case calculate.OutcomeStepLimit:
		fmt.Fprintf(&sb, "The program was stopped: it may take at most %d million steps. Make it do less.", calculate.MaxSteps/1_000_000)
	case calculate.OutcomeMemoryLimit, calculate.OutcomeTimeLimit:
		sb.WriteString("The program was stopped: " + resp.Error + ". Make it do less.")
	case calculate.OutcomeBusy:
		sb.WriteString("The program wasn't run: " + resp.Error + ". Try again shortly, or answer without it.")
	default:
		sb.WriteString("The program failed:\n" + resp.Error)
	}
	return strings.TrimSpace(sb.String()), nil
}
