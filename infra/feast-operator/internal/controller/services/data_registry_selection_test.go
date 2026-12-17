package services

import (
	"context"
	"testing"

	feastdevv1 "github.com/feast-dev/feast/infra/feast-operator/api/v1"
	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/handler"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestEnsureGlobalProjectSelectionConfigMapCreatesOnlyTheInitialEmptySelection(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := feastdevv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cr := &feastdevv1.FeatureStore{ObjectMeta: metav1.ObjectMeta{Name: DataRegistryCRName, Namespace: "rhoai-data-registry"}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).Build()
	feast := &FeastServices{Handler: handler.FeastHandler{Client: cl, Context: context.Background(), FeatureStore: cr}}

	if err := feast.ensureGlobalProjectSelectionConfigMap(); err != nil {
		t.Fatal(err)
	}
	selection := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: cr.Namespace, Name: "data-registry-global-project-selection"}
	if err := cl.Get(context.Background(), key, selection); err != nil {
		t.Fatal(err)
	}
	if got := selection.Data["selection.json"]; got != `{"schemaVersion":1,"projects":[]}` {
		t.Fatalf("initial selection = %q", got)
	}

	selection.Data["selection.json"] = "invalid administrator content"
	if err := cl.Update(context.Background(), selection); err != nil {
		t.Fatal(err)
	}
	if err := cl.Delete(context.Background(), selection); err != nil {
		t.Fatal(err)
	}
	if err := feast.ensureGlobalProjectSelectionConfigMap(); err != nil {
		t.Fatal(err)
	}
	if err := cl.Get(context.Background(), key, &corev1.ConfigMap{}); err == nil {
		t.Fatal("runtime-deleted selection ConfigMap was recreated after bootstrap completed")
	}
}

func TestEnsureGlobalProjectSelectionConfigMapBootstrapsDespiteExistingCondition(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := feastdevv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cr := &feastdevv1.FeatureStore{ObjectMeta: metav1.ObjectMeta{Name: DataRegistryCRName, Namespace: "rhoai-data-registry"}}
	cr.Status.Conditions = []metav1.Condition{{
		Type: feastdevv1.GlobalDataRegistryConditionType, Status: metav1.ConditionFalse,
		Reason: "SelectionConfigMapMissing", Message: "selection ConfigMap is missing", LastTransitionTime: metav1.Now(),
	}}
	cl := fake.NewClientBuilder().WithScheme(scheme).WithObjects(cr).Build()
	feast := &FeastServices{Handler: handler.FeastHandler{Client: cl, Context: context.Background(), FeatureStore: cr}}

	if err := feast.ensureGlobalProjectSelectionConfigMap(); err != nil {
		t.Fatal(err)
	}
	key := types.NamespacedName{Namespace: cr.Namespace, Name: "data-registry-global-project-selection"}
	selection := &corev1.ConfigMap{}
	if err := cl.Get(context.Background(), key, selection); err != nil {
		t.Fatalf("selection ConfigMap was not bootstrapped: %v", err)
	}
	if got := selection.Data["selection.json"]; got != `{"schemaVersion":1,"projects":[]}` {
		t.Fatalf("initial selection = %q", got)
	}
	stored := &feastdevv1.FeatureStore{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}, stored); err != nil {
		t.Fatal(err)
	}
	if stored.Annotations[DataRegistrySelectionBootstrappedAnnotation] != "true" {
		t.Fatalf("bootstrap annotation = %q", stored.Annotations[DataRegistrySelectionBootstrappedAnnotation])
	}
}

func TestEnsureGlobalProjectSelectionConfigMapPreservesExistingSelection(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := feastdevv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	cl := fake.NewClientBuilder().WithScheme(scheme).Build()
	cr := &feastdevv1.FeatureStore{ObjectMeta: metav1.ObjectMeta{Name: DataRegistryCRName, Namespace: "rhoai-data-registry"}}
	key := types.NamespacedName{Namespace: cr.Namespace, Name: "data-registry-global-project-selection"}
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Data:       map[string]string{"selection.json": `{"schemaVersion":2,"projects":[{"namespace":"kept"}]}`, "operator-note": "keep"},
	}
	if err := cl.Create(context.Background(), existing); err != nil {
		t.Fatal(err)
	}
	if err := cl.Create(context.Background(), cr); err != nil {
		t.Fatal(err)
	}
	feast := &FeastServices{Handler: handler.FeastHandler{Client: cl, Context: context.Background(), FeatureStore: cr}}
	if err := feast.ensureGlobalProjectSelectionConfigMap(); err != nil {
		t.Fatal(err)
	}
	got := &corev1.ConfigMap{}
	if err := cl.Get(context.Background(), key, got); err != nil {
		t.Fatal(err)
	}
	if got.Data["selection.json"] != existing.Data["selection.json"] || got.Data["operator-note"] != "keep" {
		t.Fatalf("existing ConfigMap data changed: %#v", got.Data)
	}
	stored := &feastdevv1.FeatureStore{}
	if err := cl.Get(context.Background(), types.NamespacedName{Namespace: cr.Namespace, Name: cr.Name}, stored); err != nil {
		t.Fatal(err)
	}
	if stored.Annotations[DataRegistrySelectionBootstrappedAnnotation] != "true" {
		t.Fatalf("bootstrap annotation = %q", stored.Annotations[DataRegistrySelectionBootstrappedAnnotation])
	}
}
