package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	datadoghqcomv1alpha1 "github.com/DataDog/datadog-operator/api/datadoghq/v1alpha1"
	datadogv1alpha1 "github.com/kuberik/datadog-controller/api/v1alpha1"
	kuberikrolloutv1alpha1 "github.com/kuberik/rollout-controller/api/v1alpha1"
)

func newNS(prefix string) string {
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: prefix}}
	Expect(k8sClient.Create(context.Background(), ns)).To(Succeed())
	return ns.Name
}

func key(ns, name string) types.NamespacedName {
	return types.NamespacedName{Namespace: ns, Name: name}
}

var _ = Describe("DatadogMonitor generator", func() {
	var (
		ctx = context.Background()
		ns  string
		r   *DatadogMonitorReconciler
	)
	BeforeEach(func() {
		ns = newNS("mon-")
		r = &DatadogMonitorReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})

	newMonitor := func(annotations map[string]string) *datadoghqcomv1alpha1.DatadogMonitor {
		a := map[string]string{AnnotationKeyHealthCheck: AnnotationValueHealthCheck}
		for k, v := range annotations {
			a[k] = v
		}
		m := &datadoghqcomv1alpha1.DatadogMonitor{
			ObjectMeta: metav1.ObjectMeta{Name: "cpu", Namespace: ns, Labels: map[string]string{"app": "api"}, Annotations: a},
			Spec:       datadoghqcomv1alpha1.DatadogMonitorSpec{Name: "CPU", Type: "metric alert", Query: "avg(last_5m):avg:system.cpu.user{*} > 80"},
		}
		Expect(k8sClient.Create(ctx, m)).To(Succeed())
		return m
	}
	reconcileMonitor := func() {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, "cpu")})
		Expect(err).NotTo(HaveOccurred())
	}
	getHC := func() *kuberikrolloutv1alpha1.HealthCheck {
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(ns, "datadog-check-cpu"), hc)).To(Succeed())
		return hc
	}

	It("reads the bake annotations into spec.bake and sets sourceRef", func() {
		newMonitor(map[string]string{AnnotationBakeTime: "30m", AnnotationBakeMinTime: "10m"})
		reconcileMonitor()
		hc := getHC()
		Expect(hc.Spec.Bake).NotTo(BeNil())
		Expect(hc.Spec.Bake.Time.Duration).To(Equal(30 * time.Minute))
		Expect(hc.Spec.Bake.MinTime.Duration).To(Equal(10 * time.Minute))
		Expect(hc.Spec.SourceRef).To(Equal(&kuberikrolloutv1alpha1.HealthCheckSourceRef{
			APIVersion: "datadoghq.com/v1alpha1", Kind: "DatadogMonitor", Name: "cpu",
		}))
		Expect(hc.Annotations).NotTo(HaveKey(AnnotationBakeTime))
	})

	It("has no bake without the annotation, and ignores an invalid minimum", func() {
		m := newMonitor(nil)
		reconcileMonitor()
		Expect(getHC().Spec.Bake).To(BeNil())

		m.Annotations[AnnotationBakeTime] = "5m"
		m.Annotations[AnnotationBakeMinTime] = "10m"
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
		reconcileMonitor()
		bake := getHC().Spec.Bake
		Expect(bake.Time.Duration).To(Equal(5 * time.Minute))
		Expect(bake.MinTime).To(BeNil())
	})

	It("syncs labels, annotations and bake after creation, and drops what the monitor dropped", func() {
		m := newMonitor(map[string]string{AnnotationBakeTime: "30m", "team": "a"})
		reconcileMonitor()

		m.Labels = map[string]string{"app": "web"}
		delete(m.Annotations, "team")
		m.Annotations["owner"] = "b"
		m.Annotations[AnnotationBakeTime] = "1h"
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
		reconcileMonitor()

		hc := getHC()
		Expect(hc.Labels).To(HaveKeyWithValue("app", "web"))
		Expect(hc.Labels).To(HaveKeyWithValue("kuberik.com/managed-by", "datadog-controller"))
		Expect(hc.Annotations).To(HaveKeyWithValue("owner", "b"))
		Expect(hc.Annotations).NotTo(HaveKey("team"))
		Expect(hc.Spec.Bake.Time.Duration).To(Equal(time.Hour))

		delete(m.Annotations, AnnotationBakeTime)
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
		reconcileMonitor()
		Expect(getHC().Spec.Bake).To(BeNil())
	})

	It("keeps lastEvaluatedTime across a sync", func() {
		m := newMonitor(nil)
		reconcileMonitor()
		hc := getHC()
		now := metav1.Now()
		hc.Status.LastEvaluatedTime = &now
		Expect(k8sClient.Status().Update(ctx, hc)).To(Succeed())

		m.Labels["tier"] = "web"
		Expect(k8sClient.Update(ctx, m)).To(Succeed())
		reconcileMonitor()
		hc = getHC()
		Expect(hc.Labels).To(HaveKeyWithValue("tier", "web"))
		Expect(hc.Status.LastEvaluatedTime).NotTo(BeNil())
	})

	It("leaves a HealthCheck it does not own alone", func() {
		newMonitor(nil)
		Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "datadog-check-cpu", Namespace: ns, Labels: map[string]string{"mine": "yes"}},
			Spec:       kuberikrolloutv1alpha1.HealthCheckSpec{Class: ptr.To("kustomization")},
		})).To(Succeed())
		reconcileMonitor()
		hc := getHC()
		Expect(hc.Labels).To(Equal(map[string]string{"mine": "yes"}))
		Expect(*hc.Spec.Class).To(Equal("kustomization"))
	})

	It("stamps lastEvaluatedTime and starts healthySince when the provider evaluates the monitor", func() {
		m := newMonitor(nil)
		reconcileMonitor()
		m.Status.MonitorState = datadoghqcomv1alpha1.DatadogMonitorStateOK
		Expect(k8sClient.Status().Update(ctx, m)).To(Succeed())

		hcr := &HealthCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), DatadogAPI: &fakeDatadogAPI{}}
		_, err := hcr.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, "datadog-check-cpu")})
		Expect(err).NotTo(HaveOccurred())
		hc := getHC()
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
		Expect(hc.Status.LastEvaluatedTime).NotTo(BeNil())
		Expect(hc.Status.HealthySince).NotTo(BeNil())
	})
})

var _ = Describe("DatadogIncidentCheck generator", func() {
	var (
		ctx = context.Background()
		ns  string
		r   *DatadogIncidentCheckReconciler
	)
	BeforeEach(func() {
		ns = newNS("inc-")
		r = &DatadogIncidentCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	})
	newCheck := func(name string) *datadogv1alpha1.DatadogIncidentCheck {
		dic := &datadogv1alpha1.DatadogIncidentCheck{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: map[string]string{"app": "api"},
				Annotations: map[string]string{"note": "n", "kubectl.kubernetes.io/last-applied-configuration": "{}",
					"kustomize.toolkit.fluxcd.io/checksum": "abc"}},
			Spec: datadogv1alpha1.DatadogIncidentCheckSpec{
				Query: "service:shop state:active",
				Bake:  &kuberikrolloutv1alpha1.BakeSpec{Time: &metav1.Duration{Duration: 10 * time.Minute}},
			},
		}
		Expect(k8sClient.Create(ctx, dic)).To(Succeed())
		return dic
	}
	reconcileCheck := func(name string) {
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, name)})
		Expect(err).NotTo(HaveOccurred())
	}

	It("creates a datadog-incidents HealthCheck with sourceRef, owner, labels and bake", func() {
		dic := newCheck("shop-incidents")
		reconcileCheck("shop-incidents")
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(ns, "shop-incidents"), hc)).To(Succeed())
		Expect(*hc.Spec.Class).To(Equal("datadog-incidents"))
		Expect(hc.Spec.SourceRef).To(Equal(&kuberikrolloutv1alpha1.HealthCheckSourceRef{
			APIVersion: "kuberik.com/v1alpha1", Kind: "DatadogIncidentCheck", Name: "shop-incidents",
		}))
		Expect(hc.Labels).To(Equal(map[string]string{"app": "api"}))
		Expect(hc.Annotations).To(Equal(map[string]string{"note": "n"}))
		Expect(hc.Spec.Bake.Time.Duration).To(Equal(10 * time.Minute))
		Expect(metav1.IsControlledBy(hc, dic)).To(BeTrue())
	})

	It("syncs labels, annotations and bake on every reconcile", func() {
		dic := newCheck("sync")
		reconcileCheck("sync")
		Expect(k8sClient.Get(ctx, key(ns, "sync"), dic)).To(Succeed())
		dic.Labels = map[string]string{"tier": "web"}
		dic.Spec.Bake = nil
		Expect(k8sClient.Update(ctx, dic)).To(Succeed())
		reconcileCheck("sync")
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(ns, "sync"), hc)).To(Succeed())
		Expect(hc.Labels).To(Equal(map[string]string{"tier": "web"}))
		Expect(hc.Spec.Bake).To(BeNil())
	})

	It("says NameConflict and leaves a HealthCheck it does not control alone", func() {
		Expect(k8sClient.Create(ctx, &kuberikrolloutv1alpha1.HealthCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "taken", Namespace: ns, Labels: map[string]string{"mine": "yes"}},
			Spec:       kuberikrolloutv1alpha1.HealthCheckSpec{Class: ptr.To("kustomization")},
		})).To(Succeed())
		dic := newCheck("taken")
		reconcileCheck("taken")
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(ns, "taken"), hc)).To(Succeed())
		Expect(hc.Labels).To(Equal(map[string]string{"mine": "yes"}))
		Expect(k8sClient.Get(ctx, key(ns, "taken"), dic)).To(Succeed())
		Expect(dic.Status.Conditions[0].Reason).To(Equal("NameConflict"))
	})
})

var _ = Describe("DatadogIncidentCheck evaluation", func() {
	var (
		ctx  = context.Background()
		ns   string
		api  *fakeDatadogAPI
		keys []string
		rec  *HealthCheckReconciler
	)
	makeProvider := func(namespace, name string, interval time.Duration) {
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-keys", Namespace: namespace},
			Data:       map[string][]byte{"api": []byte("api-" + name), "app": []byte("app-" + name)},
		})).To(Succeed())
		Expect(k8sClient.Create(ctx, &datadogv1alpha1.DatadogProvider{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: datadogv1alpha1.DatadogProviderSpec{
				Site:            "datadoghq.eu",
				APIKeySecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name + "-keys"}, Key: "api"},
				AppKeySecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: name + "-keys"}, Key: "app"},
				Interval:        &metav1.Duration{Duration: interval},
			},
		})).To(Succeed())
	}
	makeCheck := func(ref *datadogv1alpha1.ProviderRef) *kuberikrolloutv1alpha1.HealthCheck {
		Expect(k8sClient.Create(ctx, &datadogv1alpha1.DatadogIncidentCheck{
			ObjectMeta: metav1.ObjectMeta{Name: "shop", Namespace: ns},
			Spec:       datadogv1alpha1.DatadogIncidentCheckSpec{ProviderRef: ref, Query: "service:shop state:active"},
		})).To(Succeed())
		gen := &DatadogIncidentCheckReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := gen.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, "shop")})
		Expect(err).NotTo(HaveOccurred())
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(ns, "shop"), hc)).To(Succeed())
		return hc
	}
	evaluate := func() (*kuberikrolloutv1alpha1.HealthCheck, reconcile.Result) {
		res, err := rec.Reconcile(ctx, reconcile.Request{NamespacedName: key(ns, "shop")})
		Expect(err).NotTo(HaveOccurred())
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(ns, "shop"), hc)).To(Succeed())
		return hc, res
	}

	BeforeEach(func() {
		ns = newNS("incev-")
		api = &fakeDatadogAPI{}
		keys = nil
		rec = &HealthCheckReconciler{
			Client: k8sClient, Scheme: k8sClient.Scheme(),
			APIForProvider: func(apiKey, appKey, site string) datadogAPI {
				keys = []string{apiKey, appKey, site}
				return api
			},
		}
		makeProvider(ns, "default", 20*time.Second)
	})

	It("uses the provider's keys and site and the producer's query, and stamps lastEvaluatedTime", func() {
		makeCheck(nil)
		hc, res := evaluate()
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
		Expect(keys).To(Equal([]string{"api-default", "app-default", "datadoghq.eu"}))
		Expect(api.incidentQuery).To(Equal("service:shop state:active"))
		Expect(res.RequeueAfter).To(Equal(20 * time.Second))
		Expect(hc.Status.LastEvaluatedTime).NotTo(BeNil())
	})

	It("is Unhealthy with failures while an incident is open, dated by its creation, and keeps lastErrorTime", func() {
		makeCheck(nil)
		hc := &kuberikrolloutv1alpha1.HealthCheck{}
		Expect(k8sClient.Get(ctx, key(ns, "shop"), hc)).To(Succeed())

		created := time.Now().Add(-2 * time.Hour).Truncate(time.Second)
		api.incidents = []datadogIncident{{PublicID: 42, Title: "API down", Created: &created}}
		hc, _ = evaluate()
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusUnhealthy))
		Expect(hc.Status.Failures).To(HaveLen(1))
		Expect(hc.Status.LastErrorTime.Time.UTC()).To(Equal(created.UTC()))

		api.incidents = nil
		hc, _ = evaluate()
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusHealthy))
		Expect(hc.Status.LastErrorTime).NotTo(BeNil(), "LastErrorTime is a witness and survives recovery")
	})

	It("uses an explicit providerRef", func() {
		makeProvider(ns, "other", 15*time.Second)
		makeCheck(&datadogv1alpha1.ProviderRef{Name: "other"})
		_, res := evaluate()
		Expect(keys[0]).To(Equal("api-other"))
		Expect(res.RequeueAfter).To(Equal(15 * time.Second))
	})

	It("falls back to default in the check's namespace, then in monitoring", func() {
		dic := &datadogv1alpha1.DatadogIncidentCheck{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: ns}}
		p, err := resolveDatadogProvider(ctx, k8sClient, dic)
		Expect(err).NotTo(HaveOccurred())
		Expect(p.Namespace).To(Equal(ns))

		err = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "monitoring"}})
		if err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
		}
		err = k8sClient.Create(ctx, &datadogv1alpha1.DatadogProvider{
			ObjectMeta: metav1.ObjectMeta{Name: "default", Namespace: "monitoring"},
			Spec: datadogv1alpha1.DatadogProviderSpec{
				APIKeySecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "k"}, Key: "a"},
				AppKeySecretRef: corev1.SecretKeySelector{LocalObjectReference: corev1.LocalObjectReference{Name: "k"}, Key: "b"},
			},
		})
		if err != nil {
			Expect(apierrors.IsAlreadyExists(err)).To(BeTrue())
		}
		bare := newNS("bare-")
		p, err = resolveDatadogProvider(ctx, k8sClient, &datadogv1alpha1.DatadogIncidentCheck{ObjectMeta: metav1.ObjectMeta{Name: "x", Namespace: bare}})
		Expect(err).NotTo(HaveOccurred())
		Expect(p.Namespace).To(Equal("monitoring"))
	})

	It("is Pending, not Healthy, when the provider or its keys are missing", func() {
		makeCheck(&datadogv1alpha1.ProviderRef{Name: "missing"})
		hc, _ := evaluate()
		Expect(hc.Status.Status).To(Equal(kuberikrolloutv1alpha1.HealthStatusPending))
		Expect(*hc.Status.Message).To(ContainSubstring("not found"))
	})
})
