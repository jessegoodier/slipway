# Install quark8s

quark8s has two layers. The **platform** layer is installed once per cluster: Agent Substrate, the shared worker pool and the
cluster's NetworkPolicies. A **team** is one Helm release in its own namespace, with its own address, sign-in, database and
encryption key. Add as many teams as the cluster has room for. [multi-team-helm.md](multi-team-helm.md) explains the design.

Trying it on your own machine? Use [kind](../README.md#local-kind-cluster) instead. On AWS, start at
[AWS](#aws), which creates the cluster and writes most of the files below for you.

## Requirements

| Requirement | Why |
| --- | --- |
| Kubernetes 1.37 or later, with the `PodCertificateRequest` and `ClusterTrustBundle` APIs | Substrate's identities |
| A CNI that enforces NetworkPolicy for ingress and egress | It is the boundary between teams |
| Nodes that allow hostPath volumes and root DaemonSets | Substrate's node agent. It brings its own gVisor, and needs no KVM |
| S3-compatible object storage | Workspace snapshots |
| A StorageClass | The databases of Substrate and of each team |
| A Gateway API or Ingress controller, with a TLS certificate for each team's hostname | Browsers |
| An OIDC issuer that puts the user's groups in the ID token | Sign-in, admin rights and personas |
| Encryption between nodes (such as WireGuard in the CNI), or a network you trust | Some hops inside the cluster are plain HTTP |

On your machine: `just`, `uv`, `kubectl`, `helm`, `go`, `git` and `ssh-keygen`, and cluster-admin rights for the platform layer.

Images come from `ghcr.io/jessegoodier/slipway` and `ghcr.io/agent-substrate/substrate`. See
[Use your own registry](#use-your-own-registry) to change that.

## 1. Install the platform

```sh
cp platform.example.yaml platform.yaml   # git ignores it
```

Set your kubectl context, the team ids, the size of the worker pool and the snapshot storage. Then create the Secret with the
storage's credentials, check the cluster and install:

```sh
kubectl create namespace ate-system
kubectl -n ate-system create secret generic snapshot-storage \
  --from-file=access-key-id=<file> --from-file=secret-access-key=<file>   # files without a trailing newline

just preflight --network
just platform
```

`just platform` installs the pinned Substrate release or updates it to that release, so use it on a cluster that already runs
Substrate too. If somebody else manages that Substrate, talk to them first: it sets the router's allowed clients and the list
of credential providers to the ones in `platform.yaml`.

**Team ids** are 1 to 12 lowercase letters or digits. Never change or reuse one: Substrate's permissions are keyed by it.

**The worker pool** is shared. A workspace takes 4 CPUs and 6 GiB by default, so a worker of 76 CPUs and 116 GiB holds 19.
CPU may be overcommitted (`cpuRequest`). Memory may not.

## 2. Install a team

1. Register an OIDC client at the team's issuer with the redirect URL `https://<hostname>/oauth2/callback`.
2. Write `teams/<team>.yaml`, the values for [charts/slipway](../charts/slipway/values.yaml). Git ignores `teams/`.

   ```yaml
   team: acme
   hostname: acme.slipway.example.com
   oidc:
     issuerUrl: https://sso.example.com
     allowedGroups: [acme_users, acme_admins]   # who may sign in
   adminGroups: [acme_admins]
   personaGroups:
     - { group: acme_engineering, persona: engineering }
   workspaces:
     cap: 25
   ```

   Every group in `adminGroups` and `personaGroups` must also let its members sign in, so list it in `allowedGroups` or make
   sure they are in another group that is.
3. Create the team's Secrets and install the release:

   ```sh
   just team-secrets acme --oidc-client-id <id> --oidc-client-secret-file <file>
   just team-deploy acme
   ```

4. Point the hostname's DNS record at your Gateway or Ingress controller and open `https://<hostname>/quark8s/dashboard`.
5. Optional: connect a GitHub App at `/quark8s/admin/github` ([github-app.md](github-app.md)).

**Copy the encryption key somewhere safe, apart from the database backups.** Without it every saved GitHub token and API key
is lost, and users have to connect again:

```sh
kubectl -n slipway-acme get secret slipway-encryption -o jsonpath='{.data.keys}' | base64 -d
```

### Reaching it from a browser

`route.type` selects what the chart creates in front of oauth2-proxy. TLS always ends at your controller.

| `route.type` | Creates | Set |
| --- | --- | --- |
| `gateway` (default) | An HTTPRoute | `route.gateway`: your Gateway's name, namespace and HTTPS listener. The listener must accept routes from namespaces labelled `slipway.dev/public-routes: "true"` |
| `ingress` | An Ingress | `route.ingress`: class, annotations and the TLS Secret |
| `none` | Nothing | Send the hostname to Service `oauth2-proxy` yourself |

Whichever you use, set `network.routeFrom` to your controller's pods. The default is the Envoy Gateway from
[k8s/platform/edge](../k8s/platform/edge). Everything else is refused, which shows up as a timeout (502 or 504).

For ingress-nginx:

```yaml
route:
  type: ingress
  ingress:
    className: nginx
    tlsSecret: acme-tls
    annotations:
      nginx.ingress.kubernetes.io/proxy-read-timeout: "3600" # WebSockets
network:
  routeFrom:
    - namespaceSelector: { matchLabels: { kubernetes.io/metadata.name: ingress-nginx } }
      podSelector: { matchLabels: { app.kubernetes.io/name: ingress-nginx } }
```

### An issuer on a private network

Only public HTTPS is open by default. For an issuer on a private address, allow it and, if a private CA signed its
certificate, pass the CA:

```yaml
oidc:
  caConfigMap: sso-ca # kubectl -n slipway-acme create configmap sso-ca --from-file=ca.crt
network:
  extraEgress:
    - to: [{ ipBlock: { cidr: 10.1.2.3/32 } }]
      ports: [{ port: 443, protocol: TCP }]
```

If signing in works but every page then answers 401, the ID token is missing the groups or the email.
[id-token-enforcement.md](id-token-enforcement.md) shows how to find out which.

## Argo CD

The charts create only namespaced objects and never generate a Secret, so Argo CD can manage the team releases. Keep the
platform layer (`just platform`) and the Secrets outside it, or create the Secrets with your own tool under the names in
[values.yaml](../charts/slipway/values.yaml).

```yaml
apiVersion: argoproj.io/v1alpha1
kind: Application
metadata:
  name: slipway-acme
  namespace: argocd
spec:
  project: default
  destination: { server: https://kubernetes.default.svc, namespace: slipway-acme }
  source:
    repoURL: ghcr.io/jessegoodier/slipway/charts
    chart: slipway
    targetRevision: 0.1.0
    helm:
      releaseName: slipway
      valuesObject: { team: acme, hostname: acme.slipway.example.com } # and the rest of teams/acme.yaml
  syncPolicy: { automated: { selfHeal: true } }
```

Don't set `CreateNamespace`: `just platform` creates the namespace with the labels the network rules select on.

## Add or remove a team

Add it to `platform.yaml`, run `just platform-teams`, then follow [Install a team](#2-install-a-team).

**This restarts Substrate's egress gateway.** Open outbound connections of every team's workspaces drop. Workspaces keep
running. Do it at a quiet time, or add several teams at once.

To remove a team and everything in it:

```sh
helm uninstall slipway -n slipway-acme          # keeps the database's volumes
kubectl delete namespace slipway-acme           # deletes them
ate=$(ls ~/.cache/quark8s/kubectl-ate-*)        # `just platform` built it
$ate get actors -A | grep '^acme-u-'            # then, for each line and each of its actor templates:
$ate delete actor <name> -a <atespace>
$ate delete actor-template <name> -a <atespace>
$ate delete atespace <atespace>
```

Then take it out of `platform.yaml` and run `just platform-teams`.

## Upgrade

```sh
git pull
just platform            # only if k8s/substrate changed
just team-deploy acme    # new services, and new images for new workspaces
just team-migrate acme   # move existing workspaces to the new images
```

`team-migrate` stops what runs in the workspaces and keeps their files. Without it, people update their own from the dashboard.

## Database

The bundled PostgreSQL is one replica. A daily job dumps it onto a second volume and keeps 14 dumps. **Copy them off the
cluster yourself.** Losing the database orphans the team's workspaces.

Save a team's Secrets and database, for example before moving to another cluster:

```sh
just team-save acme ~/slipway-state   # as sensitive as the cluster: it has the encryption key
```

### Restore the database

```sh
# Into a new namespace: the Secrets first, so that the release starts with the same encryption key.
scripts/team_state.py --context <context> restore-config ~/slipway-state acme
just team-deploy acme
scripts/team_state.py --context <context> restore-db ~/slipway-state acme

# Over a running one, from a file such as a daily dump. This replaces what is there.
scripts/team_state.py --context <context> restore-db ~/slipway-state acme --dump slipway-<time>.dump --replace
```

Workspaces' files aren't in this database. They are in the snapshot storage, and Substrate's own database (namespace
`ate-system`) knows which is whose. Back up all three.

### Use an external PostgreSQL

Create a database and four logins (`gateway`, `credentials`, `ssh`, `bedrock`), with `gateway` as the database's owner. On a
server several teams share, give each team its own logins. The connection uses TLS and verifies the certificate.

```yaml
postgres:
  bundled: false
  existingSecret: acme-postgres # gateway-password, credentials-password, ssh-password, bedrock-password
  database: acme
  users: { gateway: acme_gateway, credentials: acme_credentials, ssh: acme_ssh, bedrock: acme_bedrock }
  external:
    host: postgres.example.com
    cidrs: [10.1.2.4/32]
    caConfigMap: postgres-ca # leave out for a public CA
```

### Rotate the encryption key

Put a new line `<id>:<base64 of 32 random bytes>` **first** in the Secret's `keys` and restart `workspace-gateway` and
`github-credential-provider`. New values use it. Keep the old lines: they still decrypt what was saved before.

## SSH

Off by default, and only for admins when on. `ssh.mode` is what the settings page tells people. `ssh.service` and `ssh.from`
decide who can connect.

```yaml
ssh:
  enabled: true
  mode: vpn
  host: ssh.acme.example.com
  service: { type: LoadBalancer }
  from: [{ ipBlock: { cidr: 10.8.0.0/16 } }] # the addresses the pods see
```

On AWS, with the load balancer controller that `just edge` installs:

```yaml
ssh:
  service:
    type: LoadBalancer
    loadBalancerClass: service.k8s.aws/nlb
    loadBalancerSourceRanges: [10.8.0.0/16] # vpn: your VPN's addresses
    annotations:
      service.beta.kubernetes.io/aws-load-balancer-scheme: internal # public: internet-facing
      service.beta.kubernetes.io/aws-load-balancer-nlb-target-type: ip
      service.beta.kubernetes.io/aws-load-balancer-cross-zone-load-balancing-enabled: "true"
      # public: preserve_client_ip.enabled=true, with from 0.0.0.0/0 and no loadBalancerSourceRanges
      service.beta.kubernetes.io/aws-load-balancer-target-group-attributes: preserve_client_ip.enabled=false
  from: [{ ipBlock: { cidr: 10.42.0.0/16 } }] # vpn: the VPC, as the pods see the load balancer's addresses
```

With the Tailscale operator:

```yaml
ssh:
  mode: tailscale
  service:
    type: LoadBalancer
    loadBalancerClass: tailscale
    annotations: { tailscale.com/hostname: acme-ssh }
  from:
    - namespaceSelector: { matchLabels: { kubernetes.io/metadata.name: tailscale } }
      podSelector:
        matchLabels: { tailscale.com/parent-resource: ssh-gateway, tailscale.com/parent-resource-ns: slipway-acme }
```

## Bedrock

[charts/slipway-bedrock](../charts/slipway-bedrock/values.yaml) is the only part of quark8s that talks to AWS, and it works on
any cluster. Every call goes through a tagged application inference profile ([AGENTS.md](../AGENTS.md)).

1. In AWS, create the inference profiles (`scripts/aws-create-inference-profiles.py`) and two roles: one that may invoke
   them, and one for the proxy that may assume the first with a `user-id` session tag.
   [finops.tf](../infra/terraform/envs/eks-quark8s-1/finops.tf) has both.
2. Put the proxy's access key in a Secret named `slipway-bedrock-aws` (`access-key-id`, `secret-access-key`), or use
   `credentials.type: webIdentity` or `podIdentity`, which need no key.
3. In `teams/<team>.yaml`:

   ```yaml
   bedrock:
     enabled: true
     groups: [acme_bedrock] # whose new workspaces may use it
   ```

4. In `teams/<team>-bedrock.yaml`:

   ```yaml
   region: us-east-1
   modelProfiles:
     claude-sonnet-5-5: arn:aws:bedrock:us-east-1:111122223333:application-inference-profile/abc123
   invokerRoleArn: arn:aws:iam::111122223333:role/bedrock-invoker
   ```

5. `just team-deploy acme` installs both releases.

## Monitoring

`/quark8s/admin/resources` reads Prometheus. Set `gateway.prometheusUrl`, and `network.prometheus` if its pods aren't the ones
of `just monitoring` (kube-prometheus-stack in namespace `monitoring`). Add
[podmonitors.yaml](../k8s/platform/monitoring/podmonitors.yaml) to scrape Substrate. Each team sees only its own workspaces.

## Use your own registry

Everything defaults to `ghcr.io/jessegoodier/slipway`. Anything can be overridden in the team's values:

```yaml
image:
  registry: registry.example.com/slipway # the services, oauth2-proxy and postgres
  pullSecrets: [registry-login]
workspaces:
  version: "" # your own images, without a version
  images:
    base: { repository: registry.example.com/slipway/workspace-base, digest: "sha256:..." }
    sre: { repository: registry.example.com/slipway/workspace-sre, digest: "sha256:..." }
```

`just services-push <registry>` and `just images-push <registry>` build and push from this checkout and print these values.
Substrate's images: `substrate.imageRepo` in `platform.yaml`.

**Workspace images must be pullable without a login**, except from ECR on EKS. Substrate pulls them itself and doesn't use
`pullSecrets`.

## AWS

`infra/terraform/envs/eks-quark8s-1` creates the VPC, EKS, snapshot storage, edge, RDS and, if you ask for it, Bedrock and ECR.
It ends in the same `platform.yaml` and team values as any other cluster.

1. Copy `example.tfvars` there to `<name>.local.auto.tfvars` and set the domain, the DNS zone and `teams`.
2. Write `teams/<team>.yaml` as above, without `team` and `hostname`, which come from Terraform.
3. Install the AWS Session Manager plugin, as the EKS API is private, and run `just up-all`. It creates everything and names
   the teams that still need an OIDC client.
4. For each of them, run `just team-secrets` with the client, as above, then `just team-deploy`.

`just aws-config` writes `platform.yaml`, `teams/<team>.aws.yaml` and `teams/<team>-bedrock.aws.yaml` again after a Terraform
change. Your own files stay as they are, and win over the generated ones.

| Setting (tfvars) | Default | Effect |
| --- | --- | --- |
| `substrate_database` | `rds` | `bundled` runs it in the cluster: cheaper, but no backups and no `just sleep` |
| `enable_bedrock`, and `bedrock = true` per team | `false` | Roles, inference profiles and the prompt log bucket |
| `enable_ecr` | `false` | ECR repositories for mirrored Substrate images and your own builds |

`just sleep` suspends every workspace, saves each team's Secrets and database next to the Terraform state, and destroys EKS and
the NAT gateway. `just wake` brings it all back.

## Check the network rules

`scripts/netpol-probe.py --context <context>` connects from inside the real pods and compares the result with its table of
allowed and refused connections. Run it after changing a policy or the CNI.
