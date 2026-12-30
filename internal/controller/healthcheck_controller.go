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
	"fmt"
	"strconv"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	datadoghqcomv1alpha1 "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	obs "github.com/kuberik/rollout-controller/pkg/healthcheck/observation"
)

// HealthCheckReconciler reconciles a HealthCheck object
type HealthCheckReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// DatadogAPI overrides the client built from the controller environment.
	DatadogAPI datadogAPI
	// SkipMonitorWatch disables the DatadogMonitor watch. Set it when the
	// Datadog Operator CRD is not installed; the API-based classes
	// (datadog, datadog-incidents) do not need it.
	SkipMonitorWatch bool

	// polled remembers, per check, the end of the last history window whose
	// verdict was persisted (see historyStart).
	polled sync.Map // types.NamespacedName -> time.Time
	// APIForProvider builds the Datadog client of a DatadogProvider from its
	// keys and site. Nil builds the real client; tests set it.
	APIForProvider func(apiKey, appKey, site string) datadogAPI
}

const datadogMonitorKind = "DatadogMonitor"

// monitorRequeue is how often a HealthCheck generated from a DatadogMonitor is
// refreshed from the monitor's status.
const monitorRequeue = 30 * time.Second

// +kubebuilder:rbac:groups=kuberik.com,resources=healthchecks,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=kuberik.com,resources=healthchecks/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=datadoghq.com,resources=datadogmonitors,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *HealthCheckReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the HealthCheck instance
	healthCheck := &kuberikrolloutv1alpha1.HealthCheck{}
	err := r.Get(ctx, req.NamespacedName, healthCheck)
	if err != nil {
		if errors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Return and don't requeue
			logger.Info("HealthCheck resource not found. Ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		logger.Error(err, "Failed to get HealthCheck")
		return ctrl.Result{}, err
	}

	if result, ok, err := r.reconcileDatadogClassHealthCheck(ctx, healthCheck); ok {
		return result, err
	}

	// Check if this HealthCheck is managed by our controller
	if !r.isManagedByDatadogController(healthCheck) {
		logger.V(1).Info("HealthCheck is not managed by datadog-controller, skipping")
		return ctrl.Result{}, nil
	}

	// Find the owner DatadogMonitor
	datadogMonitor, err := r.findOwnerDatadogMonitor(ctx, healthCheck)
	if err != nil {
		logger.Error(err, "Failed to find owner DatadogMonitor")
		return ctrl.Result{}, err
	}

	if datadogMonitor == nil {
		// No owner found: the check cannot run, so it is Pending with no
		// observations (stale ones would still read as failing).
		if err := r.updateHealthCheckStatus(ctx, healthCheck, monitorRequeue, kuberikrolloutv1alpha1.HealthStatusPending,
			"DatadogMonitor not found", nil, []observation(nil)); err != nil {
			logger.Error(err, "Failed to update HealthCheck status")
			return ctrl.Result{}, err
		}
		return ctrl.Result{RequeueAfter: monitorRequeue}, nil
	}

	// Update HealthCheck status based on DatadogMonitor status
	if err := r.updateHealthCheckStatusFromMonitor(ctx, healthCheck, datadogMonitor); err != nil {
		logger.Error(err, "Failed to update HealthCheck status from monitor")
		return ctrl.Result{}, err
	}

	// Requeue every 30 seconds to keep status updated
	return ctrl.Result{RequeueAfter: monitorRequeue}, nil
}

// isManagedByDatadogController checks if the HealthCheck is managed by our controller
func (r *HealthCheckReconciler) isManagedByDatadogController(healthCheck *kuberikrolloutv1alpha1.HealthCheck) bool {
	if healthCheck.Spec.Class != nil && *healthCheck.Spec.Class == HealthCheckClassDatadogMonitorCRD {
		return true
	}
	// HealthChecks generated before the class existed only carry the label.
	if healthCheck.Labels == nil {
		return false
	}

	value, exists := healthCheck.Labels["kuberik.com/managed-by"]
	return exists && value == "datadog-controller"
}

// isMonitorMissing reports a Get error that means "no such monitor": the
// object is gone, or the DatadogMonitor CRD is not installed at all.
func isMonitorMissing(err error) bool {
	return errors.IsNotFound(err) || meta.IsNoMatchError(err)
}

// findOwnerDatadogMonitor finds the DatadogMonitor that owns this HealthCheck
func (r *HealthCheckReconciler) findOwnerDatadogMonitor(ctx context.Context, healthCheck *kuberikrolloutv1alpha1.HealthCheck) (*datadoghqcomv1alpha1.DatadogMonitor, error) {
	// First try to find by owner reference
	for _, ownerRef := range healthCheck.OwnerReferences {
		if ownerRef.Kind == datadogMonitorKind && ownerRef.APIVersion == datadoghqcomv1alpha1.GroupVersion.String() {
			datadogMonitor := &datadoghqcomv1alpha1.DatadogMonitor{}
			err := r.Get(ctx, types.NamespacedName{
				Namespace: healthCheck.Namespace,
				Name:      ownerRef.Name,
			}, datadogMonitor)

			if err != nil && !isMonitorMissing(err) {
				return nil, fmt.Errorf("failed to get owner DatadogMonitor: %w", err)
			}

			if err == nil {
				return datadogMonitor, nil
			}
		}
	}

	// Fallback: try to find by annotation
	if healthCheck.Annotations != nil {
		if monitorName, exists := healthCheck.Annotations["kuberik.com/datadog-monitor-name"]; exists {
			datadogMonitor := &datadoghqcomv1alpha1.DatadogMonitor{}
			err := r.Get(ctx, types.NamespacedName{
				Namespace: healthCheck.Namespace,
				Name:      monitorName,
			}, datadogMonitor)

			if err != nil && !isMonitorMissing(err) {
				return nil, fmt.Errorf("failed to get DatadogMonitor by annotation: %w", err)
			}

			if err == nil {
				return datadogMonitor, nil
			}
		}
	}

	return nil, nil
}

// updateHealthCheckStatusFromMonitor updates the HealthCheck status based on DatadogMonitor status
func (r *HealthCheckReconciler) updateHealthCheckStatusFromMonitor(ctx context.Context, healthCheck *kuberikrolloutv1alpha1.HealthCheck, monitor *datadoghqcomv1alpha1.DatadogMonitor) error {
	logger := log.FromContext(ctx)

	var healthStatus kuberikrolloutv1alpha1.HealthStatus

	// Determine health status based on monitor state
	switch monitor.Status.MonitorState {
	case datadoghqcomv1alpha1.DatadogMonitorStateOK:
		healthStatus = kuberikrolloutv1alpha1.HealthStatusHealthy
	case datadoghqcomv1alpha1.DatadogMonitorStateAlert:
		healthStatus = kuberikrolloutv1alpha1.HealthStatusUnhealthy
	case datadoghqcomv1alpha1.DatadogMonitorStateWarn:
		// Warning state is considered pending (not explicitly failed)
		healthStatus = kuberikrolloutv1alpha1.HealthStatusPending
	case datadoghqcomv1alpha1.DatadogMonitorStateNoData:
		// No data state is considered pending
		healthStatus = kuberikrolloutv1alpha1.HealthStatusPending
	case datadoghqcomv1alpha1.DatadogMonitorStateSkipped:
		// Skipped state is considered pending
		healthStatus = kuberikrolloutv1alpha1.HealthStatusPending
	case datadoghqcomv1alpha1.DatadogMonitorStateIgnored:
		// Ignored state is considered pending
		healthStatus = kuberikrolloutv1alpha1.HealthStatusPending
	default:
		// Unknown state is considered pending
		healthStatus = kuberikrolloutv1alpha1.HealthStatusPending
	}

	logger.Info("Updating HealthCheck status from monitor",
		"healthCheck", healthCheck.Name,
		"monitor", monitor.Name,
		"monitorState", monitor.Status.MonitorState,
		"healthStatus", healthStatus)

	var healthy *bool
	switch monitor.Status.MonitorState {
	case datadoghqcomv1alpha1.DatadogMonitorStateOK:
		t := true
		healthy = &t
	case datadoghqcomv1alpha1.DatadogMonitorStateAlert, datadoghqcomv1alpha1.DatadogMonitorStateWarn:
		f := false
		healthy = &f
	}
	facts := monitorFacts{Name: monitor.Spec.Name, Type: string(monitor.Spec.Type), Query: monitor.Spec.Query, Healthy: healthy}
	if facts.Name == "" {
		facts.Name = monitor.Name
	}
	if monitor.Spec.Options.Thresholds != nil && monitor.Spec.Options.Thresholds.Critical != nil {
		if critical, err := strconv.ParseFloat(*monitor.Spec.Options.Thresholds.Critical, 64); err == nil {
			facts.Critical = &critical
		}
	}
	// The resource carries no current value; ask Datadog when the controller has
	// credentials, otherwise the observation degrades to a State.
	var querier metricQuerier
	if api, err := r.datadogAPI(); err == nil {
		querier, _ = api.(metricQuerier)
	}
	o := monitorObservation(ctx, querier, facts, nil, metav1.Now())
	var alertingGroups []string
	for _, t := range monitor.Status.TriggeredState {
		if t.State == datadoghqcomv1alpha1.DatadogMonitorStateAlert {
			alertingGroups = append(alertingGroups, t.MonitorGroup)
		}
	}
	o.Message = groupsMessage(alertingGroups)

	message := fmt.Sprintf("Monitor %s is %s", facts.Name, monitorStateLabel(monitor.Status.MonitorState))
	var failures []kuberikrolloutv1alpha1.HealthCheckFailure
	if monitor.Status.MonitorState == datadoghqcomv1alpha1.DatadogMonitorStateAlert {
		// The error time is when the monitor entered Alert (or its alerting groups
		// did), as the resource says. Without one the check holds Pending.
		if at, ok := monitorAlertTime(monitor); ok {
			var priority *int64
			if monitor.Spec.Priority != 0 {
				priority = &monitor.Spec.Priority
			}
			failures = applySeverityOverride([]kuberikrolloutv1alpha1.HealthCheckFailure{
				alertingMonitorFailure(facts.Name, 0, priority, alertingGroups, metav1.NewTime(at)),
			}, healthCheck.Annotations)
		} else {
			healthStatus = kuberikrolloutv1alpha1.HealthStatusPending
			message += ", but its resource carries no time for the alert; holding"
		}
	}
	// A monitor that alerted since the last evaluation and recovered still counts.
	var historyEnd time.Time // set when the history was read
	if hq, ok := r.historyAPI(); ok && monitor.Status.ID != 0 && healthStatus != kuberikrolloutv1alpha1.HealthStatusUnhealthy {
		polledAt := time.Now()
		events, herr := hq.MonitorAlertsSince(ctx, int64(monitor.Status.ID), r.historyStart(healthCheck, polledAt, monitorRequeue))
		switch {
		case herr != nil && !strictHistory(healthCheck):
			// A monitor that predates the history read keeps its verdict.
			return r.updateHealthCheckStatus(ctx, healthCheck, monitorRequeue, healthStatus,
				message, failures, []observation{o, historyWarning(herr, metav1.Now())})
		case herr != nil && healthStatus == kuberikrolloutv1alpha1.HealthStatusHealthy:
			// Not Healthy while blind to the history.
			return r.updateHealthCheckStatus(ctx, healthCheck, monitorRequeue, kuberikrolloutv1alpha1.HealthStatusPending,
				herr.Error(), nil, []observation{o})
		case herr == nil:
			historyEnd = polledAt
			if groups, latest := alertedSince(events, nil); len(groups) > 0 {
				healthStatus = kuberikrolloutv1alpha1.HealthStatusUnhealthy
				message = fmt.Sprintf("Monitor %s alerted at %s and has recovered", facts.Name, latest.UTC().Format(time.RFC3339))
				o.Message = groupsMessage(nil)
				failures = applySeverityOverride([]kuberikrolloutv1alpha1.HealthCheckFailure{
					alertingMonitorFailure(facts.Name, 0, nil, nil, metav1.NewTime(latest)),
				}, healthCheck.Annotations)
			}
		}
	}
	err := r.updateHealthCheckStatus(ctx, healthCheck, monitorRequeue, healthStatus, message, failures, []observation{o})
	if err == nil && !historyEnd.IsZero() {
		r.recordPoll(healthCheck, historyEnd)
	}
	return err
}

// historyAPI is the Datadog client when it can read history.
func (r *HealthCheckReconciler) historyAPI() (historyQuerier, bool) {
	api, err := r.datadogAPI()
	if err != nil {
		return nil, false
	}
	hq, ok := api.(historyQuerier)
	return hq, ok
}

// updateHealthCheckStatus updates the HealthCheck status
func (r *HealthCheckReconciler) updateHealthCheckStatus(ctx context.Context, healthCheck *kuberikrolloutv1alpha1.HealthCheck, interval time.Duration, status kuberikrolloutv1alpha1.HealthStatus, message string, failures []kuberikrolloutv1alpha1.HealthCheckFailure, observations ...[]observation) error {
	lastErrorTime, ok := nextLastErrorTime(healthCheck, status, failures)
	verdict := verdictFrom(ctx, status) // bake.Observe is told the provider's own verdict
	if !ok {
		// Unhealthy with no time from its inputs: hold Pending, never stamp now.
		status = kuberikrolloutv1alpha1.HealthStatusPending
		failures = nil
	}
	mergedFailures := healthCheck.Status.Failures
	if len(failures) > 0 {
		mergedFailures = mergeFailures(healthCheck.Status.Failures, failures)
	}
	failuresChanged := !sameFailures(mergedFailures, healthCheck.Status.Failures)
	now := metav1.Now()
	historyChanged := observeHistory(healthCheck, verdict, now.Time, interval)
	// Only update if status has changed
	var merged []observation
	observationsChanged := false
	writeObservations := len(observations) > 0
	if writeObservations {
		merged, observationsChanged = obs.Merge(healthCheck.Status.Observations, observations[0])
	}
	if !historyChanged && !observationsChanged && !failuresChanged && healthCheck.Status.Status == status &&
		ptr.Deref(healthCheck.Status.Message, "") == message &&
		sameTime(healthCheck.Status.LastErrorTime, lastErrorTime) {
		return nil // nothing really changed: nothing to write (no periodic stamp)
	}

	if healthCheck.Status.Status != status {
		healthCheck.Status.LastChangeTime = &now
	}
	healthCheck.Status.Status = status
	healthCheck.Status.Message = &message
	healthCheck.Status.LastErrorTime = lastErrorTime
	healthCheck.Status.Failures = mergedFailures
	if writeObservations {
		healthCheck.Status.Observations = merged
	}
	healthCheck.Status.LastEvaluatedTime = &now

	return r.Status().Update(ctx, healthCheck)
}

// enqueueHealthChecksForMonitor enqueues HealthCheck objects that are owned by a given DatadogMonitor
func (r *HealthCheckReconciler) enqueueHealthChecksForMonitor(ctx context.Context, obj client.Object) []reconcile.Request {
	datadogMonitor, ok := obj.(*datadoghqcomv1alpha1.DatadogMonitor)
	if !ok {
		return []reconcile.Request{}
	}

	// Find all HealthCheck resources that might be owned by this DatadogMonitor
	healthChecks := &kuberikrolloutv1alpha1.HealthCheckList{}
	err := r.List(ctx, healthChecks, client.InNamespace(datadogMonitor.Namespace))
	if err != nil {
		return []reconcile.Request{}
	}

	var requests []reconcile.Request
	for _, healthCheck := range healthChecks.Items {
		// Check if this HealthCheck is owned by our DatadogMonitor
		for _, ownerRef := range healthCheck.OwnerReferences {
			if ownerRef.UID == datadogMonitor.UID && ownerRef.Kind == datadogMonitorKind && ownerRef.APIVersion == datadoghqcomv1alpha1.GroupVersion.String() {
				requests = append(requests, reconcile.Request{
					NamespacedName: types.NamespacedName{
						Name:      healthCheck.Name,
						Namespace: healthCheck.Namespace,
					},
				})
				break
			}
		}
	}

	return requests
}

// SetupWithManager sets up the controller with the Manager.
func (r *HealthCheckReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&kuberikrolloutv1alpha1.HealthCheck{}, builder.WithPredicates(obs.IgnoreObservationOnlyUpdates(), ignoreLastEvaluatedOnly))
	if !r.SkipMonitorWatch {
		b = b.Watches(
			&datadoghqcomv1alpha1.DatadogMonitor{},
			handler.EnqueueRequestsFromMapFunc(r.enqueueHealthChecksForMonitor),
		)
	}
	return b.Named("healthcheck").Complete(r)
}

// monitorStateLabel is the state as a person would say it; an empty state is "unknown".
func monitorStateLabel(state datadoghqcomv1alpha1.DatadogMonitorState) string {
	if state == "" {
		return "unknown"
	}
	return string(state)
}

// monitorAlertTime is when the DatadogMonitor resource says the monitor went
// into Alert: the newest transition time of its alerting groups, else the
// transition time of the monitor's state. False when the resource has neither.
func monitorAlertTime(monitor *datadoghqcomv1alpha1.DatadogMonitor) (time.Time, bool) {
	var best time.Time
	for _, t := range monitor.Status.TriggeredState {
		if t.State == datadoghqcomv1alpha1.DatadogMonitorStateAlert && t.LastTransitionTime.After(best) {
			best = t.LastTransitionTime.Time
		}
	}
	if best.IsZero() && monitor.Status.MonitorStateLastTransitionTime != nil {
		best = monitor.Status.MonitorStateLastTransitionTime.Time
	}
	return best, !best.IsZero()
}
