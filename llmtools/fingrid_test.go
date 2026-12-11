package llmtools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// The Fingrid tool, against a day of Fingrid's answer captured on 2026-12-11, trimmed to the first point of each
// hour (testdata/fingrid). Other days are that day moved, so they keep its shape.

// fingridCaptured is the captured day, 2026-12-10 in Finnish time
func fingridCaptured(t *testing.T) map[string][]map[string]any {
	t.Helper()
	body, err := os.ReadFile("testdata/fingrid/fingrid-2026-12-10.json")
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(body, &parsed); err != nil {
		t.Fatal(err)
	}
	series := map[string][]map[string]any{}
	for key, raw := range parsed {
		var points []map[string]any
		if json.Unmarshal(raw, &points) == nil {
			series[key] = points
		}
	}
	return series
}

// fingridAPI serves the Finnish days asked for, from start to the day before end, as Fingrid's endpoint does: the
// captured day moved to each of them, without the series in leave. It records the start dates asked for.
func fingridAPI(t *testing.T, asked *[]string, leave ...string) http.HandlerFunc {
	captured := fingridCaptured(t)
	loc := finnishTime()
	capturedDay := time.Date(2026, 12, 10, 0, 0, 0, 0, loc)
	var mu sync.Mutex
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		*asked = append(*asked, r.URL.Query().Get("start"))
		mu.Unlock()
		start, err1 := time.ParseInLocation("2006-01-02", r.URL.Query().Get("start"), loc)
		end, err2 := time.ParseInLocation("2006-01-02", r.URL.Query().Get("end"), loc)
		if err1 != nil || err2 != nil || !end.After(start) {
			t.Errorf("Fingrid was asked for %s", r.URL.RawQuery)
		}
		answer := map[string][]map[string]any{}
		for key, points := range captured {
			for _, skip := range leave {
				if key == skip {
					points = nil
				}
			}
			answer[key] = []map[string]any{}
			for day := start; day.Before(end); day = day.AddDate(0, 0, 1) {
				shift := day.Sub(capturedDay)
				for _, p := range points {
					at, _ := time.Parse(time.RFC3339, p["startTime"].(string))
					moved := map[string]any{}
					for k, v := range p {
						moved[k] = v
					}
					moved["startTime"] = at.Add(shift).UTC().Format(time.RFC3339)
					answer[key] = append(answer[key], moved)
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}
}

// capturedValue is a series' value at a time in the captured day
func capturedValue(t *testing.T, key string, at time.Time) float64 {
	t.Helper()
	for _, p := range fingridCaptured(t)[key] {
		if p["startTime"] == at.UTC().Format(time.RFC3339) {
			return p["value"].(float64)
		}
	}
	t.Fatalf("the captured day has no %s at %s", key, at)
	return 0
}

func TestFingridPowerStats(t *testing.T) {
	useTimezone(t, "Europe/Helsinki")
	var asked []string
	useFakeInternet(t, map[string]http.HandlerFunc{"www.fingrid.fi": fingridAPI(t, &asked)})

	result := call(t, handleFingridToolCall, `{"start":"2026-12-10 12:00"}`)
	at := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	assertContains(t, result, "**Finland's power system at 2026-12-10 12:00 EET**",
		fmt.Sprintf("Consumption: %.0f", capturedValue(t, "Consumption", at)),
		fmt.Sprintf("Wind: %.0f", capturedValue(t, "WindPower", at)),
		fmt.Sprintf("Net export (negative is import): %.0f", capturedValue(t, "NetImportExport", at)),
		fmt.Sprintf("CO₂ of consumption: %.1f gCO₂/kWh", capturedValue(t, "ConsumptionEmissionCo2", at)),
		"Battery discharging: ")
	if len(asked) != 1 || asked[0] != "2026-12-10" {
		t.Errorf("Fingrid was asked for %q", asked)
	}
	// A past day's figures are final, so they're kept
	call(t, handleFingridToolCall, `{"start":"2026-12-10 15:00"}`)
	if len(asked) != 1 {
		t.Errorf("Fingrid was asked again for a day it had given: %q", asked)
	}
	// A moment in the past without figures near it is explained
	assertContains(t, call(t, handleFingridToolCall, `{"start":"2026-12-10 12:30"}`), "Fingrid has no figures within 10m0s")
}

// Just after midnight Finnish time, the day to ask Fingrid for is the Finnish day, which is the day before in UTC
// (B18)
func TestFingridAskForTheFinnishDay(t *testing.T) {
	useTimezone(t, "Europe/Helsinki")
	var asked []string
	useFakeInternet(t, map[string]http.HandlerFunc{"www.fingrid.fi": fingridAPI(t, &asked)})

	result := call(t, handleFingridToolCall, `{"start":"2026-12-10 01:00"}`)
	if len(asked) == 0 || asked[0] != "2026-12-10" {
		t.Errorf("for 01:00 on 10.12. Fingrid was asked for %q, want the Finnish day 2026-12-10", asked)
	}
	assertContains(t, result, "at 2026-12-10 01:00 EET", fmt.Sprintf("Consumption: %.0f",
		capturedValue(t, "Consumption", time.Date(2026, 12, 9, 23, 0, 0, 0, time.UTC))))
}

// A range of up to a day comes hour by hour, a longer one day by day, each with its means and extremes
func TestFingridRanges(t *testing.T) {
	useTimezone(t, "Europe/Helsinki")
	var asked []string
	useFakeInternet(t, map[string]http.HandlerFunc{"www.fingrid.fi": fingridAPI(t, &asked)})

	hours := call(t, handleFingridToolCall, `{"start":"2026-12-10 06:00","end":"2026-12-10 09:00"}`)
	var sum float64
	for h := 4; h < 7; h++ {
		sum += capturedValue(t, "WindPower", time.Date(2026, 12, 10, h, 0, 0, 0, time.UTC))
	}
	assertContains(t, hours, "**Finland's power system from 2026-12-10 06:00 to 2026-12-10 09:00 EET**", "hourly means",
		fmt.Sprintf("Wind: mean %.0f", sum/3), fmt.Sprintf("\n2026-12-10 06:00 %.0f | 07:00 ", capturedValue(t, "WindPower",
			time.Date(2026, 12, 10, 4, 0, 0, 0, time.UTC))))
	if len(hours) > 4096 {
		t.Errorf("hourly figures are %d bytes, more than later turns replay whole", len(hours))
	}

	// A whole day, in 3-hour steps
	day := call(t, handleFingridToolCall, `{"start":"2026-12-10","end":"2026-12-10"}`)
	assertContains(t, day, "**Finland's power system from 2026-12-10 00:00 to 2026-12-11 00:00 EET**", "3-hour means",
		"\n2026-12-10 00:00 ", " | 03:00 ", " | 21:00 ")
	if len(day) > 4096 {
		t.Errorf("a day's figures are %d bytes, more than later turns replay whole", len(day))
	}

	days := call(t, handleFingridToolCall, `{"start":"2026-12-04","end":"2026-12-10"}`)
	assertContains(t, days, "**Finland's power system from 2026-12-04 00:00 to 2026-12-11 00:00 EET**", "daily means",
		"GWh in all", "\n2026-12-04 ", "| 2026-12-10 ")
	if asked[len(asked)-1] != "2026-12-04" {
		t.Errorf("the days were asked for from %q", asked[len(asked)-1])
	}
	if len(days) > 4096 {
		t.Errorf("daily figures are %d bytes, more than later turns replay whole", len(days))
	}

	for _, arguments := range []string{
		`{"start":"2026-12-01","end":"2026-12-10"}`,
		`{"start":"2026-12-10 12:00","end":"2026-12-10 11:00"}`,
		`{"start":"yesterday"}`,
	} {
		if _, err := handleFingridToolCall(context.Background(), arguments); err == nil {
			t.Errorf("get_fingrid_power_stats(%s) gave no error", arguments)
		}
	}
	assertContains(t, call(t, handleFingridToolCall, `{"start":"2099-01-01 12:00"}`), "none for the future")
}

// A series missing from Fingrid's answer is named, and the rest are shown
func TestFingridMissingSeries(t *testing.T) {
	useTimezone(t, "Europe/Helsinki")
	var asked []string
	useFakeInternet(t, map[string]http.HandlerFunc{"www.fingrid.fi": fingridAPI(t, &asked, "BatteryDischargingPower")})

	result := call(t, handleFingridToolCall, `{"start":"2026-12-10 12:00"}`)
	assertContains(t, result, "Consumption: ", "Not in Fingrid's figures for this time: Battery discharging")
	if strings.Contains(result, "Battery discharging: ") {
		t.Errorf("a missing series has a value:\n%s", result)
	}
}

// For now, the forecasts of the next 24 hours come with the figures
func TestFingridNow(t *testing.T) {
	useTimezone(t, "Europe/Helsinki")
	loc := finnishTime()
	now := time.Now()
	useFakeInternet(t, map[string]http.HandlerFunc{"www.fingrid.fi": func(w http.ResponseWriter, r *http.Request) {
		start, _ := time.ParseInLocation("2006-01-02", r.URL.Query().Get("start"), loc)
		end, _ := time.ParseInLocation("2006-01-02", r.URL.Query().Get("end"), loc)
		point := func(at time.Time, value float64) string {
			return fmt.Sprintf(`{"value":%v,"startTime":%q}`, value, at.UTC().Format(time.RFC3339))
		}
		var consumption, forecast []string
		for at := start; at.Before(end) && at.Before(now); at = at.Add(3 * time.Minute) {
			consumption = append(consumption, point(at, 10000))
		}
		for at := now.Truncate(time.Hour); at.Before(now.Add(24 * time.Hour)); at = at.Add(time.Hour) {
			forecast = append(forecast, point(at, 12000))
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"Consumption":[%s],"ConsumptionForecast":[%s],"ProductionForecast":[]}`,
			strings.Join(consumption, ","), strings.Join(forecast, ","))
	}})

	result := call(t, handleFingridToolCall, `{}`)
	assertContains(t, result, "Consumption: 10000", "Forecast of consumption for the next 24 hours, hourly means in MW:", " 12000")
	if strings.Contains(result, "Forecast of production") {
		t.Errorf("a forecast without values is shown:\n%s", result)
	}
}
