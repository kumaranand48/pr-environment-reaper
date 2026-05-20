# PR Environment Reaper

A Kubernetes controller that automatically cleans up orphaned PR preview environments.

## The Problem

When you deploy PR preview environments (per-PR namespaces, ArgoCD apps, PersistentVolumes), they pile up after PRs are merged or closed. Namespaces linger, PVs stay in Released state, and GitOps directories accumulate. Manual cleanup doesn't scale.

## What This Does

The reaper runs a reconciliation loop every 5 minutes (configurable). Each cycle:

```
┌──────────────────────────────────────────────────────────┐
│  RECONCILE                                               │
├──────────────────────────────────────────────────────────┤
│                                                          │
│  1. GitHub: list open PRs with a deploy label            │
│     → these are the VALID environments                   │
│                                                          │
│  2. GitOps repo: list environments/pr-<number> dirs      │
│     → these are deployed ArgoCD environments             │
│                                                          │
│  3. K8s cluster: list namespaces matching your pattern   │
│     e.g. myapp-pr-123, myapp-pr-456                      │
│                                                          │
│  4. Compute orphans:                                     │
│     anything in GitOps or K8s that is NOT in GitHub      │
│                                                          │
│  5. Clean up Released PVs from orphaned PR namespaces    │
│                                                          │
│  6. Delete orphaned GitOps directories                   │
│     (ArgoCD cascade-deletes the apps)                    │
│                                                          │
│  7. Delete orphaned K8s namespaces                       │
│                                                          │
└──────────────────────────────────────────────────────────┘
```

**Safety guards:**
- Namespace pattern regex — refuses to delete anything that doesn't match
- Grace period (default 30m) — won't reap namespaces younger than this
- Skips namespaces already in Terminating state (clears stuck finalizers)
- Dry-run mode available
- GitHub `null` response treated as error (prevents false-positive mass deletion)

## Quick Start

### Run Locally (dry-run)

```bash
go run main.go \
  --kubeconfig=$HOME/.kube/config \
  --namespace-pattern='^myapp-(pr-\d+)$' \
  --github-token=$GITHUB_TOKEN \
  --github-repo=example-org/my-app \
  --gitops-repo-url=https://github.com/example-org/k8s-deployments.git \
  --gitops-token=$GITOPS_TOKEN \
  --dry-run=true \
  --v=2
```

### Deploy to Kubernetes

1. Create the secrets:

```bash
kubectl create namespace devops

kubectl create secret generic pr-reaper-secrets \
  --from-literal=GITHUB_TOKEN=ghp_your_token \
  --from-literal=GITOPS_TOKEN=ghp_your_gitops_token \
  -n devops
```

2. Create a deployment (no Helm chart included — adapt to your setup):

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: pr-environment-reaper
  namespace: devops
spec:
  replicas: 1
  selector:
    matchLabels:
      app: pr-environment-reaper
  template:
    metadata:
      labels:
        app: pr-environment-reaper
    spec:
      serviceAccountName: pr-environment-reaper
      containers:
        - name: reaper
          image: your-registry/pr-environment-reaper:latest
          env:
            - name: NAMESPACE_PATTERN
              value: "^myapp-(pr-\\d+)$"
            - name: GITHUB_REPO
              value: "example-org/my-app"
            - name: GITOPS_REPO_URL
              value: "https://github.com/example-org/k8s-deployments.git"
            - name: GITHUB_TOKEN
              valueFrom:
                secretKeyRef:
                  name: pr-reaper-secrets
                  key: GITHUB_TOKEN
            - name: GITOPS_TOKEN
              valueFrom:
                secretKeyRef:
                  name: pr-reaper-secrets
                  key: GITOPS_TOKEN
```

3. Create RBAC:

```yaml
apiVersion: v1
kind: ServiceAccount
metadata:
  name: pr-environment-reaper
  namespace: devops
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: pr-environment-reaper
rules:
  - apiGroups: [""]
    resources: ["namespaces"]
    verbs: ["get", "list", "watch", "delete", "update"]
  - apiGroups: [""]
    resources: ["namespaces/finalize"]
    verbs: ["update"]
  - apiGroups: [""]
    resources: ["persistentvolumes"]
    verbs: ["get", "list", "watch", "delete"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: pr-environment-reaper
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: pr-environment-reaper
subjects:
  - kind: ServiceAccount
    name: pr-environment-reaper
    namespace: devops
```

## Configuration

| Flag | Env Var | Description | Default |
|------|---------|-------------|---------|
| `--namespace-pattern` | `NAMESPACE_PATTERN` | Regex matching PR namespaces (**required**). Must have one capture group for `pr-<number>`. | — |
| `--github-token` | `GITHUB_TOKEN` | GitHub API token (**required**) | — |
| `--github-repo` | `GITHUB_REPO` | GitHub repo in `owner/repo` format (**required**) | — |
| `--gitops-repo-url` | `GITOPS_REPO_URL` | GitOps repo HTTPS URL (**required**) | — |
| `--gitops-token` | `GITOPS_TOKEN` | GitHub PAT with write access to GitOps repo (**required**) | — |
| `--gitops-repo-branch` | — | GitOps repo branch | `main` |
| `--reconcile-interval` | — | How often to reconcile | `5m` |
| `--grace-period` | — | Min age before a namespace can be reaped | `30m` |
| `--dry-run` | — | Log what would be deleted without deleting | `false` |
| `--listen-addr` | — | Health/metrics HTTP server address | `:8080` |
| `--kubeconfig` | — | Path to kubeconfig (local dev only) | In-cluster config |

### Namespace Pattern

The `--namespace-pattern` is a regex that identifies PR namespaces in your cluster. It must contain **exactly one capture group** that extracts the `pr-<number>` segment.

Examples:
| Pattern | Matches | Captures |
|---------|---------|----------|
| `^myapp-(pr-\d+)$` | `myapp-pr-123` | `pr-123` |
| `^preview-(pr-\d+)$` | `preview-pr-456` | `pr-456` |
| `^team-frontend-(pr-\d+)$` | `team-frontend-pr-789` | `pr-789` |

### Deploy Labels

The controller looks for open PRs that have a label matching `DEPLOY` or `scheduler-deploy` (case-insensitive). Only PRs with these labels are considered "active" — everything else is an orphan candidate.

## Endpoints

| Path | Description |
|------|-------------|
| `/healthz` | Liveness probe |
| `/readyz` | Readiness probe |
| `/metrics` | Prometheus metrics |

### Prometheus Metrics

| Metric | Type | Description |
|--------|------|-------------|
| `pr_reaper_reconcile_total` | Counter | Total reconciliation loops |
| `pr_reaper_reconcile_errors_total` | Counter | Failed reconciliation loops |
| `pr_reaper_orphans_detected` | Gauge | Orphans found in last reconcile |
| `pr_reaper_orphans_deleted_total` | Counter | Total orphaned environments deleted |
| `pr_reaper_pvs_deleted_total` | Counter | Total Released PVs deleted |
| `pr_reaper_reconcile_duration_seconds` | Histogram | Reconciliation loop duration |

## GitOps Integration

The reaper expects your GitOps repo to have this structure:

```
k8s-deployments/
  environments/
    pr-123/
    pr-456/
    develop/
    staging/
```

When a PR environment is orphaned, the reaper deletes the `environments/pr-<number>` directory and pushes the commit. If you use ArgoCD ApplicationSets that generate apps from this directory structure, ArgoCD will cascade-delete the applications automatically.

## Building

```bash
docker build -t your-registry/pr-environment-reaper:latest .
docker push your-registry/pr-environment-reaper:latest
```

## License

Apache 2.0
