#!/usr/bin/env bash

set -e

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=hack/kind-version.sh
. "${SCRIPT_DIR}/kind-version.sh"

CLUSTER_NAME="${CLUSTER_NAME:-virt-platform-autopilot}"
IMAGE_NAME="${IMAGE_NAME:-virt-platform-autopilot:latest}"
NAMESPACE="${NAMESPACE:-openshift-cnv}"

# Colors for output
RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m' # No Color

log_info() {
    echo -e "${GREEN}[INFO]${NC} $1"
}

log_warn() {
    echo -e "${YELLOW}[WARN]${NC} $1"
}

log_error() {
    echo -e "${RED}[ERROR]${NC} $1"
}

# Check if cluster exists
check_cluster() {
    require_kind_version_for_podman "$(detect_runtime)"
    if ! kind get clusters 2>/dev/null | grep -q "^${CLUSTER_NAME}$"; then
        log_error "Cluster '$CLUSTER_NAME' not found"
        log_info "Run 'make kind-setup' to create the cluster"
        exit 1
    fi
    log_info "Using cluster: $CLUSTER_NAME"
}

# Detect container runtime
detect_runtime() {
    if command -v docker &> /dev/null && docker info &> /dev/null; then
        echo "docker"
    elif command -v podman &> /dev/null; then
        echo "podman"
    else
        log_error "Neither docker nor podman found"
        exit 1
    fi
}

# Build the operator image
build_image() {
    local runtime
    runtime=$(detect_runtime)
    log_info "Building operator image with $runtime: $IMAGE_NAME"

    if [ "$runtime" = "podman" ]; then
        podman build -t "$IMAGE_NAME" .
    else
        docker build -t "$IMAGE_NAME" .
    fi

    log_info "Image built successfully"
}

# Load image into Kind cluster
load_image() {
    log_info "Loading image into Kind cluster"

    # Kind uses docker for loading images, even with podman
    # If using podman, we need to save and load the image
    if [ "$(detect_runtime)" = "podman" ]; then
        log_info "Saving image from podman and loading into kind"
        # Podman prefixes images with localhost/, we need to handle both variants
        local podman_image="localhost/$IMAGE_NAME"
        if podman image exists "$podman_image"; then
            podman save "$podman_image" | kind load image-archive /dev/stdin --name "$CLUSTER_NAME"
        else
            podman save "$IMAGE_NAME" | kind load image-archive /dev/stdin --name "$CLUSTER_NAME"
        fi
    else
        kind load docker-image "$IMAGE_NAME" --name "$CLUSTER_NAME"
    fi

    log_info "Image loaded successfully"
}

# Create namespace
create_namespace() {
    log_info "Creating namespace: $NAMESPACE"
    kubectl create namespace "$NAMESPACE" \
        --context "kind-$CLUSTER_NAME" \
        --dry-run=client -o yaml | kubectl apply --context "kind-$CLUSTER_NAME" -f -
}

# Install HCO CRD (required for operator to start)
install_hco_crd() {
    log_info "Installing HCO CRD"
    kubectl apply --server-side --context "kind-$CLUSTER_NAME" -f test/crds/kubevirt/hyperconverged-crd.yaml

    # Wait for CRD to be established.
    # kubectl wait can fail immediately after apply if .status.conditions is still
    # nil (before the CRD controller populates it), so retry until it succeeds.
    log_info "Waiting for HCO CRD to be established..."
    local deadline=$((SECONDS + 60))
    until kubectl wait --for condition=established --timeout=5s \
        crd/hyperconvergeds.hco.kubevirt.io \
        --context "kind-$CLUSTER_NAME" 2>/dev/null; do
        if [ $SECONDS -ge $deadline ]; then
            log_error "HCO CRD failed to become established"
            return 1
        fi
        sleep 2
    done
    log_info "HCO CRD installed successfully"
}

# Create the metrics serving-cert secret.
# On OpenShift the service-ca operator mints this secret automatically; Kind has
# no service-ca, so we generate a self-signed serving certificate here. Without
# it the operator keeps its HTTPS/mTLS metrics endpoint disabled (it never falls
# back to plaintext), and the e2e metric-reading helpers cannot scrape it.
create_metrics_serving_cert() {
    local secret_name="virt-platform-autopilot-metrics-tls"
    local svc_dns="virt-platform-autopilot-metrics.${NAMESPACE}.svc"

    if kubectl get secret "$secret_name" -n "$NAMESPACE" \
        --context "kind-$CLUSTER_NAME" >/dev/null 2>&1; then
        log_info "Metrics serving-cert secret already exists"
        return 0
    fi

    if ! command -v openssl >/dev/null 2>&1; then
        log_error "openssl is required to mint the Kind metrics serving certificate but was not found in PATH"
        log_error "install it (e.g. 'sudo dnf install openssl' / 'sudo apt-get install openssl') and re-run"
        return 1
    fi

    log_info "Generating self-signed metrics serving certificate for Kind"
    local tmpdir
    tmpdir="$(mktemp -d)"
    trap 'rm -rf "$tmpdir"' RETURN

    openssl req -x509 -newkey rsa:2048 -nodes \
        -keyout "$tmpdir/tls.key" -out "$tmpdir/tls.crt" -days 3650 \
        -subj "/CN=${svc_dns}" \
        -addext "subjectAltName=DNS:${svc_dns},DNS:${svc_dns}.cluster.local" >/dev/null 2>&1

    kubectl create secret tls "$secret_name" \
        --cert="$tmpdir/tls.crt" --key="$tmpdir/tls.key" \
        -n "$NAMESPACE" --context "kind-$CLUSTER_NAME"

    log_info "Metrics serving-cert secret created"
}

# Deploy operator manifests
deploy_operator() {
    log_info "Deploying operator manifests"

    # Apply RBAC (skip kustomization.yaml)
    kubectl apply --context "kind-$CLUSTER_NAME" -f config/rbac/service_account.yaml
    kubectl apply --context "kind-$CLUSTER_NAME" -f config/rbac/role.yaml
    kubectl apply --context "kind-$CLUSTER_NAME" -f config/rbac/role_binding.yaml
    kubectl apply --context "kind-$CLUSTER_NAME" -f config/rbac/role_inspection.yaml
    kubectl apply --context "kind-$CLUSTER_NAME" -f config/rbac/inspection_role_binding.yaml

    # Determine the actual image name to use
    # Podman prefixes with localhost/, so we need to use that in the deployment
    local deploy_image="$IMAGE_NAME"
    if [ "$(detect_runtime)" = "podman" ] && [[ "$IMAGE_NAME" != localhost/* ]]; then
        deploy_image="localhost/$IMAGE_NAME"
    fi

    # Update image in deployment manifest and apply
    sed "s|image:.*|image: $deploy_image|" config/manager/manager.yaml | \
        sed "s|imagePullPolicy:.*|imagePullPolicy: Never|" | \
        kubectl apply --context "kind-$CLUSTER_NAME" -f -

    log_info "Operator deployed successfully"
}

# Deploy operator manifests for E2E tests (without leader election)
deploy_operator_e2e() {
    log_info "Deploying operator for E2E tests (leader election disabled)"

    # Determine the actual image name to use
    # Podman prefixes with localhost/, so we need to use that in the deployment
    local deploy_image="$IMAGE_NAME"
    if [ "$(detect_runtime)" = "podman" ] && [[ "$IMAGE_NAME" != localhost/* ]]; then
        deploy_image="localhost/$IMAGE_NAME"
    fi

    # Use E2E kustomization overlay and patch the image
    kubectl kustomize config/e2e | \
        sed "s|image:.*|image: $deploy_image|" | \
        sed "s|imagePullPolicy:.*|imagePullPolicy: Never|" | \
        kubectl apply --context "kind-$CLUSTER_NAME" -f -

    log_info "Operator deployed successfully (E2E mode)"
}

# Wait for operator to be ready
wait_for_operator() {
    log_info "Waiting for operator to be ready..."

    kubectl wait --for=condition=available --timeout=120s \
        deployment/virt-platform-autopilot \
        -n "$NAMESPACE" \
        --context "kind-$CLUSTER_NAME" || {
        log_warn "Operator did not become ready in time"
        log_info "Check logs with: make logs-local"
        make logs-local
        return 1
    }

    log_info "Operator is ready"
}

# Show operator status
show_status() {
    log_info "Operator status:"
    kubectl get pods -n "$NAMESPACE" --context "kind-$CLUSTER_NAME"
    echo ""
    log_info "To view logs, run: make logs-local"
}

# Undeploy operator
undeploy_operator() {
    log_info "Undeploying operator"

    kubectl delete --context "kind-$CLUSTER_NAME" -f config/manager/manager.yaml --ignore-not-found=true
    kubectl delete --context "kind-$CLUSTER_NAME" -f config/rbac/role_binding.yaml --ignore-not-found=true
    kubectl delete --context "kind-$CLUSTER_NAME" -f config/rbac/inspection_role_binding.yaml --ignore-not-found=true
    kubectl delete --context "kind-$CLUSTER_NAME" -f config/rbac/role_inspection.yaml --ignore-not-found=true
    kubectl delete --context "kind-$CLUSTER_NAME" -f config/rbac/role.yaml --ignore-not-found=true
    kubectl delete --context "kind-$CLUSTER_NAME" -f config/rbac/service_account.yaml --ignore-not-found=true

    log_info "Operator undeployed"
}

# Main deployment flow
deploy() {
    check_cluster
    build_image
    load_image
    create_namespace
    create_metrics_serving_cert
    install_hco_crd
    deploy_operator
    wait_for_operator
    show_status

    echo ""
    log_info "✓ Deployment complete!"
    echo ""
    log_info "Next steps:"
    echo "  - View logs: make logs-local"
    echo "  - Check HCO: kubectl get hyperconverged -n openshift-cnv"
    echo "  - Watch operator: kubectl get pods -n $NAMESPACE -w"
}

# Quick redeploy (rebuild + reload image only)
redeploy() {
    check_cluster
    build_image
    load_image

    log_info "Restarting operator pods"
    kubectl rollout restart deployment/virt-platform-autopilot \
        -n "$NAMESPACE" \
        --context "kind-$CLUSTER_NAME"

    wait_for_operator
    show_status
}

# Deploy with pre-built image (skips build step)
# Used by E2E tests where image is already built
deploy_prebuilt() {
    check_cluster
    load_image
    create_namespace
    create_metrics_serving_cert
    install_hco_crd
    deploy_operator_e2e  # Use E2E deployment (no leader election)
    wait_for_operator
    show_status

    echo ""
    log_info "✓ Deployment complete!"
    echo ""
    log_info "Next steps:"
    echo "  - View logs: make logs-local"
    echo "  - Check HCO: kubectl get hyperconverged -n openshift-cnv"
}

# Main script
case "${1:-deploy}" in
    deploy)
        deploy
        ;;
    deploy-prebuilt)
        deploy_prebuilt
        ;;
    redeploy)
        redeploy
        ;;
    undeploy)
        check_cluster
        undeploy_operator
        ;;
    status)
        check_cluster
        show_status
        ;;
    build)
        build_image
        ;;
    load)
        check_cluster
        load_image
        ;;
    *)
        echo "Usage: $0 {deploy|deploy-prebuilt|redeploy|undeploy|status|build|load}"
        echo ""
        echo "Commands:"
        echo "  deploy          Full deployment (build + load + deploy + wait)"
        echo "  deploy-prebuilt Deploy with pre-built image (load + deploy + wait)"
        echo "  redeploy        Quick redeploy (rebuild + reload image + restart)"
        echo "  undeploy        Remove operator from cluster"
        echo "  status          Show operator status"
        echo "  build           Build operator image only"
        echo "  load            Load image into cluster only"
        exit 1
        ;;
esac
