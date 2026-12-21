# Edge: AWS Load Balancer Controller + Envoy Gateway + the NLB-backed Gateway (k8s/platform/edge).
# Imported by the root justfile, which pins AWS_PROFILE/AWS_REGION. IAM role and ACM cert: infra/terraform/envs/eks-quark8s-1/edge.tf.

lbc_chart_version := "3.6.3"
envoy_gateway_version := "v1.10.0"

# Install/upgrade LBC and Envoy Gateway, apply the Gateway, and print the NLB hostname for the CNAME.
edge:
    #!/usr/bin/env bash
    set -euo pipefail
    out() { terraform -chdir={{tf_dir}} output -raw "$1"; }
    helm repo add eks https://aws.github.io/eks-charts >/dev/null 2>&1 || true
    helm repo update eks >/dev/null
    helm --kube-context {{cluster}} upgrade --install aws-load-balancer-controller eks/aws-load-balancer-controller \
        --version {{lbc_chart_version}} -n kube-system -f k8s/platform/edge/aws-load-balancer-controller.values.yaml \
        --set clusterName={{cluster}} --set region="$AWS_REGION" --set vpcId="$(out vpc_id)" --wait
    helm --kube-context {{cluster}} upgrade --install eg oci://docker.io/envoyproxy/gateway-helm \
        --version {{envoy_gateway_version}} -n envoy-gateway-system --create-namespace --wait
    # NLB -> Envoy TLS certificate. The NLB accepts any target certificate, so self-signed is enough; created once.
    if ! kubectl --context {{cluster}} -n envoy-gateway-system get secret edge-backend-tls >/dev/null 2>&1; then
        d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
        openssl req -x509 -newkey rsa:2048 -nodes -days 3650 -subj "/CN=edge.envoy-gateway-system" \
            -keyout "$d/key" -out "$d/crt" 2>/dev/null
        kubectl --context {{cluster}} -n envoy-gateway-system create secret tls edge-backend-tls --cert="$d/crt" --key="$d/key"
    fi
    sed -e "s|EDGE_ACM_CERT_ARN|$(out edge_acm_certificate_arns)|" \
        -e "s|agent-platform/edge=eks-quark8s-1|agent-platform/edge={{cluster}}|" k8s/platform/edge/gateway.yaml | kubectl --context {{cluster}} apply -f -
    kubectl --context {{cluster}} -n envoy-gateway-system wait gateway/edge --for=condition=Programmed --timeout=5m
    echo "NLB (the teams' Route 53 CNAMEs: just tf-plan && just tf-apply): $(kubectl --context {{cluster}} -n envoy-gateway-system get gateway edge -o jsonpath='{.status.addresses[0].value}')"
