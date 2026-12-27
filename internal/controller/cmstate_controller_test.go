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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cachev1alpha1 "github.com/stollenaar/cmstate-injector-operator/api/v1alpha1"
)

var _ = Describe("CMState Controller", func() {
	const (
		stateName    = "cmstate-test"
		templateName = "state-template"
	)
	ctx := context.Background()
	key := types.NamespacedName{Name: stateName, Namespace: "default"}

	newState := func() *cachev1alpha1.CMState {
		return &cachev1alpha1.CMState{
			ObjectMeta: metav1.ObjectMeta{
				Name: stateName, Namespace: "default",
				Labels: map[string]string{"example.com/role": "my-role"},
			},
			Spec: cachev1alpha1.CMStateSpec{
				Audience:   []cachev1alpha1.CMAudience{{Kind: "Pod", Name: "app-"}},
				CMTemplate: templateName,
			},
		}
	}
	newConfigMap := func(data string) *corev1.ConfigMap {
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: stateName, Namespace: "default"},
			Data:       map[string]string{"config": data},
		}
	}
	reconcileState := func() error {
		r := &CMStateReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		return err
	}
	// expectOwned checks the target, the ownership and the data of the ConfigMap.
	expectOwned := func(data string) {
		GinkgoHelper()
		state := &cachev1alpha1.CMState{}
		Expect(k8sClient.Get(ctx, key, state)).To(Succeed())
		Expect(state.Spec.Target).To(Equal(stateName))
		cm := &corev1.ConfigMap{}
		Expect(k8sClient.Get(ctx, key, cm)).To(Succeed())
		Expect(metav1.IsControlledBy(cm, state)).To(BeTrue())
		Expect(cm.Data).To(HaveKeyWithValue("config", data))
	}

	BeforeEach(func() {
		Expect(k8sClient.Create(ctx, &cachev1alpha1.CMTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: templateName},
			Spec: cachev1alpha1.CMTemplateSpec{Template: cachev1alpha1.Template{
				AnnotationReplace: map[string]string{"example.com/role": "{role}"},
				CMTemplate:        map[string]string{"config": "role={role}"},
				TargetAnnotation:  "example.com/configmap",
			}},
		})).To(Succeed())
	})

	AfterEach(func() {
		// envtest has no garbage collector, so remove everything explicitly.
		for _, obj := range []client.Object{
			&cachev1alpha1.CMState{ObjectMeta: metav1.ObjectMeta{Name: stateName, Namespace: "default"}},
			&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: stateName, Namespace: "default"}},
			&cachev1alpha1.CMTemplate{ObjectMeta: metav1.ObjectMeta{Name: templateName}},
		} {
			Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, obj))).To(Succeed())
		}
	})

	It("renders a ConfigMap owned by the CMState", func() {
		Expect(k8sClient.Create(ctx, newState())).To(Succeed())
		Expect(reconcileState()).To(Succeed())
		expectOwned("role=my-role")
	})

	It("recreates a ConfigMap that was deleted while in use", func() {
		Expect(k8sClient.Create(ctx, newState())).To(Succeed())
		Expect(reconcileState()).To(Succeed())
		Expect(k8sClient.Delete(ctx, newConfigMap(""))).To(Succeed())
		Expect(reconcileState()).To(Succeed())
		expectOwned("role=my-role")
	})

	It("adopts a tracked ConfigMap from an older version without changing its data", func() {
		Expect(k8sClient.Create(ctx, newConfigMap("original"))).To(Succeed())
		state := newState()
		state.Spec.Target = stateName
		Expect(k8sClient.Create(ctx, state)).To(Succeed())
		Expect(reconcileState()).To(Succeed())
		expectOwned("original")
	})

	It("adopts and re-renders a ConfigMap left behind by a deleted CMState", func() {
		Expect(k8sClient.Create(ctx, newConfigMap("stale"))).To(Succeed())
		Expect(k8sClient.Create(ctx, newState())).To(Succeed())
		Expect(reconcileState()).To(Succeed())
		expectOwned("role=my-role")
	})

	It("deletes the ConfigMap and the CMState when the audience is empty", func() {
		Expect(k8sClient.Create(ctx, newState())).To(Succeed())
		Expect(reconcileState()).To(Succeed())
		state := &cachev1alpha1.CMState{}
		Expect(k8sClient.Get(ctx, key, state)).To(Succeed())
		state.Spec.Audience = []cachev1alpha1.CMAudience{}
		Expect(k8sClient.Update(ctx, state)).To(Succeed())
		Expect(reconcileState()).To(Succeed())
		Expect(errors.IsNotFound(k8sClient.Get(ctx, key, &corev1.ConfigMap{}))).To(BeTrue())
		Expect(errors.IsNotFound(k8sClient.Get(ctx, key, &cachev1alpha1.CMState{}))).To(BeTrue())
	})

	It("reports a missing template in the status", func() {
		state := newState()
		state.Spec.CMTemplate = "does-not-exist"
		Expect(k8sClient.Create(ctx, state)).To(Succeed())
		Expect(reconcileState()).NotTo(Succeed())
		Expect(k8sClient.Get(ctx, key, state)).To(Succeed())
		Expect(state.Status.Conditions).To(HaveLen(1))
		Expect(state.Status.Conditions[0].Status).To(Equal(metav1.ConditionFalse))
	})
})
