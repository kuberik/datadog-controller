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
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// DefaultProviderName is the name of the provider a DatadogIncidentCheck falls
// back to when spec.providerRef is unset. It is looked up in the check's own
// namespace first, then in FallbackProviderNamespace.
const DefaultProviderName = "default"

// FallbackProviderNamespace is the namespace searched for the default provider
// when the check's namespace has none.
const FallbackProviderNamespace = "monitoring"

// DatadogProviderSpec is how to reach one Datadog account.
type DatadogProviderSpec struct {
	// Site is the Datadog site, for example datadoghq.com or datadoghq.eu.
	// +kubebuilder:default="datadoghq.com"
	// +optional
	Site string `json:"site,omitempty"`

	// APIKeySecretRef selects the Secret key holding the API key. The Secret is
	// in the provider's namespace.
	APIKeySecretRef corev1.SecretKeySelector `json:"apiKeySecretRef"`

	// AppKeySecretRef selects the Secret key holding the application key. The
	// Secret is in the provider's namespace. Its scopes need monitors_read and
	// incident_read, and events_read: checks read the monitor alert events and the
	// incidents (resolved ones included) created since their last evaluation, so an
	// alert that fired and recovered between two polls still counts. Without
	// events_read a check reports Pending ("API key lacks events_read"), never Healthy.
	AppKeySecretRef corev1.SecretKeySelector `json:"appKeySecretRef"`

	// Interval is how often the checks using this provider are evaluated.
	// Defaults to 60s; values under 10s count as 10s.
	// +kubebuilder:default="60s"
	// +optional
	Interval *metav1.Duration `json:"interval,omitempty"`
}

// +kubebuilder:object:root=true

// DatadogProvider holds the connection settings of one Datadog account. A
// provider named "default" in a check's namespace, or in "monitoring", is what
// checks without a providerRef use.
type DatadogProvider struct {
	metav1.TypeMeta `json:",inline"`

	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// +required
	Spec DatadogProviderSpec `json:"spec"`
}

// +kubebuilder:object:root=true

// DatadogProviderList contains a list of DatadogProvider
type DatadogProviderList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []DatadogProvider `json:"items"`
}

func init() {
	SchemeBuilder.Register(&DatadogProvider{}, &DatadogProviderList{})
}
