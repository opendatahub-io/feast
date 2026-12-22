package utils

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	testutils "github.com/feast-dev/feast/infra/feast-operator/test/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

const (
	// FeastOperatorDeployment is the RHOAI/ODH Feast operator Deployment name.
	FeastOperatorDeployment = "feast-operator-controller-manager"
	// FeastOperatorMetricsService is the operator metrics Service name.
	FeastOperatorMetricsService = "feast-operator-controller-manager-metrics-service"
	// FeastOperatorManagerContainer is the manager container name.
	FeastOperatorManagerContainer = "manager"
	// FeastOperatorImageSubstring matches RHOAI (registry.redhat.io/rhoai/odh-feast-operator)
	// and ODH (quay.io/.../odh-feast-operator) image references.
	FeastOperatorImageSubstring = "odh-feast-operator"
	// FeastMcpContainerName is the MCP server container in the FeatureStore pod.
	FeastMcpContainerName = "mcpserver"
)

// ApplicationsNamespace returns the platform applications namespace
// (default redhat-ods-applications).
func ApplicationsNamespace() string {
	if ns := strings.TrimSpace(os.Getenv("APPLICATIONS_NAMESPACE")); ns != "" {
		return ns
	}
	return "redhat-ods-applications"
}

// VerifyFeastOperatorDeploymentAvailable waits for the Feast operator Deployment
// to become Available (ods-ci Feature Store Smoke).
func VerifyFeastOperatorDeploymentAvailable(testDir string) {
	ns := ApplicationsNamespace()
	By(fmt.Sprintf("Waiting for %s/%s to become Available", ns, FeastOperatorDeployment))
	cmd := exec.Command(
		"kubectl", "wait",
		"--for=condition=Available",
		"--timeout=300s",
		"deployment/"+FeastOperatorDeployment,
		"-n", ns,
	)
	output, err := testutils.Run(cmd, testDir)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(),
		"Timeout waiting for deployment/%s in %s: %s", FeastOperatorDeployment, ns, string(output))
	fmt.Printf("%s deployment is available in %s\n", FeastOperatorDeployment, ns)
}

// VerifyFeastOperatorMetricsServiceExists asserts the operator metrics Service exists.
func VerifyFeastOperatorMetricsServiceExists(testDir string) {
	ns := ApplicationsNamespace()
	By(fmt.Sprintf("Checking Service %s/%s exists", ns, FeastOperatorMetricsService))
	cmd := exec.Command("kubectl", "get", "service", FeastOperatorMetricsService, "-n", ns)
	output, err := testutils.Run(cmd, testDir)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(),
		"Cannot find service %s in %s: %s", FeastOperatorMetricsService, ns, string(output))
	fmt.Printf("%s exists in %s\n", FeastOperatorMetricsService, ns)
}

// VerifyFeastOperatorManagerImage asserts the manager container image contains
// odh-feast-operator (RHOAI or ODH registry).
func VerifyFeastOperatorManagerImage(testDir string) {
	ns := ApplicationsNamespace()
	By(fmt.Sprintf("Verifying %s manager image contains %s", FeastOperatorDeployment, FeastOperatorImageSubstring))
	jsonpath := fmt.Sprintf(
		`{.spec.template.spec.containers[?(@.name=="%s")].image}`,
		FeastOperatorManagerContainer,
	)
	cmd := exec.Command(
		"kubectl", "get", "deployment", FeastOperatorDeployment,
		"-n", ns,
		"-o", "jsonpath="+jsonpath,
	)
	output, err := testutils.Run(cmd, testDir)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to read manager image: %s", string(output))
	image := strings.TrimSpace(string(output))
	ExpectWithOffset(1, image).NotTo(BeEmpty(), "Manager container image empty on %s/%s", ns, FeastOperatorDeployment)
	ExpectWithOffset(1, image).To(ContainSubstring(FeastOperatorImageSubstring),
		"Expected manager image to contain %q, got %q", FeastOperatorImageSubstring, image)
	fmt.Printf("%s manager image verified: %s\n", FeastOperatorDeployment, image)
}

// FeatureStoreCRDHasMcpServerField asserts the FeatureStore CRD exposes
// spec.services.mcpServer (ods-ci Feast CRD Should Have MCP Server Field).
func FeatureStoreCRDHasMcpServerField(testDir string) {
	By("Checking FeatureStore CRD has spec.services.mcpServer")
	cmd := exec.Command("kubectl", "get", "crd", "featurestores.feast.dev")
	output, err := testutils.Run(cmd, testDir)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "FeatureStore CRD not found: %s", string(output))

	jsonpath := `{.spec.versions[?(@.name=="v1")].schema.openAPIV3Schema.properties.spec.properties.services.properties.mcpServer.type}`
	cmd = exec.Command("kubectl", "get", "crd", "featurestores.feast.dev", "-o", "jsonpath="+jsonpath)
	output, err = testutils.Run(cmd, testDir)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "%s", string(output))
	ExpectWithOffset(1, strings.TrimSpace(string(output))).To(Equal("object"),
		"FeatureStore CRD has no spec.services.mcpServer field; installed operator has no MCP server support")
}

// ApplyFeastMcpYaml applies the MCP FeatureStore manifest after substituting
// $NAMESPACE and $FEAST_PROJECT_NAME.
func ApplyFeastMcpYaml(namespace, feastCRName, yamlPath, testDir string) {
	By("Applying Feast MCP FeatureStore manifest")
	data, err := os.ReadFile(yamlPath)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	rendered := strings.ReplaceAll(string(data), "$NAMESPACE", namespace)
	rendered = strings.ReplaceAll(rendered, "$FEAST_PROJECT_NAME", feastCRName)

	tmp, err := os.CreateTemp("", "feast-mcp-rendered-*.yaml")
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	tmpPath := tmp.Name()
	defer func() {
		if rmErr := os.Remove(tmpPath); rmErr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not remove temp file %s: %v\n", tmpPath, rmErr)
		}
	}()
	_, err = tmp.WriteString(rendered)
	ExpectWithOffset(1, err).NotTo(HaveOccurred())
	ExpectWithOffset(1, tmp.Close()).To(Succeed())

	cmd := exec.Command("kubectl", "apply", "-n", namespace, "-f", tmpPath)
	output, err := testutils.Run(cmd, testDir)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), "Failed to apply MCP manifest: %s", string(output))
	fmt.Printf("Applied Feast MCP manifest to namespace %q (FeatureStore %q)\n", namespace, feastCRName)
}

// WaitForFeastPodsReady waits until pods labeled feast.dev/name=<feastCRName> are Ready.
func WaitForFeastPodsReady(namespace, feastCRName, testDir string) {
	By(fmt.Sprintf("Waiting for feast.dev/name=%s pods to be Ready", feastCRName))
	cmd := exec.Command(
		"kubectl", "wait",
		"--for=condition=Ready",
		"pod",
		"-l", "feast.dev/name="+feastCRName,
		"-n", namespace,
		"--timeout=5m",
	)
	output, err := testutils.Run(cmd, testDir)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(),
		"Pods for FeatureStore %s/%s not Ready: %s", namespace, feastCRName, string(output))
}

// VerifyFeastMcpServerConditionTrue waits until status.conditions[type=McpServer].status is True.
func VerifyFeastMcpServerConditionTrue(namespace, feastCRName, testDir string) {
	By(fmt.Sprintf("Waiting for FeatureStore %s/%s McpServer condition True", namespace, feastCRName))
	Eventually(func(g Gomega) {
		cmd := exec.Command(
			"kubectl", "get", "featurestore", feastCRName,
			"-n", namespace,
			"-o", `jsonpath={.status.conditions[?(@.type=="McpServer")].status}`,
		)
		output, err := testutils.Run(cmd, testDir)
		g.Expect(err).NotTo(HaveOccurred(), string(output))
		g.Expect(strings.TrimSpace(string(output))).To(Equal("True"),
			"McpServer condition is not True (got %q)", strings.TrimSpace(string(output)))
	}).WithTimeout(5 * time.Minute).WithPolling(10 * time.Second).Should(Succeed())
}

// VerifyFeastMcpServerContainerReady asserts the mcpserver container is ready.
func VerifyFeastMcpServerContainerReady(namespace, feastCRName, testDir string) {
	By(fmt.Sprintf("Checking MCP container %q is ready on feast.dev/name=%s", FeastMcpContainerName, feastCRName))
	jsonpath := fmt.Sprintf(
		`{.items[*].status.containerStatuses[?(@.name=="%s")].ready}`,
		FeastMcpContainerName,
	)
	cmd := exec.Command(
		"kubectl", "get", "pods",
		"-l", "feast.dev/name="+feastCRName,
		"-n", namespace,
		"-o", "jsonpath="+jsonpath,
	)
	output, err := testutils.Run(cmd, testDir)
	ExpectWithOffset(1, err).NotTo(HaveOccurred(), string(output))
	ready := strings.TrimSpace(string(output))
	// ods-ci expects a single ready=true; tolerate repeated "true" from multi-pod jsonpath.
	ExpectWithOffset(1, ready).NotTo(BeEmpty(), "MCP server container missing on pods")
	ExpectWithOffset(1, strings.TrimSpace(strings.ReplaceAll(ready, "true", ""))).To(BeEmpty(),
		"MCP server container is missing or not ready (jsonpath=%q)", ready)
	fmt.Printf("MCP server container %q is ready\n", FeastMcpContainerName)
}

// DeleteFeatureStore deletes a FeatureStore CR if present.
func DeleteFeatureStore(namespace, feastCRName, testDir string) {
	cmd := exec.Command(
		"kubectl", "delete", "featurestore", feastCRName,
		"-n", namespace,
		"--ignore-not-found=true",
		"--timeout=180s",
	)
	_, _ = testutils.Run(cmd, testDir)
}
