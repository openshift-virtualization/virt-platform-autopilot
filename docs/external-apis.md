# External API Surface

This document is review context for assets and rendering. It describes APIs that
Autopilot manages but does not define. It is not a compatibility promise or a
replacement for the CRD definitions under `test/crds/`.

## Dependency rule

Optional APIs are soft dependencies. An absent CRD, or an absent operator
namespace for a namespaced optional resource, must skip only the affected asset.
It must not fail the complete reconciliation or block unrelated assets.

Every asset gets a `RequiredCRD` derived from its template. Declare `gate_crd`
in `assets/active/metadata.yaml` when an asset uses a core API but must wait for
an additional operator API. Rendering conditions may also check a CRD enum when
compatibility depends on a specific value.

## Feature maturity derivation

Feature maturity is derived, not stored. `deriveFeatureMaturity` in
`pkg/assets/features.go` is the only authority; this section restates it so
reviewers and tooling classify changes the same way.

Resolve a feature's assets through both the `assets` and `groups` fields in
`assets/active/metadata.yaml`, then:

1. An explicit feature `maturity` of `dp` or `tp` wins.
2. Otherwise the feature is **DP** when any resolved asset has
   `install: opt-in`.
3. Otherwise the feature is **GA**: `maturity` is omitted and every resolved
   asset has `install: always`.

`always` and `opt-in` are the only install modes. A feature with `maturity`
omitted is therefore not automatically GA; a single `opt-in` asset makes it DP.

Only GA features may be configured without an opt-in gate. A DP or TP
feature must keep every entry point behind an opt-in: `install: opt-in` on
its assets and a matching `enablement` annotation in the feature entry.
CodeRabbit labels a PR `non-ga-ungated` when the post-change catalog violates
this rule.

`framework.maturity` is a separate axis describing the autopilot framework
itself. Never use it to classify an individual asset or feature.

A change that moves an existing feature between these states is a graduation;
introducing or removing a feature is not, because no transition occurred. A
new GA feature still needs release-process review. The `Release Type` field on
the feature's Jira Epic must match: `Dev Preview` for DP, `Tech Preview` for
TP, `GA` for GA. CodeRabbit performs an advisory comparison only when the Epic
and field are publicly readable. A cited child issue is resolved only through
its explicitly shown public parent/Epic relationship; manual approval remains
authoritative.

## APIs reviewed most often

### HyperConverged

`hco.kubevirt.io/v1`, kind `HyperConverged`, is the HCO managed by the golden
config asset. Reconcile it before dependent assets, then use the effective HCO
state in `RenderContext`. Preserve patches, ignored fields, unmanaged mode, root
exclusion, feature opt-ins, and the global autopilot opt-out.

### MachineConfig and MachineConfiguration

`machineconfiguration.openshift.io/v1`, kind `MachineConfig`, configures nodes
and can cause MCO rollouts and reboots. Preserve rollout coalescing. A bypass is
valid only with the documented Node Disruption Policy basis.

`operator.openshift.io/v1`, kind `MachineConfiguration`, is the cluster
singleton that carries Node Disruption Policy entries. Assets that declare
`node_disruption_policy` in metadata must use the matching policy asset and the
observed-generation barrier; do not infer rebootless behavior from a
MachineConfig change.

### Observability APIs

`monitoring.coreos.com/v1` `ServiceMonitor` and `PrometheusRule`, and
`perses.dev/v1alpha2` `PersesDashboard`, are optional operator APIs. Missing
CRDs skip only their assets. Do not make their absence a controller-wide error.

### Admission authorization shims

An owning operator may gate writes to an API it serves behind a second RBAC
check in a *virtual* API group: a group that serves no resources and exists
only as an authorization token. Real permission on the resource is not enough.
The write is intercepted, a SubjectAccessReview runs against the virtual group
in the request's namespace, and the write is denied when it fails.

Cluster Observability Operator 1.5.7 and later does this for Perses through
`authorization.observability.openshift.io`, so Autopilot's `perses.dev` grant
alone no longer authorizes its dashboards and datasources. The check runs on
dry-run applies too, so drift detection is denied along with the write.

These grants are declared in `pkg/rbac.authorizationShims` and emitted by
`make generate-rbac` for the protected resources the catalog actually manages.
Adding an operator that hardens this way is one entry. Confirm the covered
resources against the policy itself rather than inferring them from a denial
message, which names only the resource that happened to be written. For COO
the set is `protectedResources()` in `pkg/operator/admission.go` on the
`release-coo-1.5` branch; on a live cluster, read `matchConstraints` from
`oc get validatingadmissionpolicy <policy> -o yaml`.
`oc auth can-i` cannot answer this question, because it resolves the resource
through discovery and so always reports "no" for a virtual resource whether or
not the permission is held.

Granting the companion permission is not a bypass of the gate. The gate exists
to distinguish a deliberate grant from one OLM aggregated into `admin`/`edit`
without anyone deciding to, and the shim table is where that decision is
recorded.

### Kube Descheduler

`operator.openshift.io/v1`, kind `KubeDescheduler`, is optional and is gated by
the Kube Descheduler CRD. Keep the related PSI MachineConfig and dashboard
dependency behavior explicit; a cluster without the operator must still
reconcile all unrelated assets.

## Test CRDs are the pinned contract

`test/crds/` contains CRD definitions pinned for envtest and Kind coverage. It
is generated or synchronized contract data, not a place to hand-maintain API
behavior. Update it through the documented CRD synchronization workflow and
validate with `make verify-crds`. Tests that exercise Server-Side Apply, drift,
or managed-field ownership must use envtest rather than a fake client.
