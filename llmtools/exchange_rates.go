package llmtools

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/siikabot/llm"
	"github.com/rs/zerolog/log"
)

// ExchangeRatesToolDefinition converts between currencies at the European Central Bank's reference rates, today's
// or those of a day in the last 90 days
var ExchangeRatesToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "get_exchange_rates",
		Description: "Convert between currencies at the European Central Bank's reference rates: the latest, or a " +
			"day's in the last 90 days. The ECB publishes them for about 30 currencies against the euro at about " +
			"16:00 CET on working days; rates between two other currencies are worked out through the euro. No " +
			"cryptocurrencies.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"from": {
					"type": "string",
					"description": "The currency to convert from, such as USD (default EUR)"
				},
				"to": {
					"type": "string",
					"description": "The currency or currencies to convert to, such as SEK or USD,GBP,JPY. Leave out for every currency."
				},
				"amount": {
					"type": "number",
					"description": "How much to convert (default 1)"
				},
				"date": {
					"type": "string",
					"description": "YYYY-MM-DD, a day in the last 90 days. Leave out for the latest rates."
				}
			}
		}`),
	},
	Handler:          handleExchangeRatesToolCall,
	ValidityDuration: 1 * time.Hour,
	Trusted:          true,
}

const (
	// ecbDaily has the latest day's rates, and ecbHistory those of the last 90 days
	ecbDaily   = "https://www.ecb.europa.eu/stats/eurofxref/eurofxref-daily.xml"
	ecbHistory = "https://www.ecb.europa.eu/stats/eurofxref/eurofxref-hist-90d.xml"
	// ecbCacheDuration is how long the rates are kept. The ECB publishes once a working day.
	ecbCacheDuration = 1 * time.Hour
)

// ecbEnvelope is the ECB's file of rates, a day's or several days'
type ecbEnvelope struct {
	XMLName xml.Name  `xml:"Envelope"`
	Days    []ecbCube `xml:"Cube>Cube"`
}

// ecbCube is a day's rates
type ecbCube struct {
	Time  string         `xml:"time,attr"`
	Rates []ecbRateEntry `xml:"Cube"`
}

type ecbRateEntry struct {
	Currency string  `xml:"currency,attr"`
	Rate     float64 `xml:"rate,attr"`
}

// The ECB's files read lately, by URL
var (
	exchangeRatesCache      = map[string]cachedRates{}
	exchangeRatesCacheMutex sync.Mutex
)

type cachedRates struct {
	days []ecbCube
	read time.Time
}

// handleExchangeRatesToolCall handles exchange rates tool calls
func handleExchangeRatesToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		From   string   `json:"from"`
		To     string   `json:"to"`
		Amount *float64 `json:"amount"`
		Date   string   `json:"date"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received exchange rates tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse exchange rates tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	amount := 1.0
	if args.Amount != nil {
		amount = *args.Amount
	}
	if amount <= 0 {
		return "", fmt.Errorf("amount must be more than zero")
	}

	var day ecbCube
	note := ""
	date := strings.TrimSpace(args.Date)
	if date == "" {
		days, err := getExchangeRates(ctx, ecbDaily)
		if err != nil {
			return "", err
		}
		if len(days) == 0 {
			return "", fmt.Errorf("the ECB's latest rates are empty")
		}
		day = days[0]
	} else {
		asked, err := time.Parse("2006-01-02", date)
		if err != nil {
			return "", fmt.Errorf("can't read the date %q: give it as YYYY-MM-DD", args.Date)
		}
		days, err := getExchangeRates(ctx, ecbHistory)
		if err != nil {
			return "", err
		}
		// The latest working day on or before the date
		found := false
		for _, d := range days {
			if d.Time <= date {
				if !found || d.Time > day.Time {
					day, found = d, true
				}
			}
		}
		oldest := ""
		for _, d := range days {
			if oldest == "" || d.Time < oldest {
				oldest = d.Time
			}
		}
		switch {
		case !found || (date < oldest):
			return fmt.Sprintf("The tool has the ECB's rates from %s on, the last 90 days, not for %s.", oldest, date), nil
		case day.Time != date:
			note = fmt.Sprintf("The ECB published no rates on %s, %s: these are from %s, the working day before.",
				date, asked.Weekday(), day.Time)
		}
	}

	// Rates against the euro, the euro's own included
	rates := map[string]float64{"EUR": 1}
	for _, r := range day.Rates {
		rates[r.Currency] = r.Rate
	}
	currencies := make([]string, 0, len(rates))
	for c := range rates {
		currencies = append(currencies, c)
	}
	sort.Strings(currencies)

	from := strings.ToUpper(strings.TrimSpace(args.From))
	if from == "" {
		from = "EUR"
	}
	if _, ok := rates[from]; !ok {
		return fmt.Sprintf("The ECB has no rate for %q. It has: %s.", from, strings.Join(currencies, ", ")), nil
	}
	var to []string
	for _, c := range strings.FieldsFunc(strings.ToUpper(args.To), func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		if _, ok := rates[c]; !ok {
			return fmt.Sprintf("The ECB has no rate for %q. It has: %s.", c, strings.Join(currencies, ", ")), nil
		}
		to = append(to, c)
	}
	if len(to) == 0 {
		for _, c := range currencies {
			if c != from {
				to = append(to, c)
			}
		}
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "**The ECB's reference rates of %s**\n", day.Time)
	if note != "" {
		sb.WriteString(note + "\n")
	}
	if from != "EUR" && (len(to) > 1 || to[0] != "EUR") {
		sb.WriteString("Rates between currencies other than the euro are worked out through the euro.\n")
	}
	sb.WriteString("\n")
	for _, c := range to {
		// The ECB gives how much of a currency a euro buys
		converted := amount / rates[from] * rates[c]
		fmt.Fprintf(&sb, "%s %s = %s %s\n", strconv.FormatFloat(amount, 'f', -1, 64), from, formatAmount(converted, amount == 1), c)
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// formatAmount writes a converted amount: a rate, what 1 of a currency is worth, with 4 decimals, and money with
// 2, or 6 when it's less than a cent
func formatAmount(v float64, rate bool) string {
	switch {
	case v < 0.01:
		return fmt.Sprintf("%.6f", v)
	case rate:
		return fmt.Sprintf("%.4f", v)
	}
	return fmt.Sprintf("%.2f", v)
}

// getExchangeRates reads one of the ECB's files, the days newest first, from the cache when it was read lately
func getExchangeRates(ctx context.Context, url string) ([]ecbCube, error) {
	exchangeRatesCacheMutex.Lock()
	cached, ok := exchangeRatesCache[url]
	exchangeRatesCacheMutex.Unlock()
	if ok && time.Since(cached.read) < ecbCacheDuration {
		log.Debug().Ctx(ctx).Str("url", url).Msg("Using cached exchange rates")
		return cached.days, nil
	}

	log.Debug().Ctx(ctx).Str("url", url).Msg("Fetching exchange rates from ECB")
	var envelope ecbEnvelope
	if err := getXML(ctx, url, fetchOptions{}, &envelope); err != nil {
		return nil, fmt.Errorf("failed to read the ECB's exchange rates: %w", err)
	}
	sort.Slice(envelope.Days, func(i, j int) bool { return envelope.Days[i].Time > envelope.Days[j].Time })
	log.Debug().Ctx(ctx).Int("day_count", len(envelope.Days)).Msg("Successfully fetched exchange rates")

	exchangeRatesCacheMutex.Lock()
	exchangeRatesCache[url] = cachedRates{days: envelope.Days, read: time.Now()}
	exchangeRatesCacheMutex.Unlock()
	return envelope.Days, nil
}
