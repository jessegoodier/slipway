# Import from the root justfile with:  import 'images/images.just'
# All images are built for linux/amd64 (EKS worker nodes) even on arm64 Macs.

images_platform := "linux/amd64"
images_registry := "workspace"
images_tag := "dev"

# Build base, SRE and all persona images locally (tags: workspace/<name>:<tag>).
images-build:
    for t in base sre; do \
        docker buildx build --platform {{images_platform}} --target $t -f images/base/Containerfile \
            -t {{images_registry}}/$t:{{images_tag}} --load images/base || exit 1; \
    done
    for p in frontend-dev backend-dev sre-ops; do \
        docker buildx build --platform {{images_platform}} -f images/$p/Containerfile \
            --build-arg BASE_IMAGE={{images_registry}}/base:{{images_tag}} \
            ${GITHUB_TOKEN:+--secret id=github_token,env=GITHUB_TOKEN} \
            -t {{images_registry}}/$p:{{images_tag}} --load images/$p || exit 1; \
    done

# Lint every Containerfile with hadolint (skipped with a notice if not installed).
images-lint:
    #!/usr/bin/env bash
    set -euo pipefail
    command -v hadolint >/dev/null || { echo "hadolint not installed (brew install hadolint); skipping"; exit 0; }
    for f in images/*/Containerfile; do hadolint --config images/.hadolint.yaml "$f"; done

# Bump the agent ARGs (Claude Code, Bob, Codex, Pi, Kiro) to latest upstream and raise IMAGE_VERSION's patch.
# Quark follows QUARK_REF at image build time; it is not pinned here.
images-bump:
    scripts/image-bump-versions.py

# Bump the tool pins (every images/*/mise.toml, the Containerfile's tool ARGs) to releases at least 2 days old. Then images-bump for a new IMAGE_VERSION.
images-bump-tools *args:
    scripts/image-bump-tools.py {{args}}

# Build workspace/base and workspace/sre :<IMAGE_VERSION> and smoke-test them (versions, /versions.txt, quarkd, pairing, seeds).
images-base-test *args:
    scripts/image-build-test.py {{args}}

# Bump agents + quark to latest (new IMAGE_VERSION), then build and smoke-test the base image under the new tag.
images-update: images-bump images-base-test

# Push the tested images to your own registry and print the Helm values that use them. Others pull ours from ghcr.io.
images-push registry:
    scripts/image-push.py workspaces {{quote(registry)}}

# Build the services from this checkout, push them to your own registry and print the Helm values that use them.
services-push registry platform="linux/amd64":
    scripts/image-push.py services {{quote(registry)}} --platform {{platform}}

# Log docker in to this account's ECR (needs enable_ecr). A configured credHelper can't store a login and doesn't need one.
ecr-login: _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    registry=$(terraform -chdir={{tf_dir}} output -raw ecr_registry)
    jq -e --arg r "$registry" '.credHelpers[$r]' "${DOCKER_CONFIG:-$HOME/.docker}/config.json" >/dev/null 2>&1 \
        || aws ecr get-login-password | docker login --username AWS --password-stdin "$registry"
    echo "$registry"
