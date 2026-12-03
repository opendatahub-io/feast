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

package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"time"

	feastdevv1 "github.com/feast-dev/feast/infra/feast-operator/api/v1"
	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/capabilities"
	"github.com/feast-dev/feast/infra/feast-operator/internal/controller/services"
	"github.com/feast-dev/feast/infra/feast-operator/test/utils"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/cert"
	ctrl "sigs.k8s.io/controller-runtime"
)

const globalRegistryBackend = capabilities.DefaultDataRegistryNamespace

type globalRegistryPersona struct {
	token, group string
	client       *kubernetes.Clientset
}

type globalRegistryFixture struct {
	ctx                     context.Context
	config                  *rest.Config
	client                  *kubernetes.Clientset
	projects                []string
	privateProject          string
	viewer, admin, outsider globalRegistryPersona
	httpClient              *http.Client
	address                 string
	closeForward            func()
}

func runGlobalRegistryPermissionMatrix(ctx SpecContext) {
	assertGlobalRegistryTestClusterIsIsolated()
	// Never modify an installed platform's Auth policy or backend namespace.
	for _, resource := range []struct{ kind, name string }{{"crd", globalRegistryAuthCRD}, {"namespace", globalRegistryBackend}} {
		data, err := runKubectl("get", resource.kind, resource.name, "--ignore-not-found=true", "-o", "name")
		Expect(err).NotTo(HaveOccurred())
		if outputHasResources(data) {
			skipGlobalRegistryTest("permission matrix requires a disposable cluster without platform Auth or a registry namespace")
		}
	}
	configData, err := runKubectl("get", "configmap", capabilities.ConfigMapName, "-n", utils.FeastControllerNamespace, "--ignore-not-found=true", "-o", "name")
	Expect(err).NotTo(HaveOccurred())
	if outputHasResources(configData) {
		skipGlobalRegistryTest("permission matrix must not change existing platform capabilities")
	}
	cfg, err := ctrl.GetConfig()
	Expect(err).NotTo(HaveOccurred())
	cfg.Timeout = kubectlCommandTimeout
	kube, err := kubernetes.NewForConfig(cfg)
	Expect(err).NotTo(HaveOccurred())
	f := &globalRegistryFixture{ctx: ctx, config: cfg, client: kube}
	suffix := fmt.Sprintf("feast-gr-%x", time.Now().UnixNano())
	f.projects = []string{suffix + "-one", suffix + "-two"}
	f.privateProject = suffix + "-private"
	for _, ns := range append(append([]string{}, f.projects...), f.privateProject, suffix+"-viewer", suffix+"-admin", suffix+"-outsider", globalRegistryBackend) {
		namespace := ns
		kubectl("create", "namespace", namespace)
		DeferCleanup(func() {
			deleteKubectlResourceWithTimeout(kubectlNamespaceCleanupTimeout, "namespace", namespace, "--ignore-not-found=true", "--wait=true", "--timeout=180s")
		})
	}
	DeferCleanup(func() {
		deleteKubectlResourceWithTimeout(kubectlCRDCleanupTimeout, "crd", globalRegistryAuthCRD, "--ignore-not-found=true", "--wait=true", "--timeout=60s")
	})
	applyKubectlFile("test/e2e/testdata/global_registry_auth_crd.yaml")
	kubectl("wait", "--for=condition=Established", "--timeout=25s", "crd/"+globalRegistryAuthCRD)
	f.viewer = f.newPersona(suffix + "-viewer")
	f.admin = f.newPersona(suffix + "-admin")
	f.outsider = f.newPersona(suffix + "-outsider")
	f.setAuth([]string{f.viewer.group}, []string{f.admin.group})
	kubectl("label", "namespace", globalRegistryBackend, services.DataRegistryNamespaceLabel+"=true")
	// Register cleanup before installing, including partial setup failures.
	DeferCleanup(func() {
		deleteKubectlResourceWithTimeout(kubectlFeatureStoreCleanupTimeout, "featurestore", services.DataRegistryCRName, "-n", globalRegistryBackend, "--ignore-not-found=true", "--timeout=180s")
	})
	f.installBackend()
	f.waitForBackend()
	f.openProxy()
	DeferCleanup(func() {
		if f.closeForward != nil {
			f.closeForward()
		}
	})

	By("denying protected requests before enrollment, including requests without a token")
	f.expectStatus("", http.MethodGet, f.collectionPath(f.projects[0]), nil, http.StatusUnauthorized)
	for _, project := range f.projects {
		f.expectRead(f.viewer, project, http.StatusForbidden)
		f.expectRead(f.admin, project, http.StatusForbidden)
	}

	By("granting two global projects through Auth groups, with no direct persona bindings")
	for _, project := range f.projects {
		kubectl("label", "namespace", project, globalRegistryLabel+"=true")
	}
	f.expectGrants([]string{f.viewer.group}, []string{f.admin.group})
	f.checkPermissionMatrix()
	f.checkSecretAndRBACBoundaries()

	By("preserving a manual curator's effective access across reconciliation and label removal")
	_, err = kube.RbacV1().RoleBindings(f.projects[0]).Create(ctx, &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "manual-registry-curator"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: services.DataRegistryAdminClusterRoleName},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.GroupKind, APIGroup: rbacv1.GroupName, Name: f.outsider.group}},
	}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	f.expectRead(f.outsider, f.projects[0], http.StatusOK)
	kubectl("label", "namespace", f.projects[0], globalRegistryLabel+"-")
	expectEventuallyNoGlobalRegistryResources(f.projects[0])
	f.expectRead(f.viewer, f.projects[0], http.StatusForbidden)
	f.expectStatus(f.outsider.token, http.MethodPatch, f.assetPath(f.projects[0]), map[string]any{"properties": map[string]string{"description": "curated"}}, http.StatusOK)
	kubectl("label", "namespace", f.projects[0], globalRegistryLabel+"=true")
	f.expectGrants([]string{f.viewer.group}, []string{f.admin.group})
	f.expectDescription(f.viewer, f.projects[0], "curated")
	kubectl("delete", "rolebinding", "manual-registry-curator", "-n", f.projects[0])

	By("removing and restoring one project's label without disturbing the other project's access or data")
	second := f.projects[1]
	kubectl("label", "namespace", second, globalRegistryLabel+"-")
	expectEventuallyNoGlobalRegistryResources(second)
	f.expectRead(f.viewer, second, http.StatusForbidden)
	f.expectRead(f.admin, second, http.StatusForbidden)
	f.expectRead(f.viewer, f.projects[0], http.StatusOK)
	kubectl("label", "namespace", second, globalRegistryLabel+"=true")
	f.expectGrants([]string{f.viewer.group}, []string{f.admin.group})
	f.expectDescription(f.viewer, second, second)
	By("withdrawing enrollment for false, legacy namespace-name, and malformed label values")
	for _, value := range []string{"false", second, "wrong-value"} {
		kubectl("label", "namespace", second, globalRegistryLabel+"="+value, "--overwrite")
		expectEventuallyNoGlobalRegistryResources(second)
		f.expectRead(f.viewer, second, http.StatusForbidden)
		f.expectRead(f.admin, second, http.StatusForbidden)
		f.expectRead(f.viewer, f.projects[0], http.StatusOK)
		kubectl("label", "namespace", second, globalRegistryLabel+"=true", "--overwrite")
		f.expectGrants([]string{f.viewer.group}, []string{f.admin.group})
		f.expectDescription(f.viewer, second, second)
	}

	By("revoking old viewer and admin groups across both projects")
	f.setAuth([]string{f.outsider.group}, []string{f.admin.group})
	f.expectGrants([]string{f.outsider.group}, []string{f.admin.group})
	for _, project := range f.projects {
		f.expectRead(f.viewer, project, http.StatusForbidden)
		f.expectRead(f.outsider, project, http.StatusOK)
	}
	f.setAuth([]string{f.viewer.group}, []string{f.outsider.group})
	f.expectGrants([]string{f.viewer.group}, []string{f.outsider.group})
	for _, project := range f.projects {
		f.expectRead(f.admin, project, http.StatusForbidden)
		f.expectStatus(f.outsider.token, http.MethodPatch, f.assetPath(project), map[string]any{"properties": map[string]string{"description": "new-admin"}}, http.StatusOK)
		f.expectDescription(f.viewer, project, "new-admin")
	}

	By("withholding all managed grants for invalid or missing Auth, and restoring them on recovery")
	f.setAuth([]string{f.viewer.group}, []string{})
	f.expectNoGrants()
	for _, project := range f.projects {
		f.expectRead(f.viewer, project, http.StatusForbidden)
		f.expectRead(f.outsider, project, http.StatusForbidden)
	}
	f.setAuth([]string{f.viewer.group}, []string{f.admin.group})
	f.expectGrants([]string{f.viewer.group}, []string{f.admin.group})
	kubectl("delete", "auth", "auth")
	f.expectNoGrants()
	for _, project := range f.projects {
		f.expectRead(f.viewer, project, http.StatusForbidden)
		f.expectRead(f.admin, project, http.StatusForbidden)
	}
	f.setAuth([]string{f.viewer.group}, []string{f.admin.group})
	f.expectGrants([]string{f.viewer.group}, []string{f.admin.group})

	By("revoking and restoring access when the platform capability changes")
	DeferCleanup(func() {
		deleteKubectlResourceWithTimeout(kubectlFeatureStoreCleanupTimeout, "configmap", capabilities.ConfigMapName, "-n", utils.FeastControllerNamespace, "--ignore-not-found=true", "--timeout=180s")
	})
	f.setCapability("false")
	f.expectNoGrants()
	f.waitForBackendPhase("Failed")
	f.setCapability("true")
	f.waitForBackend()
	f.expectGrants([]string{f.viewer.group}, []string{f.admin.group})
	f.openProxy()
	for _, project := range f.projects {
		f.expectRead(f.viewer, project, http.StatusOK)
	}
	// Delete while the CR exists, so its controller can release the platform
	// ConfigMap's finalizer before the standalone defaults take over again.
	deleteKubectlResourceWithTimeout(kubectlFeatureStoreCleanupTimeout, "configmap", capabilities.ConfigMapName, "-n", utils.FeastControllerNamespace, "--timeout=180s")

	By("revoking grants when the backend annotation is disabled, then recovering without relabeling projects")
	kubectl("annotate", "featurestore", services.DataRegistryCRName, "-n", globalRegistryBackend, services.DataRegistryAnnotation+"-")
	f.expectNoGrants()
	f.waitForBackendPhase("Failed")
	kubectl("annotate", "featurestore", services.DataRegistryCRName, "-n", globalRegistryBackend, services.DataRegistryAnnotation+"=true")
	f.waitForBackend()
	f.expectGrants([]string{f.viewer.group}, []string{f.admin.group})
	f.openProxy()
	for _, project := range f.projects {
		f.expectRead(f.viewer, project, http.StatusOK)
	}

	By("revoking grants when the registry is deleted, and rejecting a replacement in a tenant namespace")
	deleteKubectlResourceWithTimeout(kubectlFeatureStoreCleanupTimeout, "featurestore", services.DataRegistryCRName, "-n", globalRegistryBackend, "--timeout=180s")
	f.expectNoGrants()
	DeferCleanup(func() {
		deleteKubectlResourceWithTimeout(kubectlFeatureStoreCleanupTimeout, "featurestore", services.DataRegistryCRName, "-n", f.projects[0], "--ignore-not-found=true", "--timeout=180s")
	})
	f.applyBackend(f.projects[0])
	Eventually(func() (string, error) {
		data, err := runKubectlPoll("get", "featurestore", services.DataRegistryCRName, "-n", f.projects[0], "-o", fmt.Sprintf("jsonpath={.status.conditions[?(@.type=='%s')].reason}", feastdevv1.ReadyType))
		return string(data), err
	}, "2m", "2s").Should(Equal(feastdevv1.DataRegistryNamespaceRejectedReason))
	f.expectNoGrants()
}

func (f *globalRegistryFixture) newPersona(namespace string) globalRegistryPersona {
	_, err := f.client.CoreV1().ServiceAccounts(namespace).Create(f.ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: "persona"}}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	expiration := int64(3600)
	token, err := f.client.CoreV1().ServiceAccounts(namespace).CreateToken(f.ctx, "persona", &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: &expiration}}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	// Retaining the administrator's client certificate would bypass token auth.
	actorConfig := &rest.Config{Host: f.config.Host, TLSClientConfig: rest.TLSClientConfig{CAFile: f.config.CAFile, CAData: f.config.CAData, ServerName: f.config.ServerName, Insecure: f.config.Insecure}, BearerToken: token.Status.Token, Timeout: kubectlPollTimeout}
	actorClient, err := kubernetes.NewForConfig(actorConfig)
	Expect(err).NotTo(HaveOccurred())
	return globalRegistryPersona{token: token.Status.Token, group: "system:serviceaccounts:" + namespace, client: actorClient}
}

func (f *globalRegistryFixture) setAuth(viewers, admins []string) {
	groups := authGroups{}
	groups.Spec.AllowedGroups, groups.Spec.AdminGroups = viewers, admins
	applyGlobalRegistryObject(map[string]any{"apiVersion": "services.platform.opendatahub.io/v1alpha1", "kind": "Auth", "metadata": map[string]string{"name": "auth"}, "spec": groups.Spec})
}

func (f *globalRegistryFixture) installBackend() {
	_, err := f.client.CoreV1().Secrets(globalRegistryBackend).Create(f.ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "global-registry-sql"}, StringData: map[string]string{"sql": "path: sqlite:////tmp/global-registry.db\n"}}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	host := "feast-data-registry-data-registry." + globalRegistryBackend + ".svc"
	certPEM, keyPEM, err := cert.GenerateSelfSignedCertKey(host, nil, nil)
	Expect(err).NotTo(HaveOccurred())
	_, err = f.client.CoreV1().Secrets(globalRegistryBackend).Create(f.ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "feast-data-registry-data-registry-tls"}, Type: corev1.SecretTypeTLS, Data: map[string][]byte{corev1.TLSCertKey: certPEM, corev1.TLSPrivateKeyKey: keyPEM}}, metav1.CreateOptions{})
	Expect(err).NotTo(HaveOccurred())
	roots := x509.NewCertPool()
	Expect(roots.AppendCertsFromPEM(certPEM)).To(BeTrue())
	f.httpClient = &http.Client{Timeout: kubectlPollTimeout, Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: host, MinVersion: tls.VersionTLS12}}}
	DeferCleanup(f.httpClient.CloseIdleConnections)
	f.applyBackend(globalRegistryBackend)
}

func (f *globalRegistryFixture) applyBackend(namespace string) {
	applyGlobalRegistryObject(map[string]any{
		"apiVersion": "feast.dev/v1", "kind": "FeatureStore",
		"metadata": map[string]any{"name": services.DataRegistryCRName, "namespace": namespace, "annotations": map[string]string{services.DataRegistryAnnotation: "true"}},
		"spec": map[string]any{"feastProject": "data_registry", "authz": map[string]bool{"noAuth": true}, "services": map[string]any{
			"onlineStore": map[string]bool{"disabled": true},
			"registry":    map[string]any{"local": map[string]any{"persistence": map[string]any{"store": map[string]any{"type": "sql", "secretRef": map[string]string{"name": "global-registry-sql"}}}, "server": map[string]bool{"restAPI": true}}},
		}},
	})
}

func applyGlobalRegistryObject(obj any) {
	data, err := json.Marshal(obj)
	Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithTimeout(context.Background(), kubectlFixtureTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "kubectl", "apply", "-f", "-")
	cmd.Stdin = bytes.NewReader(data)
	_, err = cmd.CombinedOutput()
	Expect(err).NotTo(HaveOccurred())
}

func (f *globalRegistryFixture) waitForBackend() {
	f.waitForBackendPhase("Ready")
}

func (f *globalRegistryFixture) waitForBackendPhase(phase string) {
	Eventually(func() (string, error) {
		data, err := runKubectlPoll("get", "featurestore", services.DataRegistryCRName, "-n", globalRegistryBackend, "-o", "jsonpath={.status.phase}")
		return string(data), err
	}, "5m", "2s").Should(Equal(phase))
}

func (f *globalRegistryFixture) setCapability(enabled string) {
	applyGlobalRegistryObject(map[string]any{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]string{"name": capabilities.ConfigMapName, "namespace": utils.FeastControllerNamespace},
		"data":     map[string]string{capabilities.KeyFeatureStoreEnabled: "true", capabilities.KeyDataRegistryEnabled: enabled, capabilities.KeyDataRegistryNamespace: globalRegistryBackend},
	})
}

func (f *globalRegistryFixture) openProxy() {
	if f.closeForward != nil {
		closeForward := f.closeForward
		f.closeForward = nil
		closeForward()
	}
	// OpenShift may replace the fixture certificate with a service certificate.
	// Trust the actual serving certificate as well as the initial test CA.
	servingSecret, err := f.client.CoreV1().Secrets(globalRegistryBackend).Get(f.ctx, "feast-data-registry-data-registry-tls", metav1.GetOptions{})
	Expect(err).NotTo(HaveOccurred())
	tlsConfig := f.httpClient.Transport.(*http.Transport).TLSClientConfig.Clone()
	tlsConfig.RootCAs = tlsConfig.RootCAs.Clone()
	Expect(tlsConfig.RootCAs.AppendCertsFromPEM(servingSecret.Data[corev1.TLSCertKey])).To(BeTrue())
	f.httpClient.CloseIdleConnections()
	f.httpClient.Transport = &http.Transport{TLSClientConfig: tlsConfig}
	pods, err := f.client.CoreV1().Pods(globalRegistryBackend).List(f.ctx, metav1.ListOptions{LabelSelector: "feast.dev/name=data-registry,feast.dev/service-type=data-registry"})
	Expect(err).NotTo(HaveOccurred())
	var pod string
	for _, item := range pods.Items {
		if item.DeletionTimestamp == nil && item.Status.Phase == corev1.PodRunning {
			pod = item.Name
		}
	}
	Expect(pod).NotTo(BeEmpty())
	forward, err := utils.StartPortForward(f.ctx, globalRegistryBackend, pod, int(services.DataRegistryProxyPort), kubectlCommandTimeout, kubectlPollTimeout)
	Expect(err).NotTo(HaveOccurred())
	f.closeForward = func() { Expect(forward.Close()).To(Succeed()) }
	f.address = fmt.Sprintf("https://127.0.0.1:%d", forward.Port)
}

func (f *globalRegistryFixture) collectionPath(project string) string {
	return "/v1/" + project + "/namespaces"
}
func (f *globalRegistryFixture) assetPath(project string) string {
	return f.collectionPath(project) + "/matrix/volumes/asset"
}

func (f *globalRegistryFixture) request(ctx context.Context, token, method, path string, body any) (int, []byte, error) {
	var data []byte
	var err error
	// A new TokenRequest carries a distinct credential ID in TokenReview's
	// user extras, which are part of the proxy's SAR cache key. Keep the same
	// ServiceAccount and groups while evaluating the current phase's policy.
	for _, persona := range []globalRegistryPersona{f.viewer, f.admin, f.outsider} {
		if token != "" && token == persona.token {
			namespace := strings.TrimPrefix(persona.group, "system:serviceaccounts:")
			credential, tokenErr := f.client.CoreV1().ServiceAccounts(namespace).CreateToken(ctx, "persona", &authenticationv1.TokenRequest{}, metav1.CreateOptions{})
			if tokenErr != nil {
				return 0, nil, tokenErr
			}
			token = credential.Status.Token
			break
		}
	}
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, f.address+path, bytes.NewReader(data))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	response, err := f.httpClient.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = response.Body.Close() }()
	result, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, result, err
}

func (f *globalRegistryFixture) expectStatus(token, method, path string, body any, status int) {
	err := utils.CheckHTTPStatus(f.ctx, method, status, 2*time.Minute, 2*time.Second, func(ctx context.Context) (int, error) {
		actual, _, err := f.request(ctx, token, method, path, body)
		return actual, err
	})
	ExpectWithOffset(1, err).To(Succeed(), "%s %s", method, path)
}

func (f *globalRegistryFixture) expectRead(persona globalRegistryPersona, project string, status int) {
	f.expectStatus(persona.token, http.MethodGet, f.collectionPath(project), nil, status)
}

func (f *globalRegistryFixture) expectDescription(persona globalRegistryPersona, project, description string) {
	status, data, err := f.request(f.ctx, persona.token, http.MethodGet, f.assetPath(project), nil)
	Expect(err).NotTo(HaveOccurred())
	Expect(status).To(Equal(http.StatusOK))
	var asset struct {
		Properties map[string]string `json:"properties"`
	}
	Expect(json.Unmarshal(data, &asset)).To(Succeed())
	Expect(asset.Properties["description"]).To(Equal(description))
}

func (f *globalRegistryFixture) expectGrants(viewers, admins []string) {
	for _, project := range f.projects {
		expectEventuallyRoleBinding(project, "data-registry-global-viewer", "ClusterRole", services.DataRegistryViewerClusterRoleName, viewers, admins)
		expectEventuallyRoleBinding(project, "data-registry-global-admin", "ClusterRole", services.DataRegistryAdminClusterRoleName, admins)
		expectEventuallyRoleBinding(project, "data-registry-global-discovery", "Role", "data-registry-project-discovery", viewers, admins)
		expectEventuallyDiscoveryRole(project)
	}
}

func (f *globalRegistryFixture) expectNoGrants() {
	for _, project := range f.projects {
		expectEventuallyNoGlobalRegistryResources(project)
	}
}

func (f *globalRegistryFixture) checkPermissionMatrix() {
	for _, project := range f.projects {
		f.expectRead(f.viewer, project, http.StatusOK)
		f.expectRead(f.admin, project, http.StatusOK)
		f.expectRead(f.outsider, project, http.StatusForbidden)
		f.expectStatus(f.viewer.token, http.MethodPost, f.collectionPath(project), map[string]any{"namespace": []string{"viewer-must-not-create"}}, http.StatusForbidden)
		f.expectStatus(f.admin.token, http.MethodPost, f.collectionPath(project), map[string]any{"namespace": []string{"matrix"}}, http.StatusOK)
		f.expectStatus(f.admin.token, http.MethodPost, f.collectionPath(project)+"/matrix/volumes", map[string]any{"name": "asset", "format": "documents", "storage_location": "s3://test-bucket/", "properties": map[string]string{"description": project}}, http.StatusOK)
		f.expectStatus(f.viewer.token, http.MethodPatch, f.assetPath(project), map[string]any{"properties": map[string]string{"description": "forbidden"}}, http.StatusForbidden)
		f.expectStatus(f.viewer.token, http.MethodDelete, f.assetPath(project), nil, http.StatusForbidden)
		f.expectDescription(f.viewer, project, project)
	}
	for _, persona := range []globalRegistryPersona{f.viewer, f.admin, f.outsider} {
		f.expectRead(persona, f.privateProject, http.StatusForbidden)
	}
}

func (f *globalRegistryFixture) checkSecretAndRBACBoundaries() {
	for _, persona := range []globalRegistryPersona{f.viewer, f.admin, f.outsider} {
		for _, project := range f.projects {
			for _, permission := range []struct{ group, resource, verb string }{{"", "secrets", "list"}, {"", "secrets", "update"}, {"", "secrets", "patch"}, {rbacv1.GroupName, "rolebindings", "create"}} {
				result, err := persona.client.AuthorizationV1().SelfSubjectAccessReviews().Create(f.ctx, &authorizationv1.SelfSubjectAccessReview{Spec: authorizationv1.SelfSubjectAccessReviewSpec{ResourceAttributes: &authorizationv1.ResourceAttributes{Group: permission.group, Resource: permission.resource, Verb: permission.verb, Namespace: project}}}, metav1.CreateOptions{})
				Expect(err).NotTo(HaveOccurred())
				Expect(result.Status.Allowed).To(BeFalse(), "%s %s in %s must not be granted by registry roles", permission.verb, permission.resource, project)
			}
		}
	}
}
