package v1alpha1

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/pkg/errors"
	cachev1alpha1 "github.com/stollenaar/cmstate-injector-operator/api/v1alpha1"
	ctrl "sigs.k8s.io/controller-runtime"

	v1admission "k8s.io/api/admission/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// +kubebuilder:webhook:path=/mutate-v1-pod,mutating=true,failurePolicy=ignore,sideEffects=None,groups="",resources=pods,verbs=create;delete,versions=v1,name=cmstate-operator-webhook.spicedelver.me,admissionReviewVersions=v1

// checkOwner reads the workloads that own a pod.
// +kubebuilder:rbac:groups=apps,resources=daemonsets;deployments;replicasets;statefulsets,verbs=get;list;watch

type PatchOperation struct {
	Op    string      `json:"op"`
	Path  string      `json:"path"`
	Value interface{} `json:"value"`
}

type cmStateCreator struct {
	Client client.Client
}

func CMStateCreator(mgr ctrl.Manager) error {
	hookServer := mgr.GetWebhookServer()
	hookServer.Register("/mutate-v1-pod", &webhook.Admission{Handler: &cmStateCreator{Client: mgr.GetClient()}})
	return nil
}

// cmStateCreator creates the cmstate if needed or patches the audience.
func (hook *cmStateCreator) Handle(ctx context.Context, req admission.Request) admission.Response {
	resp, err := hook.handleInner(ctx, req)
	if err != nil {
		return admission.Errored(http.StatusInternalServerError, err)
	}
	return *resp
}

func (hook *cmStateCreator) handleInner(ctx context.Context, req admission.Request) (*admission.Response, error) {
	log := ctrl.Log.WithName("webhooks").WithName("CMStateCreator")

	var err error
	pod := &corev1.Pod{}
	switch req.Operation {
	case v1admission.Create:
		err = json.Unmarshal(req.Object.Raw, pod)
	case v1admission.Delete:
		err = json.Unmarshal(req.OldObject.Raw, pod)
	default:
		resp := admission.Allowed("skipping cmstate check due to bad operation")
		return &resp, nil
	}
	if err != nil {
		log.Error(err, "Error decoding request into Pod")
		return nil, errors.Wrap(err, "error decoding request into Pod")
	}

	cmState := &cachev1alpha1.CMState{}
	cmTemplate := &cachev1alpha1.CMTemplate{}
	if pod.Annotations["cache.spicedelver.me/cmtemplate"] != "" {

		// The template is needed first: its AnnotationReplace keys decide which
		// CMState (and so which rendered ConfigMap) this pod belongs to.
		err = hook.Client.Get(
			ctx,
			types.NamespacedName{
				Name: pod.Annotations["cache.spicedelver.me/cmtemplate"],
			},
			cmTemplate,
		)
		if err != nil {
			log.Error(err, "fetching cmtemplate has resulted in an error")
			return nil, errors.Wrap(err, "fetching cmtemplate has resulted in an error")
		}

		crdName := generateName(cmTemplate, pod.GetAnnotations())
		// On delete, use the CMState the pod was actually admitted with (its target
		// annotation). This also drains pods admitted under the legacy
		// per-namespace name, so that CMState and its ConfigMap get cleaned up.
		if target := pod.Annotations[cmTemplate.Spec.Template.TargetAnnotation]; req.Operation == v1admission.Delete && target != "" {
			crdName = target
		}
		err = hook.Client.Get(
			ctx,
			types.NamespacedName{
				Namespace: pod.Namespace,
				Name:      crdName,
			},
			cmState,
		)
		if err != nil && !apierrors.IsNotFound(err) {
			log.Error(err, "fetching cmstate has resulted in an error")
			return nil, errors.Wrap(err, "fetching cmstate has resulted in an error")
		}

		switch req.Operation {
		case v1admission.Create:
			return hook.handlePodCreate(req, cmState, cmTemplate, pod, ctx)
		case v1admission.Delete:
			return hook.handlePodDelete(cmState, pod, ctx)
		}
	}
	resp := admission.Allowed("skipping cmstate check due to missing annotation")
	return &resp, nil
}

func (hook *cmStateCreator) handlePodDelete(cmState *cachev1alpha1.CMState, pod *corev1.Pod, ctx context.Context) (*admission.Response, error) {
	if cmState.Name == "" {
		resp := admission.Allowed("skipping cmstate patch due to missing cmstate")
		return &resp, nil
	}
	podName := audienceName(pod)

	if len(pod.GetOwnerReferences()) > 0 && hook.checkOwners(pod, ctx) {
		resp := admission.Allowed("skipping cmstate patch due to pod being kept around")
		return &resp, nil
	}

	index := findIndex(cmState.Spec.Audience, podName)
	if index == -1 {
		resp := admission.Allowed("skipping cmstate patch due to pod not in audience")
		return &resp, nil
	}
	cmState.Spec.Audience = append(cmState.Spec.Audience[:index], cmState.Spec.Audience[index+1:]...)

	err := hook.Client.Patch(ctx, cmState, client.Merge)
	if err != nil {
		resp := admission.Denied("patching cmstate has resulted in an error")
		return &resp, err
	}

	resp := admission.Allowed("cmstate has been patched, no need to mutate pod")
	return &resp, nil
}

func (hook *cmStateCreator) handlePodCreate(req admission.Request, cmState *cachev1alpha1.CMState, cmTemplate *cachev1alpha1.CMTemplate, pod *corev1.Pod, ctx context.Context) (*admission.Response, error) {
	if cmState.Name == "" {
		// create the cmstate
		cmState = generateCMState(cmTemplate, pod)

		err := hook.Client.Create(ctx, cmState)
		if apierrors.IsAlreadyExists(err) {
			// Another pod with the same annotation values won the race: join it.
			existing := &cachev1alpha1.CMState{}
			if err = hook.Client.Get(ctx, types.NamespacedName{Namespace: cmState.Namespace, Name: cmState.Name}, existing); err == nil {
				cmState = existing
				err = hook.addToAudience(ctx, cmState, pod)
			}
		}
		if err != nil {
			resp := admission.Denied("creating cmstate has resulted in an error")
			return &resp, err
		}
	} else if err := hook.addToAudience(ctx, cmState, pod); err != nil {
		// Without this, a rollout's new ReplicaSet never joins the audience, and
		// scaling the old one to zero empties it and deletes the ConfigMap the new
		// pods mount.
		resp := admission.Denied("patching cmstate audience has resulted in an error")
		return &resp, err
	}

	pod.Annotations[cmTemplate.Spec.Template.TargetAnnotation] = cmState.Name

	pData, err := json.Marshal(pod)
	if err != nil {
		return nil, errors.Wrap(err, "error encoding response object")
	}

	resp := admission.PatchResponseFromRaw(req.Object.Raw, pData)
	return &resp, nil
}

// Generating a CMState used for later
func generateCMState(cmTemplate *cachev1alpha1.CMTemplate, pod *corev1.Pod) *cachev1alpha1.CMState {
	annotations := pod.GetAnnotations()

	labels := make(map[string]string)
	for annotation := range cmTemplate.Spec.Template.AnnotationReplace {
		labels[annotation] = annotations[annotation]
	}

	return &cachev1alpha1.CMState{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "cache.spicedelver.me/v1alpha1",
			Kind:       "CMState",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      generateName(cmTemplate, annotations),
			Namespace: pod.GetNamespace(),
			Labels:    labels,
		},
		Spec: cachev1alpha1.CMStateSpec{
			Audience: []cachev1alpha1.CMAudience{
				{
					Kind: "Pod",
					Name: audienceName(pod),
				},
			},
			CMTemplate: cmTemplate.Name,
		},
	}
}

// addToAudience records the pod (by generateName for owned pods, matching
// handlePodDelete) on an existing CMState if it isn't tracked yet.
func (hook *cmStateCreator) addToAudience(ctx context.Context, cmState *cachev1alpha1.CMState, pod *corev1.Pod) error {
	name := audienceName(pod)
	if findIndex(cmState.Spec.Audience, name) != -1 {
		return nil
	}
	cmState.Spec.Audience = append(cmState.Spec.Audience, cachev1alpha1.CMAudience{Kind: "Pod", Name: name})
	return hook.Client.Patch(ctx, cmState, client.Merge)
}

func audienceName(pod *corev1.Pod) string {
	if pod.GetGenerateName() != "" {
		return pod.GetGenerateName()
	}
	return pod.GetName()
}

// generateName names the CMState for a template and the pod's values for the
// template's AnnotationReplace keys. Pods whose values differ (e.g. a different
// vault.hashicorp.com/aws-role) get their own CMState and rendered ConfigMap;
// before this, the first pod in a namespace fixed the values for every later pod.
func generateName(cmTemplate *cachev1alpha1.CMTemplate, annotations map[string]string) string {
	keys := make([]string, 0, len(cmTemplate.Spec.Template.AnnotationReplace))
	for k := range cmTemplate.Spec.Template.AnnotationReplace {
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return legacyName(cmTemplate.Name)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s=%s\n", k, annotations[k])
	}
	return fmt.Sprintf("%s-%s", legacyName(cmTemplate.Name), hex.EncodeToString(h.Sum(nil))[:10])
}

// legacyName is the per-namespace, per-template name used before CMStates were
// keyed by annotation values.
func legacyName(cmTemplateName string) string {
	return strings.ToLower(strings.ReplaceAll(fmt.Sprintf("cmstate-%s", cmTemplateName), "_", "-"))
}

func findIndex(slice []cachev1alpha1.CMAudience, name string) int {
	for i, aud := range slice {
		if aud.Name == name {
			return i
		}
	}
	return -1
}

func (hook *cmStateCreator) checkOwners(pod *corev1.Pod, ctx context.Context) bool {
	for _, owner := range pod.GetOwnerReferences() {
		if !hook.checkOwner(owner, pod, ctx) {
			return false
		}
	}
	return true
}

// checkOwner reports whether the owner will keep pods around. An owner that is
// being deleted won't, even if its replica count is still non-zero (foreground
// deletion keeps the owner until its pods are gone).
func (hook *cmStateCreator) checkOwner(owner metav1.OwnerReference, pod *corev1.Pod, ctx context.Context) bool {
	switch owner.Kind {
	case "Deployment":
		ownerObject := &appsv1.Deployment{}
		err := hook.Client.Get(
			ctx,
			types.NamespacedName{
				Namespace: pod.Namespace,
				Name:      owner.Name,
			},
			ownerObject,
		)
		if err != nil {
			fmt.Println(err)
			return false
		}
		return ownerObject.DeletionTimestamp.IsZero() && *ownerObject.Spec.Replicas != 0
	case "DaemonSet":
		ownerObject := &appsv1.DaemonSet{}
		err := hook.Client.Get(
			ctx,
			types.NamespacedName{
				Namespace: pod.Namespace,
				Name:      owner.Name,
			},
			ownerObject,
		)
		if err != nil {
			fmt.Println(err)
			return false
		}
		return ownerObject.DeletionTimestamp.IsZero()
	case "StatefulSet":
		ownerObject := &appsv1.StatefulSet{}
		err := hook.Client.Get(
			ctx,
			types.NamespacedName{
				Namespace: pod.Namespace,
				Name:      owner.Name,
			},
			ownerObject,
		)
		if err != nil {
			fmt.Println(err)
			return false
		}
		return ownerObject.DeletionTimestamp.IsZero() && *ownerObject.Spec.Replicas != 0
	case "ReplicaSet":
		ownerObject := &appsv1.ReplicaSet{}
		err := hook.Client.Get(
			ctx,
			types.NamespacedName{
				Namespace: pod.Namespace,
				Name:      owner.Name,
			},
			ownerObject,
		)
		if err != nil {
			fmt.Println(err)
			return false
		}
		return ownerObject.DeletionTimestamp.IsZero() && *ownerObject.Spec.Replicas != 0
	}
	return false
}

// err = hook.Client.Get(
// 	ctx,
// 	types.NamespacedName{
// 		Name: pod.Annotations["cache.spicedelver.me/cmtemplate"],
// 	},
// 	cmTemplate,
// )
