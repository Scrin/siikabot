// Package calculate runs the programs the chat's calculate tool is given: Starlark, a dialect of Python with no
// files, network or clock of its own.
//
// Starlark's step limit counts the interpreter's steps, not what its builtins do, so a single step can allocate
// gigabytes or run for seconds: list(range(10**9)) or "x" * 10**9. So a program runs in a child process of the
// bot's own binary (Run), which limits its own memory and CPU time (RunChild), and which the parent kills when it
// runs out of time. Whatever a program does, it can't take the bot down.
package calculate

import (
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	gomath "math"
	"math/big"
	"net/netip"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.starlark.net/lib/json"
	"go.starlark.net/lib/math"
	starlarktime "go.starlark.net/lib/time"
	"go.starlark.net/starlark"
	"go.starlark.net/starlarkstruct"
	"go.starlark.net/syntax"
)

// The outcomes of a calculation
const (
	OutcomeOK = "ok"
	// OutcomeError is a program that failed: a syntax error, or an error as it ran
	OutcomeError       = "error"
	OutcomeStepLimit   = "step_limit"
	OutcomeMemoryLimit = "memory_limit"
	OutcomeTimeLimit   = "time_limit"
	// OutcomeBusy is a program that wasn't run, because as many as may run at once already were for too long
	OutcomeBusy = "busy"
)

const (
	// MaxSteps is how many of the interpreter's steps a program may take
	MaxSteps = 10_000_000
	// maxOutputBytes is the most kept of what a program prints, and of its value
	maxOutputBytes = 16 << 10
)

// Request is a program to run
type Request struct {
	Code string `json:"code"`
	// Now is what time.now() gives, the time of the turn
	Now time.Time `json:"now"`
	// Zone is the time zone time.now() gives the time in
	Zone string `json:"zone"`
}

// Response is how a program went
type Response struct {
	Outcome string `json:"outcome"`
	// Printed is what the program printed
	Printed string `json:"printed,omitempty"`
	// Value is the value of the program's last statement, when it's an expression whose value isn't None
	Value string `json:"value,omitempty"`
	// Error says what went wrong, when the outcome isn't ok
	Error string `json:"error,omitempty"`
}

// fileOptions are the Starlark the tool takes: with while loops, sets, recursion, and statements at the top level,
// which a short calculation wants
var fileOptions = &syntax.FileOptions{Set: true, While: true, TopLevelControl: true, GlobalReassign: true, Recursion: true}

// Eval runs a program in this process. Only the child process does (RunChild): run in the bot, a program could
// take its memory.
func Eval(req Request) Response {
	file, err := fileOptions.Parse("calculation.star", req.Code, 0)
	if err != nil {
		return Response{Outcome: OutcomeError, Error: err.Error()}
	}

	printed := &cappedText{max: maxOutputBytes}
	thread := &starlark.Thread{
		Name:  "calculate",
		Print: func(_ *starlark.Thread, msg string) { printed.write(msg + "\n") },
		Load: func(*starlark.Thread, string) (starlark.StringDict, error) {
			return nil, errors.New("load() isn't available: math, time and json are there already")
		},
	}
	thread.SetMaxExecutionSteps(MaxSteps)
	now := req.Now
	if loc, err := time.LoadLocation(req.Zone); err == nil && req.Zone != "" {
		now = now.In(loc)
	}
	starlarktime.SetNow(thread, func() (time.Time, error) { return now, nil })

	// The last statement's value is the program's, as in a REPL, so it's evaluated on its own
	var last syntax.Expr
	if n := len(file.Stmts); n > 0 {
		if stmt, ok := file.Stmts[n-1].(*syntax.ExprStmt); ok {
			last = stmt.X
			file.Stmts = file.Stmts[:n-1]
		}
	}
	globals := predeclared()
	if err := starlark.ExecREPLChunk(file, thread, globals); err != nil {
		return failed(err, printed.String())
	}
	resp := Response{Outcome: OutcomeOK}
	if last != nil {
		value, err := starlark.EvalExprOptions(fileOptions, thread, last, globals)
		if err != nil {
			return failed(err, printed.String())
		}
		if value != starlark.None {
			text := value.String()
			if s, ok := value.(starlark.String); ok {
				text = string(s)
			}
			resp.Value, _ = cut(text, maxOutputBytes)
		}
	}
	resp.Printed = printed.String()
	return resp
}

// failed is how a program that failed went: what it printed before, and what went wrong, with where
func failed(err error, printed string) Response {
	resp := Response{Outcome: OutcomeError, Printed: printed, Error: err.Error()}
	var evalErr *starlark.EvalError
	if errors.As(err, &evalErr) {
		resp.Error = evalErr.Backtrace()
		if strings.Contains(evalErr.Msg, "too many steps") {
			resp.Outcome = OutcomeStepLimit
		}
	}
	resp.Error, _ = cut(resp.Error, maxOutputBytes)
	return resp
}

// cappedText keeps the first so many bytes written to it
type cappedText struct {
	strings.Builder
	max int
	cut bool
}

func (c *cappedText) write(s string) {
	if c.cut {
		return
	}
	if c.Len()+len(s) > c.max {
		s, _ = cut(s, c.max-c.Len())
		c.cut = true
		c.WriteString(s + "…")
		return
	}
	c.WriteString(s)
}

// cut cuts s to at most n bytes, never inside a character
func cut(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

// predeclared are the modules and functions a program has. Starlark has no ** operator, and none of Python's sum,
// pow, round or divmod, which models write all the time, so they're here as functions.
func predeclared() starlark.StringDict {
	return starlark.StringDict{
		"math":          math.Module,
		"time":          starlarktime.Module,
		"json":          json.Module,
		"struct":        starlark.NewBuiltin("struct", starlarkstruct.Make),
		"sum":           starlark.NewBuiltin("sum", sum),
		"pow":           starlark.NewBuiltin("pow", pow),
		"round":         starlark.NewBuiltin("round", round),
		"divmod":        starlark.NewBuiltin("divmod", divmod),
		"digest":        starlark.NewBuiltin("digest", digest),
		"base64_encode": starlark.NewBuiltin("base64_encode", textFunc(func(s string) (string, error) { return base64.StdEncoding.EncodeToString([]byte(s)), nil })),
		"base64_decode": starlark.NewBuiltin("base64_decode", textFunc(decodeBase64)),
		"hex_encode":    starlark.NewBuiltin("hex_encode", textFunc(func(s string) (string, error) { return hex.EncodeToString([]byte(s)), nil })),
		"hex_decode": starlark.NewBuiltin("hex_decode", textFunc(func(s string) (string, error) {
			b, err := hex.DecodeString(s)
			return string(b), err
		})),
		"ip_network":    starlark.NewBuiltin("ip_network", ipNetwork),
		"ip_in_network": starlark.NewBuiltin("ip_in_network", ipInNetwork),
	}
}

// textFunc makes a builtin of a function from text to text
func textFunc(f func(string) (string, error)) func(*starlark.Thread, *starlark.Builtin, starlark.Tuple, []starlark.Tuple) (starlark.Value, error) {
	return func(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
		var s string
		if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &s); err != nil {
			return nil, err
		}
		out, err := f(s)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", b.Name(), err)
		}
		return starlark.String(out), nil
	}
}

// decodeBase64 decodes standard or URL-safe base64, padded or not
func decodeBase64(s string) (string, error) {
	s = strings.TrimSpace(s)
	for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding, base64.RawURLEncoding} {
		if b, err := encoding.DecodeString(s); err == nil {
			return string(b), nil
		}
	}
	return "", errors.New("not base64")
}

// digest is digest(algorithm, text): the text's digest in hex
func digest(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var algorithm, text string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 2, &algorithm, &text); err != nil {
		return nil, err
	}
	var h hash.Hash
	switch strings.ToLower(strings.ReplaceAll(algorithm, "-", "")) {
	case "md5":
		h = md5.New()
	case "sha1":
		h = sha1.New()
	case "sha256":
		h = sha256.New()
	case "sha512":
		h = sha512.New()
	default:
		return nil, fmt.Errorf("digest: unknown algorithm %q: use md5, sha1, sha256 or sha512", algorithm)
	}
	h.Write([]byte(text))
	return starlark.String(hex.EncodeToString(h.Sum(nil))), nil
}

// ipNetwork is ip_network(cidr): a network's addresses, size and mask
func ipNetwork(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var cidr string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 1, &cidr); err != nil {
		return nil, err
	}
	prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr))
	if err != nil {
		return nil, fmt.Errorf("ip_network: %w", err)
	}
	prefix = prefix.Masked()
	first := prefix.Addr()
	hostBits := first.BitLen() - prefix.Bits()

	// The last address has every host bit set
	bytes := first.AsSlice()
	for i := 0; i < hostBits; i++ {
		bytes[len(bytes)-1-i/8] |= 1 << (i % 8)
	}
	last, _ := netip.AddrFromSlice(bytes)
	size := new(big.Int).Lsh(big.NewInt(1), uint(hostBits))

	fields := starlark.StringDict{
		"network": starlark.String(prefix.String()),
		"first":   starlark.String(first.String()),
		"last":    starlark.String(last.String()),
		"size":    starlark.MakeBigInt(size),
		"prefix":  starlark.MakeInt(prefix.Bits()),
		"version": starlark.MakeInt(4),
	}
	if first.Is4() {
		mask := make([]byte, 4)
		for i := 0; i < prefix.Bits(); i++ {
			mask[i/8] |= 0x80 >> (i % 8)
		}
		netmask, _ := netip.AddrFromSlice(mask)
		fields["netmask"] = starlark.String(netmask.String())
	} else {
		fields["version"] = starlark.MakeInt(6)
	}
	return starlarkstruct.FromStringDict(starlark.String("ip_network"), fields), nil
}

// ipInNetwork is ip_in_network(address, cidr): whether a network has an address
func ipInNetwork(_ *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var address, cidr string
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 2, &address, &cidr); err != nil {
		return nil, err
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(address))
	if err != nil {
		return nil, fmt.Errorf("ip_in_network: %w", err)
	}
	prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr))
	if err != nil {
		return nil, fmt.Errorf("ip_in_network: %w", err)
	}
	return starlark.Bool(prefix.Masked().Contains(addr.Unmap())), nil
}

// sum is Python's sum(iterable, start=0)
func sum(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var iterable starlark.Iterable
	var total starlark.Value = starlark.MakeInt(0)
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "iterable", &iterable, "start?", &total); err != nil {
		return nil, err
	}
	iter := iterable.Iterate()
	defer iter.Done()
	var x starlark.Value
	for iter.Next(&x) {
		var err error
		if total, err = starlark.Binary(syntax.PLUS, total, x); err != nil {
			return nil, fmt.Errorf("sum: %w", err)
		}
	}
	return total, nil
}

// pow is Python's pow(base, exp, mod=None): exact for integers, with big results, and float otherwise
func pow(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var base, exp, mod starlark.Value = nil, nil, starlark.None
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "base", &base, "exp", &exp, "mod?", &mod); err != nil {
		return nil, err
	}
	bi, baseInt := base.(starlark.Int)
	ei, expInt := exp.(starlark.Int)
	if baseInt && expInt && ei.Sign() >= 0 {
		var m *big.Int
		if mi, ok := mod.(starlark.Int); ok {
			if mi.Sign() == 0 {
				return nil, errors.New("pow: mod is zero")
			}
			m = mi.BigInt()
		} else if mod != starlark.None {
			return nil, errors.New("pow: mod must be an integer")
		}
		// A result too large to hold is refused rather than built
		if m == nil && ei.BigInt().BitLen() > 24 || m == nil && bi.BigInt().BitLen()*int(ei.BigInt().Int64()) > 1<<24 {
			return nil, errors.New("pow: the result would be too large")
		}
		return starlark.MakeBigInt(new(big.Int).Exp(bi.BigInt(), ei.BigInt(), m)), nil
	}
	if mod != starlark.None {
		return nil, errors.New("pow: mod needs a non-negative integer exponent")
	}
	x, ok1 := starlark.AsFloat(base)
	y, ok2 := starlark.AsFloat(exp)
	if !ok1 || !ok2 {
		return nil, fmt.Errorf("pow: unsupported types %s and %s", base.Type(), exp.Type())
	}
	return starlark.Float(gomath.Pow(x, y)), nil
}

// round is Python's round(x, ndigits=None): to an integer without ndigits, half to even as Python does
func round(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var x starlark.Value
	var ndigits starlark.Value = starlark.None
	if err := starlark.UnpackArgs(b.Name(), args, kwargs, "x", &x, "ndigits?", &ndigits); err != nil {
		return nil, err
	}
	if i, ok := x.(starlark.Int); ok && ndigits == starlark.None {
		return i, nil
	}
	f, ok := starlark.AsFloat(x)
	if !ok {
		return nil, fmt.Errorf("round: unsupported type %s", x.Type())
	}
	if ndigits == starlark.None {
		return starlark.NumberToInt(starlark.Float(gomath.RoundToEven(f)))
	}
	var n int
	if err := starlark.AsInt(ndigits, &n); err != nil {
		return nil, fmt.Errorf("round: ndigits: %w", err)
	}
	if n >= 0 {
		// Rounded from the float's exact value, as Python does: round(2.675, 2) is 2.67, since 2.675 is stored as
		// a little less
		rounded, err := strconv.ParseFloat(strconv.FormatFloat(f, 'f', n, 64), 64)
		if err != nil {
			return nil, fmt.Errorf("round: %w", err)
		}
		return starlark.Float(rounded), nil
	}
	scale := gomath.Pow(10, float64(-n))
	return starlark.Float(gomath.RoundToEven(f/scale) * scale), nil
}

// divmod is Python's divmod(a, b): (a // b, a % b)
func divmod(thread *starlark.Thread, b *starlark.Builtin, args starlark.Tuple, kwargs []starlark.Tuple) (starlark.Value, error) {
	var x, y starlark.Value
	if err := starlark.UnpackPositionalArgs(b.Name(), args, kwargs, 2, &x, &y); err != nil {
		return nil, err
	}
	quotient, err := starlark.Binary(syntax.SLASHSLASH, x, y)
	if err != nil {
		return nil, fmt.Errorf("divmod: %w", err)
	}
	remainder, err := starlark.Binary(syntax.PERCENT, x, y)
	if err != nil {
		return nil, fmt.Errorf("divmod: %w", err)
	}
	return starlark.Tuple{quotient, remainder}, nil
}
