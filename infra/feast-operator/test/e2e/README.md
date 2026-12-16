# Global Data Registry permission and lifecycle matrix

Run the focused matrix on a disposable cluster:

    make test-global-registry-e2e

The normal make test-e2e suite also includes it, as an independent top-level
spec outside the remote-registry Ordered container. The Kind GitHub workflow
runs the focused matrix before the remaining E2E tests, so a remote-registry
failure cannot prevent its execution. The focused target sets
FEAST_GLOBAL_REGISTRY_E2E_REQUIRED=true, so an isolation-related skip is a
failure. Operator build/deployment uses the existing suite setup;
RUN_ON_OPENSHIFT_CI means the operator has already been installed by the
caller.

The fixture requires no platform Auth CRD, existing registry backend namespace,
existing platform capabilities configuration, or existing global grants. It
creates its own Auth CRD and singleton backend in rhoai-data-registry, two
candidate projects, an unrelated private project, a configured Dashboard
namespace, and three ServiceAccounts in separate identity namespaces. It never
changes an installed platform's Auth policy. It cleans up only its fixtures.

The operator bootstraps the selection ConfigMap with an empty schema version 1
document. The fixture labels both candidate namespaces with the legacy
opendatahub.io/global-data-registry-project=true label and verifies that the
labels grant nothing. It then uses an Auth.adminGroups ServiceAccount token to
write the named selection ConfigMap directly. A disposable ClusterRole in the
fixture grants the admin group permission to edit only that ConfigMap. Project
eligibility is checked by looking up its Namespace and requiring it to be
Active and not terminating. The test covers single-project selection, A-to-B
movement, clear, invalid multi-project content, and status acknowledgment
freshness.

The selection ConfigMap's `data.selection.json` contains
`{"schemaVersion":1,"projects":[{"namespace":"project-name"}]}`; an empty
`projects` array clears the selection, and schema version 1 permits at most one
project. The operator writes `data-registry-global-project-status` with
`data.status.json` as a freshness acknowledgment for the observed selection
ConfigMap UID and resourceVersion, state (`ready`, `unset`, or `error`), and
observed Namespace UID. It also retains the last-approved selection tuple and
any required reapproval tuple. The status ConfigMap is operator-owned and is
not writable through the selection editor Role.

Diagnostics are published separately as the `GlobalDataRegistry` condition in
the existing `FeatureStore.status.conditions` list. The condition field and
status schema already exist in the FeatureStore API, so this feature does not
change the CRD.

The backend uses a disposable SQLite SQL registry and a test TLS certificate.
Requests use the actual kube-rbac-proxy HTTPS listener through a port-forward,
verify that certificate, and carry real TokenRequest tokens. Auth groups are
the identities' system:serviceaccounts:<namespace> groups. Viewer/admin access
comes exclusively from controller-created bindings; a separate manual curator
binding is created only during its explicit preservation scenario. Tokens and
Secret contents are never printed.

Each HTTP check obtains a fresh token for the same ServiceAccount. Its
credential ID distinguishes the proxy's cached SAR decisions from earlier
phases while preserving the tested username and groups. This suite verifies
current policy with fresh authentication; it does not measure expiration of
cached authorizations for previously issued tokens.

Read checks poll under context deadlines while authorization converges.
Mutating requests run once: a lost response is reported as a transport failure,
without replaying a create or masking an unexpectedly allowed write.
Port-forwarding uses a cancellable kubectl process with separate startup and
shutdown budgets; an established forward remains available beyond the startup
budget.

Regression tests for stalled upgrades, bounded shutdown, forwarding lifetime,
read cancellation, and lost create responses run without a cluster:

    go test ./test/utils -run 'TestPortForward|TestCheckHTTPStatus'

The normal operator make test includes these helper tests.

| Scenario | Assertions |
| --- | --- |
| Before selection | Viewer/admin protected reads denied; no token returns 401. |
| One selected project | Viewer/admin reads succeed, viewer create/patch/delete denied, admin asset creation succeeds. |
| Tenant isolation | All personas are denied the private project's catalog. |
| Other privileges | SelfSubjectAccessReview denies Secret list/update/patch and RoleBinding creation for every persona. |
| Selection editor | Auth.adminGroups can update only the selection ConfigMap; a viewer cannot read it; the status ConfigMap is outside the Role. |
| Selection lifecycle | Legacy labels grant nothing; selecting A then B moves managed bindings; clearing removes them; invalid multi-project JSON produces an error acknowledgment and no grants. |
| Manual curator | An unrelated administrator binding remains effective while Feast moves the selected project. |
| Auth rotation | Old viewers/admins lose effective access; replacement groups receive expected permissions. |
| Invalid/missing Auth | Previously active managed grants disappear; valid Auth restores them. |
| Backend lifecycle | Disabling the platform capability or removing the annotation revokes grants; re-enabling restores access; deleting the CR revokes grants; a CR in a tenant namespace is rejected. |

Controller unit tests additionally cover strict JSON/schema validation,
reserved names, missing or non-Active target Namespaces, selection Role scope,
missing acknowledgment reapproval, Namespace UID
replacement, status condition preservation, and cleanup of legacy
Feast-owned discovery grants.

This matrix does not validate identity-provider group claims, Dashboard project
selectors, or Secret-backed connection selectors. Those remain RHOAI browser
acceptance checks. It also does not test database durability across backend
replacement: its database is deliberately ephemeral.
