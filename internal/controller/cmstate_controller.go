/*
Copyright 2023.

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
	_ "embed"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"

	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/go-logr/logr"
	cachev1alpha1 "github.com/stollenaar/cmstate-injector-operator/api/v1alpha1"
)

// Definitions to manage status conditions
const (
	// typeAvailableCMState represents the status of the ConfigMap reconciliation
	typeAvailableCMState = "Available"
)

// CMStateReconciler reconciles a CMState object
type CMStateReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Recorder record.EventRecorder
}

//+kubebuilder:rbac:groups=cache.spicedelver.me,resources=cmstates,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=cache.spicedelver.me,resources=cmstates/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=cache.spicedelver.me,resources=cmstates/finalizers,verbs=update
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch;create;update;patch;delete

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.14.1/pkg/reconcile
func (r *CMStateReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	cmState := &cachev1alpha1.CMState{}
	err := r.Get(ctx, req.NamespacedName, cmState)
	if err != nil {
		// If this is not nil we are already tracking one. So in this case we need to add to the audience
		if apierrors.IsNotFound(err) {
			log.Info("cmstate resource was not found. Ignoring, as the object must be deleted")
			return ctrl.Result{}, nil
		}
		// Error reading the object - requeue the request.
		log.Error(err, "Failed to get cmstate")
		return ctrl.Result{}, err
	}

	// The ConfigMap is owned by the CMState, so garbage collection removes it.
	if !cmState.GetDeletionTimestamp().IsZero() {
		return ctrl.Result{}, nil
	}

	if len(cmState.Spec.Audience) == 0 {
		return ctrl.Result{}, r.cleanup(ctx, cmState)
	}

	if err := r.ensureConfigMap(ctx, cmState); err != nil {
		log.Error(err, "Failed to ensure ConfigMap for CMState")
		return ctrl.Result{}, err
	}

	return ctrl.Result{}, nil
}

// cleanup removes a CMState that no pod uses anymore. The ConfigMap is deleted
// explicitly because one created by an older version may not have an owner yet.
func (r *CMStateReconciler) cleanup(ctx context.Context, cmState *cachev1alpha1.CMState) error {
	if cmState.Spec.Target != "" {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: cmState.Spec.Target, Namespace: cmState.Namespace}}
		if err := client.IgnoreNotFound(r.Delete(ctx, cm)); err != nil {
			return err
		}
	}
	return client.IgnoreNotFound(r.Delete(ctx, cmState))
}

// ensureConfigMap makes sure the rendered ConfigMap exists, is owned by the
// CMState and is recorded as its target. The data of a ConfigMap that is already
// tracked is left alone.
func (r *CMStateReconciler) ensureConfigMap(ctx context.Context, cmState *cachev1alpha1.CMState) error {
	log := log.FromContext(ctx)

	name := cmState.Spec.Target
	if name == "" {
		name = cmState.Name
	}

	found := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: cmState.Namespace}, found)
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	missing := err != nil

	if missing || !metav1.IsControlledBy(found, cmState) {
		cm := found
		if missing || cmState.Spec.Target == "" {
			rendered, err := r.renderConfigMap(ctx, cmState, log)
			if err != nil {
				return err
			}
			if missing {
				cm = rendered
				cm.Name = name
			} else {
				// Left behind by an earlier CMState of the same name: its data may be stale.
				cm.Data = rendered.Data
			}
		}
		if err := controllerutil.SetControllerReference(cmState, cm, r.Scheme); err != nil {
			return err
		}
		if missing {
			log.Info("Creating a new ConfigMap", "ConfigMap.Namespace", cm.Namespace, "ConfigMap.Name", cm.Name)
			err = r.Create(ctx, cm)
		} else {
			log.Info("Adopting existing ConfigMap", "ConfigMap.Namespace", cm.Namespace, "ConfigMap.Name", cm.Name)
			err = r.Update(ctx, cm)
		}
		if err != nil {
			return err
		}
	}

	if cmState.Spec.Target == "" {
		cmState.Spec.Target = name
		return r.Patch(ctx, cmState, client.Merge)
	}
	return nil
}

// renderConfigMap renders the ConfigMap and records a failure in the CMState status.
func (r *CMStateReconciler) renderConfigMap(
	ctx context.Context, cmState *cachev1alpha1.CMState, log logr.Logger) (*corev1.ConfigMap, error) {
	cm, err := r.configMapForCMState(cmState, ctx, log)
	if err == nil {
		return cm, nil
	}
	meta.SetStatusCondition(&cmState.Status.Conditions, metav1.Condition{Type: typeAvailableCMState,
		Status: metav1.ConditionFalse, Reason: "Reconciling",
		Message: fmt.Sprintf("Failed to create Configmap for the custom resource (%s): (%s)", cmState.Name, err)})
	if statusErr := r.Status().Update(ctx, cmState); statusErr != nil {
		log.Error(statusErr, "Failed to update CMState status")
	}
	return nil, err
}

// SetupWithManager sets up the controller with the Manager.
func (r *CMStateReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&cachev1alpha1.CMState{}).
		Named("CMStateController").
		Owns(&corev1.ConfigMap{}).
		Complete(r)
}

// configMapForCMState returns a CMState Deployment object
func (r *CMStateReconciler) configMapForCMState(
	cmstate *cachev1alpha1.CMState, ctx context.Context, log logr.Logger) (*corev1.ConfigMap, error) {
	cmTemplate := &cachev1alpha1.CMTemplate{}
	err := r.Get(ctx, types.NamespacedName{
		Name: cmstate.Spec.CMTemplate,
	}, cmTemplate)
	if err != nil {
		log.Error(err, "Error fetching cmTemplate")
		return nil, err
	}

	labels := cmstate.GetLabels()

	data := make(map[string]string)

	for key, template := range cmTemplate.Spec.Template.CMTemplate {
		for annotation, templateKey := range cmTemplate.Spec.Template.AnnotationReplace {
			template = strings.ReplaceAll(template, templateKey, labels[annotation])
		}
		data[key] = template
	}
	// configReplace := strings.NewReplacer("${exit_after_auth}", "false", "${internal_role_name}", labels["internal-role"], "${aws_role_name}", labels["aws-role"])
	// configInitReplace := strings.NewReplacer("${exit_after_auth}", "true", "${internal_role_name}", labels["internal-role"], "${aws_role_name}", labels["aws-role"])

	return &corev1.ConfigMap{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "v1",
			Kind:       "ConfigMap",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      cmstate.Name,
			Namespace: cmstate.GetNamespace(),
		},
		Data: data,
		// Data: map[string]string{
		// 	"config.hcl":      configReplace.Replace(agentTemplate),
		// 	"config-init.hcl": configInitReplace.Replace(agentTemplate),
		// },
	}, nil
}
