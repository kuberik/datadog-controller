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

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	datadogv1alpha1 "github.com/kuberik/datadog-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/producer"
)

// DatadogIncidentCheckKind is the kind recorded in a generated HealthCheck's
// spec.sourceRef.
const DatadogIncidentCheckKind = "DatadogIncidentCheck"

// DatadogIncidentCheckReconciler generates one HealthCheck of class
// datadog-incidents per DatadogIncidentCheck, with the same name and namespace.
// The HealthCheckReconciler evaluates it.
type DatadogIncidentCheckReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=kuberik.com,resources=datadogincidentchecks,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=kuberik.com,resources=datadogincidentchecks/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=kuberik.com,resources=datadogincidentchecks/finalizers,verbs=update
// +kubebuilder:rbac:groups=kuberik.com,resources=healthchecks,verbs=get;list;watch;create;update;patch;delete

// Reconcile creates or updates the HealthCheck generated for one DatadogIncidentCheck.
func (r *DatadogIncidentCheckReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	dic := &datadogv1alpha1.DatadogIncidentCheck{}
	if err := r.Get(ctx, req.NamespacedName, dic); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	hc := &kuberikrolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: dic.Name, Namespace: dic.Namespace}}
	// A HealthCheck of that name that something else owns is not ours to rewrite.
	if err := r.Get(ctx, client.ObjectKeyFromObject(hc), hc); err == nil {
		if !metav1.IsControlledBy(hc, dic) {
			logger.Info("HealthCheck exists and is not controlled by this DatadogIncidentCheck", "healthCheck", hc.Name)
			return ctrl.Result{}, r.setReady(ctx, dic, metav1.ConditionFalse, "NameConflict",
				fmt.Sprintf("HealthCheck %s exists and is not controlled by this DatadogIncidentCheck", hc.Name), "")
		}
	} else if !apierrors.IsNotFound(err) {
		return ctrl.Result{}, err
	}

	hc = &kuberikrolloutv1alpha1.HealthCheck{ObjectMeta: metav1.ObjectMeta{Name: dic.Name, Namespace: dic.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, hc, func() error {
		if err := controllerutil.SetControllerReference(dic, hc, r.Scheme); err != nil {
			return err
		}
		desired := desiredIncidentHealthCheck(dic)
		// Labels and annotations are the template's, wholesale: an entry removed
		// from the template leaves the HealthCheck.
		hc.Labels = desired.Labels
		hc.Annotations = desired.Annotations
		hc.Spec = desired.Spec
		return nil
	})
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{}, r.setReady(ctx, dic, metav1.ConditionTrue, "HealthCheckReady",
		fmt.Sprintf("HealthCheck %s matches the spec", hc.Name), hc.Name)
}

// desiredIncidentHealthCheck is the HealthCheck a DatadogIncidentCheck stands for,
// without its owner reference. The class is datadog-incidents, today's.
func desiredIncidentHealthCheck(dic *datadogv1alpha1.DatadogIncidentCheck) *kuberikrolloutv1alpha1.HealthCheck {
	labels, annotations := producer.Metadata(dic.Labels, dic.Annotations)
	if len(labels) == 0 {
		labels = nil
	}
	if len(annotations) == 0 {
		annotations = nil
	}
	class := HealthCheckClassDatadogIncidents
	hc := &kuberikrolloutv1alpha1.HealthCheck{}
	hc.Labels, hc.Annotations = labels, annotations
	hc.Spec.Class = &class
	hc.Spec.SourceRef = &kuberikrolloutv1alpha1.HealthCheckSourceRef{
		APIVersion: datadogv1alpha1.GroupVersion.String(), Kind: DatadogIncidentCheckKind, Name: dic.Name,
	}
	hc.Spec.Bake = dic.Spec.Bake.DeepCopy()
	return hc
}

func (r *DatadogIncidentCheckReconciler) setReady(ctx context.Context, dic *datadogv1alpha1.DatadogIncidentCheck, status metav1.ConditionStatus, reason, msg, hcName string) error {
	before := dic.Status.DeepCopy()
	dic.Status.HealthCheckName = hcName
	meta.SetStatusCondition(&dic.Status.Conditions, metav1.Condition{
		Type: "Ready", Status: status, Reason: reason, Message: msg, ObservedGeneration: dic.Generation,
	})
	if equality.Semantic.DeepEqual(before, &dic.Status) {
		return nil
	}
	return r.Status().Update(ctx, dic)
}

// generatedHealthCheckChanges drops HealthCheck updates that touch only status:
// the generator has nothing to do for them.
func generatedHealthCheckChanges() builder.Predicates {
	return builder.WithPredicates(predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool {
		return e.ObjectOld.GetGeneration() != e.ObjectNew.GetGeneration() ||
			!equality.Semantic.DeepEqual(e.ObjectOld.GetLabels(), e.ObjectNew.GetLabels()) ||
			!equality.Semantic.DeepEqual(e.ObjectOld.GetAnnotations(), e.ObjectNew.GetAnnotations()) ||
			!equality.Semantic.DeepEqual(e.ObjectOld.GetOwnerReferences(), e.ObjectNew.GetOwnerReferences())
	}})
}

// SetupWithManager sets up the controller with the Manager.
func (r *DatadogIncidentCheckReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&datadogv1alpha1.DatadogIncidentCheck{}).
		Owns(&kuberikrolloutv1alpha1.HealthCheck{}, generatedHealthCheckChanges()).
		Named("datadogincidentcheck").
		Complete(r)
}
