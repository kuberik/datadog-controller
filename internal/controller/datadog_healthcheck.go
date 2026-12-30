/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/log"

	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
	obs "github.com/kuberik/rollout-controller/pkg/healthcheck/observation"
)

const (
	// HealthCheckClassDatadog evaluates Datadog monitors selected by ID and/or tags.
	HealthCheckClassDatadog = "datadog"
	// HealthCheckClassDatadogIncidents is unhealthy while a matching Datadog incident is open.
	HealthCheckClassDatadogIncidents = "datadog-incidents"
	// HealthCheckClassDatadogMonitorCRD marks HealthChecks generated from an annotated
	// DatadogMonitor resource; their state mirrors the resource's status.
	HealthCheckClassDatadogMonitorCRD = "datadog-monitor-crd"

	// AnnotationDatadogMonitorIDs is a comma-separated list of monitor IDs.
	AnnotationDatadogMonitorIDs = "healthcheck.kuberik.com/datadog-monitor-ids"
	// AnnotationDatadogMonitorTags is a comma-separated list of monitor tags; a monitor
	// is selected when it carries all of them.
	AnnotationDatadogMonitorTags = "healthcheck.kuberik.com/datadog-monitor-tags"
	// AnnotationDatadogGroupTags is a comma-separated list of tags that narrows the
	// groups of each selected monitor (e.g. "service:api" picks the service:api group
	// of a monitor grouped by service).
	AnnotationDatadogGroupTags = "healthcheck.kuberik.com/datadog-group-tags"
	// AnnotationDatadogIncidentQuery is a Datadog incident search query; only open
	// (active or stable) incidents are considered.
	AnnotationDatadogIncidentQuery = "healthcheck.kuberik.com/datadog-incident-query"
	// AnnotationRequeueInterval overrides how often Datadog is polled.
	AnnotationRequeueInterval = "healthcheck.kuberik.com/requeue-interval"

	defaultDatadogPollInterval = 60 * time.Second
	monitorStatusAlert         = "Alert"
	maxListedInMessage         = 5
)

// reconcileDatadogClassHealthCheck handles HealthChecks of the datadog and
// datadog-incidents classes. ok is false for any other class.
func (r *HealthCheckReconciler) reconcileDatadogClassHealthCheck(
	ctx context.Context,
	healthCheck *kuberikrolloutv1alpha1.HealthCheck,
) (result ctrl.Result, ok bool, err error) {
	if healthCheck.Spec.Class == nil {
		return ctrl.Result{}, false, nil
	}
	class := *healthCheck.Spec.Class
	if class != HealthCheckClassDatadog && class != HealthCheckClassDatadogIncidents {
		return ctrl.Result{}, false, nil
	}

	logger := log.FromContext(ctx)
	interval := pollInterval(healthCheck)
	requeue := ctrl.Result{RequeueAfter: interval}

	// A check generated from a DatadogIncidentCheck reads its query and its
	// credentials from the producer and its provider; every other check reads
	// annotations and the controller environment.
	annotations := healthCheck.Annotations
	var api datadogAPI
	if isGeneratedIncidentCheck(healthCheck) {
		var settings *generatedSettings
		settings, err = r.generatedIncidentSettings(ctx, healthCheck)
		if settings != nil {
			interval = settings.interval
			requeue = ctrl.Result{RequeueAfter: interval}
		}
		if err != nil {
			logger.Info("Cannot evaluate generated HealthCheck, marking it Pending", "error", err.Error())
			return requeue, true, r.setPending(ctx, healthCheck, interval, err.Error())
		}
		api, annotations = settings.api, settings.annotations
	} else {
		api, err = r.datadogAPI()
	}
	if err != nil {
		logger.Info("Datadog API is not configured, marking HealthCheck Pending", "error", err.Error())
		return requeue, true, r.setPending(ctx, healthCheck, interval, err.Error())
	}

	var unhealthy bool
	var message string
	var observations []observation
	var failures []kuberikrolloutv1alpha1.HealthCheckFailure
	now := metav1.Now()
	// What happened since the last evaluation counts too, when the API can say.
	blind := false
	hist := history{strict: strictHistory(healthCheck), since: r.historyStart(healthCheck, now.Time, interval), blind: &blind}
	hist.api, _ = api.(historyQuerier)
	if class == HealthCheckClassDatadog {
		unhealthy, message, observations, failures, err = evaluateMonitors(ctx, api, hist, annotations, now)
	} else {
		unhealthy, message, observations, failures, err = evaluateIncidents(ctx, api, hist, annotations, now)
	}
	if err != nil {
		logger.Info("Datadog evaluation failed, marking HealthCheck Pending", "error", err.Error())
		if errors.Is(err, errUntimedAlert) {
			ctx = withVerdict(ctx, kuberikrolloutv1alpha1.HealthStatusUnhealthy) // a real failure, only without a time
		}
		return requeue, true, r.setPending(ctx, healthCheck, interval, err.Error())
	}

	status := kuberikrolloutv1alpha1.HealthStatusHealthy
	if unhealthy && len(failures) == 0 {
		// Something is failing but nothing it reports has a time of its own, so
		// there is no error time to write: hold, never stamp now (the clock still ends).
		ctx = withVerdict(ctx, kuberikrolloutv1alpha1.HealthStatusUnhealthy)
		return requeue, true, r.setPending(ctx, healthCheck, interval, message)
	}
	if unhealthy {
		status = kuberikrolloutv1alpha1.HealthStatusUnhealthy
	}
	failures = applySeverityOverride(failures, healthCheck.Annotations)
	err = r.setStatusWithObservations(ctx, healthCheck, interval, status, message, observations, true, failures...)
	if err == nil && !blind {
		r.recordPoll(healthCheck, now.Time)
	}
	return requeue, true, err
}

func (r *HealthCheckReconciler) datadogAPI() (datadogAPI, error) {
	if r.DatadogAPI != nil {
		return r.DatadogAPI, nil
	}
	return newDatadogAPIFromEnv()
}

// evaluateMonitors is unhealthy while any selected monitor, restricted to the
// groups matching the group tags, is alerting.
//
//nolint:gocyclo // one pass over the monitors: filter, history, verdict, failures
func evaluateMonitors(ctx context.Context, api datadogAPI, hist history, annotations map[string]string, now metav1.Time) (bool, string, []observation, []kuberikrolloutv1alpha1.HealthCheckFailure, error) {
	ids, err := parseMonitorIDs(annotations[AnnotationDatadogMonitorIDs])
	if err != nil {
		return false, "", nil, nil, err
	}
	monitorTags := splitList(annotations[AnnotationDatadogMonitorTags])
	groupTags := splitList(annotations[AnnotationDatadogGroupTags])
	if len(ids) == 0 && len(monitorTags) == 0 {
		return false, "", nil, nil, fmt.Errorf("set %s and/or %s", AnnotationDatadogMonitorIDs, AnnotationDatadogMonitorTags)
	}

	monitors := map[int64]datadogMonitorState{}
	for _, id := range ids {
		monitor, err := api.GetMonitor(ctx, id)
		if err != nil {
			return false, "", nil, nil, err
		}
		monitors[monitor.ID] = monitor
	}
	if len(monitorTags) > 0 {
		listed, err := api.ListMonitorsByTags(ctx, monitorTags)
		if err != nil {
			return false, "", nil, nil, err
		}
		for _, monitor := range listed {
			if hasAllTags(monitor.Tags, monitorTags) {
				monitors[monitor.ID] = monitor
			}
		}
	}
	if len(monitors) == 0 {
		return false, fmt.Sprintf("No Datadog monitors carry tags %v; nothing to evaluate", monitorTags), nil, nil, nil
	}

	querier, _ := api.(metricQuerier)
	observations := make([]observation, 0, len(monitors))
	var alerting []string
	var failures []kuberikrolloutv1alpha1.HealthCheckFailure
	var failureIDs []int64
	evaluated := 0
	var historyErr error
	var untimed []string
	for _, monitor := range monitors {
		statuses := monitorStatuses(monitor, groupTags)
		if len(statuses) == 0 {
			continue
		}
		evaluated++
		var alertingGroups []string
		var errAt time.Time // newest time Datadog gives for an alerting group
		note := func(t time.Time) {
			if t.After(errAt) {
				errAt = t
			}
		}
		verdicts := make([]string, 0, len(statuses))
		for group, status := range statuses {
			verdicts = append(verdicts, status)
			if status == monitorStatusAlert {
				alertingGroups = append(alertingGroups, group)
				if t, ok := monitor.GroupTimes[group]; ok {
					note(t)
				}
			}
		}
		// Alerts since the last evaluation that have already resolved.
		if hist.api != nil {
			events, err := hist.api.MonitorAlertsSince(ctx, monitor.ID, hist.since)
			if err != nil {
				historyErr = err
				hist.markBlind()
			} else {
				recent, latest := alertedSince(events, groupTags)
				if len(recent) > 0 {
					note(latest)
				}
				for _, g := range recent {
					if !contains(alertingGroups, g) {
						alertingGroups = append(alertingGroups, g)
					}
				}
			}
		}
		o := monitorObservation(ctx, querier, monitorFacts{
			Name: monitor.Name, Type: monitor.Type, Query: monitor.Query,
			Critical: monitor.Critical, Healthy: healthFromStatuses(verdicts),
		}, groupTags, now)
		o.Message = groupsMessage(alertingGroups)
		observations = append(observations, o)
		if len(alertingGroups) > 0 && errAt.IsZero() {
			// Alerting, but Datadog gives no time for it: not an error we can date.
			untimed = append(untimed, fmt.Sprintf("%s [%s]", monitor.Name, strings.Join(alertingGroups, "; ")))
			continue
		}
		if len(alertingGroups) > 0 {
			sort.Strings(alertingGroups)
			failures = append(failures, alertingMonitorFailure(monitor.Name, monitor.ID, monitor.Priority, alertingGroups, metav1.NewTime(errAt)))
			failureIDs = append(failureIDs, monitor.ID)
			alerting = append(alerting, fmt.Sprintf("%s [%s]", monitor.Name, strings.Join(alertingGroups, "; ")))
		}
	}
	if evaluated == 0 {
		return false, fmt.Sprintf("None of the %d matched Datadog monitors has groups matching %v; nothing to evaluate",
			len(monitors), groupTags), nil, nil, nil
	}
	observations = obs.Sort(observations)
	// Without the history the check cannot tell a quiet window from a blind one,
	// so it is never Healthy. An alert that is visible anyway still fails.
	if historyErr != nil && hist.strict && len(alerting) == 0 {
		return false, "", nil, nil, historyErr
	}
	if historyErr != nil && !hist.strict {
		observations = append(observations, historyWarning(historyErr, now))
	}
	if len(alerting) == 0 && len(untimed) > 0 {
		sort.Strings(untimed)
		return false, "", nil, nil, fmt.Errorf("%w, holding: %s", errUntimedAlert, summarize(untimed))
	}
	if len(alerting) > 0 {
		sort.Strings(alerting)
		sort.Sort(failuresByID{failures, failureIDs})
		disambiguateSources(failures, failureIDs)
		return true, fmt.Sprintf("%d of %d Datadog monitors alerting: %s",
			len(alerting), evaluated, summarize(alerting)), observations, failures, nil
	}
	return false, fmt.Sprintf("%d Datadog monitors OK", evaluated), observations, nil, nil
}

// monitorStatuses returns the status of each monitor group consistent with the
// group tags. A group is consistent unless it has one of the tag keys with a
// different value, so a monitor not grouped by a key is evaluated as a whole.
// Monitors without group state fall back to their overall state.
func monitorStatuses(monitor datadogMonitorState, groupTags []string) map[string]string {
	if len(monitor.Groups) == 0 {
		return map[string]string{"*": monitor.OverallState}
	}
	statuses := map[string]string{}
	for group, status := range monitor.Groups {
		if groupMatches(group, groupTags) {
			statuses[group] = status
		}
	}
	return statuses
}

func groupMatches(group string, groupTags []string) bool {
	values := map[string]string{}
	for _, tag := range strings.Split(group, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(tag), ":")
		if ok {
			values[key] = value
		}
	}
	for _, tag := range groupTags {
		key, want, ok := strings.Cut(tag, ":")
		if !ok {
			continue
		}
		if got, grouped := values[key]; grouped && got != want {
			return false
		}
	}
	return true
}

// evaluateIncidents is unhealthy while any open incident matches the query.
func evaluateIncidents(ctx context.Context, api datadogAPI, hist history, annotations map[string]string, now metav1.Time) (bool, string, []observation, []kuberikrolloutv1alpha1.HealthCheckFailure, error) {
	query := strings.TrimSpace(annotations[AnnotationDatadogIncidentQuery])
	if query == "" {
		return false, "", nil, nil, fmt.Errorf("set %s", AnnotationDatadogIncidentQuery)
	}
	var incidents []datadogIncident
	var resolved = map[int64]bool{}
	var warning []observation
	if hist.api != nil {
		records, err := hist.api.IncidentsSince(ctx, query, hist.since)
		if err != nil && hist.strict {
			return false, "", nil, nil, err
		}
		if err != nil {
			// Degrade to the open incidents, with a warning.
			warning = append(warning, historyWarning(err, now))
			hist.markBlind()
			if incidents, err = api.SearchOpenIncidents(ctx, query); err != nil {
				return false, "", nil, nil, err
			}
		}
		for _, rec := range records {
			// Open ones, and ones opened since the last evaluation even if they
			// have closed again. One opened and closed before it is history.
			if rec.Open || !rec.Created.Before(hist.since) {
				inc := rec.datadogIncident
				created := rec.Created
				inc.Created = &created
				incidents = append(incidents, inc)
				resolved[rec.PublicID] = !rec.Open
			}
		}
	} else {
		var err error
		incidents, err = api.SearchOpenIncidents(ctx, query)
		if err != nil {
			return false, "", nil, nil, err
		}
	}
	if len(incidents) == 0 {
		return false, "No open Datadog incidents match", append([]observation{obs.Count(incidentsObservationName, 0, now)}, warning...), nil, nil
	}
	described := make([]string, 0, len(incidents))
	failures := make([]kuberikrolloutv1alpha1.HealthCheckFailure, 0, len(incidents))
	var untimed []string
	for _, incident := range incidents {
		d := fmt.Sprintf("#%d %s", incident.PublicID, incident.Title)
		if incident.Created == nil {
			// No creation time from Datadog: it cannot be dated, and is never "now".
			untimed = append(untimed, d)
			continue
		}
		failures = append(failures, incidentFailure(incident, metav1.NewTime(*incident.Created)))
		if resolved[incident.PublicID] {
			d += " (resolved)"
		}
		described = append(described, d)
	}
	if len(failures) == 0 {
		return false, "", nil, nil, fmt.Errorf("Datadog incidents open with no creation time reported, holding: %s", summarize(untimed)) //nolint:staticcheck // ST1005: Datadog is a proper noun
	}
	count := obs.Count(incidentsObservationName, len(failures), now)
	count.Message = listMessage(described, ", ")
	word := "open "
	for _, r := range resolved {
		if r {
			word = ""
		}
	}
	return true, fmt.Sprintf("%d %sDatadog incidents: %s", len(failures), word, summarize(described)), append([]observation{count}, warning...), failures, nil
}

// setPending writes Pending and a message with no observations: it is used when
// the check cannot be evaluated, and values from an earlier evaluation would
// still read as a verdict. lastErrorTime is left as it was; only an Unhealthy
// evaluation writes it, from the time its inputs give, and nothing clears it.
func (r *HealthCheckReconciler) setPending(
	ctx context.Context,
	healthCheck *kuberikrolloutv1alpha1.HealthCheck,
	interval time.Duration,
	message string,
) error {
	return r.setStatusWithObservations(ctx, healthCheck, interval, kuberikrolloutv1alpha1.HealthStatusPending, message, nil, true)
}

// setStatusWithObservations is setPending for any status, and also writes status.observations
// when writeObservations is set; otherwise observations are left as they were
// (an evaluation error says nothing new about the measured values).
func (r *HealthCheckReconciler) setStatusWithObservations(
	ctx context.Context,
	healthCheck *kuberikrolloutv1alpha1.HealthCheck,
	interval time.Duration,
	status kuberikrolloutv1alpha1.HealthStatus,
	message string,
	observations []observation,
	writeObservations bool,
	failures ...kuberikrolloutv1alpha1.HealthCheckFailure,
) error {
	lastErrorTime, ok := nextLastErrorTime(healthCheck, status, failures)
	verdict := verdictFrom(ctx, status) // bake.Observe is told the provider's own verdict
	if !ok {
		// Unhealthy, but nothing it reports carries a time: hold Pending.
		status = kuberikrolloutv1alpha1.HealthStatusPending
		failures = nil
	}

	currentMessage := ""
	if healthCheck.Status.Message != nil {
		currentMessage = *healthCheck.Status.Message
	}
	observationsChanged := false
	if writeObservations {
		observations, observationsChanged = obs.Merge(healthCheck.Status.Observations, observations)
	}
	// Failures are a witness: only merged into, never dropped by a Healthy or
	// Pending evaluation (the rollout controller resets them on a new deploy).
	mergedFailures := healthCheck.Status.Failures
	if len(failures) > 0 {
		mergedFailures = mergeFailures(healthCheck.Status.Failures, failures)
	}
	failuresChanged := !sameFailures(mergedFailures, healthCheck.Status.Failures)
	now := metav1.Now()
	historyChanged := observeHistory(healthCheck, verdict, now.Time, interval)
	if !historyChanged && healthCheck.Status.Status == status && currentMessage == message && sameTime(lastErrorTime, healthCheck.Status.LastErrorTime) && !observationsChanged && !failuresChanged {
		return nil // nothing really changed: nothing to write (no periodic stamp)
	}
	healthCheck.Status.Failures = mergedFailures
	if writeObservations {
		healthCheck.Status.Observations = observations
	}

	if healthCheck.Status.Status != status {
		healthCheck.Status.LastChangeTime = &now
	}
	healthCheck.Status.Status = status
	healthCheck.Status.Message = &message
	healthCheck.Status.LastErrorTime = lastErrorTime
	healthCheck.Status.LastEvaluatedTime = &now
	return r.Status().Update(ctx, healthCheck)
}

// observeHistory keeps the health history (healthySince) for the verdict being
// written, through the shared bake.Observe, and reports whether it changed anything.
// A Datadog check watches the same monitor for ever: no identity, only Unhealthy
// restarts it.
func observeHistory(healthCheck *kuberikrolloutv1alpha1.HealthCheck, status kuberikrolloutv1alpha1.HealthStatus, now time.Time, interval time.Duration) bool {
	before := healthCheck.Status.DeepCopy()
	floorOnRecovery(&healthCheck.Status, *before, status, now, interval)
	bake.Observe(&healthCheck.Status, status, nil, now, healthCheck.CreationTimestamp.Time)
	return !equality.Semantic.DeepEqual(before.HealthySince, healthCheck.Status.HealthySince)
}

func sameTime(a, b *metav1.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(b)
}

func pollInterval(healthCheck *kuberikrolloutv1alpha1.HealthCheck) time.Duration {
	if value := strings.TrimSpace(healthCheck.Annotations[AnnotationRequeueInterval]); value != "" {
		if interval, err := time.ParseDuration(value); err == nil && interval >= 10*time.Second {
			return interval
		}
	}
	return defaultDatadogPollInterval
}

func parseMonitorIDs(value string) ([]int64, error) {
	items := splitList(value)
	ids := make([]int64, 0, len(items))
	for _, item := range items {
		id, err := strconv.ParseInt(item, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid monitor id %q in %s", item, AnnotationDatadogMonitorIDs)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func splitList(value string) []string {
	var items []string
	for _, item := range strings.Split(value, ",") {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			items = append(items, trimmed)
		}
	}
	return items
}

func hasAllTags(tags []string, required []string) bool {
	present := map[string]bool{}
	for _, tag := range tags {
		present[tag] = true
	}
	for _, tag := range required {
		if !present[tag] {
			return false
		}
	}
	return true
}

func summarize(items []string) string {
	if len(items) <= maxListedInMessage {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:maxListedInMessage], ", "), len(items)-maxListedInMessage)
}

// nextLastErrorTime is the lastErrorTime to write for a new status. An Unhealthy
// verdict takes it from the failures it reports (their FirstSeenTime is the time
// Datadog gives for the alert, event or incident), moving forward only; any other
// verdict keeps the existing value, so the witness survives recovery. ok is false
// for an Unhealthy verdict with no time to report: it must be held Pending, because
// an error time is never "now".
func nextLastErrorTime(healthCheck *kuberikrolloutv1alpha1.HealthCheck, status kuberikrolloutv1alpha1.HealthStatus, failures []kuberikrolloutv1alpha1.HealthCheckFailure) (*metav1.Time, bool) {
	lastErrorTime := healthCheck.Status.LastErrorTime
	if status != kuberikrolloutv1alpha1.HealthStatusUnhealthy {
		return lastErrorTime, true
	}
	var newest *metav1.Time
	for i := range failures {
		if t := failures[i].FirstSeenTime; !t.IsZero() && (newest == nil || t.After(newest.Time)) {
			t := t
			newest = &t
		}
	}
	if newest == nil {
		return lastErrorTime, false
	}
	if lastErrorTime == nil || newest.After(lastErrorTime.Time) {
		lastErrorTime = newest
	}
	return lastErrorTime, true
}

// failuresByID sorts failures by monitor id, so entries come out in a stable
// order regardless of map iteration.
type failuresByID struct {
	failures []kuberikrolloutv1alpha1.HealthCheckFailure
	ids      []int64
}

func (f failuresByID) Len() int           { return len(f.ids) }
func (f failuresByID) Less(i, j int) bool { return f.ids[i] < f.ids[j] }
func (f failuresByID) Swap(i, j int) {
	f.ids[i], f.ids[j] = f.ids[j], f.ids[i]
	f.failures[i], f.failures[j] = f.failures[j], f.failures[i]
}

// history is what an evaluation may read about the time since the last one.
type history struct {
	// strict makes an unreadable history Pending instead of a warning.
	strict bool
	api    historyQuerier
	since  time.Time
	// blind is set when a history read failed in this evaluation, so the
	// window it covered is not counted as read.
	blind *bool
}

func (h history) markBlind() {
	if h.blind != nil {
		*h.blind = true
	}
}

func contains(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// errUntimedAlert: monitors are alerting but none of them reports a time.
var errUntimedAlert = errors.New("Datadog monitors alerting with no time reported") //nolint:staticcheck // ST1005: Datadog is a proper noun

type verdictCtxKey struct{}

// withVerdict carries the provider's own verdict to the status writer when what is written
// is Pending because the failure has no time: no error time is invented, but the failure
// still ends the run of health.
func withVerdict(ctx context.Context, v kuberikrolloutv1alpha1.HealthStatus) context.Context {
	return context.WithValue(ctx, verdictCtxKey{}, v)
}

func verdictFrom(ctx context.Context, written kuberikrolloutv1alpha1.HealthStatus) kuberikrolloutv1alpha1.HealthStatus {
	if v, ok := ctx.Value(verdictCtxKey{}).(kuberikrolloutv1alpha1.HealthStatus); ok {
		return v
	}
	return written
}
