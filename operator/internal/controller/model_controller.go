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
	"slices"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	servingv1alpha1 "github.com/chr1sgong/mini-maas/operator/api/v1alpha1"
)

const (
	resourceGPU       corev1.ResourceName = "nvidia.com/gpu"
	vllmCacheHostPath string              = "/data/mini-maas/vllm-cache"
	appLabelKey       string              = "app"
	managedByLabelKey string              = "app.kubernetes.io/managed-by"
	managedByValue    string              = "maas-operator"
	modelLabelKey     string              = "mini-maas.io/model"
	httpPortName      string              = "http"
	healthProbePath   string              = "/health"
	mockEngine        string              = "mock"

	mockTerminationGracePeriodSeconds int64 = 30
	vllmTerminationGracePeriodSeconds int64 = 60
	mockPreStopSleepCmd                     = "sleep 2"
	vllmPreStopSleepCmd                     = "sleep 5"
	mockDrainDelayArg                       = "--drain-delay=1s"
	mockShutdownTimeoutArg                  = "--shutdown-timeout=20s"
)

// ModelReconciler reconciles a Model object
type ModelReconciler struct {
	client.Client
	Scheme *runtime.Scheme
}

// +kubebuilder:rbac:groups=serving.mini-maas.io,resources=models,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=serving.mini-maas.io,resources=models/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=serving.mini-maas.io,resources=models/finalizers,verbs=update
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// TODO(user): Modify the Reconcile function to compare the state specified by
// the Model object against the actual cluster state, and then
// perform operations to make the cluster state reflect the state specified by
// the user.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.25.0/pkg/reconcile
func (r *ModelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logs := logf.FromContext(ctx)

	// 1. Get Model CR; Not Found -> return nil
	model := &servingv1alpha1.Model{}
	if err := r.Get(ctx, req.NamespacedName, model); err != nil {
		if client.IgnoreNotFound(err) == nil {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	// 2. CreateOrUpdate Deployment (mutateFn: 覆盖字段 + SetControllerReference)
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      parseDeploymentName(model),
			Namespace: model.Namespace,
		},
	}
	desired := buildDeployment(model)
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, deployment, func() error {
		// mutateFn: 把deployment改成期望状态，只修改自己管理的字段
		deployment.Labels = desired.Labels
		deployment.Spec.Strategy = desired.Spec.Strategy
		deployment.Spec.Replicas = desired.Spec.Replicas
		deployment.Spec.Template = desired.Spec.Template
		deployment.Spec.Selector = desired.Spec.Selector
		return controllerutil.SetControllerReference(model, deployment, r.Scheme)
	})
	if err != nil {
		logs.Error(err, "failed to create or update Deployment", "operation", op)
		return ctrl.Result{}, err
	}
	// 3. CreateOrUpdate Service (同理： select = app label, targetPort 用命名端口http)
	svc := corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			// Service 名字必须是 RFC 1123 label（不允许点号），而 Deployment 允许 subdomain
			Name:      parseServiceName(model),
			Namespace: model.Namespace,
		},
	}
	op, err = controllerutil.CreateOrUpdate(ctx, r.Client, &svc, func() error {
		svc.Labels = childLabels(model)
		svc.Spec.Selector = map[string]string{
			appLabelKey: model.Name, // 与Deployment的Selector一致
		}
		svc.Spec.Ports = []corev1.ServicePort{
			{
				Name:       httpPortName,
				Port:       8000,
				TargetPort: intstr.FromString(httpPortName),
			},
		}
		return controllerutil.SetControllerReference(model, &svc, r.Scheme)
	})
	if err != nil {
		logs.Error(err, "failed to create or update Service", "operation", op)
		return ctrl.Result{}, err
	}
	// 4. 读Deployment Available condition -> 推phase
	phase := derivePhase(deployment)

	// 5. list Pods (app label, Running + Ready) -> 填写endpoints
	podList := &corev1.PodList{}
	if err := r.List(ctx, podList, client.InNamespace(model.Namespace), client.MatchingLabels(map[string]string{appLabelKey: model.Name})); err != nil {
		return ctrl.Result{}, err
	}

	endpoints := collectReadyEndpoints(podList.Items)

	// 6. phase/endpoints 变了才执行Status().Update
	if model.Status.Phase == phase && slices.Equal(model.Status.Endpoints, endpoints) {
		return ctrl.Result{}, nil
	}
	model.Status.Phase = phase
	model.Status.Endpoints = endpoints
	if err := r.Status().Update(ctx, model); err != nil {
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

func collectReadyEndpoints(pods []corev1.Pod) []string {
	var endpoints []string
	for i := range pods {
		if isPodEndpointEligible(&pods[i]) {
			endpoints = append(endpoints, pods[i].Status.PodIP+":8000")
		}
	}
	slices.Sort(endpoints)
	return endpoints
}

func isPodReady(pod *corev1.Pod) bool {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodReady {
			return condition.Status == corev1.ConditionTrue
		}
	}
	return false
}

func isPodEndpointEligible(pod *corev1.Pod) bool {
	if pod == nil {
		return false
	}
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning || pod.Status.PodIP == "" {
		return false
	}
	return isPodReady(pod)
}

func isManagedModelPod(obj client.Object) bool {
	if obj == nil {
		return false
	}
	labels := obj.GetLabels()
	return labels[managedByLabelKey] == managedByValue && labels[modelLabelKey] != ""
}

func podEndpointStateChanged(oldPod, newPod *corev1.Pod) bool {
	if (oldPod.DeletionTimestamp == nil) != (newPod.DeletionTimestamp == nil) {
		return true
	}
	if oldPod.Status.Phase != newPod.Status.Phase || oldPod.Status.PodIP != newPod.Status.PodIP {
		return true
	}
	if isPodReady(oldPod) != isPodReady(newPod) {
		return true
	}
	if oldPod.Labels[modelLabelKey] != newPod.Labels[modelLabelKey] ||
		oldPod.Labels[managedByLabelKey] != newPod.Labels[managedByLabelKey] {
		return true
	}
	return false
}

func podEndpointPredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			pod, ok := e.Object.(*corev1.Pod)
			return ok && isManagedModelPod(pod) && isPodEndpointEligible(pod)
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPod, okOld := e.ObjectOld.(*corev1.Pod)
			newPod, okNew := e.ObjectNew.(*corev1.Pod)
			if !okOld || !okNew {
				return false
			}
			if !isManagedModelPod(oldPod) && !isManagedModelPod(newPod) {
				return false
			}
			return podEndpointStateChanged(oldPod, newPod)
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			pod, ok := e.Object.(*corev1.Pod)
			return ok && isManagedModelPod(pod)
		},
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}

func (r *ModelReconciler) mapPodToModel(_ context.Context, obj client.Object) []reconcile.Request {
	if !isManagedModelPod(obj) {
		return nil
	}
	return []reconcile.Request{
		{
			NamespacedName: types.NamespacedName{
				Namespace: obj.GetNamespace(),
				Name:      obj.GetLabels()[modelLabelKey],
			},
		},
	}
}

func derivePhase(deployment *appsv1.Deployment) string {
	if deployment.Status.ObservedGeneration == 0 {
		return "Pending"
	}

	for _, condition := range deployment.Status.Conditions {
		if condition.Type == appsv1.DeploymentAvailable {
			if condition.Status == corev1.ConditionTrue {
				return "Ready"
			}
		}
	}

	return "Creating"
}

// SetupWithManager sets up the controller with the Manager.
func (r *ModelReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&servingv1alpha1.Model{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Watches(
			&corev1.Pod{},
			handler.EnqueueRequestsFromMapFunc(r.mapPodToModel),
			builder.WithPredicates(podEndpointPredicate()),
		).
		Named("model").
		Complete(r)
}

func buildArgs(model *servingv1alpha1.Model) []string {
	args := []string{}
	modelName := parseModelName(model)
	args = append(args, "--model="+modelName)
	args = append(args, "--served-model-name="+model.Name)
	args = append(args, "--max-model-len="+strconv.Itoa(model.Spec.EngineConfig.MaxModelLen))
	args = append(args, "--max-num-seqs="+strconv.Itoa(model.Spec.EngineConfig.MaxNumSeqs))
	args = append(args, "--gpu-memory-utilization="+*model.Spec.Serving.GPUMemoryUtilization)
	if *model.Spec.EngineConfig.EnablePrefixCaching {
		args = append(args, "--enable-prefix-caching")
	} else {
		args = append(args, "--no-enable-prefix-caching")
	}

	return args
}

func parseModelName(model *servingv1alpha1.Model) string {
	artifactURI := model.Spec.ArtifactURI
	return strings.TrimPrefix(artifactURI, "hf://")
}

func parseDeploymentName(model *servingv1alpha1.Model) string {
	return model.Spec.Engine + "-" + model.Name
}

// parseServiceName 与 Deployment 同名，但把点号替换为横线：
// Service 名必须是 RFC 1123 label（[a-z0-9]([-a-z0-9]*[a-z0-9])?），不允许点号，
// 而 Model 名允许点号（DNS 1123 subdomain），如 qwen2.5-3b。
func parseServiceName(model *servingv1alpha1.Model) string {
	return strings.ReplaceAll(parseDeploymentName(model), ".", "-")
}

func buildDeployment(model *servingv1alpha1.Model) *appsv1.Deployment {
	labels := childLabels(model)
	replicas := int32(*model.Spec.Serving.Replicas)

	strategy := appsv1.DeploymentStrategy{
		Type: appsv1.RecreateDeploymentStrategyType,
	}
	var container corev1.Container
	var volumes []corev1.Volume
	terminationGracePeriodSeconds := vllmTerminationGracePeriodSeconds

	switch model.Spec.Engine {
	case mockEngine:
		strategy = appsv1.DeploymentStrategy{
			Type: appsv1.RollingUpdateDeploymentStrategyType,
		}
		terminationGracePeriodSeconds = mockTerminationGracePeriodSeconds
		container = corev1.Container{
			Name:            mockEngine,
			Image:           model.Spec.Image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Args: []string{
				"--served-model-name=" + model.Name,
				"--max-num-seqs=" + strconv.Itoa(model.Spec.EngineConfig.MaxNumSeqs),
				mockDrainDelayArg,
				mockShutdownTimeoutArg,
			},
			Ports: []corev1.ContainerPort{
				{
					Name:          httpPortName,
					ContainerPort: 8000,
				},
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("50m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("200m"),
					corev1.ResourceMemory: resource.MustParse("128Mi"),
				},
			},
			StartupProbe:   healthProbe(1, 1, 30),
			ReadinessProbe: healthProbe(0, 1, 2),
			Lifecycle:      preStopSleep(mockPreStopSleepCmd),
		}
	default:
		container = corev1.Container{
			Name:            model.Spec.Engine, // vllm
			Image:           model.Spec.Image,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Args:            buildArgs(model),
			Env: []corev1.EnvVar{
				{
					Name:  "HF_ENDPOINT", // 国内镜像加速
					Value: "https://hf-mirror.com",
				},
			},
			Ports: []corev1.ContainerPort{
				{
					Name:          httpPortName,
					ContainerPort: 8000,
				},
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("4"),
					corev1.ResourceMemory: resource.MustParse("16Gi"),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceMemory: resource.MustParse("32Gi"),
					resourceGPU:           resource.MustParse("1"),
				},
			},
			StartupProbe:   healthProbe(5, 2, 90),
			ReadinessProbe: healthProbe(0, 2, 2),
			Lifecycle:      preStopSleep(vllmPreStopSleepCmd),
			VolumeMounts: []corev1.VolumeMount{
				{
					Name:      "vllm-cache",
					MountPath: "/root/.cache/vllm",
				},
				{
					Name:      "hf-cache",
					MountPath: "/root/.cache/huggingface",
				},
				{
					Name:      "shm",
					MountPath: "/dev/shm",
				},
			},
		}
		volumes = []corev1.Volume{
			{
				Name: "vllm-cache",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: vllmCacheHostPath,
						Type: ptr.To(corev1.HostPathDirectoryOrCreate),
					},
				},
			},
			{
				Name: "hf-cache",
				VolumeSource: corev1.VolumeSource{
					HostPath: &corev1.HostPathVolumeSource{
						Path: "/data/mini-maas/hf-cache",
						Type: ptr.To(corev1.HostPathDirectoryOrCreate),
					},
				},
			},
			{
				Name: "shm",
				VolumeSource: corev1.VolumeSource{
					EmptyDir: &corev1.EmptyDirVolumeSource{
						Medium:    corev1.StorageMediumMemory,
						SizeLimit: new(resource.MustParse("8Gi")),
					},
				},
			},
		}
	}

	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      parseDeploymentName(model),
			Namespace: model.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Strategy: strategy,
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					appLabelKey: model.Name,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: labels,
					// Prometheus 按 pod 注解发现（role: pod 读不到 Deployment 上的注解）
					Annotations: map[string]string{
						"prometheus.io/scrape": "true",
						"prometheus.io/port":   "8000",
					},
				},
				Spec: corev1.PodSpec{
					TerminationGracePeriodSeconds: new(terminationGracePeriodSeconds),
					Containers:                    []corev1.Container{container},
					Volumes:                       volumes,
				},
			},
		},
	}
}

func healthProbe(initialDelay, period, failureThreshold int32) *corev1.Probe {
	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path: healthProbePath,
				Port: intstr.FromString(httpPortName),
			},
		},
		InitialDelaySeconds: initialDelay,
		PeriodSeconds:       period,
		FailureThreshold:    failureThreshold,
	}
}

func preStopSleep(cmd string) *corev1.Lifecycle {
	return &corev1.Lifecycle{
		PreStop: &corev1.LifecycleHandler{
			Exec: &corev1.ExecAction{
				Command: []string{"/bin/sh", "-c", cmd},
			},
		},
	}
}

func childLabels(model *servingv1alpha1.Model) map[string]string {
	return map[string]string{
		appLabelKey:       model.Name,
		managedByLabelKey: managedByValue, // 资源区分，故障排查用
		modelLabelKey:     model.Name,
	}
}
