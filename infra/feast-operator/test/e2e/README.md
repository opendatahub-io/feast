# Global Data Registry permission and lifecycle matrix

Run the focused matrix on a disposable cluster:

```sh
make test-global-registry-e2e
```

The normal `make test-e2e` suite also includes it, as an independent top-level
spec outside the remote-registry `Ordered` container. The Kind GitHub workflow
runs the focused matrix before the remaining E2E tests, so a remote-registry
failure cannot prevent its execution. The focused target sets
`FEAST_GLOBAL_REGISTRY_E2E_REQUIRED=true`, so an isolation-related skip is
a failure. Operator build/deployment
uses the existing suite setup; `RUN_ON_OPENSHIFT_CI` means the operator has
already been installed by the caller.

The fixture requires no platform Auth CRD, existing registry backend namespace,
existing platform capabilities configuration, or existing global projects/grants.
It creates its own Auth CRD and singleton
backend in `rhoai-data-registry`, two enrolled projects, an unrelated private
project, and three ServiceAccounts in separate identity namespaces. It never
changes an installed platform's Auth policy. It cleans up only its fixtures.

Projects enroll with `opendatahub.io/global-data-registry-project=true`.
Only lowercase `"true"` enrolls; `"false"` or label removal withdraws enrollment.
The matrix also checks that old namespace-name values and malformed values
withdraw managed access. To migrate a namespace-name label, overwrite it with
`"true"` using the enrollment command in the
[Data Registry guide](../../../../docs/how-to-guides/feast-operator/09-data-registry.md#global-registry-projects).

The backend uses a disposable SQLite SQL registry and a test TLS certificate.
Requests use the actual kube-rbac-proxy HTTPS listener through a port-forward,
verify that certificate, and carry real TokenRequest tokens. Auth groups are
the identities' `system:serviceaccounts:<namespace>` groups. Viewer/admin
access comes exclusively from controller-created bindings; a separate manual
curator binding is created only during its explicit preservation scenario.
Tokens and Secret contents are never printed.

Each HTTP check obtains a fresh token for the same ServiceAccount. Its
credential ID distinguishes the proxy's cached SAR decisions from earlier
phases while preserving the tested username and groups. This suite verifies
current policy with fresh authentication; it does not measure expiration of
cached authorizations for previously issued tokens.

Read checks poll under context deadlines while authorization converges. Mutating
requests run once: a lost response is reported as a transport failure, without
replaying a create or masking an unexpectedly allowed write. Port-forwarding
uses a cancellable `kubectl` process with separate startup and shutdown budgets;
an established forward remains available beyond the startup budget.

Regression tests for stalled upgrades, bounded shutdown, forwarding lifetime,
read cancellation, and lost create responses run without a cluster:

```sh
go test ./test/utils -run 'TestPortForward|TestCheckHTTPStatus'
```

The normal operator `make test` includes these helper tests.

| Scenario | Assertions |
| --- | --- |
| Before enrollment | Viewer/admin protected reads denied; no token returns 401. |
| Two enrolled projects | Viewer/admin reads succeed, viewer create/patch/delete denied, admin asset creation succeeds. |
| Tenant isolation | Identically named assets retain distinct metadata in each project; all personas are denied the private project. |
| Other privileges | SelfSubjectAccessReview denies Secret list/update/patch and RoleBinding creation for every persona. |
| Manual curator | Manual access survives label removal; managed viewer access is revoked; curator edit is read back after re-enrollment. |
| Label lifecycle | Removing a label or setting it to `"false"`, the old namespace name, or a malformed value revokes only that project's grants; `"true"` restores access and existing data. |
| Auth rotation | Old viewers/admins lose effective access across both projects; replacement groups receive the expected permissions and admin writes are read back. |
| Invalid/missing Auth | Previously active managed grants disappear; protected reads are denied; valid Auth restores grants. |
| Backend lifecycle | Disabling the platform capability or removing the annotation revokes grants; re-enabling restores access; deleting the CR revokes grants; a CR in a tenant namespace is rejected. |

Controller unit tests additionally cover platform capability disablement,
missing/invalid required configuration, terminating namespaces/CRs, Auth read
failures, resource ownership, drift repair, and cleanup error isolation.

This matrix does not validate identity-provider group claims, Dashboard project
selectors, or Secret-backed connection selectors. Those remain RHOAI browser
acceptance checks. It also does not test database durability across backend
replacement: its database is deliberately ephemeral.
