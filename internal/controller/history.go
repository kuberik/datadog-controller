package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/DataDog/datadog-api-client-go/v2/api/datadogV2"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	obs "github.com/kuberik/rollout-controller/pkg/healthcheck/observation"
)

// errMissingEventsScope says the application key may not read events. A check
// that cannot read the history of alerts since its last evaluation must not
// say Healthy, so this becomes a Pending message.
var errMissingEventsScope = errors.New("API key lacks events_read: cannot see monitor alerts since the last evaluation")

// errMissingIncidentScope is the same for the incident search.
var errMissingIncidentScope = errors.New("API key lacks incident_read: cannot search incidents")

const (
	// historyPageSize and historyMaxPages bound one history read.
	historyPageSize = 100
	historyMaxPages = 5
)

// monitorAlertEvent is one transition of a monitor into Alert.
type monitorAlertEvent struct {
	Time time.Time
	// Tags are the event's tags; the alerting group's tags are among them.
	Tags []string
}

// incidentRecord is an incident as the history search returns it.
type incidentRecord struct {
	datadogIncident
	Created  time.Time
	Resolved *time.Time
	Open     bool
}

// historyQuerier reads what happened since the last evaluation. It is optional
// on a datadogAPI: without it checks judge current state only.
type historyQuerier interface {
	// MonitorAlertsSince lists the transitions of one monitor into Alert since
	// the given time, through the Events API (scope events_read).
	MonitorAlertsSince(ctx context.Context, monitorID int64, since time.Time) ([]monitorAlertEvent, error)
	// IncidentsSince lists incidents matching the query that are open or were
	// created or resolved at or after the given time.
	IncidentsSince(ctx context.Context, query string, since time.Time) ([]incidentRecord, error)
}

func isForbidden(resp *http.Response) bool {
	return resp != nil && (resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized)
}

func (c *datadogAPIClient) MonitorAlertsSince(ctx context.Context, monitorID int64, since time.Time) ([]monitorAlertEvent, error) {
	query := fmt.Sprintf("source:alert monitor_id:%d status:error", monitorID)
	var out []monitorAlertEvent
	cursor := ""
	for page := 0; page < historyMaxPages; page++ {
		params := datadogV2.NewListEventsOptionalParameters().
			WithFilterQuery(query).
			WithFilterFrom(since.UTC().Format(time.RFC3339)).
			WithFilterTo(time.Now().UTC().Format(time.RFC3339)).
			WithPageLimit(historyPageSize)
		if cursor != "" {
			params = params.WithPageCursor(cursor)
		}
		result, resp, err := c.events.ListEvents(c.requestContext(ctx), *params)
		if err != nil {
			if isForbidden(resp) {
				return nil, errMissingEventsScope
			}
			return nil, fmt.Errorf("list events %q: %w", query, withResponseBody(err))
		}
		for _, e := range result.Data {
			attrs := e.Attributes
			if attrs == nil || attrs.Timestamp == nil {
				continue
			}
			out = append(out, monitorAlertEvent{Time: *attrs.Timestamp, Tags: attrs.Tags})
		}
		next := ""
		if result.Meta != nil && result.Meta.Page != nil && result.Meta.Page.After != nil {
			next = *result.Meta.Page.After
		}
		if next == "" || len(result.Data) < historyPageSize {
			break
		}
		cursor = next
	}
	return out, nil
}

func (c *datadogAPIClient) IncidentsSince(ctx context.Context, query string, since time.Time) ([]incidentRecord, error) {
	fullQuery := "state:(active OR stable OR resolved) AND " + query
	var out []incidentRecord
	for page := 0; page < historyMaxPages; page++ {
		result, resp, err := c.incidents.SearchIncidents(c.requestContext(ctx), fullQuery,
			*datadogV2.NewSearchIncidentsOptionalParameters().
				WithPageSize(incidentSearchPageSz).
				WithPageOffset(int64(page) * incidentSearchPageSz).
				WithSort(datadogV2.INCIDENTSEARCHSORTORDER_CREATED_DESCENDING))
		if err != nil {
			if isForbidden(resp) {
				return nil, errMissingIncidentScope
			}
			return nil, fmt.Errorf("search incidents %q: %w", fullQuery, withResponseBody(err))
		}
		attributes := result.Data.Attributes
		if attributes == nil {
			return out, nil
		}
		for _, incident := range attributes.Incidents {
			a := incident.Data.Attributes
			if a == nil || a.Created == nil {
				continue
			}
			rec := incidentRecord{
				datadogIncident: datadogIncident{PublicID: a.GetPublicId(), Title: a.Title, Severity: incidentSeverity(a), Created: a.Created},
				Created:         *a.Created,
			}
			if r := a.Resolved.Get(); r != nil {
				rec.Resolved = r
			}
			rec.Open = rec.Resolved == nil
			if rec.Open || !rec.Created.Before(since) || (rec.Resolved != nil && !rec.Resolved.Before(since)) {
				out = append(out, rec)
			}
		}
		if len(attributes.Incidents) < incidentSearchPageSz {
			break
		}
	}
	return out, nil
}

// alertedSince is the groups of a monitor that transitioned into Alert in the
// events, restricted to groups matching the group tags. "*" stands for a
// monitor that is not grouped.
func alertedSince(events []monitorAlertEvent, groupTags []string) (groups []string, latest time.Time) {
	seen := map[string]bool{}
	for _, e := range events {
		group := eventGroup(e.Tags, groupTags)
		if group == "" {
			continue
		}
		if e.Time.After(latest) {
			latest = e.Time
		}
		if !seen[group] {
			seen[group] = true
			groups = append(groups, group)
		}
	}
	return groups, latest
}

// eventGroup is the alert group an event belongs to: its tags that look like
// group tags (key:value), or "*" without any. Empty when the event's tags
// contradict the group tags.
func eventGroup(tags, groupTags []string) string {
	wanted := map[string]string{}
	for _, t := range groupTags {
		if k, v, ok := strings.Cut(t, ":"); ok {
			wanted[k] = v
		}
	}
	var group []string
	for _, t := range tags {
		k, v, ok := strings.Cut(t, ":")
		if !ok {
			continue
		}
		if want, grouped := wanted[k]; grouped {
			if want != v {
				return ""
			}
			group = append(group, t)
		}
	}
	if len(group) == 0 {
		return "*"
	}
	return strings.Join(group, ",")
}

// maxLookBack bounds how far back a history window reaches when this controller
// has no record of its previous poll (after a restart) or could not read the
// history for a long time.
const maxLookBack = 24 * time.Hour

// historyStart is where the history window of an evaluation at now begins: the
// end of the previous history read whose verdict was persisted, if this
// controller has one in memory, else windowStart (after a restart), never
// further back than maxLookBack.
//
// lastEvaluatedTime alone is not the previous poll: a steady check writes no
// status, and a check that could not read the history writes Pending and moves
// lastEvaluatedTime without having looked, so a window from it would skip the
// time before that write.
//
// The window can only grow while nothing was found: an alert that fired makes a
// change (Unhealthy), which moves lastEvaluatedTime. So the page cap
// (historyMaxPages) cannot hide an alert behind a long quiet stretch: an
// evaluation needs one event or incident of the window to see it, and the
// events API returns the newest first.
func (r *HealthCheckReconciler) historyStart(hc *kuberikrolloutv1alpha1.HealthCheck, now time.Time, interval time.Duration) time.Time {
	var lastEvaluated *time.Time
	if t := hc.Status.LastEvaluatedTime; t != nil {
		lastEvaluated = &t.Time
	}
	start := windowStart(lastEvaluated, now, interval)
	if t, ok := r.polled.Load(client.ObjectKeyFromObject(hc)); ok {
		start = t.(time.Time)
	}
	if floor := now.Add(-maxLookBack); start.Before(floor) {
		start = floor
	}
	return start
}

// recordPoll remembers that the history up to end was read and its verdict
// persisted; the next window starts there.
func (r *HealthCheckReconciler) recordPoll(hc *kuberikrolloutv1alpha1.HealthCheck, end time.Time) {
	r.polled.Store(client.ObjectKeyFromObject(hc), end)
}

// windowStart is where the history window begins when this controller has no
// poll in memory: the last status write (status.lastEvaluatedTime), or one
// interval back for a check never evaluated. What the window finds carries its
// own time; whether it belongs to a consumer's attempt is the consumer's call
// (its cutoff).
func windowStart(lastEvaluated *time.Time, now time.Time, interval time.Duration) time.Time {
	start := now.Add(-interval)
	if lastEvaluated != nil {
		start = *lastEvaluated
	}
	return start
}

// strictHistory says whether a check must be Pending when it cannot read the
// history. The producers that opt in (DatadogIncidentCheck, and a DatadogMonitor
// with a bake) are strict; the annotation-driven checks that existed before the
// history read degrade to the current state with a warning observation instead,
// so an upgrade does not stall their bakes behind a missing key scope.
func strictHistory(hc *kuberikrolloutv1alpha1.HealthCheck) bool {
	if isGeneratedIncidentCheck(hc) {
		return true
	}
	ref := hc.Spec.SourceRef
	return ref != nil && ref.Kind == datadogMonitorKind && hc.Spec.Bake != nil
}

// historyWarning is the observation a degraded check carries. It has no verdict.
func historyWarning(err error, now metav1.Time) observation {
	reason := err.Error()
	switch {
	case errors.Is(err, errMissingEventsScope):
		reason = "API key lacks events_read"
	case errors.Is(err, errMissingIncidentScope):
		reason = "API key lacks incident_read"
	}
	o := obs.State("History", true, now)
	o.Healthy = nil
	o.Message = obs.Message("history unavailable: " + reason)
	return o
}
