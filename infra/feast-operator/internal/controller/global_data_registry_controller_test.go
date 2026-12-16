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
	"encoding/json"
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
)

const (
	testBackendNamespace   = capabilities.DefaultDataRegistryNamespace
	testDashboardNamespace = "dashboard-system"
)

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
			ObjectMeta: metav1.ObjectMeta{Name: services.DataRegistryCRName, Namespace: testBackendNamespace,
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
	emptyStatus, err := json.Marshal(globalRegistryStatus{SchemaVersion: 1, State: "unset", Projects: []globalRegistryObservedProject{}})
	if err != nil {
		t.Fatal(err)
	}
	objects = append(objects, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: globalStatusConfigMapName, Namespace: testBackendNamespace, Labels: globalRegistryLabels(),
	}, Data: map[string]string{globalStatusDataKey: string(emptyStatus)}})

	cl := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&feastdevv1.FeatureStore{}, &corev1.Namespace{}).
		WithObjects(objects...).Build()
	reconciler := &GlobalDataRegistryReconciler{
		Client: cl, APIReader: cl,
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

func readGlobalStatus(t *testing.T, cl client.Client) globalRegistryStatus {
	t.Helper()
	cm := &corev1.ConfigMap{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: testBackendNamespace, Name: globalStatusConfigMapName}, cm); err != nil {
		t.Fatal(err)
	}
	var status globalRegistryStatus
	if err := json.Unmarshal([]byte(cm.Data[globalStatusDataKey]), &status); err != nil {
		t.Fatal(err)
	}
	return status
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
	status := readGlobalStatus(t, cl)
	if status.State != "unset" || status.ObservedSelectionUID == "" || status.ObservedSelectionVersion == "" {
		t.Fatalf("unexpected unset acknowledgment: %#v", status)
	}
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
	if len(role.Rules) != 1 || !reflect.DeepEqual(role.Rules[0].APIGroups, []string{""}) ||
		!reflect.DeepEqual(role.Rules[0].Resources, []string{"configmaps"}) ||
		!reflect.DeepEqual(role.Rules[0].ResourceNames, []string{globalSelectionConfigMapName}) ||
		!reflect.DeepEqual(role.Rules[0].Verbs, []string{"get", "update", "patch"}) {
		t.Fatalf("selection Role is broader than required: %#v", role.Rules)
	}
	binding := getGlobalBinding(t, cl, testBackendNamespace, globalSelectionAdminBindingName)
	if len(binding.Subjects) != 2 || binding.Subjects[0].Name != "admins" || binding.Subjects[1].Name != "shared" {
		t.Fatalf("selection editors are not Auth.adminGroups: %#v", binding.Subjects)
	}
	status := readGlobalStatus(t, cl)
	condition := readGlobalCondition(t, cl)
	if status.State != "ready" || len(status.Projects) != 1 || status.Projects[0].NamespaceUID != "project-uid-shared-data" {
		t.Fatalf("unexpected ready acknowledgment: %#v", status)
	}
	if status.ConditionFingerprint != conditionFingerprint(condition) {
		t.Fatalf("ack fingerprint does not match FeatureStore condition: %s vs %s", status.ConditionFingerprint, conditionFingerprint(condition))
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
	if got := readGlobalStatus(t, cl); got.Projects[0].Namespace != "project-b" {
		t.Fatalf("status still reports old project: %#v", got)
	}
}

func TestGlobalRegistrySelectionChangeDuringReconcileClearsStaleGrant(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "project-a", "project-b")
	selection := setGlobalSelection(t, cl, `{"schemaVersion":1,"projects":[{"namespace":"project-a"}]}`)
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	snapshot, err := r.readStatusSnapshot(context.Background(), testBackendNamespace)
	if err != nil {
		t.Fatal(err)
	}
	setGlobalSelection(t, cl, `{"schemaVersion":1,"projects":[{"namespace":"project-b"}]}`)
	err = r.acknowledge(context.Background(), testBackendNamespace, selection, snapshot,
		readGlobalStatus(t, cl), metav1.ConditionTrue, "Ready", "stale project selection")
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
	status := readGlobalStatus(t, cl)
	if status.State != "error" || status.LastApproved == nil || status.LastApproved.Namespace != "project-a" {
		t.Fatalf("error acknowledgment lost approval history: %#v", status)
	}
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
	if status := readGlobalStatus(t, cl); status.State != "error" || status.LastApproved == nil {
		t.Fatalf("Auth failure was not acknowledged while retaining approval history: %#v", status)
	}
	if condition := readGlobalCondition(t, cl); condition.Reason != "AuthUnavailable" {
		t.Fatalf("unexpected Auth failure condition: %#v", condition)
	}
}

func TestGlobalRegistryMissingAcknowledgmentRequiresLaterSelectionUpdate(t *testing.T) {
	r, cl := newGlobalRegistryTestReconciler(t, "shared-data")
	if err := cl.Delete(context.Background(), &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: globalStatusConfigMapName, Namespace: testBackendNamespace,
	}}); err != nil {
		t.Fatal(err)
	}
	selection := setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"shared-data\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	status := readGlobalStatus(t, cl)
	if status.State != "error" || status.ReapprovalRequired == nil ||
		status.ReapprovalRequired.SelectionResourceVersion != selection.ResourceVersion {
		t.Fatalf("missing history was not blocked: %#v", status)
	}
	expectGlobalBindingMissing(t, cl, "shared-data", globalViewerBindingName)
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	expectGlobalBindingMissing(t, cl, "shared-data", globalAdminBindingName)

	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"shared-data\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	if status := readGlobalStatus(t, cl); status.State != "ready" || status.ReapprovalRequired != nil {
		t.Fatalf("later selection update did not reapprove: %#v", status)
	}
	getGlobalBinding(t, cl, "shared-data", globalViewerBindingName)
}

func TestGlobalRegistryNamespaceUIDReplacementRequiresReapproval(t *testing.T) {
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
	status := readGlobalStatus(t, cl)
	if status.State != "error" || status.ReapprovalRequired == nil ||
		status.ReapprovalRequired.NamespaceUID != string(replacement.UID) {
		t.Fatalf("replacement Namespace was not blocked: %#v", status)
	}
	if condition := readGlobalCondition(t, cl); condition.Reason != "UIDChanged" {
		t.Fatalf("unexpected replacement condition: %#v", condition)
	}
	expectGlobalBindingMissing(t, cl, "shared-data", globalViewerBindingName)
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	expectGlobalBindingMissing(t, cl, "shared-data", globalViewerBindingName)

	setGlobalSelection(t, cl, "{\"schemaVersion\":1,\"projects\":[{\"namespace\":\"shared-data\"}]}")
	if err := reconcileGlobalRegistry(t, r); err != nil {
		t.Fatal(err)
	}
	if status := readGlobalStatus(t, cl); status.State != "ready" || status.LastApproved.NamespaceUID != string(replacement.UID) {
		t.Fatalf("reapproved selection did not become ready: %#v", status)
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
