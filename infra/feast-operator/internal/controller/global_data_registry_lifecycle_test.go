/*
Copyright 2026 Feast Community.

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
	"testing"

	feastdevv1 "github.com/feast-dev/feast/infra/feast-operator/api/v1"
	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/capabilities"
	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/services"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

func mustGlobalWrite(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestGlobalRegistryPlatformLifecycle(t *testing.T) {
	for _, scenario := range []string{"disabled", "missing-config", "invalid-config", "wrong-namespace", "unlabeled-backend", "terminating-namespace", "deleted-registry", "terminating-registry", "disabled-annotation"} {
		t.Run(scenario, func(t *testing.T) {
			r, cl := newGlobalRegistryTestReconciler(t, labeledGlobalNamespace("global-one"), labeledGlobalNamespace("global-two"))
			t.Setenv("POD_NAMESPACE", "operator-system")
			t.Setenv("FEAST_PLATFORM_CAPABILITIES_REQUIRED", "true")
			ctx := context.Background()
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: capabilities.ConfigMapName, Namespace: "operator-system"}, Data: map[string]string{
				capabilities.KeyFeatureStoreEnabled: "true", capabilities.KeyDataRegistryEnabled: "true", capabilities.KeyDataRegistryNamespace: capabilities.DefaultDataRegistryNamespace,
			}}
			mustGlobalWrite(t, cl.Create(ctx, cm))
			var ns corev1.Namespace
			mustGlobalWrite(t, cl.Get(ctx, types.NamespacedName{Name: capabilities.DefaultDataRegistryNamespace}, &ns))
			var store feastdevv1.FeatureStore
			mustGlobalWrite(t, cl.Get(ctx, types.NamespacedName{Name: services.DataRegistryCRName, Namespace: ns.Name}, &store))
			ns.Finalizers = []string{"test.example/hold"}
			if scenario == "terminating-registry" {
				store.Finalizers = []string{"test.example/hold"}
			}
			mustGlobalWrite(t, cl.Update(ctx, &ns))
			mustGlobalWrite(t, cl.Update(ctx, &store))
			mustGlobalWrite(t, reconcileGlobalRegistry(t, r))
			for _, project := range []string{"global-one", "global-two"} {
				getGlobalBinding(t, cl, project, globalViewerBindingName)
			}
			manual := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "manual-curator", Namespace: "global-one"}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: services.DataRegistryAdminClusterRoleName}}
			mustGlobalWrite(t, cl.Create(ctx, manual))
			switch scenario {
			case "disabled":
				cm.Data[capabilities.KeyDataRegistryEnabled] = "false"
			case "invalid-config":
				cm.Data[capabilities.KeyDataRegistryEnabled] = "invalid"
			case "wrong-namespace":
				cm.Data[capabilities.KeyDataRegistryNamespace] = "another-backend"
			case "unlabeled-backend":
				ns.Labels = nil
			case "disabled-annotation":
				store.Annotations = nil
			}
			mustGlobalWrite(t, cl.Update(ctx, cm))
			mustGlobalWrite(t, cl.Update(ctx, &ns))
			mustGlobalWrite(t, cl.Update(ctx, &store))
			switch scenario {
			case "missing-config":
				mustGlobalWrite(t, cl.Delete(ctx, cm))
			case "terminating-namespace":
				mustGlobalWrite(t, cl.Delete(ctx, &ns))
			case "deleted-registry", "terminating-registry":
				mustGlobalWrite(t, cl.Delete(ctx, &store))
			}
			err := reconcileGlobalRegistry(t, r)
			wantError := scenario == "missing-config" || scenario == "invalid-config"
			if (err != nil) != wantError {
				t.Fatalf("reconcile error = %v, wantError %v", err, wantError)
			}
			assertGlobalResourcesAbsent(t, cl, "global-one")
			assertGlobalResourcesAbsent(t, cl, "global-two")
			mustGlobalWrite(t, cl.Get(ctx, client.ObjectKeyFromObject(manual), &rbacv1.RoleBinding{}))
			if scenario == "disabled" || scenario == "invalid-config" || scenario == "wrong-namespace" || scenario == "unlabeled-backend" || scenario == "disabled-annotation" {
				cm.Data[capabilities.KeyDataRegistryEnabled] = "true"
				cm.Data[capabilities.KeyDataRegistryNamespace] = capabilities.DefaultDataRegistryNamespace
				ns.Labels = map[string]string{services.DataRegistryPlatformNamespaceLabel: "true"}
				store.Annotations = map[string]string{services.DataRegistryAnnotation: "true"}
				mustGlobalWrite(t, cl.Update(ctx, cm))
				mustGlobalWrite(t, cl.Update(ctx, &ns))
				mustGlobalWrite(t, cl.Update(ctx, &store))
				mustGlobalWrite(t, reconcileGlobalRegistry(t, r))
				getGlobalBinding(t, cl, "global-one", globalAdminBindingName)
				getGlobalBinding(t, cl, "global-two", globalAdminBindingName)
			}
		})
	}
}

func TestGlobalRegistryAuthFailureMatrix(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		value       any
		remove      bool
	}{
		{name: "missing allowedGroups", field: "allowedGroups", remove: true},
		{name: "malformed allowedGroups", field: "allowedGroups", value: "analysts"},
		{name: "empty allowed group", field: "allowedGroups", value: []any{""}},
		{name: "missing adminGroups", field: "adminGroups", remove: true},
		{name: "empty adminGroups", field: "adminGroups", value: []any{}},
		{name: "malformed adminGroups", field: "adminGroups", value: []any{int64(123)}},
		{name: "unsafe admin group", field: "adminGroups", value: []any{"system:authenticated"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, cl := newGlobalRegistryTestReconciler(t, labeledGlobalNamespace("global-one"), labeledGlobalNamespace("global-two"))
			mustGlobalWrite(t, reconcileGlobalRegistry(t, r))
			auth := &unstructured.Unstructured{}
			auth.SetGroupVersionKind(globalAuthGVK)
			mustGlobalWrite(t, cl.Get(context.Background(), types.NamespacedName{Name: "auth"}, auth))
			if tc.remove {
				unstructured.RemoveNestedField(auth.Object, "spec", tc.field)
			} else {
				mustGlobalWrite(t, unstructured.SetNestedField(auth.Object, tc.value, "spec", tc.field))
			}
			mustGlobalWrite(t, cl.Update(context.Background(), auth))
			if err := reconcileGlobalRegistry(t, r); err == nil {
				t.Fatal("invalid Auth should be reported")
			}
			assertGlobalResourcesAbsent(t, cl, "global-one")
			assertGlobalResourcesAbsent(t, cl, "global-two")
		})
	}
}

type globalRegistryForbiddenAuthReader struct{ client.Reader }

func (r globalRegistryForbiddenAuthReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*unstructured.Unstructured); ok {
		return apierrors.NewForbidden(schema.GroupResource{Group: globalAuthGVK.Group, Resource: "auths"}, key.Name, nil)
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

func TestGlobalRegistryAuthReadFailureRevokesExistingGrants(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, labeledGlobalNamespace("global-one"), labeledGlobalNamespace("global-two"))
	mustGlobalWrite(t, reconcileGlobalRegistry(t, r))
	r.APIReader = globalRegistryForbiddenAuthReader{Reader: cl}
	if err := reconcileGlobalRegistry(t, r); !apierrors.IsForbidden(err) {
		t.Fatalf("want Auth Forbidden error, got %v", err)
	}
	assertGlobalResourcesAbsent(t, cl, "global-one")
	assertGlobalResourcesAbsent(t, cl, "global-two")
	r.APIReader = cl
	mustGlobalWrite(t, reconcileGlobalRegistry(t, r))
	getGlobalBinding(t, cl, "global-one", globalViewerBindingName)
	getGlobalBinding(t, cl, "global-two", globalViewerBindingName)
}

func TestGlobalRegistryBackendNamespaceWatch(t *testing.T) {
	old := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: capabilities.DefaultDataRegistryNamespace, Labels: map[string]string{services.DataRegistryPlatformNamespaceLabel: "true"}}}
	current := old.DeepCopy()
	current.Labels = nil
	if !globalNamespacePredicate().Update(event.UpdateEvent{ObjectOld: old, ObjectNew: current}) {
		t.Fatal("removing backend designation must trigger revocation")
	}
}
