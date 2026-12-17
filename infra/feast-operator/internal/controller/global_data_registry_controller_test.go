/*
Copyright 2024 Feast Community.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"

	feastdevv1 "github.com/feast-dev/feast/infra/feast-operator/api/v1"
	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/capabilities"
	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/services"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/event"
)

const (
	testBackendNamespace   = capabilities.DefaultDataRegistryNamespace
	testDashboardNamespace = "dashboard-system"
)

type capabilitiesReadErrorReader struct {
	client.Reader
	err error
}

func (r capabilitiesReadErrorReader) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if key.Namespace == "operator-system" && key.Name == capabilities.ConfigMapName {
		return r.err
	}
	return r.Reader.Get(ctx, key, obj, opts...)
}

type deleteErrorClient struct {
	client.Client
	namespace string
	name      string
	err       error
}

func (c deleteErrorClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	if obj.GetNamespace() == c.namespace && obj.GetName() == c.name {
		return c.err
	}
	return c.Client.Delete(ctx, obj, opts...)
}

func newGlobalRegistryTestReconciler(t *testing.T, projectNames ...string) (*GlobalDataRegistryReconciler, client.Client) {
	t.Helper()
	t.Setenv("POD_NAMESPACE", "operator-system")
	t.Setenv("FEAST_PLATFORM_CAPABILITIES_REQUIRED", "true")
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, rbacv1.AddToScheme, feastdevv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	scheme.AddKnownTypeWithName(globalAuthGVK, &unstructured.Unstructured{})

	objects := make([]client.Object, 0, 6+len(projectNames))
	objects = append(objects,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testBackendNamespace, Labels: map[string]string{
			services.DataRegistryPlatformNamespaceLabel: "true",
		}}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: capabilities.ConfigMapName, Namespace: "operator-system"}, Data: map[string]string{
			capabilities.KeyFeatureStoreEnabled:   "true",
			capabilities.KeyDataRegistryEnabled:   "true",
			capabilities.KeyDataRegistryNamespace: testBackendNamespace,
			capabilities.KeyDashboardNamespace:    testDashboardNamespace,
		}},
		&feastdevv1.FeatureStore{
			ObjectMeta: metav1.ObjectMeta{Name: services.DataRegistryCRName, Namespace: testBackendNamespace, UID: types.UID("backend-store-uid"),
				Annotations: map[string]string{services.DataRegistryAnnotation: "true"}},
			Status: feastdevv1.FeatureStoreStatus{Conditions: []metav1.Condition{
				{Type: feastdevv1.ReadyType, Status: metav1.ConditionTrue, Reason: "Ready", Message: "ready", LastTransitionTime: metav1.Now()},
				{Type: feastdevv1.RegistryReadyType, Status: metav1.ConditionTrue, Reason: "Ready", Message: "registry ready", LastTransitionTime: metav1.Now()},
			}},
		},
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
			Name: globalSelectionConfigMapName, Namespace: testBackendNamespace, UID: types.UID("selection-uid"),
			Labels: map[string]string{"app.kubernetes.io/managed-by": "feast-operator"},
		}, Data: map[string]string{globalSelectionDataKey: "{\"schemaVersion\":1,\"projects\":[]}"}},
	)
	for i, name := range projectNames {
		objects = append(objects, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
			Name: name, UID: types.UID("project-uid-" + name),
		}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}})
		_ = i
	}
	auth := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": globalAuthGVK.GroupVersion().String(),
		"kind":       "Auth",
		"metadata":   map[string]any{"name": "auth"},
		"spec": map[string]any{
			"allowedGroups": []any{"analysts", "shared", "analysts"},
			"adminGroups":   []any{"admins", "shared"},
		},
	}}
	objects = append(objects, auth)
	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&feastdevv1.FeatureStore{}, &corev1.Namespace{}).
		WithObjects(objects...).Build()
	reconciler := &GlobalDataRegistryReconciler{
		Client: cl, APIReader: cl, Scheme: scheme,
	}
	return reconciler, cl
}

func reconcileGlobalRegistry(t *testing.T, r *GlobalDataRegistryReconciler) error {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{})
	return err
}

func setGlobalSelection(t *testing.T, cl client.Client, raw string) *corev1.ConfigMap {
	t.Helper()
	ctx := context.Background()
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: testBackendNamespace, Name: globalSelectionConfigMapName}
	if err := cl.Get(ctx, key, cm); err != nil {
		t.Fatal(err)
	}
	cm.Data[globalSelectionDataKey] = raw
	if err := cl.Update(ctx, cm); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(ctx, key, cm); err != nil {
		t.Fatal(err)
	}
	return cm
}

func getGlobalBinding(t *testing.T, cl client.Client, namespace, name string) *rbacv1.RoleBinding {
	t.Helper()
	binding := &rbacv1.RoleBinding{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, binding); err != nil {
		t.Fatal(err)
	}
	return binding
}

func expectFeatureStoreControllerReference(t *testing.T, obj metav1.Object) {
	t.Helper()
	refs := obj.GetOwnerReferences()
	if len(refs) != 1 {
		t.Fatalf("owner references = %#v, want exactly one FeatureStore controller reference", refs)
	}
	ref := refs[0]
	if ref.APIVersion != "feast.dev/v1" || ref.Kind != "FeatureStore" ||
		ref.Name != services.DataRegistryCRName || ref.UID != types.UID("backend-store-uid") ||
		ref.Controller == nil || !*ref.Controller {
		t.Fatalf("owner reference = %#v, want controller reference to the Data Registry FeatureStore", ref)
	}
}

func testFeatureStoreControllerReference() []metav1.OwnerReference {
	controller := true
	return []metav1.OwnerReference{{
		APIVersion: feastdevv1.GroupVersion.String(),
		Kind:       "FeatureStore",
		Name:       services.DataRegistryCRName,
		UID:        types.UID("previous-store-uid"),
		Controller: &controller,
	}}
}

func subjectNames(subjects []rbacv1.Subject) []string {
	names := make([]string, 0, len(subjects))
	for _, subject := range subjects {
		names = append(names, subject.Name)
	}
	return names
}

func expectGlobalBindingMissing(t *testing.T, cl client.Client, namespace, name string) {
	t.Helper()
	err := cl.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, &rbacv1.RoleBinding{})
	if !apierrors.IsNotFound(err) {
		t.Fatalf("expected RoleBinding %s/%s to be absent, got %v", namespace, name, err)
	}
}

func readGlobalCondition(t *testing.T, cl client.Client) metav1.Condition {
	t.Helper()
	store := &feastdevv1.FeatureStore{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: testBackendNamespace, Name: services.DataRegistryCRName}, store); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(store.Status.Conditions, globalRegistryConditionType)
	if condition == nil {
		t.Fatal("GlobalDataRegistry condition is missing")
	}
	return *condition
}

func setTestAuthGroups(t *testing.T, cl client.Client, allowed, admins []string) {
	t.Helper()
	auth := &unstructured.Unstructured{}
	auth.SetGroupVersionKind(globalAuthGVK)
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "auth"}, auth); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedStringSlice(auth.Object, allowed, "spec", "allowedGroups"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedStringSlice(auth.Object, admins, "spec", "adminGroups"); err != nil {
		t.Fatal(err)
	}
	if err := cl.Update(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
}

func TestParseGlobalRegistrySelection(t *testing.T) {
	tests := []struct {
		name, raw, reason string
		count             int
	}{
		{name: "empty", raw: "{\"schemaVersion\":1,\"projects\":[]}", count: 0},
		{name: "one", raw: "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"shared-data\"}]}", count: 1},
		{name: "malformed JSON", raw: "{", reason: "InvalidSelection"},
		{name: "duplicate JSON field", raw: "{\"schemaVersion\":1,\"schemaVersion\":1,\"projects\":[]}", reason: "InvalidSelection"},
		{name: "unknown top-level field", raw: "{\"schemaVersion\":1,\"projects\":[],\"revision\":2}", reason: "InvalidSelection"},
		{name: "unknown project field", raw: "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"shared-data\",\"uid\":\"x\"}]}", reason: "InvalidSelection"},
		{name: "unsupported schema", raw: "{\"schemaVersion\":2,\"projects\":[]}", reason: "UnsupportedSchemaVersion"},
		{name: "missing projects", raw: "{\"schemaVersion\":1}", reason: "InvalidSelection"},
		{name: "null projects", raw: "{\"schemaVersion\":1,\"projects\":null}", reason: "InvalidSelection"},
		{name: "multiple projects", raw: "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"one\"},{\"namespace\":\"two\"}]}", reason: "TooManyProjects"},
		{name: "duplicate project", raw: "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"one\"},{\"namespace\":\"one\"}]}", reason: "DuplicateProject"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			selection, err := parseGlobalRegistrySelection(test.raw)
			if test.reason != "" {
				var typed *globalRegistryConditionError
				if !errors.As(err, &typed) || typed.reason != test.reason {
					t.Fatalf("parse error = %v, want reason %s", err, test.reason)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(selection.Projects) != test.count {
				t.Fatalf("project count = %d, want %d", len(selection.Projects), test.count)
			}
		})
	}
}

func TestValidateGlobalRegistrySelection(t *testing.T) {
	for _, test := range []struct {
		name, namespace, dashboard, wantReason string
	}{
		{name: "valid", namespace: "shared-data", dashboard: testDashboardNamespace},
		{name: "invalid namespace", namespace: "Bad_Name", dashboard: testDashboardNamespace, wantReason: "IneligibleProject"},
		{name: "reserved default", namespace: "default", dashboard: testDashboardNamespace, wantReason: "IneligibleProject"},
		{name: "reserved kube prefix", namespace: "kube-tenant", dashboard: testDashboardNamespace, wantReason: "IneligibleProject"},
		{name: "reserved openshift prefix", namespace: "openshift-tenant", dashboard: testDashboardNamespace, wantReason: "IneligibleProject"},
		{name: "dashboard unavailable", namespace: "shared-data", wantReason: "ConfigurationUnavailable"},
		{name: "dashboard namespace", namespace: testDashboardNamespace, dashboard: testDashboardNamespace, wantReason: "IneligibleProject"},
	} {
		t.Run(test.name, func(t *testing.T) {
			selection := &globalRegistrySelection{SchemaVersion: 1, Projects: []globalRegistryProject{{Namespace: test.namespace}}}
			err := validateGlobalRegistrySelection(selection, test.dashboard)
			if test.wantReason == "" && err != nil {
				t.Fatal(err)
			}
			if test.wantReason != "" {
				var typed *globalRegistryConditionError
				if !errors.As(err, &typed) || typed.reason != test.wantReason {
					t.Fatalf("validation error = %v, want reason %s", err, test.wantReason)
				}
			}
		})
	}
}

func TestGlobalRegistryUnsetIgnoresLabelsAndPreservesFeatureStoreConditions(t *testing.T) {
	project := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name: "legacy-project", Labels: map[string]string{GlobalDataRegistryNamespaceLabel: "true"},
	}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}}
	r, cl := newGlobalRegistryTestReconciler(t, project.Name)
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	expectGlobalBindingMissing(t, cl, project.Name, globalViewerBindingName)
	expectGlobalBindingMissing(t, cl, project.Name, globalAdminBindingName)
	store := &feastdevv1.FeatureStore{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: testBackendNamespace, Name: services.DataRegistryCRName}, store); err != nil {
		t.Fatal(err)
	}
	if !apimeta.IsStatusConditionTrue(store.Status.Conditions, feastdevv1.ReadyType) ||
		!apimeta.IsStatusConditionTrue(store.Status.Conditions, feastdevv1.RegistryReadyType) {
		t.Fatalf("unrelated FeatureStore conditions were changed: %#v", store.Status.Conditions)
	}
	if got := readGlobalCondition(t, cl); got.Reason != "Unset" || got.Status != metav1.ConditionTrue {
		t.Fatalf("unexpected GlobalDataRegistry condition: %#v", got)
	}
}

func TestGlobalRegistrySelectedProjectGrantsAndSelectionEditorRBAC(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "shared-data")
	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"shared-data\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	viewer := getGlobalBinding(t, cl, "shared-data", globalViewerBindingName)
	admin := getGlobalBinding(t, cl, "shared-data", globalAdminBindingName)
	if got := subjectNames(viewer.Subjects); !reflect.DeepEqual(got, []string{"admins", "analysts", "shared"}) {
		t.Fatalf("reader groups = %v", got)
	}
	if got := []string{admin.Subjects[0].Name, admin.Subjects[1].Name}; !reflect.DeepEqual(got, []string{"admins", "shared"}) {
		t.Fatalf("writer groups = %v", got)
	}
	expectGlobalBindingMissing(t, cl, "shared-data", "data-registry-global-discovery")
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "shared-data", Name: "data-registry-project-discovery"}, &rbacv1.Role{}); !apierrors.IsNotFound(err) {
		t.Fatalf("legacy discovery Role remains: %v", err)
	}

	role := &rbacv1.Role{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: testBackendNamespace, Name: globalSelectionAdminRoleName}, role); err != nil {
		t.Fatal(err)
	}
	expectFeatureStoreControllerReference(t, role)
	if len(role.Rules) != 1 || !reflect.DeepEqual(role.Rules[0].APIGroups, []string{""}) ||
		!reflect.DeepEqual(role.Rules[0].Resources, []string{"configmaps"}) ||
		!reflect.DeepEqual(role.Rules[0].ResourceNames, []string{globalSelectionConfigMapName}) ||
		!reflect.DeepEqual(role.Rules[0].Verbs, []string{"get", "update", "patch"}) {
		t.Fatalf("selection Role is broader than required: %#v", role.Rules)
	}
	binding := getGlobalBinding(t, cl, testBackendNamespace, globalSelectionAdminBindingName)
	expectFeatureStoreControllerReference(t, binding)
	if len(binding.Subjects) != 2 || binding.Subjects[0].Name != "admins" || binding.Subjects[1].Name != "shared" {
		t.Fatalf("selection editors are not Auth.adminGroups: %#v", binding.Subjects)
	}
	condition := readGlobalCondition(t, cl)
	if condition.Status != metav1.ConditionTrue || condition.Reason != "Ready" {
		t.Fatalf("unexpected GlobalDataRegistry condition: %#v", condition)
	}
}

func TestGlobalRegistryAdoptsExistingSelectionEditorRBAC(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t)
	role := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{Name: globalSelectionAdminRoleName, Namespace: testBackendNamespace, Labels: globalRegistryLabels()},
		Rules:      []rbacv1.PolicyRule{{Verbs: []string{"get"}}},
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: globalSelectionAdminBindingName, Namespace: testBackendNamespace, Labels: globalRegistryLabels()},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: globalSelectionAdminRoleName},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "stale-user"}},
	}
	if err := cl.Create(context.Background(), role); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(context.Background(), binding); err != nil {
		t.Fatal(err)
	}

	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	updatedRole := &rbacv1.Role{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: testBackendNamespace, Name: globalSelectionAdminRoleName}, updatedRole); err != nil {
		t.Fatal(err)
	}
	expectFeatureStoreControllerReference(t, updatedRole)
	if len(updatedRole.Rules) != 1 || !reflect.DeepEqual(updatedRole.Rules[0].ResourceNames, []string{globalSelectionConfigMapName}) {
		t.Fatalf("existing selection Role rules were not reconciled: %#v", updatedRole.Rules)
	}
	updatedBinding := getGlobalBinding(t, cl, testBackendNamespace, globalSelectionAdminBindingName)
	expectFeatureStoreControllerReference(t, updatedBinding)
	if !reflect.DeepEqual(subjectNames(updatedBinding.Subjects), []string{"admins", "shared"}) {
		t.Fatalf("existing selection RoleBinding subjects were not reconciled: %#v", updatedBinding.Subjects)
	}
}

func TestGlobalRegistrySelectionEditorCleanupPreservesManualRBACInBackendNamespace(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t)
	ctx := context.Background()
	manualSubjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "manual-user"}}
	manualRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminRoleName, Namespace: testBackendNamespace,
		Labels: globalRegistryLabels(),
	}, Rules: []rbacv1.PolicyRule{{Verbs: []string{"update"}, Resources: []string{"configmaps"}}}}
	manualBinding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminBindingName, Namespace: testBackendNamespace,
		Labels: globalRegistryLabels(),
	}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: globalSelectionAdminRoleName},
		Subjects: manualSubjects}
	for _, obj := range []client.Object{manualRole, manualBinding} {
		if err := cl.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	selection := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionConfigMapName, Namespace: testBackendNamespace,
	}}
	if err := cl.Delete(ctx, selection); err != nil {
		t.Fatal(err)
	}

	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	retainedRole := &rbacv1.Role{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: testBackendNamespace, Name: globalSelectionAdminRoleName}, retainedRole); err != nil {
		t.Fatalf("manually-created selection Role was deleted: %v", err)
	}
	if !reflect.DeepEqual(retainedRole.Rules, manualRole.Rules) {
		t.Fatalf("manual Role rules changed: got %#v, want %#v", retainedRole.Rules, manualRole.Rules)
	}
	retainedBinding := &rbacv1.RoleBinding{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: testBackendNamespace, Name: globalSelectionAdminBindingName}, retainedBinding); err != nil {
		t.Fatalf("manually-created selection RoleBinding was deleted: %v", err)
	}
	if !reflect.DeepEqual(retainedBinding.Subjects, manualSubjects) {
		t.Fatalf("manual RoleBinding subjects changed: got %#v, want %#v", retainedBinding.Subjects, manualSubjects)
	}
}

func TestGlobalRegistryBackendNamespaceChangeCleansStaleSelectionEditorRBAC(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t)
	ctx := context.Background()
	newNamespace := "new-data-registry"
	manualNamespace := "manual-editor-access"
	staleRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminRoleName, Namespace: testBackendNamespace,
		Labels: globalRegistryLabels(), OwnerReferences: testFeatureStoreControllerReference(),
	}}
	staleBinding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminBindingName, Namespace: testBackendNamespace,
		Labels: globalRegistryLabels(), OwnerReferences: testFeatureStoreControllerReference(),
	}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: globalSelectionAdminRoleName},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "removed-admins"}}}
	manualSubjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, Name: "manual-user"}}
	manualRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminRoleName, Namespace: manualNamespace, Labels: globalRegistryLabels(),
	}, Rules: []rbacv1.PolicyRule{{Verbs: []string{"get"}, Resources: []string{"configmaps"}}}}
	manualBinding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminBindingName, Namespace: manualNamespace, Labels: globalRegistryLabels(),
	}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: globalSelectionAdminRoleName},
		Subjects: manualSubjects}
	for _, obj := range []client.Object{staleRole, staleBinding, manualRole, manualBinding} {
		if err := cl.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}

	newStore := &feastdevv1.FeatureStore{
		ObjectMeta: metav1.ObjectMeta{Name: services.DataRegistryCRName, Namespace: newNamespace, UID: types.UID("new-backend-store-uid"),
			Annotations: map[string]string{services.DataRegistryAnnotation: "true"}},
	}
	newSelection := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionConfigMapName, Namespace: newNamespace,
	}, Data: map[string]string{globalSelectionDataKey: `{"schemaVersion":1,"projects":[]}`}}
	newBackend := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: newNamespace, Labels: map[string]string{
		services.DataRegistryPlatformNamespaceLabel: "true",
	}}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}}
	for _, obj := range []client.Object{newBackend, newStore, newSelection} {
		if err := cl.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	capabilitiesCM := &corev1.ConfigMap{}
	capabilitiesKey := types.NamespacedName{Namespace: "operator-system", Name: capabilities.ConfigMapName}
	if err := cl.Get(ctx, capabilitiesKey, capabilitiesCM); err != nil {
		t.Fatal(err)
	}
	capabilitiesCM.Data[capabilities.KeyDataRegistryNamespace] = newNamespace
	if err := cl.Update(ctx, capabilitiesCM); err != nil {
		t.Fatal(err)
	}

	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []client.Object{
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: globalSelectionAdminRoleName, Namespace: testBackendNamespace}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: globalSelectionAdminBindingName, Namespace: testBackendNamespace}},
	} {
		if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Fatalf("stale selection editor resource %s remains: %v", client.ObjectKeyFromObject(obj), err)
		}
	}
	newRole := &rbacv1.Role{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: newNamespace, Name: globalSelectionAdminRoleName}, newRole); err != nil {
		t.Fatalf("active namespace selection Role is missing: %v", err)
	}
	newBinding := &rbacv1.RoleBinding{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: newNamespace, Name: globalSelectionAdminBindingName}, newBinding); err != nil {
		t.Fatalf("active namespace selection RoleBinding is missing: %v", err)
	}
	if !reflect.DeepEqual(subjectNames(newBinding.Subjects), []string{"admins", "shared"}) {
		t.Fatalf("active namespace editor groups = %v, want current admin groups", subjectNames(newBinding.Subjects))
	}
	for _, obj := range []client.Object{
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: globalSelectionAdminRoleName, Namespace: manualNamespace}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: globalSelectionAdminBindingName, Namespace: manualNamespace}},
	} {
		if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			t.Fatalf("manually-created selection editor resource was deleted: %v", err)
		}
	}
	retainedManualBinding := &rbacv1.RoleBinding{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: manualNamespace, Name: globalSelectionAdminBindingName}, retainedManualBinding); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(retainedManualBinding.Subjects, manualSubjects) {
		t.Fatalf("manual RoleBinding subjects changed: got %#v, want %#v", retainedManualBinding.Subjects, manualSubjects)
	}
}

func TestGlobalRegistryStaleEditorCleanupErrorStillReconcilesCurrentAuth(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "shared-data")
	ctx := context.Background()
	setGlobalSelection(t, cl, `{"schemaVersion":1,"projects":[{"namespace":"shared-data"}]}`)
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	newNamespace := "new-data-registry"
	newStore := &feastdevv1.FeatureStore{
		ObjectMeta: metav1.ObjectMeta{Name: services.DataRegistryCRName, Namespace: newNamespace, UID: types.UID("new-backend-store-uid"),
			Annotations: map[string]string{services.DataRegistryAnnotation: "true"}},
	}
	newSelection := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionConfigMapName, Namespace: newNamespace,
	}, Data: map[string]string{globalSelectionDataKey: `{"schemaVersion":1,"projects":[{"namespace":"shared-data"}]}`}}
	newBackend := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: newNamespace, Labels: map[string]string{
		services.DataRegistryPlatformNamespaceLabel: "true",
	}}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}}
	for _, obj := range []client.Object{newBackend, newStore, newSelection} {
		if err := cl.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}
	capabilitiesCM := &corev1.ConfigMap{}
	capabilitiesKey := types.NamespacedName{Namespace: "operator-system", Name: capabilities.ConfigMapName}
	if err := cl.Get(ctx, capabilitiesKey, capabilitiesCM); err != nil {
		t.Fatal(err)
	}
	capabilitiesCM.Data[capabilities.KeyDataRegistryNamespace] = newNamespace
	if err := cl.Update(ctx, capabilitiesCM); err != nil {
		t.Fatal(err)
	}
	setTestAuthGroups(t, cl, []string{"new-viewers"}, []string{"new-admins"})
	cleanupErr := errors.New("delete stale selection editor Role failed")
	r.Client = deleteErrorClient{Client: cl, namespace: testBackendNamespace, name: globalSelectionAdminRoleName, err: cleanupErr}

	if err := reconcileGlobalRegistry(t, r); !errors.Is(err, cleanupErr) {
		t.Fatalf("reconcile error = %v, want stale editor cleanup error", err)
	}
	viewer := getGlobalBinding(t, cl, "shared-data", globalViewerBindingName)
	if got, want := subjectNames(viewer.Subjects), []string{"new-admins", "new-viewers"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("viewer groups = %v, want current Auth groups %v", got, want)
	}
	admin := getGlobalBinding(t, cl, "shared-data", globalAdminBindingName)
	if got, want := subjectNames(admin.Subjects), []string{"new-admins"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("admin groups = %v, want current Auth admin groups %v", got, want)
	}
	newEditor := getGlobalBinding(t, cl, newNamespace, globalSelectionAdminBindingName)
	if got, want := subjectNames(newEditor.Subjects), []string{"new-admins"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("active namespace editor groups = %v, want current Auth admin groups %v", got, want)
	}
	staleRole := &rbacv1.Role{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: testBackendNamespace, Name: globalSelectionAdminRoleName}, staleRole); err != nil {
		t.Fatalf("injected Role deletion failure did not preserve stale Role: %v", err)
	}
	newStoreStatus := &feastdevv1.FeatureStore{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: newNamespace, Name: services.DataRegistryCRName}, newStoreStatus); err != nil {
		t.Fatal(err)
	}
	condition := apimeta.FindStatusCondition(newStoreStatus.Status.Conditions, globalRegistryConditionType)
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "GrantCleanupFailed" {
		t.Fatalf("cleanup failure condition = %#v, want False/GrantCleanupFailed", condition)
	}
}

func TestGlobalRegistryCapabilitiesReadErrorCleansOwnedSelectionEditorAndPreservesManualRBAC(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t)
	ctx := context.Background()
	previousNamespace := "previous-data-registry"
	manualNamespace := "manual-access"

	ownedRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminRoleName, Namespace: previousNamespace,
		Labels: globalRegistryLabels(), OwnerReferences: testFeatureStoreControllerReference(),
	}}
	ownedBinding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminBindingName, Namespace: previousNamespace,
		Labels: globalRegistryLabels(), OwnerReferences: testFeatureStoreControllerReference(),
	}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: globalSelectionAdminRoleName},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "manually-added-group"}}}
	manualRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminRoleName, Namespace: manualNamespace,
		Labels: globalRegistryLabels(),
	}, Rules: []rbacv1.PolicyRule{{Verbs: []string{"get"}, Resources: []string{"configmaps"}}}}
	manualBinding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminBindingName, Namespace: manualNamespace, Labels: globalRegistryLabels(),
	},
		RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: globalSelectionAdminRoleName},
		Subjects: []rbacv1.Subject{
			{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "manual-admins"},
			{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: "manual-user"},
		}}
	manualCatalogRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "data-registry-project-discovery", Namespace: manualNamespace}}
	manualCatalogBinding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: globalViewerBindingName, Namespace: manualNamespace},
		RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: services.DataRegistryViewerClusterRoleName},
		Subjects: []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: "manual-viewers"}}}
	for _, obj := range []client.Object{ownedRole, ownedBinding, manualRole, manualBinding, manualCatalogRole, manualCatalogBinding} {
		if err := cl.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}

	capabilitiesErr := errors.New("capabilities ConfigMap is unavailable")
	r.APIReader = capabilitiesReadErrorReader{Reader: cl, err: capabilitiesErr}
	if err := reconcileGlobalRegistry(t, r); !errors.Is(err, capabilitiesErr) {
		t.Fatalf("reconcile error = %v, want capabilities read error", err)
	}
	key := types.NamespacedName{Namespace: previousNamespace, Name: globalSelectionAdminBindingName}
	if err := cl.Get(ctx, key, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
		t.Fatalf("managed selection RoleBinding %s remains: %v", key, err)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: previousNamespace, Name: globalSelectionAdminRoleName}, &rbacv1.Role{}); !apierrors.IsNotFound(err) {
		t.Fatalf("managed selection Role remains: %v", err)
	}
	retainedRole := &rbacv1.Role{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: manualNamespace, Name: globalSelectionAdminRoleName}, retainedRole); err != nil {
		t.Fatalf("manually-created same-named Role was deleted: %v", err)
	}
	retainedBinding := &rbacv1.RoleBinding{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: manualNamespace, Name: globalSelectionAdminBindingName}, retainedBinding); err != nil {
		t.Fatalf("manually-created same-named RoleBinding was deleted: %v", err)
	}
	if !reflect.DeepEqual(retainedBinding.Subjects, manualBinding.Subjects) {
		t.Fatalf("manual RoleBinding subjects changed: got %#v, want %#v", retainedBinding.Subjects, manualBinding.Subjects)
	}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: manualNamespace, Name: manualCatalogRole.Name}, &rbacv1.Role{}); err != nil {
		t.Fatalf("manually-created catalog Role was deleted: %v", err)
	}
	retainedCatalogBinding := &rbacv1.RoleBinding{}
	if err := cl.Get(ctx, types.NamespacedName{Namespace: manualNamespace, Name: manualCatalogBinding.Name}, retainedCatalogBinding); err != nil {
		t.Fatalf("manually-created catalog RoleBinding was deleted: %v", err)
	}
	if !reflect.DeepEqual(retainedCatalogBinding.Subjects, manualCatalogBinding.Subjects) {
		t.Fatalf("manual catalog RoleBinding subjects changed: got %#v, want %#v", retainedCatalogBinding.Subjects, manualCatalogBinding.Subjects)
	}
}

func TestGlobalRegistryCapabilitiesReadErrorReturnsSelectionEditorCleanupErrors(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t)
	ctx := context.Background()
	previousNamespace := "previous-data-registry"
	ownedRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminRoleName, Namespace: previousNamespace,
		Labels: globalRegistryLabels(), OwnerReferences: testFeatureStoreControllerReference(),
	}}
	ownedBinding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{
		Name: globalSelectionAdminBindingName, Namespace: previousNamespace,
		Labels: globalRegistryLabels(), OwnerReferences: testFeatureStoreControllerReference(),
	}, RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: globalSelectionAdminRoleName}}
	for _, obj := range []client.Object{ownedRole, ownedBinding} {
		if err := cl.Create(ctx, obj); err != nil {
			t.Fatal(err)
		}
	}

	capabilitiesErr := errors.New("capabilities ConfigMap is unavailable")
	cleanupErr := errors.New("delete selection editor binding failed")
	r.APIReader = capabilitiesReadErrorReader{Reader: cl, err: capabilitiesErr}
	r.Client = deleteErrorClient{Client: cl, namespace: previousNamespace, name: globalSelectionAdminBindingName, err: cleanupErr}
	if err := reconcileGlobalRegistry(t, r); !errors.Is(err, capabilitiesErr) || !errors.Is(err, cleanupErr) {
		t.Fatalf("reconcile error = %v, want capabilities and cleanup errors", err)
	}
}

func TestGlobalRegistrySelectionEditorRoleRefMismatchDoesNotReportReady(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "shared-data")
	setGlobalSelection(t, cl, `{"schemaVersion":1,"projects":[{"namespace":"shared-data"}]}`)
	wrong := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: globalSelectionAdminBindingName, Namespace: testBackendNamespace, Labels: globalRegistryLabels()},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "wrong-role"},
	}
	if err := cl.Create(context.Background(), wrong); err != nil {
		t.Fatal(err)
	}
	if err := reconcileGlobalRegistry(t, r); err == nil {
		t.Fatal("expected RoleRef replacement to request another reconciliation")
	}
	condition := readGlobalCondition(t, cl)
	if condition.Status == metav1.ConditionTrue || condition.Reason == "Ready" {
		t.Fatalf("RoleRef mismatch was reported Ready: %#v", condition)
	}
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	binding := getGlobalBinding(t, cl, testBackendNamespace, globalSelectionAdminBindingName)
	if binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != globalSelectionAdminRoleName {
		t.Fatalf("selection RoleBinding RoleRef = %#v", binding.RoleRef)
	}
	if condition := readGlobalCondition(t, cl); condition.Status != metav1.ConditionTrue || condition.Reason != "Ready" {
		t.Fatalf("corrected RoleRef did not become Ready: %#v", condition)
	}
}

func TestGlobalRegistryCatalogRoleRefMismatchDoesNotReportReady(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "shared-data")
	setGlobalSelection(t, cl, `{"schemaVersion":1,"projects":[{"namespace":"shared-data"}]}`)
	wrong := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: globalViewerBindingName, Namespace: "shared-data", Labels: globalRegistryLabels()},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "wrong-role"},
	}
	if err := cl.Create(context.Background(), wrong); err != nil {
		t.Fatal(err)
	}
	if err := reconcileGlobalRegistry(t, r); err == nil {
		t.Fatal("expected RoleRef replacement to request another reconciliation")
	}
	condition := readGlobalCondition(t, cl)
	if condition.Status == metav1.ConditionTrue || condition.Reason == "Ready" {
		t.Fatalf("RoleRef mismatch was reported Ready: %#v", condition)
	}
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	binding := getGlobalBinding(t, cl, "shared-data", globalViewerBindingName)
	if binding.RoleRef.Kind != "ClusterRole" || binding.RoleRef.Name != services.DataRegistryViewerClusterRoleName {
		t.Fatalf("catalog RoleBinding RoleRef = %#v", binding.RoleRef)
	}
	if condition := readGlobalCondition(t, cl); condition.Status != metav1.ConditionTrue || condition.Reason != "Ready" {
		t.Fatalf("corrected RoleRef did not become Ready: %#v", condition)
	}
}

func TestGlobalRegistryMovesOnlyTheSelectedCatalogGrant(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "project-a", "project-b")
	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"project-a\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"project-b\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	expectGlobalBindingMissing(t, cl, "project-a", globalViewerBindingName)
	expectGlobalBindingMissing(t, cl, "project-a", globalAdminBindingName)
	getGlobalBinding(t, cl, "project-b", globalViewerBindingName)
	getGlobalBinding(t, cl, "project-b", globalAdminBindingName)
}

func TestGlobalRegistrySelectionChangeDuringReconcileClearsStaleGrant(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "project-a", "project-b")
	selection := setGlobalSelection(t, cl, `{"schemaVersion":1,"projects":[{"namespace":"project-a"}]}`)
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	setGlobalSelection(t, cl, `{"schemaVersion":1,"projects":[{"namespace":"project-b"}]}`)
	err := r.updateConditionForSelection(context.Background(), testBackendNamespace, selection,
		metav1.ConditionTrue, "Ready", "stale project selection")
	if err == nil {
		t.Fatal("expected stale selection acknowledgment to request a retry")
	}
	expectGlobalBindingMissing(t, cl, "project-a", globalViewerBindingName)
	expectGlobalBindingMissing(t, cl, "project-a", globalAdminBindingName)
	if condition := readGlobalCondition(t, cl); condition.Reason != "SelectionChanged" {
		t.Fatalf("unexpected condition after selection race: %#v", condition)
	}
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	getGlobalBinding(t, cl, "project-b", globalViewerBindingName)
}

func TestGlobalRegistryRejectsInvalidDirectSelectionAndCleansOwnedGrants(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "project-a", "project-b")
	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"project-a\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"project-a\"},{\"namespace\":\"project-b\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	expectGlobalBindingMissing(t, cl, "project-a", globalViewerBindingName)
	expectGlobalBindingMissing(t, cl, "project-a", globalAdminBindingName)
	expectGlobalBindingMissing(t, cl, "project-b", globalViewerBindingName)
	condition := readGlobalCondition(t, cl)
	if condition.Reason != "TooManyProjects" || condition.Status != metav1.ConditionFalse {
		t.Fatalf("unexpected invalid-selection condition: %#v", condition)
	}
}

func TestGlobalRegistryReconcilesAuthGroups(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "shared-data")
	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"shared-data\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	setTestAuthGroups(t, cl, []string{"new-readers"}, []string{"new-admins"})
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	viewer := getGlobalBinding(t, cl, "shared-data", globalViewerBindingName)
	if len(viewer.Subjects) != 2 || viewer.Subjects[0].Name != "new-admins" || viewer.Subjects[1].Name != "new-readers" {
		t.Fatalf("reader groups did not follow Auth: %#v", viewer.Subjects)
	}
	admin := getGlobalBinding(t, cl, "shared-data", globalAdminBindingName)
	if len(admin.Subjects) != 1 || admin.Subjects[0].Name != "new-admins" {
		t.Fatalf("writer groups did not follow Auth: %#v", admin.Subjects)
	}
	editor := getGlobalBinding(t, cl, testBackendNamespace, globalSelectionAdminBindingName)
	if len(editor.Subjects) != 1 || editor.Subjects[0].Name != "new-admins" {
		t.Fatalf("selection editor groups did not follow Auth: %#v", editor.Subjects)
	}
}

func TestGlobalRegistryAuthUnavailableRemovesAllManagedAccess(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "shared-data")
	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"shared-data\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	auth := &unstructured.Unstructured{}
	auth.SetGroupVersionKind(globalAuthGVK)
	auth.SetName("auth")
	if err := cl.Delete(context.Background(), auth); err != nil {
		t.Fatal(err)
	}
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	expectGlobalBindingMissing(t, cl, "shared-data", globalViewerBindingName)
	expectGlobalBindingMissing(t, cl, "shared-data", globalAdminBindingName)
	expectGlobalBindingMissing(t, cl, testBackendNamespace, globalSelectionAdminBindingName)
	if condition := readGlobalCondition(t, cl); condition.Reason != "AuthUnavailable" {
		t.Fatalf("unexpected Auth failure condition: %#v", condition)
	}
}

func TestGlobalRegistryNamespaceReplacementRetainsSelection(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "shared-data")
	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"shared-data\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	old := &corev1.Namespace{}
	if err := cl.Get(context.Background(), types.NamespacedName{Name: "shared-data"}, old); err != nil {
		t.Fatal(err)
	}
	if err := cl.Delete(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	replacement := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shared-data", UID: types.UID("project-uid-replacement")},
		Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}}
	if err := cl.Create(context.Background(), replacement); err != nil {
		t.Fatal(err)
	}
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	getGlobalBinding(t, cl, "shared-data", globalViewerBindingName)
	if condition := readGlobalCondition(t, cl); condition.Reason != "Ready" || condition.Status != metav1.ConditionTrue {
		t.Fatalf("replacement Namespace did not retain selected project access: %#v", condition)
	}
}

func TestGlobalRegistryMissingSelectionFailsClosedWithoutRecreatingIt(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "shared-data")
	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"shared-data\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	selection := &corev1.ConfigMap{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: testBackendNamespace, Name: globalSelectionConfigMapName}, selection); err != nil {
		t.Fatal(err)
	}
	if err := cl.Delete(context.Background(), selection); err != nil {
		t.Fatal(err)
	}
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: testBackendNamespace, Name: globalSelectionConfigMapName}, &corev1.ConfigMap{}); !apierrors.IsNotFound(err) {
		t.Fatalf("runtime-deleted selection ConfigMap was recreated: %v", err)
	}
	expectGlobalBindingMissing(t, cl, "shared-data", globalViewerBindingName)
	if condition := readGlobalCondition(t, cl); condition.Reason != "SelectionConfigMapMissing" {
		t.Fatalf("unexpected missing-selection condition: %#v", condition)
	}
}

func TestGlobalRegistryCleansLegacyOwnedDiscoveryButPreservesManualBinding(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "legacy-a", "legacy-b")
	legacyRole := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: "data-registry-project-discovery", Namespace: "legacy-a", Labels: globalRegistryLabels()}}
	if err := cl.Create(context.Background(), legacyRole); err != nil {
		t.Fatal(err)
	}
	legacyBinding := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "data-registry-global-discovery", Namespace: "legacy-a", Labels: globalRegistryLabels()}}
	manual := &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: "manual-curator", Namespace: "legacy-b"}}
	if err := cl.Create(context.Background(), legacyBinding); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(context.Background(), manual); err != nil {
		t.Fatal(err)
	}
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "legacy-a", Name: "data-registry-project-discovery"}, &rbacv1.Role{}); !apierrors.IsNotFound(err) {
		t.Fatalf("legacy discovery Role was not removed: %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "legacy-a", Name: "data-registry-global-discovery"}, &rbacv1.RoleBinding{}); !apierrors.IsNotFound(err) {
		t.Fatalf("legacy discovery binding was not removed: %v", err)
	}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: "legacy-b", Name: "manual-curator"}, &rbacv1.RoleBinding{}); err != nil {
		t.Fatalf("manual RoleBinding was removed: %v", err)
	}
}

func TestGlobalRegistryRequiresAnExistingActiveNamespace(t *testing.T) {
	for _, test := range []struct {
		name     string
		project  string
		phase    corev1.NamespacePhase
		createNS bool
	}{
		{name: "missing namespace", project: "missing-project"},
		{name: "terminating namespace", project: "shared-data", phase: corev1.NamespaceTerminating, createNS: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var names []string
			if test.createNS {
				names = append(names, test.project)
			}
			r, cl := newGlobalRegistryTestReconciler(t, names...)
			if test.createNS {
				namespace := &corev1.Namespace{}
				if err := cl.Get(context.Background(), types.NamespacedName{Name: test.project}, namespace); err != nil {
					t.Fatal(err)
				}
				namespace.Status.Phase = test.phase
				if err := cl.Status().Update(context.Background(), namespace); err != nil {
					t.Fatal(err)
				}
			}
			setGlobalSelection(t, cl, fmt.Sprintf("{\"schemaVersion\":1,\"projects\":[{\"namespace\":%q}]}", test.project))
			if err := reconcileGlobalRegistry(t, r); err != nil {
				t.Fatal(err)
			}
			expectGlobalBindingMissing(t, cl, test.project, globalViewerBindingName)
			if condition := readGlobalCondition(t, cl); condition.Reason != "IneligibleProject" || condition.Status != metav1.ConditionFalse {
				t.Fatalf("unexpected invalid namespace condition: %#v", condition)
			}
		})
	}
}

func TestGlobalRegistryNamespacePredicateFiltersUnrelatedUpdates(t *testing.T) {
	pred := globalRegistryNamespacePredicate()
	active := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shared-data"}, Status: corev1.NamespaceStatus{Phase: corev1.NamespaceActive}}
	updated := active.DeepCopy()
	updated.ResourceVersion = "2"
	if pred.Update(event.UpdateEvent{ObjectOld: active, ObjectNew: updated}) {
		t.Fatal("metadata-only Namespace update should not enqueue the global registry")
	}
	terminating := active.DeepCopy()
	terminating.Status.Phase = corev1.NamespaceTerminating
	if !pred.Update(event.UpdateEvent{ObjectOld: active, ObjectNew: terminating}) {
		t.Fatal("Namespace phase change should enqueue the global registry")
	}
	deleting := active.DeepCopy()
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	if !pred.Update(event.UpdateEvent{ObjectOld: active, ObjectNew: deleting}) {
		t.Fatal("Namespace entering deletion should enqueue the global registry")
	}
	if !pred.Create(event.CreateEvent{Object: active}) || !pred.Delete(event.DeleteEvent{Object: active}) {
		t.Fatal("Namespace create and delete events should be considered")
	}
	if pred.Generic(event.GenericEvent{Object: active}) {
		t.Fatal("generic Namespace events should be ignored")
	}
}

func TestGlobalRegistryConfigMapCacheSelectsOnlyTheSelectionName(t *testing.T) {
	opts := globalRegistryConfigCacheOptions()
	want := "metadata.name=" + globalSelectionConfigMapName
	if opts.DefaultFieldSelector == nil || opts.DefaultFieldSelector.String() != want {
		t.Fatalf("selection cache field selector = %v, want %s", opts.DefaultFieldSelector, want)
	}
	if len(opts.DefaultNamespaces) != 0 {
		t.Fatalf("selection cache should follow the capabilities namespace dynamically, got namespaces %#v", opts.DefaultNamespaces)
	}
}

type failGlobalRegistryReader struct{}

func (failGlobalRegistryReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return fmt.Errorf("uncached API reader was used")
}

func (failGlobalRegistryReader) List(context.Context, client.ObjectList, ...client.ListOption) error {
	return fmt.Errorf("uncached API reader was used")
}

func TestGlobalRegistryNamespaceMapperUsesCacheReaders(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "shared-data")
	setGlobalSelection(t, cl, `{"schemaVersion":1,"projects":[{"namespace":"shared-data"}]}`)
	r.APIReader = failGlobalRegistryReader{}
	r.CapabilitiesReader = cl
	r.SelectionReader = cl
	requests := r.mapSelectedNamespace(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shared-data"}})
	if len(requests) != 1 || requests[0].Name != "global" {
		t.Fatalf("namespace mapper requests = %#v, want the global reconciler request", requests)
	}
}
