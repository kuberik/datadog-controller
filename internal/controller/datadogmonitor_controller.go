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
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	datadoghqcomv1alpha1 "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

const (
	// AnnotationKeyHealthCheck is the annotation key that triggers HealthCheck creation
	AnnotationKeyHealthCheck = "kuberik.com/health-check"
	// AnnotationValueHealthCheck is the value that enables HealthCheck creation
	AnnotationValueHealthCheck = "true"
	// AnnotationBakeTime is how long the generated HealthCheck must stay healthy
	// (spec.bake.time), a Go duration such as 30m.
	AnnotationBakeTime = "kuberik.com/bake-time"
	// AnnotationBakeMinTime is the floor for the bake time (spec.bake.minTime).
	AnnotationBakeMinTime = "kuberik.com/bake-min-time"
)

// DatadogMonitorReconciler reconciles a DatadogMonitor object
type DatadogMonitorReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=datadoghq.com,resources=datadogmonitors,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=healthchecks,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *DatadogMonitorReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	// Fetch the DatadogMonitor instance
	datadogMonitor := &datadoghqcomv1alpha1.DatadogMonitor{}
	err := r.Get(ctx, req.NamespacedName, datadogMonitor)
	if err != nil {
		if errors.IsNotFound(err) {
			// Request object not found, could have been deleted after reconcile request.
			// Return and don't requeue
			logger.Info("DatadogMonitor resource not found. Ignoring since object must be deleted")
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		logger.Error(err, "Failed to get DatadogMonitor")
		return ctrl.Result{}, err
	}

	// Check if this DatadogMonitor should have a HealthCheck
	if !r.shouldCreateHealthCheck(datadogMonitor) {
		// Check if we need to clean up an existing HealthCheck
		if err := r.cleanupHealthCheckIfNeeded(ctx, datadogMonitor); err != nil {
			logger.Error(err, "Failed to cleanup HealthCheck")
			return ctrl.Result{}, err
		}
		return ctrl.Result{}, nil
	}

	// Ensure HealthCheck exists
	if err := r.ensureHealthCheck(ctx, datadogMonitor); err != nil {
		logger.Error(err, "Failed to ensure HealthCheck")
		return ctrl.Result{}, err
	}

	// Requeue every 30 seconds to keep HealthCheck status updated
	return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
}

// shouldCreateHealthCheck checks if a HealthCheck should be created for this DatadogMonitor
func (r *DatadogMonitorReconciler) shouldCreateHealthCheck(monitor *datadoghqcomv1alpha1.DatadogMonitor) bool {
	if monitor.Annotations == nil {
		return false
	}

	value, exists := monitor.Annotations[AnnotationKeyHealthCheck]
	return exists && value == AnnotationValueHealthCheck
}

// ensureHealthCheck ensures that a HealthCheck resource exists for the
// DatadogMonitor and matches it: labels, annotations, class, sourceRef and bake
// are synced on every reconcile, not only at creation. Status is never written
// here, so a provider's health history and lastEvaluatedTime are left
// alone.
func (r *DatadogMonitorReconciler) ensureHealthCheck(ctx context.Context, monitor *datadoghqcomv1alpha1.DatadogMonitor) error {
	logger := log.FromContext(ctx)
	healthCheckName := healthCheckNameFor(monitor)

	existing := &kuberikrolloutv1alpha1.HealthCheck{}
	err := r.Get(ctx, client.ObjectKey{Namespace: monitor.Namespace, Name: healthCheckName}, existing)
	switch {
	case err == nil && !isOwnedBy(existing, monitor):
		// Not ours to rewrite.
		logger.Info("HealthCheck exists and is not owned by this DatadogMonitor, leaving it alone", "name", healthCheckName)
		return nil
	case err != nil && !errors.IsNotFound(err):
		return fmt.Errorf("failed to get existing HealthCheck: %w", err)
	}

	healthCheck := &kuberikrolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: healthCheckName, Namespace: monitor.Namespace}}
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, healthCheck, func() error {
		if err := ctrl.SetControllerReference(monitor, healthCheck, r.Scheme); err != nil {
			return fmt.Errorf("failed to set controller reference: %w", err)
		}
		desired := desiredMonitorHealthCheck(monitor)
		healthCheck.Labels = desired.Labels
		healthCheck.Annotations = desired.Annotations
		healthCheck.Spec = desired.Spec
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to sync HealthCheck: %w", err)
	}
	if op != controllerutil.OperationResultNone {
		logger.Info("Synced HealthCheck", "name", healthCheckName, "namespace", monitor.Namespace, "operation", op)
	}
	return nil
}

func healthCheckNameFor(monitor *datadoghqcomv1alpha1.DatadogMonitor) string {
	return fmt.Sprintf("datadog-check-%s", monitor.Name)
}

// desiredMonitorHealthCheck is the HealthCheck a DatadogMonitor stands for,
// without its owner reference. Labels and annotations are the monitor's, wholesale,
// except the annotations this controller consumes: the enabling annotation and the
// bake annotations, which become spec.bake.
func desiredMonitorHealthCheck(monitor *datadoghqcomv1alpha1.DatadogMonitor) *kuberikrolloutv1alpha1.HealthCheck {
	labels := map[string]string{}
	for key, value := range monitor.Labels {
		labels[key] = value
	}
	labels["kuberik.com/datadog-monitor"] = monitor.Name
	labels["kuberik.com/managed-by"] = "datadog-controller"

	annotations := map[string]string{}
	for key, value := range monitor.Annotations {
		switch key {
		case AnnotationKeyHealthCheck, AnnotationBakeTime, AnnotationBakeMinTime:
		default:
			annotations[key] = value
		}
	}
	annotations["kuberik.com/datadog-monitor-name"] = monitor.Name
	annotations["kuberik.com/datadog-monitor-uid"] = string(monitor.UID)

	healthCheck := &kuberikrolloutv1alpha1.HealthCheck{}
	healthCheck.Labels, healthCheck.Annotations = labels, annotations
	healthCheck.Spec.Class = ptr.To(HealthCheckClassDatadogMonitorCRD)
	healthCheck.Spec.SourceRef = &kuberikrolloutv1alpha1.HealthCheckSourceRef{
		APIVersion: datadoghqcomv1alpha1.GroupVersion.String(), Kind: datadogMonitorKind, Name: monitor.Name,
	}
	healthCheck.Spec.Bake = bakeFromAnnotations(monitor.Annotations)
	return healthCheck
}

// bakeFromAnnotations reads kuberik.com/bake-time and kuberik.com/bake-min-time.
// A missing, unparsable or non-positive bake-time means no bake; a bake-min-time
// that is unparsable, non-positive or longer than the bake time is ignored.
func bakeFromAnnotations(annotations map[string]string) *kuberikrolloutv1alpha1.BakeSpec {
	bakeTime, err := time.ParseDuration(strings.TrimSpace(annotations[AnnotationBakeTime]))
	if err != nil || bakeTime <= 0 {
		return nil
	}
	bake := &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: bakeTime}}
	if minTime, err := time.ParseDuration(strings.TrimSpace(annotations[AnnotationBakeMinTime])); err == nil && minTime > 0 && minTime <= bakeTime {
		bake.MinTime = &metav1.Duration{Duration: minTime}
	}
	return bake
}

// isOwnedBy reports whether the HealthCheck is owned by the DatadogMonitor.
func isOwnedBy(healthCheck *kuberikrolloutv1alpha1.HealthCheck, monitor *datadoghqcomv1alpha1.DatadogMonitor) bool {
	for _, ownerRef := range healthCheck.OwnerReferences {
		if ownerRef.UID == monitor.UID && ownerRef.Kind == datadogMonitorKind &&
			ownerRef.APIVersion == datadoghqcomv1alpha1.GroupVersion.String() {
			return true
		}
	}
	return false
}

// cleanupHealthCheckIfNeeded removes HealthCheck if the annotation is removed
func (r *DatadogMonitorReconciler) cleanupHealthCheckIfNeeded(ctx context.Context, monitor *datadoghqcomv1alpha1.DatadogMonitor) error {
	logger := log.FromContext(ctx)

	// Generate HealthCheck name
	healthCheckName := healthCheckNameFor(monitor)

	// Check if HealthCheck exists
	existingHealthCheck := &kuberikrolloutv1alpha1.HealthCheck{}
	err := r.Get(ctx, client.ObjectKey{
		Namespace: monitor.Namespace,
		Name:      healthCheckName,
	}, existingHealthCheck)

	if err != nil && errors.IsNotFound(err) {
		// HealthCheck doesn't exist, nothing to clean up
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to get existing HealthCheck: %w", err)
	}

	if isOwnedBy(existingHealthCheck, monitor) {
		logger.Info("Deleting HealthCheck as annotation was removed", "name", healthCheckName, "namespace", monitor.Namespace)
		if err := r.Delete(ctx, existingHealthCheck); err != nil {
			return fmt.Errorf("failed to delete HealthCheck: %w", err)
		}
	}

	return nil
}

// SetupWithManager sets up the controller with the Manager.
func (r *DatadogMonitorReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&datadoghqcomv1alpha1.DatadogMonitor{}).
		Named("datadogmonitor").
		Complete(r)
}

// APIResourceInstalled reports whether the API server serves the given kind,
// using discovery. A missing group/version is "not installed", not an error.
func APIResourceInstalled(cfg *rest.Config, gv schema.GroupVersion, kind string) (bool, error) {
	dc, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return false, err
	}
	list, err := dc.ServerResourcesForGroupVersion(gv.String())
	if err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	for _, r := range list.APIResources {
		if r.Kind == kind {
			return true, nil
		}
	}
	return false, nil
}
