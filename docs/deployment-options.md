# Deployment options

Every option installs the same charts and the same Substrate release. They differ in what is around them.

| | Any cluster, such as on-prem | AWS (`infra/terraform`) | Local kind |
| --- | --- | --- | --- |
| Kubernetes | Yours, 1.37 or later | EKS on EC2, private API reached through an SSM tunnel | kind on Docker, with Colima on macOS |
| Teams | `platform.yaml` | `teams` in your tfvars | `QUARK8S_TEAMS` in `.env` |
| Browser access | Your Gateway or Ingress controller | Network Load Balancer, Route 53, ACM and Envoy Gateway | Port-forward to localhost |
| Sign-in | Each team's OIDC issuer | Each team's OIDC issuer | `dev-sso` signs everyone in as one identity |
| Substrate's database | PostgreSQL in the cluster | RDS, or PostgreSQL in the cluster | PostgreSQL in the cluster |
| Teams' databases | One PostgreSQL per team, or your own server | The same | One PostgreSQL per team |
| Encryption keys and secrets | Kubernetes Secrets | Kubernetes Secrets | Kubernetes Secrets |
| Workspace snapshots | Your S3-compatible storage | Amazon S3 | RustFS |
| Images | `ghcr.io`, or your registry | `ghcr.io`, or ECR | Services built from this checkout, workspaces from `ghcr.io` |
| Bedrock | Add-on chart with an access key or web identity | Add-on chart with EKS Pod Identity | Not installed |
| Start | `just platform`, then `just team-deploy <team>` | `just up-all` | `just kind-up` |
| Pause | | `just sleep`, `just wake` | `just kind-down` |

- **Any cluster** and **AWS**: [install.md](install.md).
- **Local kind**: [README](../README.md#local-kind-cluster).

```mermaid
flowchart LR
    Browser --> Edge["Gateway or Ingress"]
    subgraph Cluster
        Edge --> A["Team acme<br/>sign-in, gateway, database"]
        Edge --> B["Team globex<br/>sign-in, gateway, database"]
        A & B --> S["Substrate<br/>shared workers"]
    end
    S --> Snapshots["S3-compatible storage"]
    A -. "optional add-on" .-> Bedrock["Amazon Bedrock"]
```
