# Agent Substrate

How [Agent Substrate](https://github.com/agent-substrate/substrate) (gVisor), at the release pinned in
[`release.json`](release.json), is installed. `just platform` does it on any cluster from `platform.yaml`
([install.md](../../docs/install.md)), and `just kind-up` uses upstream's kind profile. Third-party provenance and licensing are
documented in [VENDORED.md](VENDORED.md).

| Profile | Used by | Storage credentials | Database |
| --- | --- | --- | --- |
| [`overlay/s3/`](overlay/s3/) | `installer: s3`, the default | A Secret in `ate-system` | Bundled PostgreSQL |
| [`overlay/aws/`](overlay/aws/) | `installer: aws`, EKS from `infra/terraform` | EKS Pod Identity | RDS, or bundled |
| Upstream's `kind` | `scripts/kind.py` | rustfs, bundled | Bundled PostgreSQL |

Both overlays go in through the same patch, [`ate-setup-aws.patch`](patches/ate-setup-aws.patch), which gives ate-setup a profile
that isn't GKE. Every team in `platform.yaml` becomes a router client, a credential provider and a global owner
(`scripts/slipway_platform.py`).

## Pins

- **Substrate release**: [`release.json`](release.json) pins the tag (now `v1.0.1`), the commit it dereferences to, the
  sha256 digest of each released image index, the gVisor tarballs and the sha256 of every upstream file we vendor.
  Every script reads it (`scripts/substrate_release.py`): clones are checked out at the commit and refused if `HEAD` is
  anything else, `mirror_substrate.py` copies only the pinned digests, and `install_substrate.py`, `slipway_platform.py` and `kind.py` fail if any
  Substrate image running in `ate-system` is not a pinned digest (ate-setup resolves tags itself). `pre-commit` runs
  `scripts/substrate-bump.py --verify`, which checks the Terraform tag and the vendored files agree.
- **Bumping**: `scripts/substrate-bump.py` pins the newest stable release at least 7 days old (the
  `update-substrate` workflow opens the PR weekly). It stops if a vendored file changed upstream or the AWS patch no longer
  applies. Roll out with `just platform` on each cluster, which also moves the workers to the new image. On EKS run
  `just substrate-mirror` and `terraform apply` (the `substrate_image_tag` default) first. Why v1.0.1: atenet-egress now refuses to dial loopback,
  link-local and metadata addresses after DNS resolution (upstream #3881), plus Go and compress CVE fixes. Our only `*`
  rule is TLS passthrough (raw TLS bytes, so Envoy's plain-HTTP admin port wasn't usefully reachable through it) and our
  egress NetworkPolicy already blocks IMDS, but NetworkPolicy can't filter the egress pod's own loopback, so this closes
  that gap in the gateway itself.
- **AWS installer patch**: [`patches/ate-setup-aws.patch`](patches/ate-setup-aws.patch) adds `--aws` / `ATE_INSTALL_AWS` to `cmd/ate-setup`, selects `manifests/ate-install/aws`, skips the GCP transfer service account check, and wires AWS paths for single-component redeploys (`ate-api-server`, `atelet`, OTEL config).
- **AWS kustomize overlay**: [`overlay/aws/`](overlay/aws/) configures S3 on the `objectstore-plugin` sidecars, EKS AL2023 credential-provider hostPaths (`/etc/eks/image-credential-provider`), drops GKE-only `PodMonitoring`, disables OTLP trace export until a collector is deployed, and drops IRSA annotations in favor of EKS Pod Identity.

On AWS, `scripts/install_substrate.py` clones the pinned commit, applies the patch, copies `overlay/aws/` into the checkout, runs `go run ./cmd/ate-setup --aws --no-dev-env deploy ate-system --sandbox-classes=gvisor`, and patches the `gvisor` `SandboxConfig` to pull assets from the S3 mirror.

## Kubernetes prerequisites

Substrate's `podcertcontroller` requires both `PodCertificateRequest` and `ClusterTrustBundle` (`certificates.k8s.io/v1` or `v1beta1`), and kubelet must support projected `podCertificate` and `clusterTrustBundle` volumes (GA in Kubernetes 1.37). `just preflight` checks a new cluster.

On EKS also (configured in `infra/terraform/envs/eks-quark8s-1/`):

- `vpc-cni` with `enableNetworkPolicy: "true"`
- `eks-pod-identity-agent` add-on
- AL2023 managed node groups (gVisor requires no `/dev/kvm`; microVM is not enabled)
- Node security group allowing node-to-node TCP on all ports (Substrate uses pod-to-pod traffic on 443 and 8443 beyond the EKS module default 1025-65535)
- No sidecar-injecting agents in `ate-system` or worker namespaces

## AWS integration

### IAM (EKS Pod Identity)

Two service accounts in `ate-system` receive AWS credentials via `aws_eks_pod_identity_association` (no IRSA annotations):

| Service account | Permissions |
| :-- | :-- |
| `ate-system/ate-api-server` | Read/write S3 on the snapshot bucket + KMS CMK access (used by the `objectstore-plugin` sidecar) |
| `ate-system/atelet` | Same snapshot bucket access, read-only S3 on the assets bucket, and ECR pull (`ecr:GetAuthorizationToken`, `BatchGetImage`, `GetDownloadUrlForLayer`, `BatchCheckLayerAvailability`) |

`AWS_REGION` is set explicitly in `overlay/aws/` because Pod Identity does not inject a region. `atelet` invokes the node's `/etc/eks/image-credential-provider/ecr-credential-provider` with its Pod Identity environment (IMDSv2 hop limit is 1, so pods cannot fall back to the node role).

### S3 buckets

- **Snapshots**: `SNAPSHOT_LOCATION=s3://<snapshot-bucket>/snapshots/`, SSE-KMS, versioning enabled with lifecycle expiration of noncurrent versions and incomplete multipart uploads, TLS-only bucket policy, reached via an S3 gateway VPC endpoint.
- **Assets (gVisor mirror)**: separate read-only bucket holding sha256-verified `gvisor.tar.zstd` release tarballs so actor cold starts do not depend on `storage.googleapis.com`.

### ECR repositories (`enable_ecr`)

By default Substrate's images come from `ghcr.io`. With `enable_ecr`, `scripts/mirror_substrate.py` (`just substrate-mirror`) copies the 11 released multi-arch images from `ghcr.io/agent-substrate/substrate/<name>:<tag>` to `<acct>.dkr.ecr.<region>.amazonaws.com/substrate/<name>:<tag>`, refusing any whose source digest is not the pinned one (`ate-idp-server`, `ateapi`, `atecontroller`, `atelet`, `atenet`, `ateworker-gvisor`, `ateworker-microvm`, `kubernetes-secrets`, `objectstore-plugin`, `podcertcontroller`, `envoy-dataplane`). `ate-setup` resolves each tag to a digest at install time.

### RDS PostgreSQL

With `substrate_database = "rds"` (the default), Substrate uses an external PostgreSQL 17 instance with TLS (`sslmode=verify-full&sslrootcert=/run/postgres-server-ca/server-ca.pem`) and two separate logins (`substrate_owner` and `substrate_readwrite`).

`scripts/bootstrap_substrate_db.py` runs [`vendor/v1.0.0/pkg/postgressetup/setup.sql`](vendor/v1.0.0/pkg/postgressetup/setup.sql) from inside the cluster with `psql --single-transaction` (pre-creating `substrate_owner` with `GRANT ... WITH SET TRUE` for RDS's non-superuser `rds_superuser` master role) and verifies both logins over `verify-full`.

Because Substrate database migrations cannot be rolled back, take an RDS snapshot before upgrading Substrate.

### Nodes and storage

- AL2023 node user-data creates `/var/lib/ate`. For higher density, mount a dedicated gp3 volume at `/var/lib/ate/snapshots` (keeping `/var/lib/ate/actors` on the same filesystem as `/var/lib/ate`).
- `atelet` tolerates `ate.dev/sandboxClass:NoSchedule` and runs on all nodes; worker pods schedule onto the gVisor node group via `nodeSelector: ate.dev/sandboxClass: gvisor`.
- `overlay/aws/atelet/kustomization.yaml` mounts `/etc/eks/image-credential-provider` (`Directory`) and `/etc/eks/image-credential-provider/config.json` (`File`) so misconfigured nodes fail fast at pod start.

## Verification

- `just substrate-demo` runs `scripts/substrate_counter_demo.py`: creates a counter actor, increments it, sync-suspends it to S3, resumes it, and verifies its state survived.
- Demo images are not published upstream; `demo/counter/` uses a locally built `demos/counter` image (`substrate-demo/counter:v1.0.0-root`).
- Set `--ateapi-authz-bootstrap-owners` before shared operator use of `kubectl ate` (otherwise it uses the default `system:serviceaccount:ate-system:ate-client` identity).
