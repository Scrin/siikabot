package llmtools

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// The world weather tool, against Open-Meteo as it answered on 2026-12-11 (testdata/weather)

func useFakeOpenMeteo(t *testing.T) *[]url.Values {
	var forecasts []url.Values
	useFakeInternet(t, map[string]http.HandlerFunc{
		"geocoding-api.open-meteo.com": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("name") == "Tokyo" {
				serveFile(t, "application/json", "weather/geocoding-tokyo.json")(w, r)
				return
			}
			serveFile(t, "application/json", "weather/geocoding-none.json")(w, r)
		},
		"api.open-meteo.com": func(w http.ResponseWriter, r *http.Request) {
			forecasts = append(forecasts, r.URL.Query())
			serveFile(t, "application/json", "weather/forecast-tokyo.json")(w, r)
		},
	})
	return &forecasts
}

func TestWorldWeather(t *testing.T) {
	forecasts := useFakeOpenMeteo(t)

	result := call(t, handleWorldWeatherToolCall, `{"location":"Tokyo"}`)
	assertContains(t, result,
		"**Weather in Tokyo, Japan** (35.69, 139.69, 44 m; times are Asia/Tokyo, GMT+9)",
		"Other places of that name: Tokyo, Central Province, Papua New Guinea; Tokyo, Karnali Pradesh, Nepal; Tōkyō Zan, Niigata, Japan.",
		"Now (2026-12-12 04:00): partly cloudy, 8.9 °C, feels like 7.9 °C, humidity 95 %, clouds 62 %, wind 0.8 m/s from N, gusts 2.4 m/s",
		"Next 24 hours:\n2026-12-12 04:00: partly cloudy, 8.9 °C, precipitation 0.0 mm (1 %), wind 0.8 m/s\n2026-12-12 07:00:",
		"2026-12-14: rain, 5.4 to 6.7 °C, precipitation 22.0 mm (96 %), wind up to 2.7 m/s, sun 06:42–16:28",
		openMeteoCredit)
	if hours := strings.Count(result[strings.Index(result, "Next 24 hours:"):strings.Index(result, "Daily:")], " °C"); hours != 8 {
		t.Errorf("the next 24 hours are in %d steps, not 8", hours)
	}
	if len(result) > 4096 {
		t.Errorf("the forecast takes %d bytes", len(result))
	}
	asked := (*forecasts)[0]
	if asked.Get("latitude") != "35.6895" || asked.Get("forecast_days") != "3" || asked.Get("timezone") != "auto" ||
		asked.Get("wind_speed_unit") != "ms" {
		t.Errorf("the forecast was asked with %v", asked)
	}

	// A country or region picks among the places of that name, and days are capped at 14
	nepal := call(t, handleWorldWeatherToolCall, `{"location":"Tokyo, Nepal","days":30}`)
	assertContains(t, nepal, "**Weather in Tokyo, Karnali Pradesh, Nepal**")
	if strings.Contains(nepal, "Other places") {
		t.Errorf("a qualified place lists others:\n%s", nepal)
	}
	if asked := (*forecasts)[1]; asked.Get("latitude") != "29.1700" || asked.Get("forecast_days") != "14" {
		t.Errorf("the forecast was asked with %v", asked)
	}

	assertContains(t, call(t, handleWorldWeatherToolCall, `{"location":"Atlantis"}`), `Open-Meteo knows no place called "Atlantis".`)
	assertContains(t, call(t, handleWorldWeatherToolCall, `{"location":"Tokyo, Finland"}`), `Open-Meteo knows no place called "Tokyo, Finland".`)
	if _, err := handleWorldWeatherToolCall(context.Background(), `{"location":" "}`); err == nil {
		t.Error("an empty location gave no error")
	}
}
