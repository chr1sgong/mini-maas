/*
Copyright 2026.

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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	servingv1alpha1 "github.com/chr1sgong/mini-maas/operator/api/v1alpha1"
)

var _ = Describe("Model Controller", func() {
	Context("When reconciling a resource", func() {
		const (
			// Model 名允许点号（DNS 1123 subdomain），Service 名不允许，用来验证名称转换
			resourceName      = "test.resource"
			resourceNamespace = "default"
			testMockImage     = "mini-maas/fake-vllm:local"
			testModelName     = "qwen2-5-7b"
		)

		ctx := context.Background()

		typeNamespacedName := types.NamespacedName{
			Name:      resourceName,
			Namespace: resourceNamespace,
		}
		model := &servingv1alpha1.Model{}

		BeforeEach(func() {
			By("creating the custom resource for the Kind Model")
			err := k8sClient.Get(ctx, typeNamespacedName, model)
			if err != nil && errors.IsNotFound(err) {
				resource := &servingv1alpha1.Model{
					ObjectMeta: metav1.ObjectMeta{
						Name:      resourceName,
						Namespace: resourceNamespace,
					},
					Spec: servingv1alpha1.ModelSpec{
						ArtifactURI: "hf://Qwen/Qwen2.5-0.5B-Instruct",
						Engine:      "vllm",
						Image:       "vllm/vllm-openai:v0.30.0",
						EngineConfig: servingv1alpha1.EngineConfig{
							MaxModelLen: 8192,
							MaxNumSeqs:  64,
						},
					},
				}
				Expect(k8sClient.Create(ctx, resource)).To(Succeed())
			}
		})

		AfterEach(func() {
			resource := &servingv1alpha1.Model{}
			err := k8sClient.Get(ctx, typeNamespacedName, resource)
			Expect(err).NotTo(HaveOccurred())

			By("Cleanup the specific resource instance Model")
			Expect(k8sClient.Delete(ctx, resource)).To(Succeed())
		})
		It("should successfully reconcile the resource", func() {
			By("Reconciling the created resource")
			controllerReconciler := &ModelReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
			}

			_, err := controllerReconciler.Reconcile(ctx, reconcile.Request{
				NamespacedName: typeNamespacedName,
			})
			Expect(err).NotTo(HaveOccurred())

			By("Creating the Deployment named after the model (subdomain name keeps dots)")
			deployment := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      "vllm-test.resource",
				Namespace: resourceNamespace,
			}, deployment)).To(Succeed())

			By("Configuring graceful drain lifecycle and separated startup/readiness probes for vllm")
			Expect(deployment.Spec.Template.Spec.TerminationGracePeriodSeconds).NotTo(BeNil())
			Expect(*deployment.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(vllmTerminationGracePeriodSeconds))
			Expect(deployment.Spec.Template.Spec.Containers).To(HaveLen(1))
			vllmContainer := deployment.Spec.Template.Spec.Containers[0]
			Expect(vllmContainer.StartupProbe).NotTo(BeNil())
			Expect(vllmContainer.StartupProbe.FailureThreshold).To(Equal(int32(90)))
			Expect(vllmContainer.ReadinessProbe).NotTo(BeNil())
			Expect(vllmContainer.ReadinessProbe.PeriodSeconds).To(Equal(int32(2)))
			Expect(vllmContainer.ReadinessProbe.FailureThreshold).To(Equal(int32(2)))
			Expect(vllmContainer.Lifecycle).NotTo(BeNil())
			Expect(vllmContainer.Lifecycle.PreStop).NotTo(BeNil())
			Expect(vllmContainer.Lifecycle.PreStop.Exec.Command).To(Equal([]string{"/bin/sh", "-c", vllmPreStopSleepCmd}))

			By("Creating the Service with an RFC 1123 label name (dots replaced by dashes)")
			service := &corev1.Service{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      "vllm-test-resource",
				Namespace: resourceNamespace,
			}, service)).To(Succeed())

			By("Setting the model phase")
			Expect(k8sClient.Get(ctx, typeNamespacedName, model)).To(Succeed())
			Expect(model.Status.Phase).To(Equal("Pending"))
		})

		It("should exclude terminating and not-ready pods from endpoints", func() {
			now := metav1.Now()
			pods := []corev1.Pod{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "ready-b"},
					Status: corev1.PodStatus{
						Phase:      corev1.PodRunning,
						PodIP:      "10.42.0.20",
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "ready-a"},
					Status: corev1.PodStatus{
						Phase:      corev1.PodRunning,
						PodIP:      "10.42.0.10",
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "terminating", DeletionTimestamp: &now},
					Status: corev1.PodStatus{
						Phase:      corev1.PodRunning,
						PodIP:      "10.42.0.30",
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "not-ready"},
					Status: corev1.PodStatus{
						Phase:      corev1.PodRunning,
						PodIP:      "10.42.0.40",
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{Name: "no-ip"},
					Status: corev1.PodStatus{
						Phase:      corev1.PodRunning,
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
					},
				},
			}
			Expect(collectReadyEndpoints(pods)).To(Equal([]string{"10.42.0.10:8000", "10.42.0.20:8000"}))
		})

		It("should build lightweight GPU-free deployment for mock engine", func() {
			mockName := types.NamespacedName{Name: "mock-test", Namespace: resourceNamespace}
			mockModel := &servingv1alpha1.Model{
				ObjectMeta: metav1.ObjectMeta{
					Name:      mockName.Name,
					Namespace: mockName.Namespace,
				},
				Spec: servingv1alpha1.ModelSpec{
					ArtifactURI: "mock://qwen2-5-7b",
					Engine:      mockEngine,
					Image:       testMockImage,
					EngineConfig: servingv1alpha1.EngineConfig{
						MaxModelLen: 4096,
						MaxNumSeqs:  16,
					},
				},
			}
			Expect(k8sClient.Create(ctx, mockModel)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, mockModel)
			}()

			reconciler := &ModelReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			_, err := reconciler.Reconcile(ctx, reconcile.Request{NamespacedName: mockName})
			Expect(err).NotTo(HaveOccurred())

			dep := &appsv1.Deployment{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name:      "mock-mock-test",
				Namespace: resourceNamespace,
			}, dep)).To(Succeed())
			Expect(dep.Spec.Template.Spec.Containers).To(HaveLen(1))
			c := dep.Spec.Template.Spec.Containers[0]
			Expect(c.Resources.Limits).NotTo(HaveKey(resourceGPU))
			Expect(dep.Spec.Template.Spec.Volumes).To(BeEmpty())
			Expect(c.Args).To(ContainElements(
				"--served-model-name=mock-test",
				"--max-num-seqs=16",
				mockDrainDelayArg,
				mockShutdownTimeoutArg,
			))
			Expect(dep.Spec.Template.Spec.TerminationGracePeriodSeconds).NotTo(BeNil())
			Expect(*dep.Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(mockTerminationGracePeriodSeconds))
			Expect(c.StartupProbe).NotTo(BeNil())
			Expect(c.StartupProbe.FailureThreshold).To(Equal(int32(30)))
			Expect(c.ReadinessProbe).NotTo(BeNil())
			Expect(c.ReadinessProbe.PeriodSeconds).To(Equal(int32(1)))
			Expect(c.ReadinessProbe.FailureThreshold).To(Equal(int32(2)))
			Expect(c.Lifecycle).NotTo(BeNil())
			Expect(c.Lifecycle.PreStop).NotTo(BeNil())
			Expect(c.Lifecycle.PreStop.Exec.Command).To(Equal([]string{"/bin/sh", "-c", mockPreStopSleepCmd}))
		})

		It("should filter pod watch events to managed endpoint state transitions", func() {
			pred := podEndpointPredicate()
			reconciler := &ModelReconciler{}

			managedLabels := map[string]string{
				appLabelKey:       testModelName,
				managedByLabelKey: managedByValue,
				modelLabelKey:     testModelName,
			}
			readyPod := func() *corev1.Pod {
				return &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "pod-1",
						Namespace: resourceNamespace,
						Labels:    managedLabels,
					},
					Status: corev1.PodStatus{
						Phase:      corev1.PodRunning,
						PodIP:      "10.42.0.10",
						Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
					},
				}
			}

			unmanagedPod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: "other", Namespace: resourceNamespace},
				Status:     readyPod().Status,
			}
			Expect(pred.Create(event.CreateEvent{Object: unmanagedPod})).To(BeFalse())
			Expect(pred.Delete(event.DeleteEvent{Object: unmanagedPod})).To(BeFalse())
			Expect(reconciler.mapPodToModel(ctx, unmanagedPod)).To(BeNil())

			pendingPod := readyPod()
			pendingPod.Status.Phase = corev1.PodPending
			pendingPod.Status.PodIP = ""
			pendingPod.Status.Conditions = nil
			Expect(pred.Create(event.CreateEvent{Object: pendingPod})).To(BeFalse())
			Expect(pred.Create(event.CreateEvent{Object: readyPod()})).To(BeTrue())
			Expect(pred.Delete(event.DeleteEvent{Object: readyPod()})).To(BeTrue())
			Expect(pred.Generic(event.GenericEvent{Object: readyPod()})).To(BeFalse())

			// Unrelated annotation update should be ignored.
			unchanged := readyPod()
			unchanged.Annotations = map[string]string{"note": "noop"}
			Expect(pred.Update(event.UpdateEvent{ObjectOld: readyPod(), ObjectNew: unchanged})).To(BeFalse())

			// Transition to Terminating (DeletionTimestamp set) must trigger reconcile immediately.
			now := metav1.Now()
			terminating := readyPod()
			terminating.DeletionTimestamp = &now
			Expect(pred.Update(event.UpdateEvent{ObjectOld: readyPod(), ObjectNew: terminating})).To(BeTrue())

			// Readiness flip must trigger reconcile.
			notReady := readyPod()
			notReady.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
			Expect(pred.Update(event.UpdateEvent{ObjectOld: readyPod(), ObjectNew: notReady})).To(BeTrue())

			// PodIP assignment must trigger reconcile.
			ipChanged := readyPod()
			ipChanged.Status.PodIP = "10.42.0.11"
			Expect(pred.Update(event.UpdateEvent{ObjectOld: readyPod(), ObjectNew: ipChanged})).To(BeTrue())

			// Mapping returns the owning Model CR.
			reqs := reconciler.mapPodToModel(ctx, readyPod())
			Expect(reqs).To(Equal([]reconcile.Request{
				{NamespacedName: types.NamespacedName{Namespace: resourceNamespace, Name: testModelName}},
			}))
		})

		It("should immediately update endpoints via pod watch when pod readiness or terminating state changes", func() {
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{
				Scheme:  scheme.Scheme,
				Metrics: metricsserver.Options{BindAddress: "0"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect((&ModelReconciler{
				Client: mgr.GetClient(),
				Scheme: mgr.GetScheme(),
			}).SetupWithManager(mgr)).To(Succeed())

			mgrCtx, mgrCancel := context.WithCancel(context.Background())
			mgrDone := make(chan error, 1)
			go func() {
				mgrDone <- mgr.Start(mgrCtx)
			}()
			defer func() {
				mgrCancel()
				Eventually(mgrDone, 5*time.Second).Should(Receive(BeNil()))
			}()
			Expect(mgr.GetCache().WaitForCacheSync(mgrCtx)).To(BeTrue())

			watchModelName := types.NamespacedName{Name: "pod-watch-model", Namespace: resourceNamespace}
			watchModel := &servingv1alpha1.Model{
				ObjectMeta: metav1.ObjectMeta{
					Name:      watchModelName.Name,
					Namespace: watchModelName.Namespace,
				},
				Spec: servingv1alpha1.ModelSpec{
					ArtifactURI: "mock://pod-watch-model",
					Engine:      mockEngine,
					Image:       testMockImage,
					EngineConfig: servingv1alpha1.EngineConfig{
						MaxModelLen: 4096,
						MaxNumSeqs:  16,
					},
				},
			}
			Expect(k8sClient.Create(ctx, watchModel)).To(Succeed())
			defer func() {
				_ = k8sClient.Delete(ctx, watchModel)
			}()

			// Wait for initial Deployment reconcile before creating a simulated Pod.
			Eventually(func(g Gomega) {
				dep := &appsv1.Deployment{}
				g.Expect(k8sClient.Get(ctx, types.NamespacedName{
					Name:      "mock-pod-watch-model",
					Namespace: resourceNamespace,
				}, dep)).To(Succeed())
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			const holdFinalizer = "test.mini-maas.io/hold-terminating"
			podName := types.NamespacedName{Name: "pod-watch-sim-0", Namespace: resourceNamespace}
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:       podName.Name,
					Namespace:  podName.Namespace,
					Labels:     childLabels(watchModel),
					Finalizers: []string{holdFinalizer},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: mockEngine, Image: testMockImage}},
				},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			defer func() {
				latest := &corev1.Pod{}
				if err := k8sClient.Get(ctx, podName, latest); err == nil {
					latest.Finalizers = nil
					_ = k8sClient.Update(ctx, latest)
					_ = k8sClient.Delete(ctx, latest)
				}
			}()

			// Mark Pod Running + Ready -> Pod Watch must add endpoint without touching Deployment.
			Expect(k8sClient.Get(ctx, podName, pod)).To(Succeed())
			pod.Status = corev1.PodStatus{
				Phase:      corev1.PodRunning,
				PodIP:      "10.42.0.99",
				Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &servingv1alpha1.Model{}
				g.Expect(k8sClient.Get(ctx, watchModelName, got)).To(Succeed())
				g.Expect(got.Status.Endpoints).To(Equal([]string{"10.42.0.99:8000"}))
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			// Mark Pod NotReady -> Pod Watch must immediately remove endpoint.
			Expect(k8sClient.Get(ctx, podName, pod)).To(Succeed())
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &servingv1alpha1.Model{}
				g.Expect(k8sClient.Get(ctx, watchModelName, got)).To(Succeed())
				g.Expect(got.Status.Endpoints).To(BeEmpty())
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			// Restore Pod Ready -> endpoint returns.
			Expect(k8sClient.Get(ctx, podName, pod)).To(Succeed())
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &servingv1alpha1.Model{}
				g.Expect(k8sClient.Get(ctx, watchModelName, got)).To(Succeed())
				g.Expect(got.Status.Endpoints).To(Equal([]string{"10.42.0.99:8000"}))
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())

			// Delete Pod (stays Terminating because of finalizer while still Running+Ready) ->
			// Pod Watch must immediately drain it from Model.status.endpoints.
			Expect(k8sClient.Delete(ctx, pod)).To(Succeed())

			Eventually(func(g Gomega) {
				got := &servingv1alpha1.Model{}
				g.Expect(k8sClient.Get(ctx, watchModelName, got)).To(Succeed())
				g.Expect(got.Status.Endpoints).To(BeEmpty())
			}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
		})
	})
})
