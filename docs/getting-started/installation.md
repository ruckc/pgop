# Installation

This guide covers the supported ways to install pgop in your Kubernetes cluster.

## Prerequisites

- Kubernetes cluster (v1.27+; `storage.retainPolicy: Delete` relies on the
  StatefulSet `persistentVolumeClaimRetentionPolicy`, which is beta and enabled
  by default since 1.27 and GA since 1.32)
- `kubectl` configured to access your cluster
- Cluster admin permissions

## Install with Helm

```bash
helm upgrade -i pgop oci://ghcr.io/ruckc/charts/pgop \
  --namespace pgop-system \
  --create-namespace
```

This installs the CRDs and deploys the operator into the `pgop-system` namespace.
Running the same command again does **not** upgrade the CRDs. See
[Upgrading the operator](../upgrading.md#upgrading-the-operator).

The chart and the operator images are public on ghcr.io, and pulling them
needs no login. If a pull fails with `403 Forbidden`, Helm's wording tells you
which of two causes you have:

- **`failed to fetch oauth token: ... 403 Forbidden`: a stale ghcr.io
  login.** When Helm has credentials saved for ghcr.io, in its own registry
  config or in Docker's `config.json` (which it also reads), it sends them
  instead of pulling anonymously. GHCR rejects an expired or revoked token
  with 403, even for a public package. Remove the saved login and retry. Each
  command reports "not logged in" when it has nothing to remove, which is
  harmless:

    ```bash
    helm registry logout ghcr.io || true
    docker logout ghcr.io || true
    ```

    Both act on the files `HELM_REGISTRY_CONFIG` and `DOCKER_CONFIG` point
    to, which CI jobs often set; a Docker credential helper may hold the
    login instead. In CI, drop the `ghcr.io` login step before the pull, or
    give it a valid token.

- **`failed to fetch anonymous token: ... 403 Forbidden`: a wrong package
  path.** The chart is `oci://ghcr.io/ruckc/charts/pgop`; any path that
  doesn't exist (for example `oci://ghcr.io/ruckc/pgop/charts/pgop`) gets 403.

A version that doesn't exist fails differently, with
`ghcr.io/ruckc/charts/pgop:<version>: not found`. Use the bare version (for
example `--version 1.2.1`), not the git tag `v1.2.1`.

## Install from Source

### Clone the Repository

```bash
git clone https://github.com/ruckc/pgop.git
cd pgop
```

### Install CRDs

```bash
make install
```

### Run the Operator Locally (Development)

```bash
make run
```

### Deploy to Cluster

```bash
make deploy IMG=<your-registry>/pgop:latest
```

## Verify Installation

Check that the operator is running:

```bash
kubectl get pods -n pgop-system
```

Expected output:

```
NAME                                      READY   STATUS    RESTARTS   AGE
pgop-controller-manager-xxxxx-xxxxx       1/1     Running   0          1m
```

Check that CRDs are installed:

```bash
kubectl get crds | grep pgop.ruck.io
```

Expected output:

```
clusters.pgop.ruck.io      2026-01-01T00:00:00Z
databases.pgop.ruck.io     2026-01-01T00:00:00Z
roles.pgop.ruck.io         2026-01-01T00:00:00Z
```

## Uninstall

```bash
helm uninstall pgop --namespace pgop-system
```

If you also want to remove the CRDs after uninstalling the release, run:

```bash
kubectl delete crd \
  backupruns.pgop.ruck.io \
  backups.pgop.ruck.io \
  clusters.pgop.ruck.io \
  databases.pgop.ruck.io \
  restores.pgop.ruck.io \
  roles.pgop.ruck.io
```

!!! warning
    Uninstalling CRDs will delete all Cluster, Role, and Database resources and their associated PostgreSQL data.
