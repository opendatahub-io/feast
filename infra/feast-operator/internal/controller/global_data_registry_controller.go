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
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"
	"time"

	feastdevv1 "github.com/feast-dev/feast/infra/feast-operator/api/v1"
	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/capabilities"
	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/services"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

const (
	GlobalDataRegistryNamespaceLabel = "opendatahub.io/global-data-registry-project"
	globalRegistryManagedLabel       = "opendatahub.io/global-data-registry-managed"
	globalRegistryManagedValue       = "true"

	globalSelectionConfigMapName = "data-registry-global-project-selection"
	globalStatusConfigMapName    = "data-registry-global-project-status"
	globalSelectionDataKey       = "selection.json"
	globalStatusDataKey          = "status.json"

	globalSelectionAdminRoleName    = "data-registry-global-selection-admin"
	globalSelectionAdminBindingName = "data-registry-global-selection-admin"
	globalViewerBindingName         = "data-registry-global-viewer"
	globalAdminBindingName          = "data-registry-global-admin"

	globalRegistryConditionType = feastdevv1.GlobalDataRegistryConditionType
	globalRegistryRequeueAfter  = time.Minute
)

var globalAuthGVK = schema.GroupVersionKind{
	Group: "services.platform.opendatahub.io", Version: "v1alpha1", Kind: "Auth",
}

// GlobalDataRegistryReconciler applies the single desired project selection
// stored in data-registry-global-project-selection. Namespace labels are not
// consulted when deciding which project receives access.
type GlobalDataRegistryReconciler struct {
	client.Client
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=services.platform.opendatahub.io,resources=auths,verbs=get;list;watch

type globalRegistrySelection struct {
	SchemaVersion int                     `json:"schemaVersion"`
	Projects      []globalRegistryProject `json:"projects"`
}

type globalRegistryProject struct {
	Namespace string `json:"namespace"`
}

type globalRegistryObservedProject struct {
	Namespace    string `json:"namespace"`
	NamespaceUID string `json:"namespaceUID"`
}

type globalRegistryApproval struct {
	Namespace                string `json:"namespace"`
	NamespaceUID             string `json:"namespaceUID"`
	SelectionUID             string `json:"selectionUID"`
	SelectionResourceVersion string `json:"selectionResourceVersion"`
}

// globalRegistryStatus is an internal freshness acknowledgment. It deliberately
// has no error reason; the FeatureStore condition is the diagnostic surface.
type globalRegistryStatus struct {
	SchemaVersion            int                             `json:"schemaVersion"`
	ObservedSelectionUID     string                          `json:"observedSelectionUID"`
	ObservedSelectionVersion string                          `json:"observedSelectionResourceVersion"`
	State                    string                          `json:"state"`
	Projects                 []globalRegistryObservedProject `json:"projects"`
	ConditionFingerprint     string                          `json:"conditionFingerprint,omitempty"`
	LastApproved             *globalRegistryApproval         `json:"lastApproved,omitempty"`
	ReapprovalRequired       *globalRegistryApproval         `json:"reapprovalRequired,omitempty"`
}

type globalRegistryStatusSnapshot struct {
	configMap *corev1.ConfigMap
	status    globalRegistryStatus
	valid     bool
}

type globalRegistryConditionError struct {
	reason  string
	message string
}

func (e *globalRegistryConditionError) Error() string { return e.message }

func (r *GlobalDataRegistryReconciler) Reconcile(ctx context.Context, _ ctrl.Request) (ctrl.Result, error) {
	result := ctrl.Result{RequeueAfter: globalRegistryRequeueAfter}
	caps, err := capabilities.Load(ctx, r.reader())
	if err != nil {
		_ = r.cleanupCatalogGrants(ctx, "")
		if caps.DataRegistryNamespace != "" {
			_ = r.cleanupSelectionEditor(ctx, caps.DataRegistryNamespace)
		}
		return result, fmt.Errorf("read Data Registry capabilities: %w", err)
	}
	if !caps.DataRegistryEnabled {
		if err := r.cleanupCatalogGrants(ctx, ""); err != nil {
			return result, err
		}
		return result, r.cleanupSelectionEditor(ctx, caps.DataRegistryNamespace)
	}

	active, err := r.dataRegistryBackendEnabled(ctx, caps)
	if err != nil || !active {
		return result, errors.Join(err, r.cleanupCatalogGrants(ctx, ""), r.cleanupSelectionEditor(ctx, caps.DataRegistryNamespace))
	}
	return r.reconcileGlobalSelection(ctx, result, caps)
}

func (r *GlobalDataRegistryReconciler) reconcileGlobalSelection(
	ctx context.Context, result ctrl.Result, caps capabilities.Config,
) (ctrl.Result, error) {
	selectionCM := &corev1.ConfigMap{}
	selectionKey := types.NamespacedName{Namespace: caps.DataRegistryNamespace, Name: globalSelectionConfigMapName}
	if err := r.reader().Get(ctx, selectionKey, selectionCM); err != nil {
		cleanupErr := errors.Join(r.cleanupCatalogGrants(ctx, ""), r.cleanupSelectionEditor(ctx, caps.DataRegistryNamespace))
		if apierrors.IsNotFound(err) {
			conditionErr := r.publishCondition(ctx, caps.DataRegistryNamespace,
				"SelectionConfigMapMissing", "the global project selection ConfigMap is missing; restore it through the Data Registry installation path")
			return result, errors.Join(cleanupErr, conditionErr)
		}
		return result, errors.Join(fmt.Errorf("read global project selection: %w", err), cleanupErr)
	}

	ackSnapshot, snapshotErr := r.readStatusSnapshot(ctx, caps.DataRegistryNamespace)
	if snapshotErr != nil {
		cleanupErr := r.cleanupCatalogGrants(ctx, "")
		conditionErr := r.publishCondition(ctx, caps.DataRegistryNamespace,
			"StatusUnavailable", "cannot read the global project status acknowledgment")
		return result, errors.Join(snapshotErr, cleanupErr, conditionErr)
	}

	allowedGroups, adminGroups, authErr := r.authGroups(ctx)
	if authErr != nil {
		return result, r.failClosedSelection(ctx, caps.DataRegistryNamespace, selectionCM, ackSnapshot,
			"AuthUnavailable", "platform Auth groups are missing or invalid; global project access is withheld", true)
	}

	if err := r.reconcileSelectionEditor(ctx, caps.DataRegistryNamespace, adminGroups); err != nil {
		return result, errors.Join(err, r.failClosedSelection(ctx, caps.DataRegistryNamespace, selectionCM, ackSnapshot,
			"GrantReconciliationFailed", "could not reconcile the selection ConfigMap administrator permission", true))
	}

	selection, selectionErr := parseGlobalRegistrySelection(selectionCM.Data[globalSelectionDataKey])
	if selectionErr == nil {
		selectionErr = validateGlobalRegistrySelection(selection, caps.DataRegistryDashboardNamespace)
	}
	if selectionErr != nil {
		reason := "InvalidSelection"
		if typed, ok := selectionErr.(*globalRegistryConditionError); ok {
			reason = typed.reason
		}
		return result, r.failClosedSelection(ctx, caps.DataRegistryNamespace, selectionCM, ackSnapshot,
			reason, selectionErr.Error(), false)
	}

	if len(selection.Projects) == 0 {
		if err := r.cleanupCatalogGrants(ctx, ""); err != nil {
			conditionErr := r.publishCondition(ctx, caps.DataRegistryNamespace,
				"GrantCleanupFailed", "one or more Feast-owned global grants could not be removed")
			return result, errors.Join(err, conditionErr)
		}
		next := statusFromSnapshot(ackSnapshot)
		next.SchemaVersion = 1
		next.State = "unset"
		next.ObservedSelectionUID = string(selectionCM.UID)
		next.ObservedSelectionVersion = selectionCM.ResourceVersion
		next.Projects = []globalRegistryObservedProject{}
		next.ReapprovalRequired = nil
		return result, r.acknowledge(ctx, caps.DataRegistryNamespace, selectionCM, ackSnapshot, next,
			metav1.ConditionTrue, "Unset", "no global Data Registry project is selected")
	}

	return result, r.reconcileSelectedProject(ctx, caps, selectionCM, ackSnapshot, selection, allowedGroups, adminGroups)

}

func (r *GlobalDataRegistryReconciler) reconcileSelectedProject(
	ctx context.Context,
	caps capabilities.Config,
	selectionCM *corev1.ConfigMap,
	ackSnapshot globalRegistryStatusSnapshot,
	selection *globalRegistrySelection,
	allowedGroups, adminGroups []string,
) error {
	targetName := selection.Projects[0].Namespace
	target, validationErr := r.validateSelectedProject(ctx, targetName)
	if validationErr != nil {
		return r.failClosedSelection(ctx, caps.DataRegistryNamespace, selectionCM, ackSnapshot,
			validationErr.reason, validationErr.message, false)
	}

	next := statusFromSnapshot(ackSnapshot)
	next.SchemaVersion = 1
	if !ackSnapshot.valid {
		next.ReapprovalRequired = approvalFor(selectionCM, targetName, string(target.UID))
	}
	reapproved := false
	if block := next.ReapprovalRequired; block != nil {
		switch {
		case block.Namespace != targetName:
			// A later explicit switch to another project is a new selection.
			next.ReapprovalRequired = nil
		case block.NamespaceUID != string(target.UID):
			// Keep the block tied to the latest Namespace identity and selection.
			next.ReapprovalRequired = approvalFor(selectionCM, targetName, string(target.UID))
		case block.SelectionUID == string(selectionCM.UID) && block.SelectionResourceVersion == selectionCM.ResourceVersion:
			// The selection has not changed since Feast recorded the block.
		case block.SelectionUID == string(selectionCM.UID):
			// A newer resourceVersion on this ConfigMap is an explicit reapproval.
			next.ReapprovalRequired = nil
			reapproved = true
		default:
			// Replacing the ConfigMap object does not count as an update.
			next.ReapprovalRequired = approvalFor(selectionCM, targetName, string(target.UID))
		}
	}
	newUIDBlock := false
	if next.ReapprovalRequired == nil && !reapproved && next.LastApproved != nil &&
		next.LastApproved.Namespace == targetName && next.LastApproved.NamespaceUID != string(target.UID) {
		next.ReapprovalRequired = approvalFor(selectionCM, targetName, string(target.UID))
		newUIDBlock = true
	}
	if block := next.ReapprovalRequired; block != nil {
		cleanupErr := r.cleanupCatalogGrants(ctx, "")
		reason, message := "ReapprovalRequired",
			fmt.Sprintf("selection of project %q must be updated after Feast observed its current Namespace identity", targetName)
		if newUIDBlock {
			reason = "UIDChanged"
			message = fmt.Sprintf("project %q was recreated; update the selection after Feast observed its new Namespace identity", targetName)
		}
		if !ackSnapshot.valid {
			reason, message = "StatusHistoryLost",
				fmt.Sprintf("the status acknowledgment was missing or unreadable; update the selection for project %q to reapprove it", targetName)
		}
		if cleanupErr != nil {
			reason, message = "GrantCleanupFailed", "reapproval is required and one or more Feast-owned global grants could not be removed"
		}
		next.State = "error"
		next.ObservedSelectionUID = string(selectionCM.UID)
		next.ObservedSelectionVersion = selectionCM.ResourceVersion
		next.Projects = []globalRegistryObservedProject{}
		conditionErr := r.acknowledge(ctx, caps.DataRegistryNamespace, selectionCM, ackSnapshot, next,
			metav1.ConditionFalse, reason, message)
		return errors.Join(cleanupErr, conditionErr)
	}

	readSubjects := groupSubjects(append(append([]string{}, allowedGroups...), adminGroups...))
	adminSubjects := groupSubjects(adminGroups)
	if err := r.cleanupCatalogGrants(ctx, targetName); err != nil {
		conditionErr := r.publishCondition(ctx, caps.DataRegistryNamespace,
			"GrantCleanupFailed", "one or more obsolete Feast-owned global grants could not be removed")
		return errors.Join(err, conditionErr)
	}
	for _, binding := range []struct {
		name     string
		roleName string
		subjects []rbacv1.Subject
	}{
		{globalViewerBindingName, services.DataRegistryViewerClusterRoleName, readSubjects},
		{globalAdminBindingName, services.DataRegistryAdminClusterRoleName, adminSubjects},
	} {
		if err := r.applyCatalogBinding(ctx, targetName, binding.name, binding.roleName, binding.subjects); err != nil {
			cleanupErr := r.cleanupCatalogGrants(ctx, "")
			conditionErr := r.publishCondition(ctx, caps.DataRegistryNamespace,
				"GrantReconciliationFailed", fmt.Sprintf("could not reconcile global catalog access for project %q", targetName))
			return errors.Join(err, cleanupErr, conditionErr)
		}
	}

	next.State = "ready"
	next.ObservedSelectionUID = string(selectionCM.UID)
	next.ObservedSelectionVersion = selectionCM.ResourceVersion
	next.Projects = []globalRegistryObservedProject{{Namespace: targetName, NamespaceUID: string(target.UID)}}
	next.ReapprovalRequired = nil
	next.LastApproved = approvalFor(selectionCM, targetName, string(target.UID))
	return r.acknowledge(ctx, caps.DataRegistryNamespace, selectionCM, ackSnapshot, next,
		metav1.ConditionTrue, "Ready", fmt.Sprintf("global Data Registry project %q is ready", targetName))
}

func (r *GlobalDataRegistryReconciler) validateSelectedProject(
	ctx context.Context, targetName string,
) (*corev1.Namespace, *globalRegistryConditionError) {
	target := &corev1.Namespace{}
	if err := r.reader().Get(ctx, types.NamespacedName{Name: targetName}, target); err != nil {
		reason, message := "IneligibleProject", fmt.Sprintf("selected project %q is unavailable", targetName)
		if !apierrors.IsNotFound(err) {
			reason, message = "ProjectValidationUnavailable", fmt.Sprintf("could not read selected project %q", targetName)
		}
		return nil, &globalRegistryConditionError{reason: reason, message: message}
	}
	if target.Status.Phase != corev1.NamespaceActive || target.DeletionTimestamp != nil {
		return nil, &globalRegistryConditionError{reason: "IneligibleProject", message: fmt.Sprintf("selected project %q is not Active", targetName)}
	}
	return target, nil
}

func (r *GlobalDataRegistryReconciler) failClosedSelection(
	ctx context.Context,
	namespace string,
	selection *corev1.ConfigMap,
	snapshot globalRegistryStatusSnapshot,
	reason, message string,
	removeSelectionEditor bool,
) error {
	cleanupErr := r.cleanupCatalogGrants(ctx, "")
	if removeSelectionEditor {
		cleanupErr = errors.Join(cleanupErr, r.cleanupSelectionEditor(ctx, namespace))
	}
	if cleanupErr != nil {
		reason = "GrantCleanupFailed"
		message = "global access is withheld but one or more Feast-owned grants could not be removed"
	}
	conditionErr := r.acknowledge(ctx, namespace, selection, snapshot, errorStatusForSelection(snapshot),
		metav1.ConditionFalse, reason, message)
	return errors.Join(cleanupErr, conditionErr)
}

func parseGlobalRegistrySelection(raw string) (*globalRegistrySelection, error) {
	if err := rejectDuplicateJSONKeys(raw); err != nil {
		return nil, &globalRegistryConditionError{reason: "InvalidSelection", message: fmt.Sprintf("selection.json contains invalid JSON structure: %v", err)}
	}
	var selection globalRegistrySelection
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&selection); err != nil {
		return nil, &globalRegistryConditionError{reason: "InvalidSelection", message: fmt.Sprintf("selection.json is not valid schema version 1 JSON: %v", err)}
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, &globalRegistryConditionError{reason: "InvalidSelection", message: "selection.json must contain exactly one JSON document"}
	}
	if selection.SchemaVersion != 1 {
		return nil, &globalRegistryConditionError{reason: "UnsupportedSchemaVersion", message: fmt.Sprintf("selection.json schemaVersion %d is unsupported; this operator accepts version 1", selection.SchemaVersion)}
	}
	if selection.Projects == nil {
		return nil, &globalRegistryConditionError{reason: "InvalidSelection", message: "selection.json projects must be an array"}
	}
	seen := map[string]struct{}{}
	for _, project := range selection.Projects {
		if _, ok := seen[project.Namespace]; ok {
			return nil, &globalRegistryConditionError{reason: "DuplicateProject", message: fmt.Sprintf("selection.json contains duplicate project %q", project.Namespace)}
		}
		seen[project.Namespace] = struct{}{}
	}
	if len(selection.Projects) > 1 {
		return nil, &globalRegistryConditionError{reason: "TooManyProjects", message: "schema version 1 accepts at most one global Data Registry project"}
	}
	return &selection, nil
}

func rejectDuplicateJSONKeys(raw string) error {
	decoder := json.NewDecoder(strings.NewReader(raw))
	if err := consumeGlobalJSONValue(decoder); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		if err == nil {
			return fmt.Errorf("multiple JSON documents")
		}
		return err
	}
	return nil
}

func consumeGlobalJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delimiter {
	case '{':
		seen := map[string]struct{}{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("object key is not a string")
			}
			if _, duplicate := seen[key]; duplicate {
				return fmt.Errorf("duplicate object key %q", key)
			}
			seen[key] = struct{}{}
			if err := consumeGlobalJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim('}') {
			return fmt.Errorf("unterminated JSON object")
		}
	case '[':
		for decoder.More() {
			if err := consumeGlobalJSONValue(decoder); err != nil {
				return err
			}
		}
		closing, err := decoder.Token()
		if err != nil || closing != json.Delim(']') {
			return fmt.Errorf("unterminated JSON array")
		}
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delimiter)
	}
	return nil
}

func validateGlobalRegistrySelection(selection *globalRegistrySelection, dashboardNamespace string) error {
	if len(selection.Projects) == 0 {
		return nil
	}
	name := selection.Projects[0].Namespace
	if problems := validation.IsDNS1123Label(name); len(problems) != 0 {
		return &globalRegistryConditionError{reason: "IneligibleProject", message: fmt.Sprintf("selected project name %q is invalid: %s", name, strings.Join(problems, "; "))}
	}
	lower := strings.ToLower(name)
	if name == "default" || name == "system" || strings.HasPrefix(lower, "openshift") ||
		strings.HasPrefix(lower, "kube") {
		return &globalRegistryConditionError{reason: "IneligibleProject", message: fmt.Sprintf("selected project %q is reserved and cannot be shared globally", name)}
	}
	if strings.TrimSpace(dashboardNamespace) == "" {
		return &globalRegistryConditionError{reason: "ConfigurationUnavailable", message: "the configured Dashboard namespace is unavailable; global project selection is withheld"}
	}
	if name == dashboardNamespace {
		return &globalRegistryConditionError{reason: "IneligibleProject", message: fmt.Sprintf("selected project %q is the configured Dashboard namespace", name)}
	}
	return nil
}

func (r *GlobalDataRegistryReconciler) dataRegistryBackendEnabled(ctx context.Context, caps capabilities.Config) (bool, error) {
	if !caps.DataRegistryEnabled {
		return false, nil
	}
	var store feastdevv1.FeatureStore
	key := types.NamespacedName{Namespace: caps.DataRegistryNamespace, Name: services.DataRegistryCRName}
	if err := r.reader().Get(ctx, key, &store); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	if store.DeletionTimestamp != nil || !services.IsDataRegistryCREnabled(&store) {
		return false, nil
	}
	var namespace corev1.Namespace
	if err := r.reader().Get(ctx, types.NamespacedName{Name: caps.DataRegistryNamespace}, &namespace); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	return namespace.DeletionTimestamp == nil && services.IsDataRegistryNamespace(&namespace), nil
}

func (r *GlobalDataRegistryReconciler) authGroups(ctx context.Context) ([]string, []string, error) {
	auth := &unstructured.Unstructured{}
	auth.SetGroupVersionKind(globalAuthGVK)
	if err := r.reader().Get(ctx, types.NamespacedName{Name: "auth"}, auth); err != nil {
		return nil, nil, err
	}
	allowed, found, err := unstructured.NestedStringSlice(auth.Object, "spec", "allowedGroups")
	if err != nil || !found {
		return nil, nil, fmt.Errorf("Auth.spec.allowedGroups is missing or invalid")
	}
	admins, found, err := unstructured.NestedStringSlice(auth.Object, "spec", "adminGroups")
	if err != nil || !found || len(admins) == 0 {
		return nil, nil, fmt.Errorf("Auth.spec.adminGroups is missing, invalid, or empty")
	}
	for _, group := range append(append([]string{}, allowed...), admins...) {
		if strings.TrimSpace(group) == "" || group != strings.TrimSpace(group) {
			return nil, nil, fmt.Errorf("Auth contains an empty or whitespace-padded group")
		}
	}
	for _, group := range admins {
		if group == "system:authenticated" {
			return nil, nil, fmt.Errorf("Auth.adminGroups cannot include system:authenticated")
		}
	}
	return uniqueStrings(allowed), uniqueStrings(admins), nil
}

func uniqueStrings(groups []string) []string {
	set := make(map[string]struct{}, len(groups))
	for _, group := range groups {
		set[group] = struct{}{}
	}
	out := make([]string, 0, len(set))
	for group := range set {
		out = append(out, group)
	}
	sort.Strings(out)
	return out
}

func groupSubjects(groups []string) []rbacv1.Subject {
	subjects := make([]rbacv1.Subject, 0, len(uniqueStrings(groups)))
	for _, group := range uniqueStrings(groups) {
		subjects = append(subjects, rbacv1.Subject{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: group})
	}
	return subjects
}

func globalRegistryLabels() map[string]string {
	return map[string]string{
		services.ManagedByLabelKey: services.ManagedByLabelValue,
		globalRegistryManagedLabel: globalRegistryManagedValue,
	}
}

func isGlobalRegistryOwned(obj client.Object) bool {
	labels := obj.GetLabels()
	return labels[services.ManagedByLabelKey] == services.ManagedByLabelValue &&
		labels[globalRegistryManagedLabel] == globalRegistryManagedValue
}

func (r *GlobalDataRegistryReconciler) reconcileSelectionEditor(ctx context.Context, namespace string, admins []string) error {
	rules := []rbacv1.PolicyRule{{
		APIGroups: []string{""}, Resources: []string{"configmaps"},
		ResourceNames: []string{globalSelectionConfigMapName}, Verbs: []string{"get", "update", "patch"},
	}}
	roleKey := types.NamespacedName{Namespace: namespace, Name: globalSelectionAdminRoleName}
	var role rbacv1.Role
	err := r.reader().Get(ctx, roleKey, &role)
	if apierrors.IsNotFound(err) {
		err = r.Create(ctx, &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: roleKey.Name, Namespace: namespace, Labels: globalRegistryLabels()}, Rules: rules})
	} else if err == nil {
		if !isGlobalRegistryOwned(&role) {
			return fmt.Errorf("selection Role %s exists without Feast ownership", roleKey)
		}
		if !reflect.DeepEqual(role.Rules, rules) {
			role.Rules = rules
			err = r.Update(ctx, &role)
		}
	}
	if err != nil {
		return fmt.Errorf("reconcile selection Role: %w", err)
	}
	bindingKey := types.NamespacedName{Namespace: namespace, Name: globalSelectionAdminBindingName}
	var binding rbacv1.RoleBinding
	err = r.reader().Get(ctx, bindingKey, &binding)
	roleRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: globalSelectionAdminRoleName}
	subjects := groupSubjects(admins)
	if apierrors.IsNotFound(err) {
		err = r.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: bindingKey.Name, Namespace: namespace, Labels: globalRegistryLabels()}, RoleRef: roleRef, Subjects: subjects})
	} else if err == nil {
		if !isGlobalRegistryOwned(&binding) {
			return fmt.Errorf("selection RoleBinding %s exists without Feast ownership", bindingKey)
		}
		if binding.RoleRef != roleRef {
			return r.deleteIfUnchanged(ctx, &binding)
		}
		if !reflect.DeepEqual(binding.Subjects, subjects) {
			binding.Subjects = subjects
			err = r.Update(ctx, &binding)
		}
	}
	if err != nil {
		return fmt.Errorf("reconcile selection RoleBinding: %w", err)
	}
	return nil
}

func (r *GlobalDataRegistryReconciler) cleanupSelectionEditor(ctx context.Context, namespace string) error {
	if namespace == "" {
		return nil
	}
	var cleanupErrors []error
	for _, obj := range []client.Object{
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: globalSelectionAdminBindingName, Namespace: namespace}},
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: globalSelectionAdminRoleName, Namespace: namespace}},
	} {
		if err := r.reader().Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
			if !apierrors.IsNotFound(err) {
				cleanupErrors = append(cleanupErrors, err)
			}
			continue
		}
		if isGlobalRegistryOwned(obj) {
			if err := client.IgnoreNotFound(r.deleteIfUnchanged(ctx, obj)); err != nil {
				cleanupErrors = append(cleanupErrors, err)
			}
		}
	}
	return errors.Join(cleanupErrors...)
}

func (r *GlobalDataRegistryReconciler) applyCatalogBinding(ctx context.Context, namespace, name, roleName string, subjects []rbacv1.Subject) error {
	key := types.NamespacedName{Namespace: namespace, Name: name}
	var binding rbacv1.RoleBinding
	err := r.reader().Get(ctx, key, &binding)
	roleRef := rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: roleName}
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, &rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: globalRegistryLabels()}, RoleRef: roleRef, Subjects: subjects})
	}
	if err != nil {
		return err
	}
	if !isGlobalRegistryOwned(&binding) {
		return fmt.Errorf("RoleBinding %s exists without Feast ownership", key)
	}
	if binding.RoleRef != roleRef {
		return r.deleteIfUnchanged(ctx, &binding)
	}
	if reflect.DeepEqual(binding.Subjects, subjects) {
		return nil
	}
	binding.Subjects = subjects
	return r.Update(ctx, &binding)
}

// cleanupCatalogGrants removes the legacy discovery grant everywhere and
// keeps only viewer/admin catalog bindings in keepNamespace, if supplied.
func (r *GlobalDataRegistryReconciler) cleanupCatalogGrants(ctx context.Context, keepNamespace string) error {
	selector := client.MatchingLabels(globalRegistryLabels())
	var cleanupErrors []error
	var bindings rbacv1.RoleBindingList
	if err := r.reader().List(ctx, &bindings, selector); err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("list Feast-owned global RoleBindings: %w", err))
	} else {
		for i := range bindings.Items {
			binding := &bindings.Items[i]
			if binding.Namespace == keepNamespace &&
				(binding.Name == globalViewerBindingName || binding.Name == globalAdminBindingName) {
				continue
			}
			if binding.Name != globalViewerBindingName && binding.Name != globalAdminBindingName &&
				binding.Name != "data-registry-global-discovery" {
				continue
			}
			if err := client.IgnoreNotFound(r.deleteIfUnchanged(ctx, binding)); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("delete RoleBinding %s/%s: %w", binding.Namespace, binding.Name, err))
			}
		}
	}
	var roles rbacv1.RoleList
	if err := r.reader().List(ctx, &roles, selector); err != nil {
		cleanupErrors = append(cleanupErrors, fmt.Errorf("list Feast-owned global Roles: %w", err))
	} else {
		for i := range roles.Items {
			role := &roles.Items[i]
			if role.Name != "data-registry-project-discovery" || !isGlobalRegistryOwned(role) {
				continue
			}
			if err := client.IgnoreNotFound(r.deleteIfUnchanged(ctx, role)); err != nil {
				cleanupErrors = append(cleanupErrors, fmt.Errorf("delete legacy discovery Role %s/%s: %w", role.Namespace, role.Name, err))
			}
		}
	}
	return errors.Join(cleanupErrors...)
}

func (r *GlobalDataRegistryReconciler) deleteIfUnchanged(ctx context.Context, obj client.Object) error {
	uid, resourceVersion := obj.GetUID(), obj.GetResourceVersion()
	return r.Delete(ctx, obj, client.Preconditions{UID: &uid, ResourceVersion: &resourceVersion})
}

func statusFromSnapshot(snapshot globalRegistryStatusSnapshot) globalRegistryStatus {
	if snapshot.valid {
		return snapshot.status
	}
	return globalRegistryStatus{SchemaVersion: 1, Projects: []globalRegistryObservedProject{}}
}

func errorStatusForSelection(snapshot globalRegistryStatusSnapshot) globalRegistryStatus {
	next := statusFromSnapshot(snapshot)
	next.SchemaVersion = 1
	next.State = "error"
	next.Projects = []globalRegistryObservedProject{}
	return next
}

func approvalFor(selection *corev1.ConfigMap, namespace, namespaceUID string) *globalRegistryApproval {
	return &globalRegistryApproval{
		Namespace: namespace, NamespaceUID: namespaceUID,
		SelectionUID: string(selection.UID), SelectionResourceVersion: selection.ResourceVersion,
	}
}

func (r *GlobalDataRegistryReconciler) readStatusSnapshot(ctx context.Context, namespace string) (globalRegistryStatusSnapshot, error) {
	cm := &corev1.ConfigMap{}
	err := r.reader().Get(ctx, types.NamespacedName{Namespace: namespace, Name: globalStatusConfigMapName}, cm)
	if apierrors.IsNotFound(err) {
		return globalRegistryStatusSnapshot{}, nil
	}
	if err != nil {
		return globalRegistryStatusSnapshot{}, fmt.Errorf("read global project status acknowledgment: %w", err)
	}
	if !isGlobalRegistryOwned(cm) {
		return globalRegistryStatusSnapshot{}, fmt.Errorf("status ConfigMap %s/%s exists without Feast ownership", namespace, globalStatusConfigMapName)
	}
	var status globalRegistryStatus
	decoder := json.NewDecoder(strings.NewReader(cm.Data[globalStatusDataKey]))
	decoder.DisallowUnknownFields()
	decodeErr := decoder.Decode(&status)
	var trailing any
	if decodeErr == nil && decoder.Decode(&trailing) != io.EOF {
		decodeErr = fmt.Errorf("trailing JSON data")
	}
	if decodeErr != nil || status.SchemaVersion != 1 ||
		(status.State != "ready" && status.State != "unset" && status.State != "error") {
		return globalRegistryStatusSnapshot{configMap: cm}, nil
	}
	return globalRegistryStatusSnapshot{configMap: cm, status: status, valid: true}, nil
}

func conditionFingerprint(condition metav1.Condition) string {
	input, _ := json.Marshal([]string{
		condition.Type, string(condition.Status), condition.Reason,
		condition.Message, fmt.Sprintf("%d", condition.ObservedGeneration),
	})
	sum := sha256.Sum256(input)
	return hex.EncodeToString(sum[:])
}

func (r *GlobalDataRegistryReconciler) publishCondition(ctx context.Context, namespace, reason, message string) error {
	_, err := r.updateGlobalRegistryCondition(ctx, namespace, metav1.ConditionFalse, reason, message)
	return err
}

func (r *GlobalDataRegistryReconciler) updateGlobalRegistryCondition(
	ctx context.Context, namespace string, status metav1.ConditionStatus, reason, message string,
) (metav1.Condition, error) {
	key := types.NamespacedName{Namespace: namespace, Name: services.DataRegistryCRName}
	var persisted metav1.Condition
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		store := &feastdevv1.FeatureStore{}
		if err := r.reader().Get(ctx, key, store); err != nil {
			return err
		}
		condition := metav1.Condition{
			Type: globalRegistryConditionType, Status: status, Reason: reason,
			Message: message, ObservedGeneration: store.Generation,
		}
		existing := apimeta.FindStatusCondition(store.Status.Conditions, globalRegistryConditionType)
		if existing != nil && existing.Status == condition.Status && existing.Reason == condition.Reason &&
			existing.Message == condition.Message && existing.ObservedGeneration == condition.ObservedGeneration {
			persisted = *existing
			return nil
		}
		apimeta.SetStatusCondition(&store.Status.Conditions, condition)
		if err := r.Status().Update(ctx, store); err != nil {
			return err
		}
		persisted = *apimeta.FindStatusCondition(store.Status.Conditions, globalRegistryConditionType)
		return nil
	})
	if err != nil {
		return metav1.Condition{}, fmt.Errorf("update FeatureStore %s/%s GlobalDataRegistry condition: %w", namespace, services.DataRegistryCRName, err)
	}
	return persisted, nil
}

func (r *GlobalDataRegistryReconciler) acknowledge(
	ctx context.Context, namespace string, selection *corev1.ConfigMap, snapshot globalRegistryStatusSnapshot,
	status globalRegistryStatus, conditionStatus metav1.ConditionStatus, reason, message string,
) error {
	condition, err := r.updateGlobalRegistryCondition(ctx, namespace, conditionStatus, reason, message)
	if err != nil {
		return err
	}
	status.SchemaVersion = 1
	status.ObservedSelectionUID = string(selection.UID)
	status.ObservedSelectionVersion = selection.ResourceVersion
	status.ConditionFingerprint = conditionFingerprint(condition)

	current := &corev1.ConfigMap{}
	if err := r.reader().Get(ctx, client.ObjectKeyFromObject(selection), current); err != nil {
		return fmt.Errorf("re-read selection before acknowledgment: %w", err)
	}
	if current.UID != selection.UID || current.ResourceVersion != selection.ResourceVersion {
		cleanupErr := r.cleanupCatalogGrants(ctx, "")
		conditionErr := r.publishCondition(ctx, namespace,
			"SelectionChanged", "the global project selection changed during reconciliation; access was cleared before retrying")
		return errors.Join(fmt.Errorf("selection changed during reconciliation; waiting to acknowledge the latest version"), cleanupErr, conditionErr)
	}
	encoded, err := json.Marshal(status)
	if err != nil {
		return fmt.Errorf("encode global project status: %w", err)
	}
	statusKey := types.NamespacedName{Namespace: namespace, Name: globalStatusConfigMapName}
	if snapshot.configMap == nil {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: statusKey.Name, Namespace: statusKey.Namespace, Labels: globalRegistryLabels()},
			Data:       map[string]string{globalStatusDataKey: string(encoded)},
		}
		if err := r.Create(ctx, cm); err != nil {
			return fmt.Errorf("create global project status acknowledgment: %w", err)
		}
		return nil
	}
	latest := &corev1.ConfigMap{}
	if err := r.reader().Get(ctx, statusKey, latest); err != nil {
		return fmt.Errorf("re-read status acknowledgment before update: %w", err)
	}
	if latest.UID != snapshot.configMap.UID || latest.ResourceVersion != snapshot.configMap.ResourceVersion {
		return fmt.Errorf("status acknowledgment changed during reconciliation; retrying")
	}
	if !isGlobalRegistryOwned(latest) {
		return fmt.Errorf("status ConfigMap %s/%s lost Feast ownership", namespace, globalStatusConfigMapName)
	}
	if latest.Data[globalStatusDataKey] == string(encoded) {
		return nil
	}
	latest.Data = map[string]string{globalStatusDataKey: string(encoded)}
	if err := r.Update(ctx, latest); err != nil {
		return fmt.Errorf("update global project status acknowledgment: %w", err)
	}
	return nil
}

func (r *GlobalDataRegistryReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *GlobalDataRegistryReconciler) mapSelectedNamespace(ctx context.Context, obj client.Object) []reconcile.Request {
	namespace, ok := obj.(*corev1.Namespace)
	if !ok {
		return nil
	}
	caps, err := capabilities.Load(ctx, r.reader())
	if err != nil {
		return nil
	}
	selection := &corev1.ConfigMap{}
	if err := r.reader().Get(ctx, types.NamespacedName{Namespace: caps.DataRegistryNamespace, Name: globalSelectionConfigMapName}, selection); err != nil {
		return nil
	}
	doc, err := parseGlobalRegistrySelection(selection.Data[globalSelectionDataKey])
	if err != nil || len(doc.Projects) != 1 || doc.Projects[0].Namespace != namespace.Name {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "global"}}}
}

func (r *GlobalDataRegistryReconciler) SetupWithManager(mgr ctrl.Manager) error {
	enqueueGlobal := handler.EnqueueRequestsFromMapFunc(func(context.Context, client.Object) []reconcile.Request {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: "global"}}}
	})
	owned := predicate.NewPredicateFuncs(isGlobalRegistryOwned)
	bldr := ctrl.NewControllerManagedBy(mgr).
		Named("global-data-registry").
		For(&feastdevv1.FeatureStore{}, builder.WithPredicates(globalRegistryFeatureStorePredicate())).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.mapSelectedNamespace)).
		Watches(&rbacv1.Role{}, enqueueGlobal, builder.WithPredicates(owned)).
		Watches(&rbacv1.RoleBinding{}, enqueueGlobal, builder.WithPredicates(owned))

	capsNS := capabilities.OperatorNamespace()
	if capsNS != "" {
		capsCache, err := newCapabilitiesConfigCache(mgr, capsNS)
		if err != nil {
			return fmt.Errorf("create global registry capabilities cache: %w", err)
		}
		if err := mgr.Add(capsCache); err != nil {
			return err
		}
		bldr = bldr.WatchesRawSource(source.Kind[client.Object](capsCache, &corev1.ConfigMap{}, enqueueGlobal, capabilitiesConfigMapPredicate(capsNS)))
	}

	backendNamespace := capabilities.DefaultDataRegistryNamespace
	if caps, err := capabilities.Load(context.Background(), mgr.GetAPIReader()); err == nil && caps.DataRegistryNamespace != "" {
		backendNamespace = caps.DataRegistryNamespace
	}
	selectionCache, err := newGlobalRegistryConfigCache(mgr, backendNamespace)
	if err != nil {
		return fmt.Errorf("create global registry ConfigMap cache: %w", err)
	}
	if err := mgr.Add(selectionCache); err != nil {
		return err
	}
	bldr = bldr.WatchesRawSource(source.Kind[client.Object](
		selectionCache, &corev1.ConfigMap{}, enqueueGlobal,
		globalRegistryConfigMapPredicate(backendNamespace),
	))

	if _, err := mgr.GetRESTMapper().RESTMapping(globalAuthGVK.GroupKind(), globalAuthGVK.Version); err == nil {
		auth := &unstructured.Unstructured{}
		auth.SetGroupVersionKind(globalAuthGVK)
		bldr = bldr.Watches(auth, enqueueGlobal)
	} else if !apimeta.IsNoMatchError(err) {
		return fmt.Errorf("discover platform Auth: %w", err)
	}
	return bldr.Complete(r)
}

func newGlobalRegistryConfigCache(mgr ctrl.Manager, namespace string) (cache.Cache, error) {
	opts := cache.Options{
		DefaultNamespaces: map[string]cache.Config{namespace: {}},
		Scheme:            mgr.GetScheme(), Mapper: mgr.GetRESTMapper(), HTTPClient: mgr.GetHTTPClient(),
	}
	return cache.New(mgr.GetConfig(), opts)
}

func globalRegistryConfigMapPredicate(namespace string) predicate.Predicate {
	return predicate.NewPredicateFuncs(func(obj client.Object) bool {
		cm, ok := obj.(*corev1.ConfigMap)
		return ok && cm.Namespace == namespace &&
			(cm.Name == globalSelectionConfigMapName || cm.Name == globalStatusConfigMapName)
	})
}

func globalRegistryFeatureStorePredicate() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return e.Object.GetName() == services.DataRegistryCRName
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return e.Object.GetName() == services.DataRegistryCRName
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldStore, oldOK := e.ObjectOld.(*feastdevv1.FeatureStore)
			newStore, newOK := e.ObjectNew.(*feastdevv1.FeatureStore)
			if !oldOK || !newOK || newStore.Name != services.DataRegistryCRName {
				return true
			}
			return oldStore.Generation != newStore.Generation ||
				!reflect.DeepEqual(oldStore.Annotations, newStore.Annotations) ||
				!reflect.DeepEqual(apimeta.FindStatusCondition(oldStore.Status.Conditions, globalRegistryConditionType),
					apimeta.FindStatusCondition(newStore.Status.Conditions, globalRegistryConditionType))
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return e.Object.GetName() == services.DataRegistryCRName
		},
	}
}
