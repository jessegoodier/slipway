# Landing page (website/). Imported by the root justfile, which pins AWS_PROFILE/AWS_REGION and the kube context.

# Apply the landing page; DNS and the apex cert come from edge.tf (`just tf-plan && just tf-apply`, then `just edge`).
website-deploy:
    #!/usr/bin/env bash
    set -euo pipefail
    domain=$(terraform -chdir={{tf_dir}} output -raw platform_domain)
    kubectl kustomize website | sed "s|quark8s\\.example\\.com|$domain|g" | kubectl --context {{cluster}} apply -f -
    kubectl --context {{cluster}} -n website rollout status deployment/website --timeout=2m
