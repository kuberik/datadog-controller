package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/DataDog/datadog-api-client-go/v2/api/datadog"
	datadoghqcomv1alpha1 "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	datadogv1alpha1 "github.com/kuberik/datadog-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

func historyServer(t *testing.T, eventsStatus int) (*datadogAPIClient, *[]string) {
	t.Helper()
	var queries []string
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/events", func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		if eventsStatus != http.StatusOK {
			w.WriteHeader(eventsStatus)
			_, _ = fmt.Fprint(w, `{"errors":["Forbidden"]}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"data":[
			{"id":"1","type":"event","attributes":{"timestamp":"2026-01-01T10:05:00Z","tags":["monitor_id:7","service:api"]}},
			{"id":"2","type":"event","attributes":{"timestamp":"2026-01-01T10:06:00Z","tags":["monitor_id:7","service:db"]}}]}`)
	})
	mux.HandleFunc("/api/v2/incidents/search", func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.Query().Get("query"))
		_, _ = fmt.Fprint(w, `{"data": {"type": "incidents_search_results", "attributes": {"facets": {}, "total": 3, "incidents": [
			{"data": {"id": "a", "type": "incidents", "attributes": {"title": "open", "public_id": 1, "created": "2026-01-01T08:00:00Z"}}},
			{"data": {"id": "b", "type": "incidents", "attributes": {"title": "blip", "public_id": 2, "created": "2026-01-01T10:01:00Z", "resolved": "2026-01-01T10:03:00Z"}}},
			{"data": {"id": "c", "type": "incidents", "attributes": {"title": "old", "public_id": 3, "created": "2026-01-01T06:00:00Z", "resolved": "2026-01-01T07:00:00Z"}}}]}}}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return newDatadogAPIClient("api-key", "app-key", defaultDatadogSite, datadog.ServerConfigurations{{URL: server.URL}}), &queries
}

func TestMonitorAlertsSince(t *testing.T) {
	client, queries := historyServer(t, http.StatusOK)
	since := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	events, err := client.MonitorAlertsSince(context.Background(), 7, since)
	if err != nil || len(events) != 2 {
		t.Fatalf("events = %+v, err = %v", events, err)
	}
	q := (*queries)[0]
	for _, want := range []string{"monitor_id%3A7", "status%3Aerror", "filter%5Bfrom%5D=2026-01-01T10%3A00%3A00Z"} {
		if !strings.Contains(q, want) {
			t.Fatalf("query %q lacks %q", q, want)
		}
	}
	groups, latest := alertedSince(events, []string{"service:api"})
	if len(groups) != 1 || groups[0] != "service:api" || !latest.Equal(time.Date(2026, 1, 1, 10, 5, 0, 0, time.UTC)) {
		t.Fatalf("groups = %v latest = %v", groups, latest)
	}
}

func TestMonitorAlertsSinceMissingScope(t *testing.T) {
	client, _ := historyServer(t, http.StatusForbidden)
	_, err := client.MonitorAlertsSince(context.Background(), 7, time.Now().Add(-time.Minute))
	if !errors.Is(err, errMissingEventsScope) || !strings.Contains(err.Error(), "API key lacks events_read") {
		t.Fatalf("err = %v", err)
	}
}

func TestIncidentsSince(t *testing.T) {
	client, queries := historyServer(t, http.StatusOK)
	since := time.Date(2026, 1, 1, 10, 0, 0, 0, time.UTC)
	records, err := client.IncidentsSince(context.Background(), "service:shop", since)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains((*queries)[0], "resolved") {
		t.Fatalf("query %q does not include resolved incidents", (*queries)[0])
	}
	ids := make([]int64, 0, len(records))
	for _, r := range records {
		ids = append(ids, r.PublicID)
	}
	// 1 is open, 2 was created and resolved in the window, 3 closed before it.
	if fmt.Sprint(ids) != "[1 2]" || !records[0].Open || records[1].Open {
		t.Fatalf("records = %+v", records)
	}
}

// fakeHistoryAPI is a datadogAPI that can also read history.
type fakeHistoryAPI struct {
	fakeDatadogAPI
	events     []monitorAlertEvent
	records    []incidentRecord
	historyErr error
	since      time.Time
}

func (f *fakeHistoryAPI) MonitorAlertsSince(_ context.Context, _ int64, since time.Time) ([]monitorAlertEvent, error) {
	f.since = since
	return f.events, f.historyErr
}

func (f *fakeHistoryAPI) IncidentsSince(_ context.Context, _ string, since time.Time) ([]incidentRecord, error) {
	f.since = since
	return f.records, f.historyErr
}

var _ = Describe("history in evaluation", func() {
	var (
		ctx = context.Background()
		ns  string
	)
	BeforeEach(func() { ns = newNS("hist-") })

	create := func(name, class string, ann map[string]string, status func(*kuberikrolloutv1alpha1.HealthCheckStatus)) *kuberikrolloutv1alpha1.HealthCheck {
		hc := &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Annotations: ann},
			Spec:       kuberikrolloutv1alpha1.HealthCheckSpec{Class: ptr.To(class)},
		}
		Expect(k8sClient.Create(ctx, hc)).To(Succeed())
		if status != nil {
			status(&hc.Status)
			Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
		}
		return hc
	}
	run := func(api datadogAPI, name string) *kuberikrolloutv1alpha1.HealthCheck {
		r := &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), DatadogAPI: api}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, name)})
		Expect(err).NotTo(HaveOccurred())
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(ns, name), hc)).To(Succeed())
		return hc
	}
	okMonitor := datadogMonitorState{ID: 1, Name: "burn", Tags: []string{"slo:x"}, OverallState: "OK"}

	It("fails a monitor that alerted and recovered since the last evaluation", func() {
		create("m", HealthCheckClassDatadog, map[string]string{AnnotationDatadogMonitorIDs: "1"}, nil)
		api := &fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: okMonitor}},
			events: []monitorAlertEvent{{Time: time.Now(), Tags: nil}}}
		hc := run(api, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
		Expect(hc.Status.Failures).To(HaveLen(1))
	})

	It("is Healthy when there is nothing in the window", func() {
		create("m", HealthCheckClassDatadog, map[string]string{AnnotationDatadogMonitorIDs: "1"}, nil)
		hc := run(&fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: okMonitor}}}, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
	})

	It("keeps a legacy annotation check's verdict, with a warning, when the key lacks events_read", func() {
		create("m", HealthCheckClassDatadog, map[string]string{AnnotationDatadogMonitorIDs: "1"}, nil)
		hc := run(&fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: okMonitor}},
			historyErr: errMissingEventsScope}, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
		var warning *kuberikrolloutv1alpha1.HealthCheckObservation
		for i := range hc.Status.Observations {
			if hc.Status.Observations[i].Name == "History" {
				warning = &hc.Status.Observations[i]
			}
		}
		Expect(warning).NotTo(BeNil())
		Expect(warning.Healthy).To(BeNil())
		Expect(warning.Message).To(Equal("history unavailable: API key lacks events_read"))
	})

	It("still fails a legacy monitor that is alerting now when the history is unreadable", func() {
		create("m", HealthCheckClassDatadog, map[string]string{AnnotationDatadogMonitorIDs: "1"}, nil)
		alerting := datadogMonitorState{ID: 1, Name: "burn", OverallState: monitorStatusAlert}
		hc := run(&fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: alerting}},
			historyErr: errMissingEventsScope}, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
	})

	It("starts the window at lastEvaluatedTime", func() {
		last := metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
		create("m", HealthCheckClassDatadog, map[string]string{AnnotationDatadogMonitorIDs: "1"}, func(s *kuberikrolloutv1alpha1.HealthCheckStatus) {
			s.LastEvaluatedTime = &last
		})
		api := &fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: okMonitor}}}
		run(api, "m")
		Expect(api.since.Equal(last.Time)).To(BeTrue())
	})

	// The window starts where this controller's previous history read ended, not at the
	// last status write: a check that could not read the history writes without having looked.
	It("starts the window at the previous history read, not at a write made while blind to the history", func() {
		create("m", HealthCheckClassDatadog, map[string]string{AnnotationDatadogMonitorIDs: "1"}, nil)
		r := &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		runWith := func(api datadogAPI) *kuberikrolloutv1alpha1.HealthCheck {
			r.DatadogAPI = api
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, "m")})
			Expect(err).NotTo(HaveOccurred())
			hc := &kuberikrolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, key(ns, "m"), hc)).To(Succeed())
			return hc
		}
		monitors := map[int64]datadogMonitorState{1: okMonitor}
		hc := runWith(&fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{monitors: monitors}})
		firstRead := hc.Status.LastEvaluatedTime.Time
		time.Sleep(2100 * time.Millisecond)
		hc = runWith(&fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{monitors: monitors}, historyErr: errMissingEventsScope})
		Expect(hc.Status.LastEvaluatedTime.Time).To(BeTemporally(">", firstRead.Add(time.Second)), "the blind poll wrote and moved lastEvaluatedTime")
		api := &fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{monitors: monitors}}
		runWith(api)
		Expect(api.since).To(BeTemporally("~", firstRead, time.Second), "from the read that saw the history")
	})

	It("starts the window at lastEvaluatedTime after a restart, and never more than a day back", func() {
		create("m", HealthCheckClassDatadog, map[string]string{AnnotationDatadogMonitorIDs: "1"}, func(s *kuberikrolloutv1alpha1.HealthCheckStatus) {
			old := metav1.NewTime(time.Now().Add(-30 * 24 * time.Hour))
			s.LastEvaluatedTime = &old
		})
		api := &fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: okMonitor}}}
		run(api, "m")
		Expect(api.since).To(BeTemporally("~", time.Now().Add(-maxLookBack), 10*time.Second))
	})

	It("fails an incident opened and resolved since the last evaluation", func() {
		create("i", HealthCheckClassDatadogIncidents, map[string]string{AnnotationDatadogIncidentQuery: "service:shop"}, nil)
		resolved := time.Now()
		api := &fakeHistoryAPI{records: []incidentRecord{
			{datadogIncident: datadogIncident{PublicID: 2, Title: "blip"}, Created: time.Now().Add(-10 * time.Second), Resolved: &resolved},
			{datadogIncident: datadogIncident{PublicID: 3, Title: "old"}, Created: time.Now().Add(-3 * time.Hour), Resolved: &resolved},
		}}
		hc := run(api, "i")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
		Expect(*hc.Status.Message).To(ContainSubstring("#2 blip (resolved)"))
		Expect(*hc.Status.Message).NotTo(ContainSubstring("#3"))
	})

	It("degrades a legacy incident check to the open incidents, with a warning", func() {
		create("i", HealthCheckClassDatadogIncidents, map[string]string{AnnotationDatadogIncidentQuery: "service:shop"}, nil)
		hc := run(&fakeHistoryAPI{historyErr: errMissingIncidentScope}, "i")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
		Expect(hc.Status.Observations).To(ContainElement(HaveField("Message", "history unavailable: API key lacks incident_read")))

		create("j", HealthCheckClassDatadogIncidents, map[string]string{AnnotationDatadogIncidentQuery: "service:shop"}, nil)
		hc = run(&fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{incidents: []datadogIncident{{PublicID: 9, Title: "down"}}},
			historyErr: errMissingIncidentScope}, "j")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
	})

	It("is Pending, never Healthy, for a DatadogIncidentCheck when the key lacks the scope", func() {
		Expect(k8sClient.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "keys", Namespace: ns},
			Data: map[string][]byte{"api": []byte("a"), "app": []byte("b")}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &datadogv1alpha1.DatadogProvider{
			ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: ns},
			Spec: datadogv1alpha1.DatadogProviderSpec{
				APIKeySecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "keys"}, Key: "api"},
				AppKeySecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "keys"}, Key: "app"},
			}})).To(Succeed())
		Expect(k8sClient.Create(ctx, &datadogv1alpha1.DatadogIncidentCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: ns},
			Spec:       datadogv1alpha1.DatadogIncidentCheckSpec{Query: "service:shop"}})).To(Succeed())
		gen := &DatadogIncidentCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := gen.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, "shop")})
		Expect(err).NotTo(HaveOccurred())
		r := &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
			APIForProvider: func(_, _, _ string) datadogAPI { return &fakeHistoryAPI{historyErr: errMissingIncidentScope} }}
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, "shop")})
		Expect(err).NotTo(HaveOccurred())
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(ns, "shop"), hc)).To(Succeed())
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusPending))
		Expect(*hc.Status.Message).To(ContainSubstring("API key lacks incident_read"))
	})

	monitorCheck := func(annotations map[string]string) string {
		a := map[string]string{AnnotationKeyHealthCheck: AnnotationValueHealthCheck}
		for k, v := range annotations {
			a[k] = v
		}
		m := &datadoghqcomv1alpha1.DatadogMonitor{
			ObjectMeta: metav1.ObjectMeta{Name: "cpu", Namespace: ns, Annotations: a},
			Spec:       datadoghqcomv1alpha1.DatadogMonitorSpec{Name: "CPU", Type: "metric alert", Query: "q"},
		}
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		gen := &DatadogMonitorReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := gen.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, "cpu")})
		Expect(err).NotTo(HaveOccurred())
		m.Status.MonitorState = datadoghqcomv1alpha1.DatadogMonitorStateOK
		m.Status.ID = 5
		Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())
		return "datadog-check-cpu"
	}

	It("counts a DatadogMonitor that alerted and recovered", func() {
		name := monitorCheck(nil)
		hc := run(&fakeHistoryAPI{events: []monitorAlertEvent{{Time: time.Now()}}}, name)
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
	})

	It("keeps a DatadogMonitor without a bake Healthy, with a warning, when the key lacks events_read", func() {
		name := monitorCheck(nil)
		hc := run(&fakeHistoryAPI{historyErr: errMissingEventsScope}, name)
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
		Expect(hc.Status.Observations).To(ContainElement(HaveField("Message", "history unavailable: API key lacks events_read")))
	})

	It("makes a DatadogMonitor with a bake Pending when the key lacks events_read", func() {
		name := monitorCheck(map[string]string{AnnotationBakeTime: "10m"})
		hc := run(&fakeHistoryAPI{historyErr: errMissingEventsScope}, name)
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusPending))
		Expect(*hc.Status.Message).To(ContainSubstring("API key lacks events_read"))
	})
})
