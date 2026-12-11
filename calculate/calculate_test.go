package calculate

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The test binary is the child: Run starts it again with childArg
func TestMain(m *testing.M) {
	if IsChild() {
		RunChild()
	}
	os.Exit(m.Run())
}

func eval(code string) Response {
	return Eval(Request{Code: code, Now: time.Date(2026, 12, 11, 18, 30, 0, 0, time.UTC), Zone: "Europe/Helsinki"})
}

func TestEval(t *testing.T) {
	for _, test := range []struct {
		code, value, printed string
	}{
		{"pow(2, 100)", "1267650600228229401496703205376", ""},
		{"pow(2, 0.5)", "1.4142135623730951", ""},
		{"pow(3, 200, 1000)", "1", ""},
		{"round(2.675, 2), round(2.5), round(3.5), round(7)", "(2.67, 2, 4, 7)", ""},
		{"divmod(17, 5)", "(3, 2)", ""},
		{"sum([0.5, 1.5], 10)", "12.0", ""},
		{"7 / 2", "3.5", ""},
		{"7 // 2", "3", ""},
		{"x = [n * n for n in range(10)]\nsum(x)", "285", ""},
		{"print('hello')\nprint(1 + 1)", "", "hello\n2\n"},
		{"s = 'siika'\ns.upper()", "SIIKA", ""},
		{"math.sqrt(2)", "1.4142135623730951", ""},
		{"math.floor(math.pi * 100) / 100", "3.14", ""},
		// The turn's time, in the bot's time zone
		{"str(time.now())", "2026-12-11 20:30:00 +0200 EET", ""},
		{"d = time.time(year=2026, month=12, day=24, location='Europe/Helsinki') - time.now()\nd.hours", "291.5", ""},
		{"time.parse_time('2026-03-29T03:30:00+03:00').unix", "1774744200", ""},
		{"json.encode({'a': [1, 2]})", `{"a":[1,2]}`, ""},
		{"json.decode('{\"x\": 1.5}')['x'] * 2", "3.0", ""},
		{"digest('sha256', 'siika')", "d3327674b399599633250627b1248c9e9e1291327830604cac63a450d627705e", ""},
		{"digest('md5', '')", "d41d8cd98f00b204e9800998ecf8427e", ""},
		{"base64_encode('siika')", "c2lpa2E=", ""},
		{"base64_decode('c2lpa2E')", "siika", ""},
		{"hex_decode(hex_encode('ä'))", "ä", ""},
		{"n = ip_network('192.168.1.77/26')\n(n.network, n.first, n.last, n.size, n.netmask)",
			`("192.168.1.64/26", "192.168.1.64", "192.168.1.127", 64, "255.255.255.192")`, ""},
		{"n = ip_network('2001:db8::/32')\n(n.last, n.size, n.version)",
			`("2001:db8:ffff:ffff:ffff:ffff:ffff:ffff", 79228162514264337593543950336, 6)`, ""},
		{"ip_in_network('10.1.2.3', '10.0.0.0/8'), ip_in_network('11.0.0.1', '10.0.0.0/8')", "(True, False)", ""},
		{"x = 1", "", ""},
		{"def f(n):\n    return 1 if n < 2 else n * f(n - 1)\nf(20)", "2432902008176640000", ""},
		{"i = 0\nwhile i < 5:\n    i += 1\ni", "5", ""},
	} {
		resp := eval(test.code)
		if resp.Outcome != OutcomeOK || resp.Value != test.value || resp.Printed != test.printed {
			t.Errorf("Eval(%q) = %+v, want value %q and printed %q", test.code, resp, test.value, test.printed)
		}
	}
}

func TestEvalErrors(t *testing.T) {
	for code, want := range map[string]string{
		"1 +":                    "got end of file, want primary expression",
		"print('before')\n1 / 0": "floating-point division by zero",
		"undefined_name":         "undefined: undefined_name",
		"load('x.star', 'y')":    "load() isn't available",
		"digest('crc32', 'x')":   "unknown algorithm",
		"2 ** 10":                "got '**', want newline",
		"pow(10, 1000000000)":    "too large",
		"ip_network('10.0.0.0')": "ip_network:",
	} {
		resp := eval(code)
		if resp.Outcome != OutcomeError || !strings.Contains(resp.Error, want) {
			t.Errorf("Eval(%q) = %+v, want an error with %q", code, resp, want)
		}
	}
	// What was printed before the error is kept
	if resp := eval("print('before')\n1 / 0"); resp.Printed != "before\n" {
		t.Errorf("the output before an error is %q", resp.Printed)
	}
	if resp := eval("x = 0\nwhile True:\n    x += 1"); resp.Outcome != OutcomeStepLimit {
		t.Errorf("an endless loop gave %+v, want the step limit", resp)
	}
}

// Output is cut, however much a program prints or returns
func TestEvalCutsOutput(t *testing.T) {
	resp := eval("for i in range(100000):\n    print('line', i)\n'x' * 100000")
	if len(resp.Printed) > maxOutputBytes+10 || len(resp.Value) > maxOutputBytes || !strings.HasSuffix(resp.Printed, "…") {
		t.Errorf("the output is %d and %d bytes", len(resp.Printed), len(resp.Value))
	}
}

// A program runs in a child process, which a program that would take the bot's memory or time only kills
func TestRun(t *testing.T) {
	ctx := context.Background()
	resp, err := Run(ctx, Request{Code: "pow(2, 64)", Now: time.Now(), Zone: "UTC"})
	if err != nil || resp.Outcome != OutcomeOK || resp.Value != "18446744073709551616" {
		t.Errorf("Run(pow(2, 64)) = %+v, %v", resp, err)
	}

	for code, want := range map[string]string{
		// Builtins allocate beyond what the step limit counts
		"x = list(range(100000000))":     OutcomeMemoryLimit,
		"x = [0] * 100000000":            OutcomeMemoryLimit,
		"x = 'ab' * 500000000":           OutcomeMemoryLimit,
		"x = 0\nwhile True:\n    x += 1": OutcomeStepLimit,
		"1 / 0":                          OutcomeError,
	} {
		if want == OutcomeMemoryLimit && !MemoryLimited {
			// A build with the race detector doesn't limit memory, and the program would take it all
			continue
		}
		resp, err := Run(ctx, Request{Code: code, Now: time.Now(), Zone: "UTC"})
		if want == OutcomeStepLimit && !MemoryLimited && resp.Outcome == OutcomeTimeLimit {
			// The race detector slows a program so much that it can run out of time before steps
			continue
		}
		if err != nil || resp.Outcome != want {
			t.Errorf("Run(%q) = %+v, %v; want %s", code, resp, err, want)
		}
	}
}

// A child that died of its memory limit is told from one that crashed, whichever way Go's runtime died
func TestOutOfMemory(t *testing.T) {
	for stderr, want := range map[string]bool{
		"fatal error: runtime: out of memory\n\nruntime stack:":                                                             true,
		"SIGSEGV: segmentation violation\nPC=0x43d81c m=0 sigcode=1 addr=0x0\n\ngoroutine 0 [idle]:":                        true,
		"runtime: cannot allocate memory":                                                                                   true,
		"panic: runtime error: invalid memory address or nil pointer dereference\n[signal SIGSEGV: segmentation violation]": false,
		"calculate: can't read the request: EOF":                                                                            false,
	} {
		if got := outOfMemory(stderr); got != want {
			t.Errorf("outOfMemory(%q) = %v, want %v", stderr, got, want)
		}
	}
}

// A child gets none of the bot's configuration, which holds secrets
func TestChildEnv(t *testing.T) {
	t.Setenv("SIIKABOT_LLM_API_KEY", "secret")
	t.Setenv("SIIKABOT_E2E_NET", "http://127.0.0.1:1")
	env := strings.Join(childEnv(), "\n")
	if strings.Contains(env, "secret") || !strings.Contains(env, "SIIKABOT_E2E_NET=") {
		t.Errorf("a child's environment is %q", env)
	}
}

// A turn that ends stops its calculation
func TestRunStopsWithTheTurn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := Run(ctx, Request{Code: "x = sorted([i * 7919 % 1000003 for i in range(3000000)])", Now: time.Now()})
	if err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("a calculation outlived its turn: %v after %s", err, time.Since(start))
	}
}

// childrenRunning finds this process's children that are calculations, by their PIDs
func childrenRunning(t *testing.T) []string {
	t.Helper()
	tasks, _ := filepath.Glob("/proc/self/task/*/children")
	var children []string
	for _, task := range tasks {
		content, _ := os.ReadFile(task)
		for _, pid := range strings.Fields(string(content)) {
			cmdline, _ := os.ReadFile("/proc/" + pid + "/cmdline")
			if strings.Contains(string(cmdline), childArg) {
				children = append(children, pid)
			}
		}
	}
	return children
}

// However many people ask at once, only so many calculations run at once, so together they can't take more than
// so much memory. Each is the first the kernel kills should memory run out anyway.
func TestRunLimitsConcurrency(t *testing.T) {
	// A program that runs for a while, well within its steps
	program := "x = 0\nfor i in range(400000):\n    x += i\nx"
	var wg sync.WaitGroup
	results := make([]Response, 6)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := Run(context.Background(), Request{Code: program, Now: time.Now()})
			if err != nil {
				t.Error(err)
			}
			results[i] = resp
		}()
	}

	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	most, scores := 0, map[string]string{}
	for sampling := true; sampling; {
		select {
		case <-done:
			sampling = false
		case <-time.After(5 * time.Millisecond):
			children := childrenRunning(t)
			most = max(most, len(children))
			for _, pid := range children {
				if score, err := os.ReadFile("/proc/" + pid + "/oom_score_adj"); err == nil && len(score) > 0 {
					scores[pid] = strings.TrimSpace(string(score))
				}
			}
		}
	}
	for _, resp := range results {
		if resp.Outcome != OutcomeOK || resp.Value != "79999800000" {
			t.Errorf("a calculation gave %+v", resp)
		}
	}
	t.Logf("at most %d calculations ran at once, with oom_score_adj %v", most, scores)
	if most > MaxConcurrent || most == 0 {
		t.Errorf("%d calculations ran at once, want at most %d", most, MaxConcurrent)
	}
	for pid, score := range scores {
		// A child's score is 1000 once it has set it; one sampled just as it started may not have yet
		if score != "1000" && score != "0" {
			t.Errorf("child %s has oom_score_adj %s, want 1000", pid, score)
		}
	}
	if !slices.Contains(slices.Collect(maps.Values(scores)), "1000") {
		t.Errorf("no child had set its oom_score_adj to 1000: %v", scores)
	}
}

// A calculation that waits too long for its turn isn't run, and says why
func TestRunWhenBusy(t *testing.T) {
	previous := maxWait
	maxWait = 100 * time.Millisecond
	for range MaxConcurrent {
		slots <- struct{}{}
	}
	t.Cleanup(func() {
		maxWait = previous
		for range MaxConcurrent {
			<-slots
		}
	})

	resp, err := Run(context.Background(), Request{Code: "1 + 1", Now: time.Now()})
	if err != nil || resp.Outcome != OutcomeBusy || !strings.Contains(resp.Error, "already running") {
		t.Errorf("a calculation while others run gave %+v, %v", resp, err)
	}
}
