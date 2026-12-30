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

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	datadogv1alpha1 "github.com/kuberik/datadog-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

const minProviderInterval = 10 * time.Second

// isGeneratedIncidentCheck says whether the HealthCheck was generated from a
// DatadogIncidentCheck.
func isGeneratedIncidentCheck(hc *kuberikrolloutv1alpha1.HealthCheck) bool {
	ref := hc.Spec.SourceRef
	return ref != nil && ref.Kind == DatadogIncidentCheckKind &&
		strings.HasPrefix(ref.APIVersion, datadogv1alpha1.GroupVersion.Group+"/")
}

// generatedSettings is what evaluating a generated check needs.
type generatedSettings struct {
	api         datadogAPI
	annotations map[string]string
	interval    time.Duration
}

// +kubebuilder:rbac:groups=kuberik.com,resources=datadogincidentchecks,verbs=get;list;watch
// +kubebuilder:rbac:groups=kuberik.com,resources=datadogproviders,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch

// generatedIncidentSettings reads the producer of a generated HealthCheck and its
// provider. The returned settings carry the interval as soon as the provider is
// known, even when a later step fails.
func (r *HealthCheckReconciler) generatedIncidentSettings(ctx context.Context, hc *kuberikrolloutv1alpha1.HealthCheck) (*generatedSettings, error) {
	settings := &generatedSettings{interval: defaultDatadogPollInterval}
	dic := &datadogv1alpha1.DatadogIncidentCheck{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: hc.Namespace, Name: hc.Spec.SourceRef.Name}, dic); err != nil {
		if k8serrors.IsNotFound(err) {
			return settings, fmt.Errorf("DatadogIncidentCheck %s not found", hc.Spec.SourceRef.Name)
		}
		return settings, err
	}
	provider, err := resolveDatadogProvider(ctx, r.Client, dic)
	if err != nil {
		return settings, err
	}
	settings.interval = providerInterval(provider)

	apiKey, err := secretValue(ctx, r.Client, provider.Namespace, provider.Spec.APIKeySecretRef)
	if err != nil {
		return settings, fmt.Errorf("API key: %w", err)
	}
	appKey, err := secretValue(ctx, r.Client, provider.Namespace, provider.Spec.AppKeySecretRef)
	if err != nil {
		return settings, fmt.Errorf("application key: %w", err)
	}
	site := provider.Spec.Site
	if site == "" {
		site = defaultDatadogSite
	}
	if r.APIForProvider != nil {
		settings.api = r.APIForProvider(apiKey, appKey, site)
	} else {
		settings.api = newDatadogAPIClient(apiKey, appKey, site, nil)
	}

	settings.annotations = map[string]string{}
	for k, v := range hc.Annotations {
		settings.annotations[k] = v
	}
	settings.annotations[AnnotationDatadogIncidentQuery] = dic.Spec.Query
	return settings, nil
}

// resolveDatadogProvider finds the DatadogProvider a check uses. An explicit
// providerRef wins (its namespace defaults to the check's). Without one the
// provider named "default" is looked up in the check's namespace, then in
// "monitoring".
func resolveDatadogProvider(ctx context.Context, c client.Reader, dic *datadogv1alpha1.DatadogIncidentCheck) (*datadogv1alpha1.DatadogProvider, error) {
	get := func(ns, name string) (*datadogv1alpha1.DatadogProvider, error) {
		p := &datadogv1alpha1.DatadogProvider{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, p); err != nil {
			return nil, err
		}
		return p, nil
	}
	if ref := dic.Spec.ProviderRef; ref != nil {
		ns := ref.Namespace
		if ns == "" {
			ns = dic.Namespace
		}
		p, err := get(ns, ref.Name)
		if k8serrors.IsNotFound(err) {
			return nil, fmt.Errorf("DatadogProvider %s/%s not found", ns, ref.Name)
		}
		return p, err
	}
	namespaces := []string{dic.Namespace}
	if dic.Namespace != datadogv1alpha1.FallbackProviderNamespace {
		namespaces = append(namespaces, datadogv1alpha1.FallbackProviderNamespace)
	}
	for _, ns := range namespaces {
		p, err := get(ns, datadogv1alpha1.DefaultProviderName)
		if err == nil {
			return p, nil
		}
		if !k8serrors.IsNotFound(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("no providerRef and no DatadogProvider %q in namespace %s or %s",
		datadogv1alpha1.DefaultProviderName, dic.Namespace, datadogv1alpha1.FallbackProviderNamespace)
}

func providerInterval(p *datadogv1alpha1.DatadogProvider) time.Duration {
	if p == nil || p.Spec.Interval == nil || p.Spec.Interval.Duration <= 0 {
		return defaultDatadogPollInterval
	}
	if p.Spec.Interval.Duration < minProviderInterval {
		return minProviderInterval
	}
	return p.Spec.Interval.Duration
}

func secretValue(ctx context.Context, c client.Reader, namespace string, sel corev1.SecretKeySelector) (string, error) {
	if sel.Name == "" || sel.Key == "" {
		return "", fmt.Errorf("secret name and key are required")
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: sel.Name}, secret); err != nil {
		return "", fmt.Errorf("secret %s/%s: %w", namespace, sel.Name, err)
	}
	v, ok := secret.Data[sel.Key]
	if !ok || len(v) == 0 {
		return "", fmt.Errorf("secret %s/%s has no key %q", namespace, sel.Name, sel.Key)
	}
	return string(v), nil
}

// ignoreLastEvaluatedOnly drops HealthCheck updates that change nothing but
// status.lastEvaluatedTime, which every provider stamps.
var ignoreLastEvaluatedOnly = predicate.Funcs{
	UpdateFunc: func(e event.UpdateEvent) bool {
		oldHC, ok1 := e.ObjectOld.(*kuberikrolloutv1alpha1.HealthCheck)
		newHC, ok2 := e.ObjectNew.(*kuberikrolloutv1alpha1.HealthCheck)
		if !ok1 || !ok2 {
			return true
		}
		o, n := oldHC.DeepCopy(), newHC.DeepCopy()
		o.Status.LastEvaluatedTime, n.Status.LastEvaluatedTime = nil, nil
		o.ResourceVersion, n.ResourceVersion = "", ""
		o.ManagedFields, n.ManagedFields = nil, nil
		return !equality.Semantic.DeepEqual(o, n)
	},
}
