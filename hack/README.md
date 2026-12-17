# Development Scripts

This directory contains scripts for local development and testing.

## Local Development with Kind

### Quick Start

```bash
# 1. Setup local Kind cluster with everything needed
make kind-setup

# 2. Deploy the operator
make deploy-local

# 3. View logs
make logs-local

# 4. Make code changes, then quick redeploy
make redeploy-local
```

### Container Runtime Support

The scripts automatically detect and support both Docker and Podman:

- **Docker**: Standard Kind workflow
- **Podman**: Automatically configures `KIND_EXPERIMENTAL_PROVIDER=podman`, and
  requires Kind v0.33.0 or newer. Podman 6 changed the `ps` label format that
  earlier Kind releases use to enumerate clusters, which makes an existing
  cluster look absent. The scripts check this and point at the upgrade.

### Available Make Targets

#### Cluster Management
```bash
make kind-setup          # Complete setup (create cluster + CRDs + mock HCO)
make kind-create         # Create cluster only
make kind-delete         # Delete cluster
make kind-status         # Check cluster status
```

#### Operator Deployment
```bash
make deploy-local        # Full deploy (build + load + deploy + wait)
make redeploy-local      # Quick redeploy (rebuild + restart)
make undeploy-local      # Remove operator
make kind-load           # Build and load image only
```

#### Debugging
```bash
make logs-local          # Tail operator logs
make status-local        # Show operator status
make debug-local         # Show all debugging info
```

#### Development Cycle
```bash
make dev-cycle           # Format + test + redeploy (fast iteration)
```

### Script Details

#### `kind-cluster.sh`

Manages Kind clusters with support for Docker and Podman.

**Usage:**
```bash
./hack/kind-cluster.sh {create|delete|list|status|setup|...}
```

**Commands:**
- `create` - Create a new Kind cluster
- `delete` - Delete the Kind cluster
- `list` - List all Kind clusters
- `status` - Check if cluster is running
- `setup` - Complete setup (create + install CRDs + mock HCO)
- `load-image <img>` - Load a container image into the cluster
- `export-kubeconfig` - Export kubeconfig for the cluster
- `install-crds` - Install CRDs into the cluster
- `create-mock-hco` - Create a mock HyperConverged instance

**Environment Variables:**
- `CLUSTER_NAME` - Name of the cluster (default: `virt-platform-autopilot`)
- `KIND_VERSION` - Version of Kind to install (default: `v0.20.0`)
- `KUBERNETES_VERSION` - Kubernetes version (default: `v1.28.0`)

**Examples:**
```bash
# Create cluster with custom name
CLUSTER_NAME=my-cluster ./hack/kind-cluster.sh create

# Use specific Kubernetes version
KUBERNETES_VERSION=v1.27.0 ./hack/kind-cluster.sh create

# Load custom image
./hack/kind-cluster.sh load-image myimage:latest
```

#### `deploy-local.sh`

Builds, loads, and deploys the operator to Kind cluster.

**Usage:**
```bash
./hack/deploy-local.sh {deploy|redeploy|undeploy|status|build|load}
```

**Commands:**
- `deploy` - Full deployment (build + load + deploy + wait)
- `redeploy` - Quick redeploy (rebuild + reload image + restart)
- `undeploy` - Remove operator from cluster
- `status` - Show operator status
- `build` - Build operator image only
- `load` - Load image into cluster only

**Environment Variables:**
- `CLUSTER_NAME` - Name of the cluster (default: `virt-platform-autopilot`)
- `IMAGE_NAME` - Operator image name (default: `virt-platform-autopilot:latest`)
- `NAMESPACE` - Operator namespace (default: `openshift-cnv`)

**Examples:**
```bash
# Deploy with custom image name
IMAGE_NAME=my-operator:dev ./hack/deploy-local.sh deploy

# Quick rebuild and restart
./hack/deploy-local.sh redeploy
```

#### `kind-config.yaml`

Kind cluster configuration with:
- 1 control-plane node (dual-role as worker)
- 1 additional worker node
- Port mappings for accessing services (30080, 30443)
- Custom networking (pod/service subnets)

### Typical Development Workflow

1. **Initial Setup:**
   ```bash
   make kind-setup
   ```

2. **Deploy Operator:**
   ```bash
   make deploy-local
   ```

3. **Watch Logs:**
   ```bash
   make logs-local
   ```

4. **Make Code Changes:**
   ```bash
   # Edit code...
   vim pkg/controller/platform_controller.go
   ```

5. **Quick Redeploy:**
   ```bash
   make redeploy-local
   ```

6. **Check Status:**
   ```bash
   make debug-local
   ```

7. **Iterate:**
   ```bash
   make dev-cycle  # Format + test + redeploy
   ```

### Testing with Mock HCO

A mock HyperConverged instance is created in the `openshift-cnv` namespace:

```bash
# View HCO
kubectl get hyperconverged -n openshift-cnv

# Edit HCO to test operator
kubectl edit hyperconverged kubevirt-hyperconverged -n openshift-cnv

# Test user annotations
kubectl annotate hyperconverged kubevirt-hyperconverged -n openshift-cnv \
  platform.kubevirt.io/patch='[{"op":"replace","path":"/spec/liveMigrationConfig/parallelMigrationsPerCluster","value":10}]'
```

### Troubleshooting

**Cluster won't start:**
```bash
# Check Docker/Podman is running
docker info  # or: podman info

# Delete and recreate cluster
make kind-delete
make kind-setup
```

**Image not loading:**
```bash
# Verify image exists
docker images | grep virt-platform-autopilot

# Manually load image
make kind-load
```

**Operator not starting:**
```bash
# Check pod status
kubectl get pods -n openshift-cnv

# View events
kubectl get events -n openshift-cnv --sort-by='.lastTimestamp'

# Describe pod
kubectl describe pod -n openshift-cnv -l app=virt-platform-autopilot

# Check logs
make logs-local
```

**CRDs missing:**
```bash
# Install CRDs manually
make kind-install-crds

# Verify CRDs
kubectl get crds | grep -E "hco|machine|descheduler"
```

### Clean Up

```bash
# Remove operator
make undeploy-local

# Delete cluster
make kind-delete
```

## Sync KubeVirt Metrics Exporter Assets

`sync-kme-assets.sh` fetches deploy manifests from
[kubevirt-metrics-exporter](https://github.com/openshift-virtualization/kubevirt-metrics-exporter)
on GitHub and copies them into `assets/active/kubevirt-metrics-exporter/`, applying an
autopilot-specific transform to the DaemonSet.

**Usage:**
```bash
make sync-kme-assets
make verify-kme-assets

# Or directly:
./hack/sync-kme-assets.sh
./hack/sync-kme-assets.sh --verify

# Test against a fork/PR branch:
KME_FORK=mygithubfork/kubevirt-metrics-exporter KME_BRANCH=mybranch ./hack/sync-kme-assets.sh --verify
```

All files are copied 1:1 from KME `deploy/` except the DaemonSet:

| KME source | Autopilot destination |
|---|---|
| `deploy/base/daemonset.yaml` | `kubevirt-metrics-exporter.yaml.tpl` |

After changing KME `deploy/`, run `make sync-kme-assets` in autopilot and commit the result.

## Sync the Audit Dashboard

`make sync-audit-dashboard` imports the latest OCP Audit Log Viewer file revision
from `perses/community-mixins` main and records its commit in the snapshot.
`make verify-audit-dashboard` checks that recorded commit, not mutable upstream
HEAD. `make test-audit-dashboard-sync` runs the updater's offline regression tests.
To regenerate a specific pin, use
`python3 hack/sync_audit_dashboard.py --ref=<full-commit-sha>`.

The daily **Update Audit Dashboard** workflow runs at 06:30 UTC, validates rendering
and API compatibility, and opens or refreshes one PR on the bot-owned
`auto/update-audit-dashboard` branch when the snapshot or its main base changes.
It uses the existing `AUTOMATION_APP_ID` and
`AUTOMATION_APP_PRIVATE_KEY` secrets so PR checks run normally. Review compatibility
before merging; installed clusters receive updates through an operator upgrade.
The sync preserves the nested Resource-query correction until upstream includes it
and fails if that query changes unexpectedly.
