package llmtools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/Scrin/siikabot/llm"
	"github.com/rs/zerolog/log"
)

// statusPages are the services whose status the tool reads, by the name the model asks with. Each publishes its
// status through Atlassian Statuspage, whose API every page serves at the same paths.
var statusPages = map[string]string{
	"github":     "https://www.githubstatus.com",
	"cloudflare": "https://www.cloudflarestatus.com",
}

// ServiceStatusToolDefinition reads a service's status page. The services' own staff write what's on it, and the
// pages are a fixed list, so its results are trusted.
var ServiceStatusToolDefinition = llm.ToolDefinition{
	Type: "function",
	Function: llm.FunctionSchema{
		Name: "service_status",
		Description: "The status of an online service from its own status page: the components that aren't working, " +
			"active incidents with their latest update, and maintenance in progress or coming up. Use it to check " +
			"whether a problem is on the service's side.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"service": {
					"type": "string",
					"enum": ["cloudflare", "github"]
				},
				"component": {
					"type": "string",
					"description": "Lists the components whose name contains this, whatever their status, such as HEL or Helsinki for one of Cloudflare's data centres"
				},
				"include_past_incidents": {
					"type": "boolean",
					"description": "Also lists the latest resolved incidents"
				}
			},
			"required": ["service"]
		}`),
	},
	Handler:          handleServiceStatusToolCall,
	ValidityDuration: 5 * time.Minute,
	Trusted:          true,
}

const (
	// maxListedPerGroup is how many components of a group that aren't operational are listed by name. A group with
	// more, such as a region of Cloudflare's data centres, is shown by how many there are of each status.
	maxListedPerGroup = 5
	// maxMatchedComponents is how many components a search by name lists
	maxMatchedComponents = 30
	// maxUpcomingMaintenances is how many upcoming maintenances are listed
	maxUpcomingMaintenances = 5
	// maxPastIncidents is how many resolved incidents are listed when asked for
	maxPastIncidents = 5
	// maxUpdateRunes is where an incident's latest update is cut
	maxUpdateRunes = 300
)

// statusPageSummary is the part of a status page's summary the tool reads
type statusPageSummary struct {
	Page struct {
		Name      string    `json:"name"`
		URL       string    `json:"url"`
		UpdatedAt time.Time `json:"updated_at"`
	} `json:"page"`
	Status struct {
		Indicator   string `json:"indicator"`
		Description string `json:"description"`
	} `json:"status"`
	Components   []statusPageComponent `json:"components"`
	Incidents    []statusPageIncident  `json:"incidents"`
	Maintenances []statusPageIncident  `json:"scheduled_maintenances"`
}

type statusPageComponent struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Status  string `json:"status"`
	Group   bool   `json:"group"`
	GroupID string `json:"group_id"`
}

// statusPageIncident is an incident or a maintenance
type statusPageIncident struct {
	Name           string     `json:"name"`
	Status         string     `json:"status"`
	Impact         string     `json:"impact"`
	CreatedAt      time.Time  `json:"created_at"`
	ResolvedAt     *time.Time `json:"resolved_at"`
	ScheduledFor   *time.Time `json:"scheduled_for"`
	ScheduledUntil *time.Time `json:"scheduled_until"`
	Shortlink      string     `json:"shortlink"`
	Updates        []struct {
		Status    string    `json:"status"`
		Body      string    `json:"body"`
		CreatedAt time.Time `json:"created_at"`
	} `json:"incident_updates"`
	Components []struct {
		Name string `json:"name"`
	} `json:"components"`
}

func handleServiceStatusToolCall(ctx context.Context, arguments string) (string, error) {
	var args struct {
		Service              string `json:"service"`
		Component            string `json:"component"`
		IncludePastIncidents bool   `json:"include_past_incidents"`
	}

	log.Debug().Ctx(ctx).Str("arguments", arguments).Msg("Received service status tool call")

	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		log.Error().Ctx(ctx).Err(err).Str("arguments", arguments).Msg("Failed to parse service status tool arguments")
		return "", fmt.Errorf("failed to parse arguments: %w", err)
	}
	service := strings.ToLower(strings.TrimSpace(args.Service))
	page, ok := statusPages[service]
	if !ok {
		services := make([]string, 0, len(statusPages))
		for name := range statusPages {
			services = append(services, name)
		}
		sort.Strings(services)
		return "", fmt.Errorf("unknown service %q: use one of %s", args.Service, strings.Join(services, ", "))
	}

	var summary statusPageSummary
	if err := getJSON(ctx, page+"/api/v2/summary.json", fetchOptions{}, &summary); err != nil {
		return "", fmt.Errorf("failed to read %s's status page: %w", service, err)
	}

	var past []statusPageIncident
	if args.IncludePastIncidents {
		var incidents struct {
			Incidents []statusPageIncident `json:"incidents"`
		}
		if err := getJSON(ctx, page+"/api/v2/incidents.json", fetchOptions{}, &incidents); err != nil {
			log.Warn().Ctx(ctx).Err(err).Str("service", service).Msg("Failed to read past incidents, going on without them")
		} else {
			past = incidents.Incidents
		}
	}

	return formatServiceStatus(summary, strings.TrimSpace(args.Component), args.IncludePastIncidents, past), nil
}

// formatServiceStatus writes a status page out for the model
func formatServiceStatus(summary statusPageSummary, component string, includePast bool, past []statusPageIncident) string {
	var sb strings.Builder
	// Some pages are named after themselves, such as "Cloudflare Status"
	name := strings.TrimSuffix(summary.Page.Name, " Status")
	fmt.Fprintf(&sb, "## %s status: %s\n", name, summary.Status.Description)
	fmt.Fprintf(&sb, "From %s, updated %s\n", summary.Page.URL, statusTime(summary.Page.UpdatedAt))

	groups := map[string]string{}
	for _, c := range summary.Components {
		if c.Group {
			groups[c.ID] = c.Name
		}
	}

	if component != "" {
		writeMatchingComponents(&sb, summary.Components, groups, component)
	} else {
		writeComponentsNotWorking(&sb, summary.Components, groups)
	}

	sb.WriteString("\n### Active incidents\n")
	if len(summary.Incidents) == 0 {
		sb.WriteString("None.\n")
	}
	for _, incident := range summary.Incidents {
		writeIncident(&sb, incident)
	}

	writeMaintenances(&sb, summary.Maintenances)

	if includePast {
		sb.WriteString("\n### Latest resolved incidents\n")
		count := 0
		for _, incident := range past {
			if incident.Status != "resolved" && incident.Status != "postmortem" {
				continue
			}
			writeIncident(&sb, incident)
			if count++; count == maxPastIncidents {
				break
			}
		}
		if count == 0 {
			sb.WriteString("None.\n")
		}
	}
	return strings.TrimSuffix(sb.String(), "\n")
}

// writeComponentsNotWorking lists the components that aren't operational, by group. A group with many of them,
// such as a region of data centres, is shown as how many there are of each status.
func writeComponentsNotWorking(sb *strings.Builder, components []statusPageComponent, groups map[string]string) {
	notWorking := map[string][]statusPageComponent{}
	var order []string
	for _, c := range components {
		if c.Group || c.Status == "operational" {
			continue
		}
		group := groups[c.GroupID]
		if _, seen := notWorking[group]; !seen {
			order = append(order, group)
		}
		notWorking[group] = append(notWorking[group], c)
	}

	sb.WriteString("\n### Components that aren't fully working\n")
	if len(order) == 0 {
		sb.WriteString("None: every component is operational.\n")
		return
	}
	counted := false
	for _, group := range order {
		members := notWorking[group]
		name := group
		if name == "" {
			name = "Other"
		}
		if len(members) > maxListedPerGroup {
			counts := map[string]int{}
			for _, c := range members {
				counts[c.Status]++
			}
			statuses := make([]string, 0, len(counts))
			for status := range counts {
				statuses = append(statuses, status)
			}
			sort.Slice(statuses, func(i, j int) bool {
				if counts[statuses[i]] != counts[statuses[j]] {
					return counts[statuses[i]] > counts[statuses[j]]
				}
				return statuses[i] < statuses[j]
			})
			var parts []string
			for _, status := range statuses {
				parts = append(parts, fmt.Sprintf("%d %s", counts[status], strings.ToLower(formatComponentStatus(status))))
			}
			fmt.Fprintf(sb, "- %s: %s\n", name, strings.Join(parts, ", "))
			counted = true
			continue
		}
		for _, c := range members {
			if group == "" {
				fmt.Fprintf(sb, "- %s: %s\n", c.Name, formatComponentStatus(c.Status))
			} else {
				fmt.Fprintf(sb, "- %s / %s: %s\n", name, c.Name, formatComponentStatus(c.Status))
			}
		}
	}
	if counted {
		sb.WriteString("Ask with component to list the ones in a group by name.\n")
	}
}

// writeMatchingComponents lists the components whose name contains a text, whatever their status
func writeMatchingComponents(sb *strings.Builder, components []statusPageComponent, groups map[string]string, text string) {
	fmt.Fprintf(sb, "\n### Components matching %q\n", text)
	lower := strings.ToLower(text)
	matched := 0
	for _, c := range components {
		if c.Group || !strings.Contains(strings.ToLower(c.Name), lower) {
			continue
		}
		if matched++; matched > maxMatchedComponents {
			continue
		}
		if group := groups[c.GroupID]; group != "" {
			fmt.Fprintf(sb, "- %s / %s: %s\n", group, c.Name, formatComponentStatus(c.Status))
		} else {
			fmt.Fprintf(sb, "- %s: %s\n", c.Name, formatComponentStatus(c.Status))
		}
	}
	switch {
	case matched == 0:
		sb.WriteString("None. Component names are in English, such as a city's name or an airport code.\n")
	case matched > maxMatchedComponents:
		fmt.Fprintf(sb, "And %d more: narrow it down.\n", matched-maxMatchedComponents)
	}
}

// writeMaintenances lists the maintenance in progress, and the next ones coming up
func writeMaintenances(sb *strings.Builder, maintenances []statusPageIncident) {
	var active, upcoming []statusPageIncident
	for _, m := range maintenances {
		switch m.Status {
		case "in_progress", "verifying":
			active = append(active, m)
		case "scheduled":
			upcoming = append(upcoming, m)
		}
	}
	sb.WriteString("\n### Maintenance\n")
	if len(active) == 0 && len(upcoming) == 0 {
		sb.WriteString("None in progress or scheduled.\n")
		return
	}
	for _, m := range active {
		fmt.Fprintf(sb, "- In progress: %s%s%s\n", m.Name, maintenanceWindow(m), maintenanceComponents(m))
	}
	slices.SortStableFunc(upcoming, func(a, b statusPageIncident) int {
		return maintenanceStart(a).Compare(maintenanceStart(b))
	})
	for i, m := range upcoming {
		if i == maxUpcomingMaintenances {
			fmt.Fprintf(sb, "- And %d more scheduled later.\n", len(upcoming)-i)
			break
		}
		fmt.Fprintf(sb, "- Scheduled: %s%s%s\n", m.Name, maintenanceWindow(m), maintenanceComponents(m))
	}
}

// maintenanceStart is when a maintenance is to start
func maintenanceStart(m statusPageIncident) time.Time {
	if m.ScheduledFor != nil {
		return *m.ScheduledFor
	}
	return m.CreatedAt
}

// maintenanceWindow says when a maintenance runs
func maintenanceWindow(m statusPageIncident) string {
	if m.ScheduledFor == nil {
		return ""
	}
	if m.ScheduledUntil == nil {
		return ", from " + statusTime(*m.ScheduledFor)
	}
	return fmt.Sprintf(", %s to %s", statusTime(*m.ScheduledFor), statusTime(*m.ScheduledUntil))
}

// maintenanceComponents names what a maintenance affects, when it's a few components
func maintenanceComponents(m statusPageIncident) string {
	if len(m.Components) == 0 || len(m.Components) > 3 {
		return ""
	}
	var names []string
	for _, c := range m.Components {
		names = append(names, c.Name)
	}
	return " (" + strings.Join(names, ", ") + ")"
}

// writeIncident writes an incident with its latest update
func writeIncident(sb *strings.Builder, incident statusPageIncident) {
	fmt.Fprintf(sb, "\n#### %s\n", incident.Name)
	fmt.Fprintf(sb, "Status: %s | Impact: %s | Started %s", formatComponentStatus(incident.Status),
		formatComponentStatus(incident.Impact), statusTime(incident.CreatedAt))
	if incident.ResolvedAt != nil {
		fmt.Fprintf(sb, " | Resolved %s", statusTime(*incident.ResolvedAt))
	}
	fmt.Fprintf(sb, "\nLink: %s\n", incident.Shortlink)
	if len(incident.Updates) > 0 {
		latest := incident.Updates[0]
		body := strings.Join(strings.Fields(latest.Body), " ")
		fmt.Fprintf(sb, "Latest update (%s): %s\n", statusTime(latest.CreatedAt), cutLine(body, maxUpdateRunes))
	}
}

// statusTime shows a time from a status page in the bot's time zone
func statusTime(t time.Time) string {
	return t.In(botLocation()).Format("2006-01-02 15:04 MST")
}

// formatComponentStatus turns a status page's status words into readable ones. One the tool doesn't know is shown
// as it came.
func formatComponentStatus(status string) string {
	switch status {
	case "operational":
		return "Operational"
	case "degraded_performance":
		return "Degraded Performance"
	case "partial_outage":
		return "Partial Outage"
	case "major_outage":
		return "Major Outage"
	case "under_maintenance":
		return "Under Maintenance"
	case "investigating", "identified", "monitoring", "resolved", "postmortem", "none", "minor", "major", "critical",
		"maintenance", "scheduled", "in_progress", "verifying", "completed":
		return strings.ToUpper(status[:1]) + strings.ReplaceAll(status[1:], "_", " ")
	}
	return status
}
