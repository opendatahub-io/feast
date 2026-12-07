# Manifest lint profile registry for kube-linter.
#
# Include from the root Makefile (GNU Make):
#
#     include scripts/lint-manifests.mk
#
# One explicit target per deployment context calls the generic engine
# (scripts/lint-manifests.sh), which lints exactly one profile per
# invocation and never changes when profiles change. Targets are
# enumerated — not a pattern rule — so a mistyped profile name fails
# with "No rule to make target" instead of linting nothing.
#
# Per-profile failure level: findings fail by default. To make one
# profile advisory (findings warn; operational errors still fail), set an
# exported target-specific variable next to its target, with the rationale
# and re-arm path (delete the override line; tracking issue) in a comment:
#
#     # Vendored manifests; fixes are upstream (tracked in ISSUE-1).
#     # Re-arm: delete the override line.
#     # lint-manifests/vendored-rhai: export KUBE_LINTER_FAIL_ON_FINDINGS = false

LINT_PROFILES := odh rhoai

.PHONY: lint-manifests print-lint-profiles $(addprefix lint-manifests/,$(LINT_PROFILES))

# The two feast-operator overlays the ODH feast-module-operator actually
# deploys — OverlayFor in its feastoperator controller selects overlays/odh
# or overlays/rhoai by platform type. The kustomize pin matches this
# repository's operator Makefile (KUSTOMIZE_VERSION).

lint-manifests/odh:
	bash ./scripts/lint-manifests.sh odh infra/feast-operator/config/overlays/odh/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@v5.4.3 build --enable-helm infra/feast-operator/config/overlays/odh

lint-manifests/rhoai:
	bash ./scripts/lint-manifests.sh rhoai infra/feast-operator/config/overlays/rhoai/kustomization.yaml \
	  sigs.k8s.io/kustomize/kustomize/v5@v5.4.3 build --enable-helm infra/feast-operator/config/overlays/rhoai

lint-manifests: ## Lint every manifest profile (all run; fails afterwards)
	@failed=0; for profile in $(LINT_PROFILES); do \
	  $(MAKE) --no-print-directory lint-manifests/$$profile || failed=1; done; exit $$failed

print-lint-profiles: ## Print the lint profile list, one per line
	@printf '%s\n' $(LINT_PROFILES)
