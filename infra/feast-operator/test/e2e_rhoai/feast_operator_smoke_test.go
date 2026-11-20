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

// Package e2erhoai ports ods-ci Feature Store Smoke (test-smoke.robot):
// operator Deployment Available, metrics Service present, manager image check.
package e2erhoai

import (
	. "github.com/feast-dev/feast/infra/feast-operator/test/e2e_rhoai/utils"
	. "github.com/onsi/ginkgo/v2"
)

var _ = Describe("Feast Operator Deploy Smoke", func() {
	const testDir = "/test/e2e_rhoai"

	Context("Feature Store operator health", func() {
		It("Should verify TestFeastOperatorDeploySmoke deployment, metrics service, and image", func() {
			VerifyFeastOperatorDeploymentAvailable(testDir)
			VerifyFeastOperatorMetricsServiceExists(testDir)
			VerifyFeastOperatorManagerImage(testDir)
		})
	})
})
