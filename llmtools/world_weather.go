package llmtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Scrin/siikabot/llm"
	"github.com/rs/zerolog/log"
)

// WorldWeatherToolDefinition gives the weather anywhere, from Open-Meteo, for the places FMI doesn't cover
var WorldWeatherToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "get_world_weather",
		Description: "The weather anywhere in the world, from Open-Meteo: the current conditions, the next 24 hours in " +
			"3-hour steps, and a daily forecast. For places in Finland, use get_fmi_data instead. Times are the " +
			"place's own.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"location": {"type": "string", "description": "A place, such as Tokyo, or a place and its country or region, such as Paris, Texas"},
				"days": {"type": "integer", "description": "How many days the daily forecast covers, 1-14 (default 3)"}
			},
			"required": ["location"]
		}`),
	},
	Handler:          handleWorldWeatherToolCall,
	ValidityDuration: 30 * time.Minute,
	Trusted:          true,
}

const (
	openMeteoGeocoding = "https://geocoding-api.open-meteo.com/v1/search"
	openMeteoForecast  = "https://api.open-meteo.com/v1/forecast"
	// openMeteoCredit credits Open-Meteo, whose data is CC BY 4.0
	openMeteoCredit = "Weather data by Open-Meteo.com (CC BY 4.0)."
)

// geoPlace is a place as Open-Meteo's geocoding finds it
type geoPlace struct {
	Name      string  `json:"name"`
	Admin1    string  `json:"admin1"`
	Country   string  `json:"country"`
	Latitude  float64 `json:"latitude"`
	Longitude float64 `json:"longitude"`
	Elevation float64 `json:"elevation"`
	Timezone  string  `json:"timezone"`
}

// label names a place with its region and country
func (p geoPlace) label() string {
	parts := []string{p.Name}
	if p.Admin1 != "" && p.Admin1 != p.Name {
		parts = append(parts, p.Admin1)
	}
	if p.Country != "" {
		parts = append(parts, p.Country)
	}
	return strings.Join(parts, ", ")
}

func handleWorldWeatherToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Location string `json:"location"`
		Days     int    `json:"days"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received world weather tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse world weather tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	location := strings.TrimSpace(args.Location)
	if location == "" {
		return "", errors.New("location is required")
	}
	days := args.Days
	if days <= 0 {
		days = 3
	}
	days = min(days, 14)

	// The geocoding takes a name only, so a country or region after a comma picks among the places of that name
	name, qualifier, _ := strings.Cut(location, ",")
	name, qualifier = strings.TrimSpace(name), strings.ToLower(strings.TrimSpace(qualifier))
	var found struct {
		Results []geoPlace `json:"results"`
	}
	params := url.Values{"name": {name}, "count": {"10"}, "language": {"en"}, "format": {"json"}}
	if err := getJSON(ctx, openMeteoGeocoding+"?"+params.Encode(), fetchOptions{}, &found); err != nil {
		return "", fmt.Errorf("failed to look the place up: %w", err)
	}
	var places []geoPlace
	for _, p := range found.Results {
		if qualifier == "" || strings.Contains(strings.ToLower(p.Country+" "+p.Admin1), qualifier) {
			places = append(places, p)
		}
	}
	if len(places) == 0 {
		return fmt.Sprintf("Open-Meteo knows no place called %q.", location), nil
	}
	place := places[0]

	params = url.Values{
		"latitude":        {strconv.FormatFloat(place.Latitude, 'f', 4, 64)},
		"longitude":       {strconv.FormatFloat(place.Longitude, 'f', 4, 64)},
		"current":         {"temperature_2m,apparent_temperature,relative_humidity_2m,precipitation,weather_code,cloud_cover,wind_speed_10m,wind_gusts_10m,wind_direction_10m"},
		"hourly":          {"temperature_2m,precipitation_probability,precipitation,weather_code,wind_speed_10m"},
		"daily":           {"weather_code,temperature_2m_max,temperature_2m_min,precipitation_sum,precipitation_probability_max,wind_speed_10m_max,sunrise,sunset"},
		"timezone":        {"auto"},
		"forecast_days":   {strconv.Itoa(days)},
		"wind_speed_unit": {"ms"},
	}
	var forecast struct {
		Timezone             string `json:"timezone"`
		TimezoneAbbreviation string `json:"timezone_abbreviation"`
		Current              struct {
			Time                string  `json:"time"`
			Temperature         float64 `json:"temperature_2m"`
			ApparentTemperature float64 `json:"apparent_temperature"`
			Humidity            float64 `json:"relative_humidity_2m"`
			Precipitation       float64 `json:"precipitation"`
			WeatherCode         int     `json:"weather_code"`
			CloudCover          float64 `json:"cloud_cover"`
			WindSpeed           float64 `json:"wind_speed_10m"`
			WindGusts           float64 `json:"wind_gusts_10m"`
			WindDirection       float64 `json:"wind_direction_10m"`
		} `json:"current"`
		Hourly struct {
			Time                     []string   `json:"time"`
			Temperature              []float64  `json:"temperature_2m"`
			PrecipitationProbability []*float64 `json:"precipitation_probability"`
			Precipitation            []float64  `json:"precipitation"`
			WeatherCode              []int      `json:"weather_code"`
			WindSpeed                []float64  `json:"wind_speed_10m"`
		} `json:"hourly"`
		Daily struct {
			Time                     []string   `json:"time"`
			WeatherCode              []int      `json:"weather_code"`
			TemperatureMax           []float64  `json:"temperature_2m_max"`
			TemperatureMin           []float64  `json:"temperature_2m_min"`
			Precipitation            []float64  `json:"precipitation_sum"`
			PrecipitationProbability []*float64 `json:"precipitation_probability_max"`
			WindSpeedMax             []float64  `json:"wind_speed_10m_max"`
			Sunrise                  []string   `json:"sunrise"`
			Sunset                   []string   `json:"sunset"`
		} `json:"daily"`
	}
	if err := getJSON(ctx, openMeteoForecast+"?"+params.Encode(), fetchOptions{}, &forecast); err != nil {
		return "", fmt.Errorf("failed to read the forecast: %w", err)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "**Weather in %s** (%.2f, %.2f, %.0f m; times are %s, %s)\n", place.label(), place.Latitude,
		place.Longitude, place.Elevation, forecast.Timezone, forecast.TimezoneAbbreviation)
	if len(places) > 1 {
		var others []string
		for _, p := range places[1:min(len(places), 4)] {
			others = append(others, p.label())
		}
		fmt.Fprintf(&sb, "Other places of that name: %s. Name a country or region to pick one.\n", strings.Join(others, "; "))
	}
	c := forecast.Current
	fmt.Fprintf(&sb, "\nNow (%s): %s, %.1f °C, feels like %.1f °C, humidity %.0f %%, clouds %.0f %%, wind %.1f m/s from %s, "+
		"gusts %.1f m/s, precipitation %.1f mm\n", strings.Replace(c.Time, "T", " ", 1), weatherText(c.WeatherCode), c.Temperature,
		c.ApparentTemperature, c.Humidity, c.CloudCover, c.WindSpeed, compass(c.WindDirection), c.WindGusts, c.Precipitation)

	// The next 24 hours in 3-hour steps, from the current hour
	sb.WriteString("\nNext 24 hours:\n")
	start := 0
	for i, t := range forecast.Hourly.Time {
		if t >= c.Time[:min(len(c.Time), 13)] {
			start = i
			break
		}
	}
	h := forecast.Hourly
	for i := start; i < len(h.Time) && i < start+24; i += 3 {
		probability := ""
		if i < len(h.PrecipitationProbability) && h.PrecipitationProbability[i] != nil {
			probability = fmt.Sprintf(" (%.0f %%)", *h.PrecipitationProbability[i])
		}
		fmt.Fprintf(&sb, "%s: %s, %.1f °C, precipitation %.1f mm%s, wind %.1f m/s\n", strings.Replace(h.Time[i], "T", " ", 1),
			weatherText(h.WeatherCode[i]), h.Temperature[i], h.Precipitation[i], probability, h.WindSpeed[i])
	}

	sb.WriteString("\nDaily:\n")
	d := forecast.Daily
	for i, day := range d.Time {
		probability := ""
		if i < len(d.PrecipitationProbability) && d.PrecipitationProbability[i] != nil {
			probability = fmt.Sprintf(" (%.0f %%)", *d.PrecipitationProbability[i])
		}
		fmt.Fprintf(&sb, "%s: %s, %.1f to %.1f °C, precipitation %.1f mm%s, wind up to %.1f m/s, sun %s–%s\n", day,
			weatherText(d.WeatherCode[i]), d.TemperatureMin[i], d.TemperatureMax[i], d.Precipitation[i], probability,
			d.WindSpeedMax[i], clockOf(d.Sunrise[i]), clockOf(d.Sunset[i]))
	}
	sb.WriteString("\n" + openMeteoCredit)
	return sb.String(), nil
}

// clockOf is the time of day of an ISO 8601 local time, such as 06:41 of 2026-12-12T06:41
func clockOf(t string) string {
	if _, clock, ok := strings.Cut(t, "T"); ok {
		return clock
	}
	return t
}

// weatherText says what a WMO weather code means, as Open-Meteo uses them
func weatherText(code int) string {
	switch code {
	case 0:
		return "clear sky"
	case 1:
		return "mainly clear"
	case 2:
		return "partly cloudy"
	case 3:
		return "overcast"
	case 45, 48:
		return "fog"
	case 51, 53, 55:
		return "drizzle"
	case 56, 57:
		return "freezing drizzle"
	case 61:
		return "light rain"
	case 63:
		return "rain"
	case 65:
		return "heavy rain"
	case 66, 67:
		return "freezing rain"
	case 71:
		return "light snow"
	case 73:
		return "snow"
	case 75:
		return "heavy snow"
	case 77:
		return "snow grains"
	case 80, 81:
		return "rain showers"
	case 82:
		return "violent rain showers"
	case 85, 86:
		return "snow showers"
	case 95:
		return "thunderstorm"
	case 96, 99:
		return "thunderstorm with hail"
	}
	return fmt.Sprintf("weather code %d", code)
}
