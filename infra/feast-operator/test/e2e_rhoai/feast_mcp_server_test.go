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

// Package e2erhoai ports ods-ci Feast MCP server (test-feast-mcp-server.robot, Tier1):
// deploy FeatureStore with spec.services.mcpServer and verify pods/condition/container.
package e2erhoai

import (
	"fmt"

	. "github.com/feast-dev/feast/infra/feast-operator/test/e2e_rhoai/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("Feast MCP Server Testing", Ordered, func() {
	const (
		namespace   = "test-ns-feast-mcp"
		feastCRName = "test-mcp-server"
		mcpYaml     = "test/e2e_rhoai/resources/feast_mcp.yaml"
		testDir     = "/test/e2e_rhoai"
	)

	BeforeAll(func() {
		By(fmt.Sprintf("Creating test namespace: %s", namespace))
		Expect(CreateNamespace(namespace, testDir)).To(Succeed())
	})

	AfterAll(func() {
		By(fmt.Sprintf("Cleaning up FeatureStore %s and namespace %s", feastCRName, namespace))
		DeleteFeatureStore(namespace, feastCRName, testDir)
		Expect(DeleteNamespace(namespace, testDir)).To(Succeed())
	})

	Context("Feast MCP Server Deployment", func() {
		It("Should create and run a TestFeastMcpServer successfully", func() {
			FeatureStoreCRDHasMcpServerField(testDir)
			ApplyFeastMcpYaml(namespace, feastCRName, mcpYaml, testDir)
			WaitForFeastPodsReady(namespace, feastCRName, testDir)
			VerifyFeastMcpServerConditionTrue(namespace, feastCRName, testDir)
			VerifyFeastMcpServerContainerReady(namespace, feastCRName, testDir)
		})
	})
})
