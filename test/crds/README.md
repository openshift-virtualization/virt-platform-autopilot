# CRD Collection for Testing

This directory contains CRDs required for envtest and Kind testing.

CRDs are automatically fetched from upstream repositories using `hack/update-crds.sh`.

## Directory Structure

```
test/crds/
├── kubevirt/          # KubeVirt ecosystem CRDs
├── openshift/         # OpenShift platform CRDs
├── remediation/       # Medik8s remediation CRDs
├── operators/         # Third-party operator CRDs
├── observability/     # Cluster Observability Operator CRDs
├── oadp/              # OADP backup/restore CRDs
└── inflightoperations # InFlightOperations CRDs
```

## CRD Sources


### KubeVirt Ecosystem

**HyperConverged**
- Repository: https://github.com/kubevirt/hyperconverged-cluster-operator
- Branch: `main`
- Path: `deploy/crds/hco00.crd.yaml`
- Local: `kubevirt/hyperconverged-crd.yaml`

**HyperConverged**
- Repository: https://github.com/kubevirt/hyperconverged-cluster-operator
- Branch: `main`
- Path: `deploy/crds/kubevirt00.crd.yaml`
- Local: `kubevirt/kubevirt.yaml`


### OpenShift Platform

**MachineConfig**
- Repository: https://github.com/openshift/api
- Branch: `master`
- Path: `machineconfiguration/v1/zz_generated.crd-manifests/0000_80_machine-config_01_machineconfigs.crd.yaml`
- Local: `openshift/machineconfig-crd.yaml`

**MachineConfigPool**
- Repository: https://github.com/openshift/api
- Branch: `master`
- Path: `machineconfiguration/v1/zz_generated.crd-manifests/0000_80_machine-config_01_machineconfigpools.crd.yaml`
- Local: `openshift/machineconfigpool-crd.yaml`

**KubeletConfig**
- Repository: https://github.com/openshift/api
- Branch: `master`
- Path: `machineconfiguration/v1/zz_generated.crd-manifests/0000_80_machine-config_01_kubeletconfigs-Default.crd.yaml`
- Local: `openshift/kubeletconfig-crd.yaml`

**MachineConfiguration**
- Repository: https://github.com/openshift/api
- Branch: `master`
- Path: `operator/v1/zz_generated.crd-manifests/0000_80_machine-config_01_machineconfigurations-Default.crd.yaml`
- Local: `openshift/machineconfiguration-crd.yaml`

**Infrastructure**
- Repository: https://github.com/openshift/api
- Branch: `master`
- Path: `config/v1/zz_generated.crd-manifests/0000_10_config-operator_01_infrastructures-Default.crd.yaml`
- Local: `openshift/infrastructure-crd.yaml`

**KubeDescheduler**
- Repository: https://github.com/openshift/cluster-kube-descheduler-operator
- Branch: `main`
- Path: `manifests/kube-descheduler-operator.crd.yaml`
- Local: `openshift/operator.openshift.io_kubedeschedulers.yaml`


### OpenShift Monitoring

**AlertingRule**
- Repository: https://github.com/openshift/api
- Branch: `master`
- Path: `monitoring/v1/zz_generated.crd-manifests/0000_50_monitoring_01_alertingrules.crd.yaml`
- Local: `openshift/alertingrules-crd.yaml`


### OpenShift Logging

**ClusterLogForwarder**
- Repository: https://github.com/openshift/cluster-logging-operator
- Branch: `master`
- Path: `config/crd/bases/observability.openshift.io_clusterlogforwarders.yaml`
- Local: `observability/observability.openshift.io_clusterlogforwarders.yaml`


### Prometheus

**PrometheusRule**
- Repository: https://github.com/prometheus-operator/kube-prometheus
- Branch: `main`
- Path: `manifests/setup/0prometheusruleCustomResourceDefinition.yaml`
- Local: `prometheus/monitoring.coreos.com_prometheusrules.yaml`

**ServiceMonitor**
- Repository: https://github.com/prometheus-operator/kube-prometheus
- Branch: `main`
- Path: `manifests/setup/0servicemonitorCustomResourceDefinition.yaml`
- Local: `prometheus/monitoring.coreos.com_servicemonitors.yaml`


### Medik8s Remediation

**NodeHealthCheck**
- Repository: https://github.com/medik8s/node-healthcheck-operator
- Branch: `main`
- Path: `config/crd/bases/remediation.medik8s.io_nodehealthchecks.yaml`
- Local: `remediation/nodehealthchecks.remediation.medik8s.io.yaml`

**Self Node Remediation**
- Repository: https://github.com/medik8s/self-node-remediation
- Branch: `main`
- Path: `config/crd/bases/self-node-remediation.medik8s.io_selfnoderemediations.yaml`
- Local: `remediation/selfnoderemediations.self-node-remediation.medik8s.io.yaml`

**Fence Agents Remediation**
- Repository: https://github.com/medik8s/fence-agents-remediation
- Branch: `main`
- Path: `config/crd/bases/fence-agents-remediation.medik8s.io_fenceagentsremediations.yaml`
- Local: `remediation/fenceagentsremediations.fence-agents-remediation.medik8s.io.yaml`

**Storage Based Remediation**
- Repository: https://github.com/medik8s/storage-based-remediation
- Branch: `main`
- Path: `config/crd/bases/storage-based-remediation.medik8s.io_storagebasedremediationconfigs.yaml`
- Local: `remediation/storagebasedremediationconfigs.storage-based-remediation.medik8s.io.yaml`


### Third-Party Operators

**MTV (Forklift)**
- Repository: https://github.com/kubev2v/forklift
- Branch: `main`
- Path: `operator/config/crd/bases/forklift.konveyor.io_forkliftcontrollers.yaml`
- Local: `operators/forklift.konveyor.io_forkliftcontrollers.yaml`

**MetalLB**
- Repository: https://github.com/metallb/metallb-operator
- Branch: `main`
- Path: `config/crd/bases/metallb.io_metallbs.yaml`
- Local: `operators/metallb.io_metallbs.yaml`

**AAQ**
- Repository: https://github.com/kubevirt/hyperconverged-cluster-operator
- Branch: `main`
- Path: `deploy/crds/application-aware-quota00.crd.yaml`
- Local: `operators/aaq.kubevirt.io_aaqoperatorconfigs.yaml`

**NMState**
- Repository: https://github.com/nmstate/kubernetes-nmstate
- Branch: `main`
- Path: `bundle/manifests/nmstate.io_nmstates.yaml`
- Local: `operators/nmstate.io_nmstates.yaml`

**Node Maintenance Operator**
- Repository: https://github.com/medik8s/node-maintenance-operator
- Branch: `main`
- Path: `bundle/manifests/nodemaintenance.medik8s.io_nodemaintenances.yaml`
- Local: `operators/nodemaintenance.medik8s.io_nodemaintenances.yaml`


### InFlightOperations

**OperationRuleset**
- Repository: https://github.com/openshift-virtualization/inflightoperations
- Branch: `main`
- Path: `config/crd/bases/ifo.kubevirt.io_operationrulesets.yaml`
- Local: `inflightoperations/ifo.kubevirt.io_operationrulesets.yaml`


### Cluster Observability Operator

**Multiple CRDs** (Perses, UIPlugin, Monitoring)
- Repository: https://github.com/rhobs/observability-operator
- Branch: `main`
- Path: `bundle/manifests/*.yaml`
- Local: `observability/`
- Count: 7 files


### OADP (OpenShift API for Data Protection)

**Multiple CRDs** (Velero, DataProtection)
- Repository: https://github.com/openshift/oadp-operator
- Branch: `oadp-dev`
- Path: `bundle/manifests/*.yaml`
- Local: `oadp/`
- Count: 23 files


## Update Instructions

**Fetch latest CRDs from upstream:**
```bash
make update-crds
```

**Verify CRDs match upstream (CI check):**
```bash
make verify-crds
```

**Validate CRDs can be loaded:**
```bash
go test ./test/crd_test.go -v
```

## Usage in Tests

### envtest

```go
testEnv = &envtest.Environment{
    CRDDirectoryPaths: []string{
        filepath.Join("crds", "kubevirt"),
        filepath.Join("crds", "openshift"),
        filepath.Join("crds", "remediation"),
        filepath.Join("crds", "operators"),
        filepath.Join("crds", "observability"),
        filepath.Join("crds", "oadp"),
        filepath.Join("crds", "inflightoperations"),
    },
}
```

### Kind

```bash
kubectl apply --server-side -f test/crds/kubevirt/
kubectl apply --server-side -f test/crds/openshift/
kubectl apply --server-side -f test/crds/remediation/
kubectl apply --server-side -f test/crds/operators/
kubectl apply --server-side -f test/crds/observability/
kubectl apply --server-side -f test/crds/oadp/
kubectl apply --server-side -f test/crds/inflightoperations/
```

## Maintenance

This README is automatically generated by `hack/update-crds.sh`.
**Do not edit manually** - changes will be overwritten.

To add a new CRD:
1. Edit the `CRD_METADATA` array in `hack/update-crds.sh`
2. Run `make update-crds`
3. Commit both the new CRD file and updated README

