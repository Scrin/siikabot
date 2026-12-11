package llmtools

import (
	"context"
	"strings"
	"testing"

	"github.com/Scrin/siikabot/calculate"
)

// The calculate tool, running programs in child processes of the test binary (TestMain)

func TestCalculate(t *testing.T) {
	useTimezone(t, "Europe/Helsinki")

	for arguments, want := range map[string]string{
		`{"code":"pow(2, 100)"}`:                         "Result: 1267650600228229401496703205376",
		`{"code":"print('a')\nprint('b')\n1 + 1"}`:       "Printed:\na\nb\n\nResult: 2",
		`{"code":"x = 1"}`:                               "The program ran, but its last line has no value and it printed nothing.",
		`{"code":"ip_network('10.0.0.0/22').size"}`:      "Result: 1024",
		`{"code":"time.now().format('MST')"}`:            "Result: EET",
		`{"code":"1 / 0"}`:                               "The program failed:\nTraceback",
		`{"code":"2 ** 8"}`:                              "The program failed:\ncalculation.star:1:5: got '**'",
		`{"code":"i = 0\nwhile True:\n    i += 1"}`:      "The program was stopped: it may take at most 10 million steps.",
		`{"code":"x = list(range(100000000))"}`:          "The program was stopped: the program used more than the 256 MB of memory it may.",
		`{"code":"for i in range(5000):\n    print(i)"}`: "[cut short]",
	} {
		if strings.Contains(want, "MB of memory") && !calculate.MemoryLimited {
			// A build with the race detector doesn't limit memory, and the program would take it all
			continue
		}
		result, err := handleCalculateToolCall(context.Background(), arguments)
		if strings.Contains(want, "million steps") && !calculate.MemoryLimited && strings.Contains(result, "took longer") {
			// The race detector slows a program so much that it can run out of time before steps
			continue
		}
		if err != nil || !strings.Contains(result, want) {
			t.Errorf("calculate(%s) = %q, %v; want %q", arguments, result, err, want)
		}
		if len(result) > 4096+200 {
			t.Errorf("calculate(%s) gave %d bytes", arguments, len(result))
		}
	}
	if _, err := handleCalculateToolCall(context.Background(), `{"code":"  "}`); err == nil {
		t.Error("an empty program gave no error")
	}
}

// Its results are computed from what the model wrote, so they count as the model's own writing
func TestCalculateIsWrittenByTheModel(t *testing.T) {
	if !CalculateToolDefinition.Trusted || !CalculateToolDefinition.WrittenByModel {
		t.Errorf("calculate is Trusted %v and WrittenByModel %v, want both", CalculateToolDefinition.Trusted,
			CalculateToolDefinition.WrittenByModel)
	}
}
