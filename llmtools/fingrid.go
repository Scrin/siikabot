package llmtools

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Scrin/siikabot/llm"
	"github.com/rs/zerolog/log"
)

// FingridToolDefinition gives the figures of Finland's power system from Fingrid, the grid operator: production by
// source, consumption, net import or export, CO₂ emissions, and forecasts.
//
// They come from the endpoint behind the charts on fingrid.fi, which isn't documented, so the tool works on a
// best-effort basis. It needs no key, and one request gives every series.
var FingridToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "get_fingrid_power_stats",
		Description: "Finland's power system from Fingrid, the grid operator, at a moment or over a time range of up " +
			"to 7 days: consumption, production by source, net import or export, battery discharging, and the CO₂ " +
			"emissions of production and consumption. A range of up to 12 hours comes hour by hour, one of up to " +
			"36 hours in 3-hour steps, and a longer one day by day. For now, it adds the forecasts of consumption and production for the next 24 hours. Times are " +
			"Finnish time.",
		Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"start": {
						"type": "string",
						"description": "The moment, or the start of a range, as YYYY-MM-DD HH:MM or YYYY-MM-DD. Leave out for now."
					},
					"end": {
						"type": "string",
						"description": "The end of a range, as YYYY-MM-DD HH:MM or YYYY-MM-DD (a date alone means its end). Leave out for a moment."
					}
				}
			}`),
	},
	Handler:          handleFingridToolCall,
	ValidityDuration: 3 * time.Minute,
	Trusted:          true,
}

const (
	// fingridURL is the endpoint behind the charts on fingrid.fi. It takes Finnish dates, from start to the day
	// before end, and gives every series in 3-minute steps.
	fingridURL = "https://www.fingrid.fi/api/graph/power-system-production"
	// fingridTimeout bounds a request. A past day can take 20 seconds, today's under one.
	fingridTimeout = 30 * time.Second
	// maxFingridBytes is the most read of an answer. A day is 1-2 MB, a week 8 MB.
	maxFingridBytes = 16 << 20
	// maxFingridRange is the longest range the tool gives
	maxFingridRange = 7 * 24 * time.Hour
	// maxFingridHourly is the longest range given hour by hour, and maxFingridThreeHourly the longest given in
	// 3-hour steps. A longer one is given day by day. Each keeps the result under the 4 KB later turns replay.
	maxFingridHourly      = 12 * time.Hour
	maxFingridThreeHourly = 36 * time.Hour
	// fingridNearest is how far from the asked moment the nearest point may be
	fingridNearest = 10 * time.Minute
	// fingridTodayTTL is how long today's figures are kept. A past day's are final, and kept for good.
	fingridTodayTTL = 3 * time.Minute
	// maxFingridCachedDays is how many past days are kept
	maxFingridCachedDays = 14
)

// fingridClient has a timeout of its own, since a past day can take longer than other tools' requests may
var fingridClient = &http.Client{Timeout: fingridTimeout, Transport: sharedTransport{}}

// sharedTransport sends a request with the shared client's transport, as it is when the request is sent
type sharedTransport struct{}

func (sharedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return httpClient.Transport.RoundTrip(req)
}

// fingridSeries are the series the tool shows, in the order it shows them, by their name in Fingrid's answer
var fingridSeries = []struct {
	key, label string
	// unit is MW unless said otherwise
	unit string
}{
	{"Consumption", "Consumption", ""},
	{"Production", "Production", ""},
	{"NuclearPower", "Nuclear", ""},
	{"HydroPower", "Hydro", ""},
	{"WindPower", "Wind", ""},
	{"SolarPower", "Solar", ""},
	{"CogenerationDistrictHeating", "CHP, district heating", ""},
	{"CogenerationIndustry", "CHP, industry", ""},
	{"OtherProduction", "Other production", ""},
	{"BatteryDischargingPower", "Battery discharging", ""},
	{"NetImportExport", "Net export (negative is import)", ""},
	{"ProductionEmissionCo2", "CO₂ of production", "gCO₂/kWh"},
	{"ConsumptionEmissionCo2", "CO₂ of consumption", "gCO₂/kWh"},
}

// fingridPoint is one 3-minute value
type fingridPoint struct {
	Value     *float64  `json:"value"`
	StartTime time.Time `json:"startTime"`
}

// fingridDay is a Finnish day's series, and the forecasts as they were when it was read
type fingridDay struct {
	series    map[string][]fingridPoint
	forecasts map[string][]fingridPoint
	read      time.Time
}

// The Finnish days read, by date
var (
	fingridDays      = map[string]fingridDay{}
	fingridDaysMutex sync.Mutex
)

func handleFingridToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Start string `json:"start"`
		End   string `json:"end"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received Fingrid power stats tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}

	loc := finnishTime()
	now := time.Now()
	start := now
	if strings.TrimSpace(args.Start) != "" {
		t, _, err := parseFingridTime(args.Start, loc)
		if err != nil {
			return "", err
		}
		start = t
	}
	if strings.TrimSpace(args.End) == "" {
		if start.After(now) {
			return "Fingrid's figures are measurements, so there are none for the future yet. For now, the tool " +
				"gives the forecasts of the next 24 hours.", nil
		}
		return fingridMoment(ctx, start, now, loc)
	}
	end, dateOnly, err := parseFingridTime(args.End, loc)
	if err != nil {
		return "", err
	}
	if dateOnly {
		end = time.Date(end.Year(), end.Month(), end.Day()+1, 0, 0, 0, 0, loc)
	}
	switch {
	case !end.After(start):
		return "", fmt.Errorf("end must be after start")
	case end.Sub(start) > maxFingridRange:
		return "", fmt.Errorf("the range is %s long, longer than the 7 days the tool gives at once: ask for less",
			end.Sub(start).Round(time.Hour))
	case start.After(now):
		return "Fingrid's figures are measurements, so there are none for the future yet.", nil
	}
	if end.After(now) {
		end = now
	}
	return fingridRange(ctx, start, end, now, loc)
}

// parseFingridTime reads a time in Finnish time, saying whether it was a date alone
func parseFingridTime(value string, loc *time.Location) (time.Time, bool, error) {
	value = strings.TrimSpace(value)
	for _, format := range []string{"2006-01-02 15:04", "2006-01-02T15:04", "02.01.2006 15:04", "2.1.2006 15:04"} {
		if t, err := time.ParseInLocation(format, value, loc); err == nil {
			return t, false, nil
		}
	}
	for _, format := range []string{"2006-01-02", "02.01.2006", "2.1.2006"} {
		if t, err := time.ParseInLocation(format, value, loc); err == nil {
			return t, true, nil
		}
	}
	return time.Time{}, false, fmt.Errorf("can't read the time %q: give it as YYYY-MM-DD HH:MM or YYYY-MM-DD", value)
}

// fingridDaysFor reads the Finnish days from start to end, those not read lately in one request
func fingridDaysFor(ctx context.Context, start, end, now time.Time, loc *time.Location) (map[string]fingridDay, error) {
	today := now.In(loc).Format("2006-01-02")
	days := map[string]fingridDay{}
	var missing []time.Time
	fingridDaysMutex.Lock()
	for day := midnight(start, loc); day.Before(end); day = day.AddDate(0, 0, 1) {
		date := day.Format("2006-01-02")
		cached, ok := fingridDays[date]
		if ok && (date != today || now.Sub(cached.read) < fingridTodayTTL) {
			days[date] = cached
		} else {
			missing = append(missing, day)
		}
	}
	fingridDaysMutex.Unlock()
	if len(missing) == 0 {
		return days, nil
	}

	first, last := missing[0], missing[len(missing)-1]
	url := fmt.Sprintf("%s?start=%s&end=%s", fingridURL, first.Format("2006-01-02"), last.AddDate(0, 0, 1).Format("2006-01-02"))
	log.Debug().Ctx(ctx).Str("url", url).Msg("Fetching Fingrid power stats")
	resp, err := fetch(ctx, url, fetchOptions{Header: http.Header{"Accept": {"application/json"}}, MaxBytes: maxFingridBytes, Client: fingridClient})
	if err != nil {
		return nil, fmt.Errorf("failed to fetch Fingrid's figures: %w", err)
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(resp.Body, &parsed); err != nil {
		log.Error().Ctx(ctx).Err(err).Msg("Failed to parse Fingrid's figures")
		return nil, fmt.Errorf("failed to parse Fingrid's figures: %w", err)
	}

	read := map[string]fingridDay{}
	forecasts := map[string][]fingridPoint{}
	for _, key := range []string{"ProductionForecast", "ConsumptionForecast"} {
		var points []fingridPoint
		_ = json.Unmarshal(parsed[key], &points)
		forecasts[key] = points
	}
	for _, s := range fingridSeries {
		var points []fingridPoint
		if raw, ok := parsed[s.key]; ok {
			if err := json.Unmarshal(raw, &points); err != nil {
				log.Warn().Ctx(ctx).Err(err).Str("series", s.key).Msg("Failed to parse one of Fingrid's series")
				continue
			}
		}
		for _, p := range points {
			if p.Value == nil {
				continue
			}
			date := p.StartTime.In(loc).Format("2006-01-02")
			day, ok := read[date]
			if !ok {
				day = fingridDay{series: map[string][]fingridPoint{}, forecasts: forecasts, read: now}
				read[date] = day
			}
			day.series[s.key] = append(day.series[s.key], p)
		}
	}

	fingridDaysMutex.Lock()
	defer fingridDaysMutex.Unlock()
	for _, day := range missing {
		date := day.Format("2006-01-02")
		got, ok := read[date]
		if !ok {
			got = fingridDay{series: map[string][]fingridPoint{}, forecasts: forecasts, read: now}
		}
		days[date] = got
		if ok && date <= today {
			fingridDays[date] = got
		}
	}
	// Today's is kept briefly; of the past days, the latest ones
	if len(fingridDays) > maxFingridCachedDays+1 {
		dates := make([]string, 0, len(fingridDays))
		for date := range fingridDays {
			dates = append(dates, date)
		}
		sort.Strings(dates)
		for _, date := range dates[:len(dates)-maxFingridCachedDays-1] {
			delete(fingridDays, date)
		}
	}
	return days, nil
}

// midnight is the start of t's day
func midnight(t time.Time, loc *time.Location) time.Time {
	t = t.In(loc)
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
}

// fingridMoment gives each series' value at the point nearest a moment
func fingridMoment(ctx context.Context, at, now time.Time, loc *time.Location) (string, error) {
	days, err := fingridDaysFor(ctx, at.Add(-fingridNearest), at.Add(fingridNearest), now, loc)
	if err != nil {
		return "", err
	}

	var sb strings.Builder
	var found []string
	missing := []string{}
	var pointTime time.Time
	for _, s := range fingridSeries {
		var nearest *fingridPoint
		for _, day := range days {
			for i, p := range day.series[s.key] {
				if d := absDuration(p.StartTime.Sub(at)); d <= fingridNearest && (nearest == nil || d < absDuration(nearest.StartTime.Sub(at))) {
					nearest = &day.series[s.key][i]
				}
			}
		}
		if nearest == nil {
			missing = append(missing, s.label)
			continue
		}
		if pointTime.IsZero() {
			pointTime = nearest.StartTime
		}
		found = append(found, fmt.Sprintf("%s: %s", s.label, fingridValue(*nearest.Value, s.unit)))
	}
	if len(found) == 0 {
		return fmt.Sprintf("Fingrid has no figures within %s of %s. Its latest come a few minutes late.",
			fingridNearest, at.In(loc).Format("2006-01-02 15:04 MST")), nil
	}
	fmt.Fprintf(&sb, "**Finland's power system at %s** (Fingrid's 3-minute data, MW unless said otherwise)\n\n",
		pointTime.In(loc).Format("2006-01-02 15:04 MST"))
	sb.WriteString(strings.Join(found, "\n") + "\n")
	if len(missing) > 0 {
		fmt.Fprintf(&sb, "Not in Fingrid's figures for this time: %s\n", strings.Join(missing, ", "))
	}
	if now.Sub(at) < time.Hour {
		for _, day := range days {
			sb.WriteString(fingridForecasts(day.forecasts, loc))
			break
		}
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// fingridRange gives each series over a range: hour by hour up to a day, day by day beyond
func fingridRange(ctx context.Context, start, end, now time.Time, loc *time.Location) (string, error) {
	days, err := fingridDaysFor(ctx, start, end, now, loc)
	if err != nil {
		return "", err
	}
	step := time.Hour
	switch {
	case end.Sub(start) > maxFingridThreeHourly:
		step = 24 * time.Hour
	case end.Sub(start) > maxFingridHourly:
		step = 3 * time.Hour
	}

	// The means of each series in each step, by step's start
	type bucket struct{ sum, count, min, max float64 }
	buckets := map[string]map[time.Time]*bucket{}
	for _, s := range fingridSeries {
		buckets[s.key] = map[time.Time]*bucket{}
	}
	for _, day := range days {
		for key, points := range day.series {
			for _, p := range points {
				if p.StartTime.Before(start) || !p.StartTime.Before(end) {
					continue
				}
				var slot time.Time
				switch step {
				case time.Hour:
					slot = p.StartTime.Truncate(time.Hour)
				case 3 * time.Hour:
					local := p.StartTime.In(loc)
					slot = time.Date(local.Year(), local.Month(), local.Day(), local.Hour()/3*3, 0, 0, 0, loc)
				default:
					slot = midnight(p.StartTime, loc)
				}
				b := buckets[key][slot]
				if b == nil {
					b = &bucket{min: math.Inf(1), max: math.Inf(-1)}
					buckets[key][slot] = b
				}
				b.sum += *p.Value
				b.count++
				b.min, b.max = math.Min(b.min, *p.Value), math.Max(b.max, *p.Value)
			}
		}
	}
	var slots []time.Time
	seen := map[time.Time]bool{}
	for _, byslot := range buckets {
		for slot := range byslot {
			if !seen[slot] {
				seen[slot] = true
				slots = append(slots, slot)
			}
		}
	}
	if len(slots) == 0 {
		return fmt.Sprintf("Fingrid has no figures from %s to %s.", start.In(loc).Format("2006-01-02 15:04"),
			end.In(loc).Format("2006-01-02 15:04 MST")), nil
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].Before(slots[j]) })

	var sb strings.Builder
	what := map[time.Duration]string{
		time.Hour:     "hourly means",
		3 * time.Hour: "3-hour means",
	}[step]
	if what == "" {
		what = "daily means, with the lowest and highest values"
	}
	fmt.Fprintf(&sb, "**Finland's power system from %s to %s** (Fingrid's figures, %s, MW unless said otherwise)\n",
		start.In(loc).Format("2006-01-02 15:04"), end.In(loc).Format("2006-01-02 15:04 MST"), what)
	for _, s := range fingridSeries {
		var sum, count float64
		lowest, highest := math.Inf(1), math.Inf(-1)
		var values []string
		for _, slot := range slots {
			b := buckets[s.key][slot]
			if b == nil {
				values = append(values, "–")
				continue
			}
			sum, count = sum+b.sum, count+b.count
			lowest, highest = math.Min(lowest, b.min), math.Max(highest, b.max)
			if step < 24*time.Hour {
				values = append(values, fmt.Sprintf("%.0f", b.sum/b.count))
			} else {
				values = append(values, fmt.Sprintf("%.0f (%.0f–%.0f)", b.sum/b.count, b.min, b.max))
			}
		}
		if count == 0 {
			fmt.Fprintf(&sb, "\n%s: not in Fingrid's figures\n", s.label)
			continue
		}
		fmt.Fprintf(&sb, "\n%s: mean %s, lowest %s, highest %s", s.label, fingridValue(sum/count, s.unit),
			fingridValue(lowest, s.unit), fingridValue(highest, s.unit))
		if s.unit == "" && s.key != "NetImportExport" {
			// The series' points come every 2 or 3 minutes, so the energy is the mean power over the range
			fmt.Fprintf(&sb, ", about %.1f GWh in all", sum/count*end.Sub(start).Hours()/1000)
		}
		sb.WriteString("\n")
		for i := range slots {
			if i > 0 {
				sb.WriteString(" | ")
			}
			fmt.Fprintf(&sb, "%s %s", fingridSlot(slots, i, step, loc), values[i])
		}
		sb.WriteString("\n")
	}
	return strings.TrimSuffix(sb.String(), "\n"), nil
}

// fingridSlot names a step of a range: a day by its date, and a step of hours by when it starts, with the date
// when it's the first step or the first of a day
func fingridSlot(slots []time.Time, i int, step time.Duration, loc *time.Location) string {
	slot := slots[i].In(loc)
	if step >= 24*time.Hour {
		return slot.Format("2006-01-02")
	}
	if i == 0 || slots[i-1].In(loc).Day() != slot.Day() {
		return slot.Format("2006-01-02 15:04")
	}
	return slot.Format("15:04")
}

// fingridForecasts writes Fingrid's forecasts of the next 24 hours, hour by hour
func fingridForecasts(forecasts map[string][]fingridPoint, loc *time.Location) string {
	var sb strings.Builder
	for _, f := range []struct{ key, label string }{{"ConsumptionForecast", "consumption"}, {"ProductionForecast", "production"}} {
		hourly := map[time.Time][]float64{}
		for _, p := range forecasts[f.key] {
			if p.Value != nil {
				hour := p.StartTime.Truncate(time.Hour)
				hourly[hour] = append(hourly[hour], *p.Value)
			}
		}
		if len(hourly) == 0 {
			continue
		}
		hours := make([]time.Time, 0, len(hourly))
		for hour := range hourly {
			hours = append(hours, hour)
		}
		sort.Slice(hours, func(i, j int) bool { return hours[i].Before(hours[j]) })
		fmt.Fprintf(&sb, "\nForecast of %s for the next 24 hours, hourly means in MW:\n", f.label)
		for i, hour := range hours {
			if i > 0 {
				sb.WriteString(" | ")
			}
			var sum float64
			for _, v := range hourly[hour] {
				sum += v
			}
			fmt.Fprintf(&sb, "%s %.0f", hour.In(loc).Format("15:04"), sum/float64(len(hourly[hour])))
		}
		sb.WriteString("\n")
	}
	return sb.String()
}

// fingridValue writes a value with its unit when it isn't MW
func fingridValue(value float64, unit string) string {
	if unit == "" {
		return fmt.Sprintf("%.0f", value)
	}
	return fmt.Sprintf("%.1f %s", value, unit)
}

func absDuration(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}
