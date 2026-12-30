package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	datadoghqcomv1alpha1 "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
	"github.com/kuberik/rollout-controller/pkg/bake"
)

// The contract of the Datadog providers: health history through
// bake.Observe, error times from Datadog's own timestamps (never now), and no
// dependency on an attempt or a reset.
var _ = Describe("health history and error times", func() {
	var (
		ctx = context.Background()
		ns  string
	)
	BeforeEach(func() { ns = newNS("bake3-") })

	create := func(name, class string, ann map[string]string) {
		Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Annotations: ann},
			Spec:       kuberikrolloutv1alpha1.HealthCheckSpec{Class: ptr.To(class)},
		})).To(Succeed())
	}
	run := func(api datadogAPI, name string) *kuberikrolloutv1alpha1.HealthCheck {
		r := &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), DatadogAPI: api}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, name)})
		Expect(err).NotTo(HaveOccurred())
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(ns, name), hc)).To(Succeed())
		return hc
	}
	// judge is what a consumer with the given cutoff concludes from the status.
	judge := func(hc *kuberikrolloutv1alpha1.HealthCheck, cutoff time.Time) bake.Result {
		spec := &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: time.Minute}}
		return bake.Evaluate(hc.Status, spec, cutoff, nil, time.Now())
	}
	secs := func(d time.Duration) time.Time { return time.Now().Add(d).Truncate(time.Second) }
	ok := datadogMonitorState{ID: 1, Name: "burn", OverallState: "OK"}
	monitorAnn := map[string]string{AnnotationDatadogMonitorIDs: "1"}

	It("dates an alert from Datadog; one from before the cutoff is Unhealthy with its own time and does not fail the consumer", func() {
		create("m", HealthCheckClassDatadog, monitorAnn)
		// Less than bake.DefaultUnhealthyTimeout ago: an alert still firing from before the
		// cutoff gets that long to resolve before the consumer fails it TimedOut.
		triggered := secs(-5 * time.Minute)
		api := &fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: {ID: 1, Name: "burn", OverallState: monitorStatusAlert,
			GroupTimes: map[string]time.Time{"*": triggered}}}}
		hc := run(api, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
		Expect(hc.Status.LastErrorTime.Time.UTC()).To(Equal(triggered.UTC()))
		Expect(hc.Status.Failures[0].FirstSeenTime.Time.UTC()).To(Equal(triggered.UTC()))

		res := judge(hc, secs(-time.Minute))
		Expect(res.Failed).To(BeFalse(), res.Reason)
		Expect(res.Baked).To(BeFalse())
		Expect(judge(hc, triggered.Add(-time.Minute)).Failed).To(BeTrue())
		Expect(judge(hc, triggered).Failed).To(BeFalse(), "an error exactly at the cutoff is not after it")
	})

	It("writes lastChangeTime on a status change and lastSeenTime on a failure still present", func() {
		create("m", HealthCheckClassDatadog, monitorAnn)
		hc := run(&fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: ok}}, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
		Expect(hc.Status.LastChangeTime).NotTo(BeNil())
		triggered := secs(-5 * time.Minute)
		alert := &fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: {ID: 1, Name: "burn", OverallState: monitorStatusAlert,
			GroupTimes: map[string]time.Time{"*": triggered}}}}
		before := hc.Status.LastChangeTime.Time
		time.Sleep(1100 * time.Millisecond)
		hc = run(alert, "m")
		Expect(hc.Status.LastChangeTime.Time.After(before)).To(BeTrue(), "Healthy -> Unhealthy is a change")
		Expect(hc.Status.Failures[0].LastSeenTime).NotTo(BeNil())
		Expect(hc.Status.Failures[0].FirstSeenTime.Time.UTC()).To(Equal(triggered.UTC()))
		Expect(hc.Status.Failures[0].LastSeenTime.Time.After(triggered)).To(BeTrue())
	})

	It("fails the consumer for an alert that triggered after the cutoff", func() {
		create("m", HealthCheckClassDatadog, monitorAnn)
		cutoff := secs(-time.Minute)
		triggered := cutoff.Add(10 * time.Second)
		hc := run(&fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: {ID: 1, Name: "burn", OverallState: monitorStatusAlert,
			GroupTimes: map[string]time.Time{"*": triggered}}}}, "m")
		Expect(hc.Status.LastErrorTime.Time.UTC()).To(Equal(triggered.UTC()))
		Expect(judge(hc, cutoff).Failed).To(BeTrue())
	})

	Describe("no periodic stamp; a reset by the generic reconciler is rewritten by the normal path", func() {
		It("a steady alerting check writes once and never again", func() {
			create("m", HealthCheckClassDatadog, monitorAnn)
			triggered := secs(-5 * time.Minute)
			api := &fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: {ID: 1, Name: "burn", OverallState: monitorStatusAlert,
				GroupTimes: map[string]time.Time{"*": triggered}}}}
			writes, rv := 0, ""
			for i := 0; i < 4; i++ {
				time.Sleep(1100 * time.Millisecond) // a write of the same status in the same second would be a no-op
				hc := run(api, "m")
				if hc.ResourceVersion != rv {
					writes++
					rv = hc.ResourceVersion
				}
			}
			Expect(writes).To(Equal(1))
		})

		It("rewrites the reset with its verdict, keeping the entries and the history", func() {
			create("m", HealthCheckClassDatadog, monitorAnn)
			hc := run(&fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: ok}}, "m")
			since := hc.Status.HealthySince.DeepCopy()
			msg := kuberikrolloutv1alpha1.ResetMessagePrefix + "ns/app attempt 1"
			entries := []kuberikrolloutv1alpha1.ObservedRollout{{Namespace: "ns", Name: "app", DeploymentID: 3, Attempt: 1}}
			hc.Status.Status, hc.Status.Message, hc.Status.ObservedRollouts = kuberikrolloutv1alpha1.HealthStatusPending, &msg, entries
			Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
			hc = run(&fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: ok}}, "m")
			Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
			Expect(*hc.Status.Message).NotTo(HavePrefix(kuberikrolloutv1alpha1.ResetMessagePrefix))
			Expect(hc.Status.ObservedRollouts).To(Equal(entries))
			Expect(hc.Status.HealthySince).To(Equal(since))
		})

		It("the monitor-owned path (updateHealthCheckStatus) also keeps the entries when it rewrites the reset", func() {
			create("o", HealthCheckClassDatadog, monitorAnn)
			hc := &kuberikrolloutv1alpha1.HealthCheck{}
			Expect(k8sClient.Get(ctx, key(ns, "o"), hc)).To(Succeed())
			msg := kuberikrolloutv1alpha1.ResetMessagePrefix + "ns/app attempt 1"
			entries := []kuberikrolloutv1alpha1.ObservedRollout{{Namespace: "ns", Name: "app", DeploymentID: 3, Attempt: 1}}
			hc.Status.Status, hc.Status.Message, hc.Status.ObservedRollouts = kuberikrolloutv1alpha1.HealthStatusPending, &msg, entries
			Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())
			Expect(k8sClient.Get(ctx, key(ns, "o"), hc)).To(Succeed())
			r := &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			Expect(r.updateHealthCheckStatus(ctx, hc, time.Minute, kuberikrolloutv1alpha1.HealthStatusHealthy, "monitor OK", nil)).To(Succeed())
			Expect(k8sClient.Get(ctx, key(ns, "o"), hc)).To(Succeed())
			Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
			Expect(hc.Status.ObservedRollouts).To(Equal(entries))
		})
	})

	It("dates a monitor that alerted and recovered from the event, not from now", func() {
		create("m", HealthCheckClassDatadog, monitorAnn)
		at := secs(-5 * time.Minute)
		hc := run(&fakeHistoryAPI{fakeDatadogAPI: fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: ok}},
			events: []monitorAlertEvent{{Time: at}}}, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
		Expect(hc.Status.LastErrorTime.Time.UTC()).To(Equal(at.UTC()))
		Expect(hc.Status.Failures[0].FirstSeenTime.Time.UTC()).To(Equal(at.UTC()))
	})

	It("dates an incident from its creation, never now", func() {
		create("i", HealthCheckClassDatadogIncidents, map[string]string{AnnotationDatadogIncidentQuery: "service:shop"})
		created := secs(-3 * time.Hour)
		hc := run(&fakeDatadogAPI{incidents: []datadogIncident{{PublicID: 7, Title: "down", Created: &created}}}, "i")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
		Expect(hc.Status.LastErrorTime.Time.UTC()).To(Equal(created.UTC()))
		Expect(time.Since(hc.Status.LastErrorTime.Time)).To(BeNumerically(">", 2*time.Hour))
	})

	It("an alert with no time is held Pending, invents no error time, and still ends the run of health", func() {
		create("m", HealthCheckClassDatadog, monitorAnn)
		ok := datadogMonitorState{ID: 1, Name: "burn", OverallState: "OK"}
		hc := run(&fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: ok}}, "m")
		Expect(hc.Status.HealthySince).NotTo(BeNil())
		hc = run(&fakeDatadogAPI{untimed: true, monitors: map[int64]datadogMonitorState{1: {ID: 1, Name: "burn", OverallState: monitorStatusAlert}}}, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusPending))
		Expect(hc.Status.LastErrorTime).To(BeNil())
		Expect(hc.Status.HealthySince).To(BeNil())
	})

	It("holds Pending, with no error time and no failure, an alert or incident that carries no time", func() {
		create("m", HealthCheckClassDatadog, monitorAnn)
		hc := run(&fakeDatadogAPI{untimed: true, monitors: map[int64]datadogMonitorState{1: {ID: 1, Name: "burn", OverallState: monitorStatusAlert}}}, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusPending))
		Expect(hc.Status.LastErrorTime).To(BeNil())
		Expect(hc.Status.Failures).To(BeEmpty())
		Expect(*hc.Status.Message).To(ContainSubstring("no time"))

		create("i", HealthCheckClassDatadogIncidents, map[string]string{AnnotationDatadogIncidentQuery: "service:shop"})
		hc = run(&fakeDatadogAPI{untimed: true, incidents: []datadogIncident{{PublicID: 7, Title: "down"}}}, "i")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusPending))
		Expect(hc.Status.LastErrorTime).To(BeNil())
		Expect(hc.Status.Failures).To(BeEmpty())
	})

	It("holds a DatadogMonitor resource in Alert with no transition time Pending, and dates one that has it", func() {
		m := &datadoghqcomv1alpha1.DatadogMonitor{
			ObjectMeta: metav1.ObjectMeta{Name: "cpu", Namespace: ns},
			Spec:       datadoghqcomv1alpha1.DatadogMonitorSpec{Name: "cpu", Query: "avg(last_5m):x > 1", Type: "metric alert", Message: "m"},
		}
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		m.Status.MonitorState = datadoghqcomv1alpha1.DatadogMonitorStateAlert
		Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())
		Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "cpu-hc", Namespace: ns, Annotations: map[string]string{"kuberik.com/datadog-monitor-name": "cpu"}},
			Spec:       kuberikrolloutv1alpha1.HealthCheckSpec{Class: ptr.To(HealthCheckClassDatadogMonitorCRD)},
		})).To(Succeed())

		hc := run(&fakeDatadogAPI{}, "cpu-hc")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusPending))
		Expect(hc.Status.LastErrorTime).To(BeNil())

		at := secs(-20 * time.Minute)
		m.Status.MonitorStateLastTransitionTime = &metav1.Time{Time: at}
		Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())
		hc = run(&fakeDatadogAPI{}, "cpu-hc")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
		Expect(hc.Status.LastErrorTime.Time.UTC()).To(Equal(at.UTC()))
	})

	It("leaves healthySince alone on Pending, and Unhealthy clears it (legacy annotation check)", func() {
		create("m", HealthCheckClassDatadog, monitorAnn)
		api := &fakeDatadogAPI{monitors: map[int64]datadogMonitorState{1: ok}}
		hc := run(api, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
		Expect(hc.Status.HealthySince).NotTo(BeNil())
		since := hc.Status.HealthySince.DeepCopy()

		// The monitor cannot be read: Pending, healthySince stays.
		api.monitors = map[int64]datadogMonitorState{}
		hc = run(api, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusPending))
		Expect(hc.Status.HealthySince).To(Equal(since))
		Expect(hc.Status.LastErrorTime).To(BeNil())

		api.monitors = map[int64]datadogMonitorState{1: ok}
		hc = run(api, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
		Expect(hc.Status.HealthySince).To(Equal(since))

		api.monitors = map[int64]datadogMonitorState{1: {ID: 1, Name: "burn", OverallState: monitorStatusAlert,
			GroupTimes: map[string]time.Time{"*": secs(-time.Second)}}}
		hc = run(api, "m")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
		Expect(hc.Status.HealthySince).To(BeNil())
	})

	It("reads a DatadogMonitor in Warn as Pending and leaves healthySince alone", func() {
		m := &datadoghqcomv1alpha1.DatadogMonitor{
			ObjectMeta: metav1.ObjectMeta{Name: "lat", Namespace: ns},
			Spec:       datadoghqcomv1alpha1.DatadogMonitorSpec{Name: "lat", Query: "avg(last_5m):x > 1", Type: "metric alert", Message: "m"},
		}
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "lat-hc", Namespace: ns, Annotations: map[string]string{"kuberik.com/datadog-monitor-name": "lat"}},
			Spec:       kuberikrolloutv1alpha1.HealthCheckSpec{Class: ptr.To(HealthCheckClassDatadogMonitorCRD)},
		})).To(Succeed())
		set := func(s datadoghqcomv1alpha1.DatadogMonitorState) {
			m.Status.MonitorState = s
			Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())
		}
		set(datadoghqcomv1alpha1.DatadogMonitorStateOK)
		hc := run(&fakeDatadogAPI{}, "lat-hc")
		since := hc.Status.HealthySince.DeepCopy()
		Expect(since).NotTo(BeNil())
		set(datadoghqcomv1alpha1.DatadogMonitorStateWarn)
		hc = run(&fakeDatadogAPI{}, "lat-hc")
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusPending))
		Expect(hc.Status.HealthySince).To(Equal(since))
	})
})
