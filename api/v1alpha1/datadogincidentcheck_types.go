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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	rolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

// ProviderRef names a DatadogProvider.
type ProviderRef struct {
	// Name of the provider.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`
	// Namespace of the provider. Defaults to the check's namespace.
	// +optional
	Namespace string `json:"namespace,omitempty"`
}

// DatadogIncidentCheckSpec defines the desired state of DatadogIncidentCheck.
type DatadogIncidentCheckSpec struct {
	// ProviderRef names the DatadogProvider to ask. Unset uses the provider
	// named "default" in the check's namespace, else in "monitoring".
	// +optional
	ProviderRef *ProviderRef `json:"providerRef,omitempty"`

	// Query is a Datadog incident search query. The check is unhealthy while an
	// open (active or stable) incident matches it.
	// +kubebuilder:validation:MinLength=1
	Query string `json:"query"`

	// Bake is copied to the generated HealthCheck's spec.bake. A bake is allowed
	// but not expected for incidents. The generated HealthCheck also carries this
	// object's labels and annotations (continuously synced, without kubectl and
	// flux bookkeeping keys).
	// +optional
	Bake *rolloutv1alpha1.BakeSpec `json:"bake,omitempty"`
}

// DatadogIncidentCheckStatus defines the observed state of DatadogIncidentCheck.
type DatadogIncidentCheckStatus struct {
	// HealthCheckName is the HealthCheck generated for this check.
	// +optional
	HealthCheckName string `json:"healthCheckName,omitempty"`

	// Conditions of the check. Ready is True once the HealthCheck exists and
	// matches the spec.
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status

// DatadogIncidentCheck generates one HealthCheck of class datadog-incidents.
type DatadogIncidentCheck struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec DatadogIncidentCheckSpec `json:"spec"`

	// +optional
	Status DatadogIncidentCheckStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// DatadogIncidentCheckList contains a list of DatadogIncidentCheck
type DatadogIncidentCheckList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []DatadogIncidentCheck `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DatadogIncidentCheck{}, &DatadogIncidentCheckList{})
}
