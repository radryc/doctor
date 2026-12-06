package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var kestrelProjectPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,15}$`)

const (
	defaultKestrelTimeout = 10 * time.Second
	defaultKestrelProject = "ops"
	defaultKestrelActor   = "doctor"
)

// KestrelConfig configures the optional Kestrel issue tracker. Doctor uses it
// for non-critical alerts: instead of paging a phone they become issues with
// the evidence attached. Critical alerts keep going through FCB/FCM.
//
// The zero value leaves the integration disabled; a receiver may still set its
// own url and secretEnv.
type KestrelConfig struct {
	Enabled   bool
	BaseURL   string
	Token     string
	Project   string
	Principal string
	Timeout   time.Duration
}

// KestrelSender creates a Kestrel issue for one alert or incident event.
type KestrelSender struct{}

// Type implements Sender.
func (KestrelSender) Type() string { return "kestrel" }

// Kinds implements Sender.
func (KestrelSender) Kinds() []string { return []string{KindAlert, KindIncident} }

// Validate implements Sender.
func (KestrelSender) Validate(receiver Receiver) error {
	if project := strings.TrimSpace(receiver.Target); project != "" {
		if !kestrelProjectPattern.MatchString(strings.ToLower(project)) {
			return fmt.Errorf("kestrel project %q must match %s", project, kestrelProjectPattern.String())
		}
	}
	return nil
}

// kestrelIssue is the subset of Kestrel's CreateWorkItemInput that Doctor sets.
type kestrelIssue struct {
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	Priority string   `json:"priority"`
	Labels   []string `json:"labels,omitempty"`
}

// Send implements Sender.
func (KestrelSender) Send(ctx context.Context, runtime Runtime, receiver Receiver, message Message) error {
	if !kestrelShouldRecord(message.Event) {
		// Kestrel tracks the opening of an issue. Resolutions and
		// intermediate incident updates would otherwise create duplicate
		// work items because the issue id is not stored on the alert.
		return nil
	}

	base := strings.TrimRight(strings.TrimSpace(receiver.URLValue()), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(runtime.Kestrel.BaseURL), "/")
	}
	if base == "" {
		return fmt.Errorf("delivery: receiver %q: kestrel backend not configured (set DOCTOR_SENTINEL_KESTREL_URL or receiver url/urlEnv)", receiver.Name)
	}
	project := strings.TrimSpace(receiver.Target)
	if project == "" {
		project = strings.TrimSpace(runtime.Kestrel.Project)
	}
	if project == "" {
		project = defaultKestrelProject
	}
	project = strings.ToLower(project)
	if !kestrelProjectPattern.MatchString(project) {
		return fmt.Errorf("delivery: receiver %q: invalid kestrel project %q", receiver.Name, project)
	}

	payload, err := json.Marshal(kestrelIssueFor(message))
	if err != nil {
		return err
	}

	endpoint := base + "/api/v1/projects/" + url.PathEscape(project) + "/issues"
	if err := runtime.checkURL(endpoint); err != nil {
		return fmt.Errorf("delivery: receiver %q: %w", receiver.Name, err)
	}

	timeout := runtime.Kestrel.Timeout
	if timeout <= 0 {
		timeout = defaultKestrelTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "doctor-sentinel")

	token := strings.TrimSpace(receiver.SecretValue())
	if token == "" {
		token = strings.TrimSpace(runtime.Kestrel.Token)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	actor := firstNonEmpty(
		headerValue(receiver.Headers, "X-Kestrel-Principal"),
		runtime.Kestrel.Principal,
		defaultKestrelActor,
	)
	req.Header.Set("X-Kestrel-Principal", actor)
	for key, value := range receiver.Headers {
		req.Header.Set(key, value)
	}
	return runtime.do(req)
}

func kestrelShouldRecord(event string) bool {
	event = strings.ToLower(strings.TrimSpace(event))
	switch event {
	case "firing", "open", "opened", "reopened":
		return true
	}
	// Incident events carry a namespace prefix ("incident.opened").
	return strings.HasSuffix(event, ".opened") || strings.HasSuffix(event, ".reopened")
}

func kestrelIssueFor(message Message) kestrelIssue {
	severity := firstNonEmpty(message.Severity, "warning")
	title := strings.TrimSpace(message.Title)
	if title == "" {
		title = "Doctor alert"
	}
	if message.Kind == KindIncident && !strings.HasPrefix(strings.ToLower(title), "incident") {
		title = "Incident: " + title
	}

	var body strings.Builder
	body.WriteString("Doctor recorded a **")
	body.WriteString(strings.ToLower(NormalizeSeverity(severity)))
	body.WriteString("** ")
	body.WriteString(message.Kind)
	body.WriteString(" via Sentinel.\n\n")
	if message.Summary != "" {
		body.WriteString(message.Summary)
		body.WriteString("\n\n")
	}
	for _, field := range message.Fields {
		if strings.TrimSpace(field.Value) == "" {
			continue
		}
		body.WriteString("- ")
		body.WriteString(field.Label)
		body.WriteString(": ")
		body.WriteString(field.Value)
		body.WriteString("\n")
	}
	for _, section := range message.Sections {
		if len(section.Lines) == 0 {
			continue
		}
		body.WriteString("\n### ")
		body.WriteString(section.Title)
		body.WriteString("\n")
		for _, line := range section.Lines {
			body.WriteString("- ")
			body.WriteString(line)
			body.WriteString("\n")
		}
	}
	body.WriteString("\n- Event: ")
	body.WriteString(firstNonEmpty(message.Event, message.Status, "firing"))
	body.WriteString("\n- Fingerprint: `")
	body.WriteString(firstNonEmpty(message.ID, "unknown"))
	body.WriteString("`\n")
	if message.URL != "" {
		body.WriteString("- Link: ")
		body.WriteString(message.URL)
		body.WriteString("\n")
	}

	labels := []string{"doctor", message.Kind, "severity:" + NormalizeSeverity(severity)}
	if message.Alert != nil {
		if message.Alert.Partition != "" {
			labels = append(labels, "partition:"+message.Alert.Partition)
		}
		if message.Alert.Source != "" {
			labels = append(labels, "source:"+message.Alert.Source)
		}
	}
	if message.ID != "" {
		labels = append(labels, "fingerprint:"+message.ID)
	}

	return kestrelIssue{
		Title:    "[" + strings.ToLower(NormalizeSeverity(severity)) + "] " + title,
		Body:     body.String(),
		Priority: kestrelPriority(message.Severity),
		Labels:   labels,
	}
}

func kestrelPriority(severity string) string {
	switch NormalizeSeverity(severity) {
	case SeverityCritical:
		// Kestrel only receives non-critical by policy, but keep a sensible
		// mapping if an operator overrides the severity filter.
		return "urgent"
	case SeverityWarning:
		return "medium"
	case SeverityInfo:
		return "low"
	default:
		return "medium"
	}
}
