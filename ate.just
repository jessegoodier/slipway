# What Substrate needs from AWS on a cluster from infra/terraform. `just platform` installs it, like on any other cluster.
# Imported by the root justfile, which pins AWS_PROFILE/AWS_REGION. Inputs come from `terraform output`; see k8s/substrate/README.md.

# Create the Substrate DB roles and schema on RDS from inside the cluster. Idempotent; nothing to do for the bundled database.
substrate-db: _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    database=$(terraform -chdir={{tf_dir}} output -raw substrate_database)
    [ "$database" = rds ] || { echo "substrate_database is $database: nothing to bootstrap"; exit 0; }
    scripts/bootstrap_substrate_db.py --context {{cluster}} --profile {{AWS_PROFILE}} --region {{AWS_REGION}} --tf-dir {{tf_dir}}

# Copy the pinned release's gVisor tarballs to S3 and, with enable_ecr, its images to ECR, each only if it matches release.json.
substrate-mirror: _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    ecr=$(terraform -chdir={{tf_dir}} output -raw enable_ecr)
    assets=$(terraform -chdir={{tf_dir}} output -raw substrate_assets_bucket)
    if [ "$ecr" = true ]; then
        scripts/mirror_substrate.py images --apply --profile {{AWS_PROFILE}} --region {{AWS_REGION}}
    fi
    scripts/mirror_substrate.py gvisor --apply --profile {{AWS_PROFILE}} --region {{AWS_REGION}} --assets-bucket "$assets"

# Counter demo: create actor, hit it, sync suspend, check S3, resume, check state.
substrate-demo:
    scripts/substrate_counter_demo.py --context {{cluster}} --profile {{AWS_PROFILE}} --region {{AWS_REGION}}
