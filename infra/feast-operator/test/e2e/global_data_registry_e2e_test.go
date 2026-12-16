/*
Copyright 2024 Feast Community.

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

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/capabilities"
	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/services"
	"github.com/feast-dev/feast/infra/feast-operator/test/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	rbacv1 "k8s.io/api/rbac/v1"
)

const (
	globalRegistryAuthCRD = "auths.services.platform.opendatahub.io"
	globalRegistryLabel   = "opendatahub.io/global-data-registry-project"
	globalRegistryOwned   = "opendatahub.io/global-data-registry-managed"

	kubectlPollTimeout                = 10 * time.Second
	kubectlCommandTimeout             = 30 * time.Second
	kubectlFixtureTimeout             = 30 * time.Second
	kubectlCRDCleanupTimeout          = 75 * time.Second
	kubectlFeatureStoreCleanupTimeout = 210 * time.Second
	kubectlNamespaceCleanupTimeout    = 210 * time.Second
)

var globalRegistryAuthCRDInstalledBySuite bool

type authGroups struct {
	Spec struct {
		AllowedGroups []string `json:"allowedGroups"`
		AdminGroups   []string `json:"adminGroups"`
	} `json:"spec"`
}

type featureStoreList struct {
	Items []struct {
		Metadata struct {
			Name              string            `json:"name"`
			Annotations       map[string]string `json:"annotations"`
			DeletionTimestamp *time.Time        `json:"deletionTimestamp"`
		} `json:"metadata"`
	} `json:"items"`
}

var _ = Describe("global Data Registry controller", Label("global-registry"), func() {
	It("enforces the permission and lifecycle matrix", func(ctx SpecContext) {
		runGlobalRegistryPermissionMatrix(ctx)
	}, SpecTimeout(15*time.Minute))
})

func prepareGlobalRegistryAuthCRD() {
	for _, resource := range []struct{ kind, name string }{
		{"crd", globalRegistryAuthCRD},
		{"namespace", globalRegistryBackend},
	} {
		data, err := runKubectl("get", resource.kind, resource.name, "--ignore-not-found=true", "-o", "name")
		Expect(err).NotTo(HaveOccurred())
		if outputHasResources(data) {
			skipGlobalRegistryTest("permission matrix requires a disposable cluster without platform Auth or a registry namespace")
		}
	}
	managerNamespace, err := runKubectl("get", "namespace", utils.FeastControllerNamespace, "--ignore-not-found=true", "-o", "name")
	Expect(err).NotTo(HaveOccurred())
	if outputHasResources(managerNamespace) {
		configData, err := runKubectl("get", "configmap", capabilities.ConfigMapName, "-n", utils.FeastControllerNamespace,
			"--ignore-not-found=true", "-o", "name")
		Expect(err).NotTo(HaveOccurred())
		if outputHasResources(configData) {
			skipGlobalRegistryTest("permission matrix must not change existing platform capabilities")
		}
	}

	// Install the test Auth API before manager startup so controller-runtime can
	// discover it and register the Auth watch used by this permission matrix.
	applyKubectlFile("test/e2e/testdata/global_registry_auth_crd.yaml")
	globalRegistryAuthCRDInstalledBySuite = true
	kubectl("wait", "--for=condition=Established", "--timeout=25s", "crd/"+globalRegistryAuthCRD)
}

func assertGlobalRegistryTestClusterIsIsolated() {
	By("checking that the temporary registry fixture cannot affect existing platform grants")
	// Legacy Namespace labels do not select a project and are intentionally not
	// treated as a reason to skip this fixture.
	var err error
	grants, err := runKubectl("get", "roles,rolebindings", "--all-namespaces", "-l", globalRegistryOwned+"=true", "-o", "name")
	Expect(err).NotTo(HaveOccurred())
	if outputHasResources(grants) {
		skipGlobalRegistryTest("global Data Registry grants already exist in this cluster")
	}

	storesJSON, err := runKubectl("get", "featurestores.feast.dev", "--all-namespaces", "-o", "json")
	Expect(err).NotTo(HaveOccurred())
	var stores featureStoreList
	Expect(json.Unmarshal(storesJSON, &stores)).To(Succeed())
	for _, store := range stores.Items {
		if store.Metadata.Name == services.DataRegistryCRName && store.Metadata.DeletionTimestamp == nil &&
			store.Metadata.Annotations[services.DataRegistryAnnotation] == "true" {
			skipGlobalRegistryTest("an enabled Data Registry FeatureStore already exists in this cluster")
		}
	}

	clusterResources, err := runKubectl("get", "clusterroles", services.DataRegistryViewerClusterRoleName,
		services.DataRegistryAdminClusterRoleName, "feast-data-registry-editor",
		"--ignore-not-found=true", "-o", "name")
	Expect(err).NotTo(HaveOccurred())
	if outputHasResources(clusterResources) {
		skipGlobalRegistryTest("Data Registry cluster roles already exist in this cluster")
	}

	delegatorBinding, err := runKubectl("get", "clusterrolebinding", "feast-data-registry-data-registry-auth-delegator",
		"--ignore-not-found=true", "-o", "name")
	Expect(err).NotTo(HaveOccurred())
	if outputHasResources(delegatorBinding) {
		skipGlobalRegistryTest("a Data Registry auth-delegator binding already exists in this cluster")
	}
}

func expectEventuallyRoleBinding(namespace, name, kind, roleName string, groupLists ...[]string) {
	groups := map[string]struct{}{}
	for _, list := range groupLists {
		for _, group := range list {
			groups[group] = struct{}{}
		}
	}
	expectedSubjects := make([]string, 0, len(groups))
	for group := range groups {
		expectedSubjects = append(expectedSubjects, group)
	}
	sort.Strings(expectedSubjects)

	Eventually(func() error {
		data, err := runKubectlPoll("get", "rolebinding", name, "-n", namespace, "-o", "json")
		if err != nil {
			return err
		}
		var binding rbacv1.RoleBinding
		if err := json.Unmarshal(data, &binding); err != nil {
			return err
		}
		if binding.RoleRef.Kind != kind || binding.RoleRef.Name != roleName {
			return fmt.Errorf("RoleBinding %s/%s refers to %s %q, want %s %q", namespace, name,
				binding.RoleRef.Kind, binding.RoleRef.Name, kind, roleName)
		}
		actualSubjects := make([]string, 0, len(binding.Subjects))
		for _, subject := range binding.Subjects {
			if subject.Kind != rbacv1.GroupKind || subject.APIGroup != rbacv1.GroupName {
				return fmt.Errorf("RoleBinding %s/%s has unexpected subject: %#v", namespace, name, subject)
			}
			actualSubjects = append(actualSubjects, subject.Name)
		}
		sort.Strings(actualSubjects)
		if fmt.Sprint(actualSubjects) != fmt.Sprint(expectedSubjects) {
			return fmt.Errorf("RoleBinding %s/%s subjects are %v, want %v", namespace, name, actualSubjects, expectedSubjects)
		}
		return nil
	}, "2m", "2s").Should(Succeed())
}

func expectEventuallyNoGlobalRegistryResources(namespace string) {
	Eventually(func() error {
		for _, resource := range []struct{ kind, name string }{
			{"role", "data-registry-project-discovery"},
			{"rolebinding", "data-registry-global-discovery"},
			{"rolebinding", "data-registry-global-viewer"},
			{"rolebinding", "data-registry-global-admin"},
		} {
			data, err := runKubectlPoll("get", resource.kind, resource.name, "-n", namespace, "-o", "name", "--ignore-not-found=true")
			if err != nil {
				return err
			}
			if outputHasResources(data) {
				return fmt.Errorf("%s %s still exists in %s", resource.kind, resource.name, namespace)
			}
		}
		return nil
	}, "2m", "2s").Should(Succeed())
}

func applyKubectlFile(path string) {
	_, err := runKubectl("apply", "-f", path)
	Expect(err).NotTo(HaveOccurred())
}

func deleteKubectlResourceWithTimeout(timeout time.Duration, resource string, args ...string) {
	_, err := runKubectlWithTimeout(timeout, append([]string{"delete", resource}, args...)...)
	Expect(err).NotTo(HaveOccurred())
}

func kubectl(args ...string) {
	_, err := runKubectl(args...)
	Expect(err).NotTo(HaveOccurred())
}

func runKubectl(args ...string) ([]byte, error) {
	return runKubectlWithTimeout(kubectlCommandTimeout, args...)
}

func runKubectlPoll(args ...string) ([]byte, error) {
	return runKubectlWithTimeout(kubectlPollTimeout, args...)
}

func runKubectlWithTimeout(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return utils.Run(exec.CommandContext(ctx, "kubectl", args...), "/test/e2e")
}

func outputHasResources(output []byte) bool {
	value := strings.TrimSpace(string(output))
	return value != "" && !strings.Contains(value, "No resources found")
}

// CI can require execution instead of treating an unsuitable cluster as a pass.
func skipGlobalRegistryTest(reason string) {
	if os.Getenv("FEAST_GLOBAL_REGISTRY_E2E_REQUIRED") == "true" {
		Fail(reason)
	}
	Skip(reason)
}
