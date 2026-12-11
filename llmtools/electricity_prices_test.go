package llmtools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// The electricity prices, against Nord Pool's answers captured from its API on 2026-12-11 (testdata/nordpool)

// nordPoolFixtures serves Nord Pool's captured answers by CET delivery date. A date in unauthorized answers 401, as
// Nord Pool does for a day older than it shares without an account, and any other date without a capture answers
// 204, as Nord Pool does for a day whose prices aren't out yet. It records the dates asked for.
func nordPoolFixtures(t *testing.T, unauthorized ...string) (http.HandlerFunc, func() []string) {
	var mu sync.Mutex
	var asked []string
	handler := func(w http.ResponseWriter, r *http.Request) {
		date := r.URL.Query().Get("date")
		if area := r.URL.Query().Get("deliveryArea"); area != "FI" {
			t.Errorf("Nord Pool was asked for area %q", area)
		}
		mu.Lock()
		asked = append(asked, date)
		mu.Unlock()
		for _, d := range unauthorized {
			if d == date {
				body, _ := os.ReadFile("testdata/nordpool/fi-2026-03-29-unauthorized.json")
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write(body)
				return
			}
		}
		body, err := os.ReadFile("testdata/nordpool/fi-" + date + ".json")
		if err != nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	}
	return handler, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), asked...)
	}
}

// capturedPrices reads the Finnish prices in c/kWh from captured answers, by their start time
func capturedPrices(t *testing.T, dates ...string) map[time.Time]float64 {
	t.Helper()
	prices := map[time.Time]float64{}
	for _, date := range dates {
		body, err := os.ReadFile("testdata/nordpool/fi-" + date + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var parsed nordPoolResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			t.Fatal(err)
		}
		for _, entry := range parsed.MultiAreaEntries {
			start, _ := time.Parse(time.RFC3339, entry.DeliveryStart)
			prices[start] = entry.EntryPerArea["FI"] / 10
		}
	}
	return prices
}

// priceRows are the result's rows of prices, one a quarter hour
var priceRows = regexp.MustCompile(`(?m)^\d\d:\d\d( [A-Z]+)?: -?\d+\.\d\d / -?\d+\.\d\d$`)

// A Finnish day's prices come from two delivery days: its first hour is the last of the CET day before
func TestElectricityPricesForAFinnishDay(t *testing.T) {
	handler, _ := nordPoolFixtures(t)
	useFakeInternet(t, map[string]http.HandlerFunc{"dataportal-api.nordpoolgroup.com": handler})

	result := call(t, handleElectricityPricesToolCall, `{"date":"2026-12-12"}`)

	rows := priceRows.FindAllString(result, -1)
	if len(rows) != 96 {
		t.Fatalf("%d rows of prices, want 96:\n%s", len(rows), result)
	}
	captured := capturedPrices(t, "2026-12-11", "2026-12-12")
	// Midnight in Finland is 22:00 UTC the day before, and the CET day before has its price
	first := captured[time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC)]
	last := captured[time.Date(2026, 12, 12, 21, 45, 0, 0, time.UTC)]
	if want := fmt.Sprintf("00:00: %.2f / %.2f", first, first*1.255); rows[0] != want {
		t.Errorf("the first row is %q, want %q", rows[0], want)
	}
	if want := fmt.Sprintf("23:45: %.2f / %.2f", last, last*1.255); rows[95] != want {
		t.Errorf("the last row is %q, want %q", rows[95], want)
	}

	var sum float64
	lowest, highest := first, first
	for start, price := range captured {
		if start.Before(time.Date(2026, 12, 11, 22, 0, 0, 0, time.UTC)) || !start.Before(time.Date(2026, 12, 12, 22, 0, 0, 0, time.UTC)) {
			continue
		}
		sum += price
		lowest, highest = min(lowest, price), max(highest, price)
	}
	assertContains(t, result, "Saturday 2026-12-12", "per 15 minutes", "VAT 25.5 %",
		fmt.Sprintf("Average: %.2f / %.2f", sum/96, sum/96*1.255),
		fmt.Sprintf("Lowest: %.2f / %.2f at ", lowest, lowest*1.255),
		fmt.Sprintf("Highest: %.2f / %.2f at ", highest, highest*1.255))
	if strings.Contains(result, "Note:") {
		t.Errorf("a whole, final day has a note:\n%s", result)
	}
}

// When the clocks go back, the Finnish day has 25 hours, and the repeated hour's times say which offset they're in
func TestElectricityPricesWhenTheClocksGoBack(t *testing.T) {
	handler, _ := nordPoolFixtures(t)
	useFakeInternet(t, map[string]http.HandlerFunc{"dataportal-api.nordpoolgroup.com": handler})

	result := call(t, handleElectricityPricesToolCall, `{"date":"2026-10-25"}`)
	if rows := priceRows.FindAllString(result, -1); len(rows) != 100 {
		t.Errorf("%d rows of prices, want 100:\n%s", len(rows), result)
	}
	assertContains(t, result, "\n03:00 EEST: ", "\n03:00 EET: ", "\n00:00 EEST: ", "\n23:45 EET: ")
	if strings.Contains(result, "Note:") {
		t.Errorf("a whole day has a note:\n%s", result)
	}
}

// When the clocks go forward, the Finnish day has 23 hours. Nord Pool no longer shares March 2026, so the day is
// built in the shape of its answers.
func TestElectricityPricesWhenTheClocksGoForward(t *testing.T) {
	useFakeInternet(t, map[string]http.HandlerFunc{"dataportal-api.nordpoolgroup.com": nordPoolAPI(t)})

	result := call(t, handleElectricityPricesToolCall, `{"date":"2026-03-29"}`)
	if rows := priceRows.FindAllString(result, -1); len(rows) != 92 {
		t.Errorf("%d rows of prices, want 92:\n%s", len(rows), result)
	}
	if strings.Contains(result, "03:00 ") {
		t.Errorf("the skipped hour has prices:\n%s", result)
	}
	if strings.Contains(result, "Note:") {
		t.Errorf("a whole day has a note:\n%s", result)
	}
}

// A day whose prices aren't out yet, and one older than Nord Pool shares, are explained rather than failing
func TestElectricityPricesNobodyHasYet(t *testing.T) {
	handler, _ := nordPoolFixtures(t, "2026-03-29", "2026-03-28")
	useFakeInternet(t, map[string]http.HandlerFunc{"dataportal-api.nordpoolgroup.com": handler})

	tomorrow := call(t, handleElectricityPricesToolCall, `{"date":"2026-12-13"}`)
	assertContains(t, tomorrow, "Sunday 2026-12-13 aren't published yet", "14:15")

	old := call(t, handleElectricityPricesToolCall, `{"date":"2026-03-29"}`)
	assertContains(t, old, "last two months")
	for _, result := range []string{tomorrow, old} {
		if strings.Contains(result, "204") || strings.Contains(result, "401") {
			t.Errorf("the result shows an HTTP status: %s", result)
		}
	}
}

// The oldest day Nord Pool shares is shown without the first hour, which the day before it would have had
func TestElectricityPricesAtTheEdgeOfWhatNordPoolShares(t *testing.T) {
	handler, _ := nordPoolFixtures(t, "2026-12-11")
	useFakeInternet(t, map[string]http.HandlerFunc{"dataportal-api.nordpoolgroup.com": handler})

	result := call(t, handleElectricityPricesToolCall, `{"date":"2026-12-12"}`)
	if rows := priceRows.FindAllString(result, -1); len(rows) != 92 || !strings.HasPrefix(rows[0], "01:00: ") {
		t.Errorf("%d rows of prices, want 92 from 01:00:\n%s", len(rows), result)
	}
	assertContains(t, result, "Note: 4 of the day's 96 quarter hours have no price here")
}

// Final prices are kept, so asking for the same day again doesn't ask Nord Pool again. Preliminary ones are asked
// for again, and said to be preliminary.
func TestElectricityPricesCache(t *testing.T) {
	handler, asked := nordPoolFixtures(t)
	var preliminary bool
	useFakeInternet(t, map[string]http.HandlerFunc{"dataportal-api.nordpoolgroup.com": func(w http.ResponseWriter, r *http.Request) {
		if !preliminary || r.URL.Query().Get("date") != "2026-12-12" {
			handler(w, r)
			return
		}
		// Recorded as asked for, with the answer replaced
		recorder := httptest.NewRecorder()
		handler(recorder, r)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.Replace(recorder.Body.String(), `"state":"Final"`, `"state":"Preliminary"`, 1)))
	}})

	call(t, handleElectricityPricesToolCall, `{"date":"2026-12-12"}`)
	call(t, handleElectricityPricesToolCall, `{"date":"2026-12-12"}`)
	if got := strings.Join(asked(), " "); got != "2026-12-11 2026-12-12" {
		t.Errorf("Nord Pool was asked for %s, want each day once", got)
	}

	electricityPriceCacheMutex.Lock()
	delete(electricityPriceCache, "2026-12-12")
	electricityPriceCacheMutex.Unlock()
	preliminary = true
	assertContains(t, call(t, handleElectricityPricesToolCall, `{"date":"2026-12-12"}`), "Note: Nord Pool marks these prices as Preliminary")
	call(t, handleElectricityPricesToolCall, `{"date":"2026-12-12"}`)
	if got := strings.Join(asked(), " "); got != "2026-12-11 2026-12-12 2026-12-12 2026-12-12" {
		t.Errorf("Nord Pool was asked for %s, want preliminary prices asked for each time", got)
	}
}

// The cache keeps the latest delivery days only
func TestElectricityPriceCacheIsBounded(t *testing.T) {
	handler, _ := nordPoolFixtures(t)
	useFakeInternet(t, map[string]http.HandlerFunc{"dataportal-api.nordpoolgroup.com": handler})

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range maxCachedDeliveryDays + 5 {
		cacheDeliveryDay(start.AddDate(0, 0, i).Format("2006-01-02"), deliveryDay{state: "Final"})
	}
	electricityPriceCacheMutex.Lock()
	defer electricityPriceCacheMutex.Unlock()
	if len(electricityPriceCache) != maxCachedDeliveryDays {
		t.Errorf("the cache keeps %d days, want %d", len(electricityPriceCache), maxCachedDeliveryDays)
	}
	if _, kept := electricityPriceCache["2026-01-01"]; kept {
		t.Error("the cache kept its oldest day")
	}
}

func TestQuartersIn(t *testing.T) {
	loc := finnishTime()
	for date, want := range map[string]int{"2026-12-12": 96, "2026-03-29": 92, "2026-10-25": 100} {
		day, _ := time.ParseInLocation("2006-01-02", date, loc)
		if got := quartersIn(day); got != want {
			t.Errorf("quartersIn(%s) = %d, want %d", date, got, want)
		}
	}
}

// Today is the Finnish date, whatever the time in UTC
func TestParseElectricityDate(t *testing.T) {
	loc := finnishTime()
	// 23:30 UTC is already the next day in Finland
	now := time.Date(2026, 12, 11, 23, 30, 0, 0, time.UTC)
	if day, err := parseElectricityDate("", now, loc); err != nil || day.Format("2006-01-02") != "2026-12-12" {
		t.Errorf("today is %v, %v; want 2026-12-12", day, err)
	}
	if _, err := handleElectricityPricesToolCall(context.Background(), `{"date":"next friday"}`); err == nil {
		t.Error("a date the tool can't read gave no error")
	}
}
