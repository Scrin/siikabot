package llmtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/siikabot/llm"
	"github.com/rs/zerolog/log"
)

// ElectricityPricesToolDefinition gives the day-ahead electricity prices in Finland for a day.
//
// They come from Nord Pool's data portal, whose API backs its website and isn't documented, so the tool works on
// a best-effort basis. Without an account, it serves only about the last two months.
var ElectricityPricesToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "get_electricity_prices",
		Description: "Get the electricity spot prices in Finland for a day: the day-ahead market's price for each 15 " +
			"minutes, in c/kWh, without VAT and with Finland's 25.5 % VAT, with the day's average, lowest and highest. " +
			"Times are Finnish time. The next day's prices come out at about 14:15 Finnish time. Only about the last " +
			"two months can be looked up.",
		Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"date": {
						"type": "string",
						"description": "The day, as YYYY-MM-DD. Leave out for today."
					}
				}
			}`),
	},
	Handler:          handleElectricityPricesToolCall,
	ValidityDuration: 1 * time.Hour,
	Trusted:          true,
}

// electricityVATRate is the VAT on electricity in Finland. Nord Pool publishes prices without it.
const electricityVATRate = 0.255

// nordPoolArea is the bidding zone the prices are for
const nordPoolArea = "FI"

// maxCachedDeliveryDays is how many delivery days the cache keeps. A day's prices are final once published, but
// people rarely ask about more than the last week or two.
const maxCachedDeliveryDays = 14

// The date forms the tool reads, besides YYYY-MM-DD
var electricityDateFormats = []string{"2006-01-02", "02.01.2006", "2.1.2006", "January 2, 2006", "Jan 2, 2006"}

// errPricesNotPublished is a delivery day Nord Pool has no prices for yet: it answers 204
var errPricesNotPublished = errors.New("the prices aren't published yet")

// errPricesTooOld is a delivery day older than Nord Pool shares without an account: it answers 401
var errPricesTooOld = errors.New("the prices are older than Nord Pool shares")

// PriceEntry is the price of one quarter hour, in c/kWh without VAT
type PriceEntry struct {
	Time  time.Time
	Price float64
}

// deliveryDay is a CET delivery day's prices, as Nord Pool gives them
type deliveryDay struct {
	entries []PriceEntry
	// state is Nord Pool's state for the prices, such as Final
	state string
}

// The delivery days read, by their CET date
var (
	electricityPriceCache      = map[string]deliveryDay{}
	electricityPriceCacheMutex sync.Mutex
)

// nordPoolResponse is the part of Nord Pool's answer the tool reads
type nordPoolResponse struct {
	MultiAreaEntries []struct {
		DeliveryStart string             `json:"deliveryStart"`
		EntryPerArea  map[string]float64 `json:"entryPerArea"`
	} `json:"multiAreaEntries"`
	AreaStates []struct {
		State string   `json:"state"`
		Areas []string `json:"areas"`
	} `json:"areaStates"`
}

// finnishTime is the time zone the prices are shown in
func finnishTime() *time.Location {
	loc, err := time.LoadLocation("Europe/Helsinki")
	if err != nil {
		return time.FixedZone("EET", 2*3600)
	}
	return loc
}

// handleElectricityPricesToolCall gives a Finnish day's prices. A Finnish day starts an hour before the CET
// delivery day of the same date, so its prices come from two delivery days.
func handleElectricityPricesToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Date string `json:"date"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received electricity prices tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}

	loc := finnishTime()
	day, err := parseElectricityDate(args.Date, time.Now(), loc)
	if err != nil {
		return "", err
	}

	previous, previousErr := getDeliveryDay(ctx, day.AddDate(0, 0, -1).Format("2006-01-02"))
	current, err := getDeliveryDay(ctx, day.Format("2006-01-02"))
	switch {
	case errors.Is(err, errPricesNotPublished):
		return fmt.Sprintf("The electricity prices for %s aren't published yet. Nord Pool publishes the next day's "+
			"prices at about 14:15 Finnish time.", day.Format("Monday 2006-01-02")), nil
	case errors.Is(err, errPricesTooOld):
		return fmt.Sprintf("The electricity prices for %s can't be looked up: Nord Pool's data portal shares only "+
			"about the last two months.", day.Format("Monday 2006-01-02")), nil
	case err != nil:
		return "", err
	}
	// The day before is missing at the edges of what Nord Pool shares, which costs only the first hour
	if previousErr != nil && !errors.Is(previousErr, errPricesNotPublished) && !errors.Is(previousErr, errPricesTooOld) {
		return "", previousErr
	}

	var prices []PriceEntry
	for _, entry := range append(previous.entries, current.entries...) {
		if sameDay(entry.Time, day, loc) {
			prices = append(prices, entry)
		}
	}
	sort.Slice(prices, func(i, j int) bool { return prices[i].Time.Before(prices[j].Time) })

	// Prices that aren't final yet are pointed out, from either day
	state := current.state
	if state == "Final" && len(previous.entries) > 0 && previous.state != "Final" {
		state = previous.state
	}
	return formatElectricityPrices(day, prices, quartersIn(day), state, loc), nil
}

// parseElectricityDate reads the day asked for, today in Finland when none is given. A date the tool can't read is
// an error, rather than some other day's prices.
func parseElectricityDate(date string, now time.Time, loc *time.Location) (time.Time, error) {
	date = strings.TrimSpace(date)
	if date == "" {
		now = now.In(loc)
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc), nil
	}
	for _, format := range electricityDateFormats {
		if d, err := time.ParseInLocation(format, date, loc); err == nil {
			return d, nil
		}
	}
	return time.Time{}, fmt.Errorf("can't read the date %q: give it as YYYY-MM-DD", date)
}

// quartersIn is how many quarter hours a day has where it is: 96, or 92 or 100 when the clocks change
func quartersIn(day time.Time) int {
	next := time.Date(day.Year(), day.Month(), day.Day()+1, 0, 0, 0, 0, day.Location())
	return int(next.Sub(day) / (15 * time.Minute))
}

// getDeliveryDay reads a CET delivery day's prices, from the cache when it has them
func getDeliveryDay(ctx context.Context, date string) (deliveryDay, error) {
	electricityPriceCacheMutex.Lock()
	cached, found := electricityPriceCache[date]
	electricityPriceCacheMutex.Unlock()
	if found {
		log.Debug().Ctx(ctx).Str("date", date).Msg("Using cached electricity prices")
		return cached, nil
	}

	url := "https://dataportal-api.nordpoolgroup.com/api/DayAheadPrices?currency=EUR&market=DayAhead&deliveryArea=" +
		nordPoolArea + "&date=" + date
	log.Debug().Ctx(ctx).Str("url", url).Str("date", date).Msg("Fetching electricity prices")

	resp, err := fetch(ctx, url, fetchOptions{Header: http.Header{"Accept": {"application/json"}}})
	switch code := statusCode(err); {
	case code == http.StatusUnauthorized:
		log.Debug().Ctx(ctx).Str("date", date).Msg("Nord Pool doesn't share the prices of this day without an account")
		return deliveryDay{}, errPricesTooOld
	case err != nil:
		return deliveryDay{}, fmt.Errorf("failed to fetch the electricity prices for %s: %w", date, err)
	case resp.Status == http.StatusNoContent || len(resp.Body) == 0:
		log.Debug().Ctx(ctx).Str("date", date).Msg("Nord Pool has no prices for this day yet")
		return deliveryDay{}, errPricesNotPublished
	}

	var parsed nordPoolResponse
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("date", date).Msg("Failed to parse Nord Pool's electricity prices")
		return deliveryDay{}, fmt.Errorf("failed to parse the electricity prices for %s: %w", date, err)
	}

	var day deliveryDay
	for _, entry := range parsed.MultiAreaEntries {
		start, err := time.Parse(time.RFC3339, entry.DeliveryStart)
		if err != nil {
			log.Error().Ctx(ctx).Err(err).Str("delivery_start", entry.DeliveryStart).Msg("Failed to parse a delivery start time")
			continue
		}
		price, ok := entry.EntryPerArea[nordPoolArea]
		if !ok {
			continue
		}
		// From €/MWh to c/kWh
		day.entries = append(day.entries, PriceEntry{Time: start, Price: price / 10})
	}
	for _, state := range parsed.AreaStates {
		for _, area := range state.Areas {
			if area == nordPoolArea {
				day.state = state.State
			}
		}
	}
	if len(day.entries) == 0 {
		log.Debug().Ctx(ctx).Str("date", date).Msg("Nord Pool's answer has no prices for Finland")
		return deliveryDay{}, errPricesNotPublished
	}
	log.Debug().Ctx(ctx).Str("date", date).Int("price_count", len(day.entries)).Str("state", day.state).
		Msg("Fetched electricity prices")

	// Only final prices are kept: preliminary ones can still change
	if day.state == "Final" {
		cacheDeliveryDay(date, day)
	}
	return day, nil
}

// cacheDeliveryDay keeps a delivery day's prices, dropping the oldest days beyond maxCachedDeliveryDays
func cacheDeliveryDay(date string, day deliveryDay) {
	electricityPriceCacheMutex.Lock()
	defer electricityPriceCacheMutex.Unlock()
	electricityPriceCache[date] = day
	if len(electricityPriceCache) <= maxCachedDeliveryDays {
		return
	}
	dates := make([]string, 0, len(electricityPriceCache))
	for d := range electricityPriceCache {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	for _, d := range dates[:len(dates)-maxCachedDeliveryDays] {
		delete(electricityPriceCache, d)
	}
}

// withVAT is a price with Finland's VAT on electricity
func withVAT(price float64) float64 {
	return price * (1 + electricityVATRate)
}

// formatElectricityPrices writes a Finnish day's prices out for the model: the day's figures, then a row a
// quarter hour, each without VAT and with it
func formatElectricityPrices(day time.Time, prices []PriceEntry, quarters int, state string, loc *time.Location) string {
	if len(prices) == 0 {
		return fmt.Sprintf("There are no electricity prices for %s.", day.Format("Monday 2006-01-02"))
	}

	var sum float64
	lowest, highest := prices[0], prices[0]
	for _, entry := range prices {
		sum += entry.Price
		if entry.Price < lowest.Price {
			lowest = entry
		}
		if entry.Price > highest.Price {
			highest = entry
		}
	}
	average := sum / float64(len(prices))

	// On a day the clocks change, an hour repeats or is skipped, so the times say which offset they're in
	layout := "15:04"
	if quarters != 96 {
		layout = "15:04 MST"
	}
	at := func(entry PriceEntry) string { return entry.Time.In(loc).Format(layout) }

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("**Electricity spot prices in Finland, %s**\n", day.Format("Monday 2006-01-02")))
	sb.WriteString(fmt.Sprintf("Nord Pool's day-ahead prices per 15 minutes, in c/kWh, Finnish time. Each figure is "+
		"given without VAT and with VAT %.1f %%.\n", electricityVATRate*100))
	if state != "" && state != "Final" {
		sb.WriteString(fmt.Sprintf("Note: Nord Pool marks these prices as %s, not final, so they may still change.\n", state))
	}
	if missing := quarters - len(prices); missing > 0 {
		sb.WriteString(fmt.Sprintf("Note: %d of the day's %d quarter hours have no price here, so the average leaves them out.\n",
			missing, quarters))
	}
	sb.WriteString("\n")
	sb.WriteString(fmt.Sprintf("Average: %.2f / %.2f\n", average, withVAT(average)))
	sb.WriteString(fmt.Sprintf("Lowest: %.2f / %.2f at %s\n", lowest.Price, withVAT(lowest.Price), at(lowest)))
	sb.WriteString(fmt.Sprintf("Highest: %.2f / %.2f at %s\n", highest.Price, withVAT(highest.Price), at(highest)))
	sb.WriteString("\nTime: without VAT / with VAT\n")
	for _, entry := range prices {
		sb.WriteString(fmt.Sprintf("%s: %.2f / %.2f\n", at(entry), entry.Price, withVAT(entry.Price)))
	}
	return strings.TrimSuffix(sb.String(), "\n")
}
