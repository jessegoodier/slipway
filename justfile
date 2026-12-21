set dotenv-load

# slipway on any cluster: platform.just. On this machine: kind.just. The recipes here, and in ate.just and edge.just, build an
# EKS cluster in AWS for it (infra/terraform). Start with docs/install.md.

# Optional tfvars file outside tf_dir (e.g. `just tf_vars=temp/new-poc/terraform.tfvars up` or `TF_VARS=...`).
# When set, cluster_name/aws_profile/region in that file drive the just recipes and Terraform backend/var-file.
tf_vars := env("TF_VARS", "")
_tf_vars_abs := if tf_vars != "" { absolute_path(tf_vars) } else { "" }
export TF_VARS := _tf_vars_abs

tf_dir := "infra/terraform/envs/eks-quark8s-1"

_tfvars_read := '''
k="$1"; dir="$2"; explicit="$3"
read_file() {
  [ -f "$1" ] || return 0
  awk -F= -v k="$k" '/^[[:space:]]*($|#|\/\/)/{next}{n=$1;gsub(/^[[:space:]]+|[[:space:]]+$/,"",n);if(n==k){v=substr($0,index($0,"=")+1);if(match(v,/"[^"]*"/))o=substr(v,RSTART+1,RLENGTH-2)}}END{if(o!="")print o}' "$1"
}
{
  if [ -n "$dir" ] && [ -d "$dir" ]; then
    for f in "$dir"/*.local.auto.tfvars; do
      read_file "$f"
    done
  fi
  if [ -n "$explicit" ]; then
    read_file "$explicit"
  fi
} | tail -n1
'''

_cluster_from_vars := shell(_tfvars_read, "cluster_name", tf_dir, _tf_vars_abs)
_profile_from_vars := shell(_tfvars_read, "aws_profile", tf_dir, _tf_vars_abs)
_region_from_vars := shell(_tfvars_read, "region", tf_dir, _tf_vars_abs)

# Use the default AWS profile and region for the managed AWS recipes unless overridden by tf_vars.
export AWS_PROFILE := if _profile_from_vars != "" { _profile_from_vars } else { "default" }
export AWS_REGION := if _region_from_vars != "" { _region_from_vars } else { "us-east-1" }
export AWS_DEFAULT_REGION := AWS_REGION

cluster := if _cluster_from_vars != "" { _cluster_from_vars } else { "eks-quark8s-1" }

import? 'images/images.just'
import 'ate.just'
import 'edge.just'
import 'platform.just'
import 'monitoring.just'
import 'kind.just'
import 'website/website.just'

default:
    @just --list

# Logs in (browser) when run from a terminal and the pinned profile's credentials are missing or expired; fails otherwise.
[private]
_aws-login:
    #!/usr/bin/env bash
    aws sts get-caller-identity >/dev/null 2>&1 && exit 0
    echo "AWS profile {{AWS_PROFILE}} is not logged in." >&2
    [ -t 0 ] || exit 1
    aws login --profile {{AWS_PROFILE}} && aws sts get-caller-identity >/dev/null

# Resolve the state bucket from the selected account, with a local override for existing buckets.
[private]
_tf-state-bucket:
    #!/usr/bin/env bash
    set -euo pipefail
    if [[ -n "${QUARK8S_STATE_BUCKET:-}" ]]; then
        printf '%s\n' "$QUARK8S_STATE_BUCKET"
    else
        account=$(aws sts get-caller-identity --query Account --output text)
        [[ "$account" =~ ^[0-9]{12}$ ]]
        printf 'agent-platform-tfstate-%s\n' "$account"
    fi

# One-time: create the versioned, encrypted, private S3 bucket for Terraform state.
tf-bootstrap: _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    bucket=$(just _tf-state-bucket)
    aws s3api head-bucket --bucket "$bucket" 2>/dev/null || aws s3api create-bucket --bucket "$bucket"
    aws s3api put-bucket-versioning --bucket "$bucket" --versioning-configuration Status=Enabled
    aws s3api put-bucket-encryption --bucket "$bucket" --server-side-encryption-configuration '{"Rules":[{"ApplyServerSideEncryptionByDefault":{"SSEAlgorithm":"AES256"}}]}'
    aws s3api put-public-access-block --bucket "$bucket" --public-access-block-configuration BlockPublicAcls=true,IgnorePublicAcls=true,BlockPublicPolicy=true,RestrictPublicBuckets=true
    aws s3api put-bucket-tagging --bucket "$bucket" --tagging 'TagSet=[{Key=Project,Value=agent-platform},{Key=ManagedBy,Value=just}]'

[private]
_check-tf-vars:
    #!/usr/bin/env bash
    set -euo pipefail
    [ -z "${TF_VARS:-}" ] || [ -f "$TF_VARS" ] || { echo "tf_vars file not found: $TF_VARS" >&2; exit 1; }

# Bedrock is off unless enable_bedrock = true. An environment that already runs it must opt in, or this plan would
# delete its proxy and invoker roles, Pod Identity association and budget. The prompt-log bucket's prevent_destroy
# would stop that plan too, but with an error that does not say why. `BEDROCK_REMOVE=yes just ...` removes it on purpose.
[private]
_bedrock-guard: _check-tf-vars _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    {{ if _tf_vars_abs != "" { "var_file=(-var-file='" + _tf_vars_abs + "')" } else { "var_file=()" } }}
    enabled=$(echo 'var.enable_bedrock' | terraform -chdir={{tf_dir}} console "${var_file[@]}")
    if [ "$enabled" = "true" ] || [ "${BEDROCK_REMOVE:-}" = "yes" ]; then
        exit 0
    fi
    state=$(terraform -chdir={{tf_dir}} state list)
    # Either address: state applied before enable_bedrock existed has no [0] yet (finops.tf moves it).
    if grep -Eqx 'aws_iam_role\.bedrock_invoker(\[0\])?' <<<"$state"; then
        echo "Bedrock is set up in {{cluster}}'s state, but enable_bedrock is not true." >&2
        echo "To keep it, add to your tfvars: enable_bedrock = true, and bedrock = true for each team that uses it." >&2
        echo "To remove it on purpose, rerun with BEDROCK_REMOVE=yes (the prompt-log bucket keeps prevent_destroy)." >&2
        exit 1
    fi

# Checks every Terraform plan or apply runs first.
[private]
_tf-preflight: _bedrock-guard _ecr-adopt

# An ECR repository that already exists is reused: the next plan imports it and leaves its images in place.
# A mutable one cannot be reused. It is not deleted unless the operator types yes at the prompt.
[private]
_ecr-adopt: _check-tf-vars _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    {{ if _tf_vars_abs != "" { "var_file=(-var-file='" + _tf_vars_abs + "')" } else { "var_file=()" } }}
    import_file={{tf_dir}}/zz_ecr_import.tf
    names=$(printf '%s\n' 'jsonencode(sort(tolist(local.ecr_repos)))' \
        | terraform -chdir={{tf_dir}} console "${var_file[@]}" | jq -r 'fromjson | .[]')
    state=$(terraform -chdir={{tf_dir}} state list)
    if [ -z "$names" ] && grep -q '^aws_ecr_repository\.this' <<<"$state"; then
        echo "{{cluster}} has ECR repositories, but enable_ecr is not true, so the plan would fail on their prevent_destroy." >&2
        echo "Add enable_ecr = true to your tfvars, or forget them and leave them in AWS:" >&2
        echo "  terraform -chdir={{tf_dir}} state rm aws_ecr_repository.this aws_ecr_lifecycle_policy.this" >&2
        exit 1
    fi
    existing=$(aws ecr describe-repositories --output json)
    adopt=()
    for name in $names; do
        addr="aws_ecr_repository.this[\"${name}\"]"
        if grep -Fxq "$addr" <<<"$state"; then
            continue
        fi
        repo=$(jq -c --arg n "$name" '.repositories[] | select(.repositoryName == $n)' <<<"$existing")
        [ -n "$repo" ] || continue
        mutability=$(jq -r '.imageTagMutability' <<<"$repo")
        if [ "$mutability" != "IMMUTABLE" ]; then
            echo "ECR repository ${name} already exists and is ${mutability}." >&2
            echo "It stays unless you type yes. Deleting it removes its images." >&2
            if [ ! -r /dev/tty ]; then
                echo "No terminal to confirm. Left ${name} in place." >&2
                echo "To replace it: aws ecr delete-repository --repository-name ${name} --force" >&2
                exit 1
            fi
            read -r -p "Delete ${name}? Type yes: " answer </dev/tty
            if [ "$answer" != "yes" ]; then
                echo "left ${name} in place" >&2
                exit 1
            fi
            aws ecr delete-repository --repository-name "$name" --force >/dev/null
            echo "deleted ${name}"
            continue
        fi
        echo "reusing existing ECR repository ${name}"
        adopt+=("$name")
    done
    if [ ${#adopt[@]} -eq 0 ]; then
        rm -f "$import_file"
        exit 0
    fi
    {
        echo "# Generated by just _ecr-adopt. The next apply imports these repositories and does not delete them."
        echo "# Removed once they are in state. Do not edit."
        echo "import {"
        echo "  for_each = toset(["
        for name in "${adopt[@]}"; do
            printf '    "%s",\n' "$name"
        done
        echo "  ])"
        echo "  to = aws_ecr_repository.this[each.key]"
        echo "  id = each.key"
        echo "}"
    } > "$import_file"

tf-init *flags: _check-tf-vars _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    bucket=$(just _tf-state-bucket)
    terraform -chdir={{tf_dir}} init -upgrade \
        -backend-config="bucket=$bucket" \
        -backend-config="key={{cluster}}/terraform.tfstate" \
        -backend-config="region={{AWS_REGION}}" \
        -backend-config="profile={{AWS_PROFILE}}" \
        {{flags}}

# Plans keep the current awake/asleep state; only `sleep` and `wake` change it.
tf-plan: _check-tf-vars _aws-login _tf-preflight
    #!/usr/bin/env bash
    set -euo pipefail
    var_file=()
    [ -n "${TF_VARS:-}" ] && var_file=(-var-file="$TF_VARS")
    terraform -chdir={{tf_dir}} plan "${var_file[@]}" -var hibernate="$(just _hibernated)" -out=tfplan

tf-apply: _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    terraform -chdir={{tf_dir}} apply tfplan
    rm -f {{tf_dir}}/zz_ecr_import.tf

# No tf-destroy/down on purpose: data stores, KMS keys, secrets and ECR carry `prevent_destroy`, so `terraform destroy`
# fails at plan time. Use `just sleep`. Deleting the environment for good means removing those guards in a reviewed commit.

# true while asleep: the state has RDS but there is no cluster. A fresh build (no state yet) counts as awake.
# Any other error (expired credentials, throttling) fails instead of guessing, since `true` would plan a teardown.
[private]
_hibernated:
    #!/usr/bin/env bash
    set -euo pipefail
    if err=$(aws eks describe-cluster --name {{cluster}} 2>&1 >/dev/null); then echo false; exit; fi
    grep -q ResourceNotFoundException <<<"$err" || { echo "$err" >&2; exit 1; }
    if terraform -chdir={{tf_dir}} state list | grep -Eqx 'aws_db_instance\.substrate(\[0\])?'; then echo true; else echo false; fi

# The EKS API is private: this context opens an SSM tunnel when kubectl or helm needs one (scripts/eks_tunnel.py).
kubeconfig: _aws-login
    scripts/eks_tunnel.py kubeconfig --cluster {{cluster}} --profile {{AWS_PROFILE}} --region {{AWS_REGION}}

# Verify Substrate prerequisites: PodCertificateRequest + ClusterTrustBundle served.
verify-k8s-apis:
    kubectl --context {{cluster}} version
    kubectl --context {{cluster}} api-versions | grep -E '^certificates.k8s.io/' || true
    kubectl --context {{cluster}} api-resources --api-group=certificates.k8s.io -o wide

# Write platform.yaml and each team's teams/<team>.aws.yaml (and -bedrock.aws.yaml) from Terraform's outputs. Yours stay: only
# files this recipe wrote are replaced.
[doc("Write platform.yaml and teams/*.aws.yaml from Terraform's outputs.")]
aws-config: _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    mark="# Written by \`just aws-config\` from infra/terraform. Change your tfvars instead."
    out() { terraform -chdir={{tf_dir}} output -json "$1"; }
    write() {
        if [ -f "$1" ] && ! head -n1 "$1" | grep -Fxq "$mark"; then
            echo "$1 was not written by just aws-config; move it away first" >&2; exit 1
        fi
        { echo "$mark"; cat; } > "$1.tmp" && mv "$1.tmp" "$1"
    }
    mkdir -p teams
    terraform -chdir={{tf_dir}} output -raw platform_yaml | write "$PLATFORM"
    values=$(out team_values) bedrock=$(out team_bedrock_values)
    rm -f teams/*-bedrock.aws.yaml # a team may have lost it
    for team in $(jq -r 'keys[]' <<<"$values"); do jq ".$team" <<<"$values" | write "teams/$team.aws.yaml"; done
    for team in $(jq -r 'keys[]' <<<"$bedrock"); do jq ".$team" <<<"$bedrock" | write "teams/$team-bedrock.aws.yaml"; done
    echo "wrote $PLATFORM and teams/*.aws.yaml"

# Create the AWS infrastructure and kubeconfig; nothing in the cluster (`just up-all` does both). Your tfvars:
# infra/terraform/envs/eks-quark8s-1/example.tfvars.
[doc("Create the AWS infrastructure and kubeconfig, nothing in the cluster.")]
up: _aws-login tf-bootstrap tf-init tf-plan tf-apply kubeconfig verify-k8s-apis

# Terraform, then everything slipway needs in the cluster: edge, Substrate, the teams, monitoring, website and DNS. Teams without
# values or an OIDC client are named, not deployed. Each Terraform apply asks first; `just up-all yes` skips those prompts.
[doc("Create the AWS infrastructure and deploy everything on it. `just up-all yes` skips Terraform prompts.")]
up-all approve="": _check-tf-vars _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    just tf-bootstrap
    just tf-init
    just _awake {{ quote(approve) }}
    just _deploy-cluster {{ quote(approve) }} up

# Terraform with the cluster awake.
[private]
_awake approve="": _tf-preflight
    #!/usr/bin/env bash
    set -euo pipefail
    approve={{ quote(approve) }}
    [ -z "$approve" ] || [ "$approve" = "yes" ] || { echo "approve must be empty or 'yes', not '$approve'" >&2; exit 1; }
    var_file=()
    [ -n "${TF_VARS:-}" ] && var_file=(-var-file="$TF_VARS")
    terraform -chdir={{tf_dir}} apply "${var_file[@]}" -var hibernate=false {{ if approve == "yes" { "-auto-approve" } else { "" } }}
    rm -f {{tf_dir}}/zz_ecr_import.tf

# Shared by `up-all` and `wake` (mode). DNS comes last: until then nobody can sign in, so a woken team's database is back before
# anyone writes to the new one.
[private]
_deploy-cluster approve mode: _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    just kubeconfig
    just verify-k8s-apis
    just aws-config
    kubectl --context {{cluster}} apply -f k8s/platform/monitoring/storageclass.yaml # gp3, also for the databases
    just edge
    [ {{mode}} = wake ] || just substrate-mirror
    just platform
    [ {{mode}} != wake ] || just _teams-restore restore-config
    just teams-deploy
    [ {{mode}} != wake ] || just _teams-restore restore-db
    just website-deploy
    just monitoring
    just netpol
    just _awake {{ quote(approve) }} # the teams' CNAMEs need the NLB `just edge` created
    terraform -chdir={{tf_dir}} output -json team_values | jq -r '.[] | "https://\(.hostname)"'

# Where `sleep` keeps the teams' Secrets and databases: next to Terraform's state, in a private, versioned bucket that no role in
# the cluster can read.
[private]
_team-state-url:
    @echo "s3://$(just _tf-state-bucket)/{{cluster}}/teams"

# Bring back what `sleep` saved, for the teams that are deployed.
[private]
_teams-restore what: _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    umask 077
    d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
    aws s3 cp --recursive --only-show-errors "$(just _team-state-url)" "$d"
    for team in $({{_platform}} show teams); do
        [ -f "$d/$team.secrets.json" ] || { echo "$team: nothing saved, so it starts empty"; continue; }
        if [ {{what}} = restore-db ] && ! { [ -f "$d/$team.dump" ] && kubectl --context {{cluster}} -n "slipway-$team" get deployment workspace-gateway >/dev/null 2>&1; }; then
            echo "$team: no database to restore"; continue
        fi
        scripts/team_state.py --context {{cluster}} {{what}} "$d" "$team"
    done

# Hibernate: block the edge, suspend every workspace to S3, save each team's Secrets and database, then destroy EKS (control
# plane, nodes, Pod Identity associations) and the NAT. Kept: RDS (running), S3, KMS, Secrets Manager, ECR, ACM, IAM, VPC.
# Terraform shows the plan and asks before destroying anything; `prevent_destroy` stops it if a data store is in it.
[doc("Hibernate: suspend every workspace to S3, save the teams' databases, destroy EKS + NAT.")]
[confirm("Hibernate the cluster? Every team's site goes down, every workspace is suspended, EKS and the NAT are destroyed. Continue?")]
sleep: _aws-login
    #!/usr/bin/env bash
    set -euo pipefail
    umask 077
    kc="kubectl --context {{cluster}}"
    database=$(terraform -chdir={{tf_dir}} output -raw substrate_database)
    [ "$database" = rds ] || { echo "Substrate's database is in the cluster; hibernating would lose every workspace" >&2; exit 1; }
    # 1. The egress MITM CA: workspaces resume from memory and keep trusting the CA they started with.
    scripts/egress_ca.py backup --context {{cluster}} --profile {{AWS_PROFILE}} --region {{AWS_REGION}}
    # 2. Edge first, so no browser can resume a workspace. Deleting the Gateway makes Envoy Gateway delete its
    #    LoadBalancer Service and the AWS LB controller delete the NLB and its security groups. Terraform doesn't own
    #    the NLB, and a leftover one would block the cluster/VPC teardown, so this has to finish while the controller runs.
    lbs=$(aws resourcegroupstaggingapi get-resources --resource-type-filters elasticloadbalancing:loadbalancer \
        --tag-filters Key=agent-platform/edge,Values={{cluster}} --query 'ResourceTagMappingList[].ResourceARN' --output text)
    $kc -n envoy-gateway-system delete gateway edge --ignore-not-found --wait
    teams=$($kc get namespaces -l slipway.dev/team -o jsonpath='{.items[*].metadata.labels.slipway\.dev/team}')
    for team in $teams; do $kc -n "slipway-$team" delete service ssh-gateway --ignore-not-found --wait; done # its NLB too
    for _ in $(seq 60); do
        n=$($kc get svc -A -o json | jq '[.items[] | select(.spec.type == "LoadBalancer")] | length')
        [ "$n" -eq 0 ] && break
        sleep 5
    done
    [ "$n" -eq 0 ] || { echo "LoadBalancer Services still present; not hibernating" >&2; $kc get svc -A | grep LoadBalancer; exit 1; }
    [ -z "$lbs" ] || aws elbv2 wait load-balancers-deleted --load-balancer-arns $lbs
    # 3. Every running workspace to S3.
    scripts/park.py suspend --context {{cluster}}
    # 4. The teams' Secrets and databases, which go with the cluster.
    d=$(mktemp -d); trap 'rm -rf "$d"' EXIT
    url=$(just _team-state-url)
    for team in $teams; do
        secrets=$($kc -n "slipway-$team" get secrets --field-selector type=Opaque -o name)
        [ -n "$secrets" ] || { echo "$team: nothing to save"; continue; }
        scripts/team_state.py --context {{cluster}} save "$d" "$team"
        for f in "$d/$team".*; do aws s3 cp --only-show-errors "$f" "$url/"; done
    done
    # 5. EBS volumes, deleted while the CSI driver still runs, or they outlive the cluster. Prometheus' history is lost.
    $kc delete namespace monitoring --ignore-not-found --wait
    for team in $teams; do $kc delete namespace "slipway-$team" --wait; done
    # 6. Destroy the compute.
    var_file=()
    [ -n "${TF_VARS:-}" ] && var_file=(-var-file="$TF_VARS")
    just _tf-preflight
    terraform -chdir={{tf_dir}} apply "${var_file[@]}" -var hibernate=true
    rm -f {{tf_dir}}/zz_ecr_import.tf
    echo "asleep. \`just wake\` restores it."

# Rebuild the cluster and everything in it from Terraform, RDS, Secrets Manager and what `sleep` saved. Workspaces restore from
# their S3 memory snapshots on their first request, so their processes keep running. Each Terraform apply shows its plan and
# asks first; `just wake yes` skips those prompts.
[doc("Rebuild the cluster after `just sleep`. `just wake yes` skips the apply prompts.")]
wake approve="": _check-tf-vars _aws-login
    just _awake {{ quote(approve) }}
    just _deploy-cluster {{ quote(approve) }} wake

# Park: sync-suspend every running actor (S3 snapshots), then scale all node groups to 0. Control plane, RDS
# and S3 keep billing; the site is down. Run `nodes-up` before any tf-apply while parked.
nodes-down:
    scripts/park.py park --context {{cluster}}

# Unpark: node groups back to their Terraform min_size; actors cold-restore from S3 on first request.
nodes-up:
    scripts/park.py unpark --context {{cluster}}
