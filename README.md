# Chihiro

## Description

Chihiro is a Go web application that watches Kubernetes Cluster API (CAPI)
custom resources and exposes a dashboard to create, edit, and delete workload
clusters. Auth is OIDC, sessions live in Redis, and the UI updates in real time
over WebSockets. More details on Chihiro's forms can be found here: <https://banh-canh.github.io/posts/chihiro-forms/>

## Quickstart (devmode)

Run a minimal Chihiro instance locally for development — no OIDC provider, no
Redis.

### Requirements

- **Go** 1.26+
- A Kubernetes cluster with **Cluster API (CAPI)** installed and accessible via
  `kubectl`
- `kubectl` configured with a valid kubeconfig

### 1. Create a minimal config

Create `config.yaml` in the repo root:

```yaml
host: '0.0.0.0'
port: 8080

# No oidc or redis sections needed in devmode.

cluster:
  domain: 'clusters.dev.local'
  port: 6443
  available_versions: ['v1.31.2']
  admin_groups: ['devmode']
  creator_groups: ['devmode']
  limits:
    max_clusters: 3
    max_total_nodes: 10
    max_total_cp: 3

  injections:
    name:
      path: metadata.name
    version:
      path: spec.topology.version
      label: 'Kubernetes Version'
    controlPlaneReplicas:
      path: spec.topology.controlPlane.replicas
      label: 'Control Plane Replicas'
    nodes:
      path: spec.topology.workers.machineDeployments[0].replicas
      label: 'Worker Nodes'

  template: |
    apiVersion: cluster.x-k8s.io/v1beta2
    kind: Cluster
    metadata:
      name: ignore
      namespace: default
    spec:
      topology:
        class: my-cluster-class
        version: '0.0.0'
        controlPlane:
          replicas: {{ chihiro.controlPlaneReplicas }}
        workers:
          machineDeployments:
            - class: default-worker
              name: worker
              replicas: {{ chihiro.nodes }}

  parameters:
    controlPlaneReplicas:
      label: 'Control Plane Replicas'
      type: number
      default: '1'
      min: 1
      max: 5
    nodes:
      label: 'Worker Nodes'
      type: number
      default: '1'
      min: 0
      max: 10
```

### 2. Start Chihiro

```sh
go run . serve --devmode --config=config.yaml
```

Open <http://localhost:8080> in your browser. You are automatically logged in
as the `devmode` user with full admin access — no login screen, no Redis, no
OIDC required.

### 3. Build the binary (optional)

```sh
go build -o chihiro .
./chihiro serve --devmode --config=config.yaml
```

> **Note:** devmode is for local development only. It disables authentication
> entirely and uses a cookie-based session store. Never run devmode in
> production.

## Configuration

Settings are read from `config.yaml` and can be overridden with environment
variables using the `CHIHIRO_` prefix. The env var name maps to the config path
with dots replaced by underscores (e.g. `oidc.issuer_url` →
`CHIHIRO_OIDC_ISSUER_URL`). Secrets (client secret, session key, redis password)
must come from environment variables only.

### Server

| Key               | Env var                   | Type   | Default   | Description                                                                                                                            |
| ----------------- | ------------------------- | ------ | --------- | -------------------------------------------------------------------------------------------------------------------------------------- |
| `host`            | `CHIHIRO_HOST`            | string | `0.0.0.0` | Address the HTTP server binds to.                                                                                                      |
| `port`            | `CHIHIRO_PORT`            | int    | `8080`    | Port the HTTP server listens on.                                                                                                       |
| `docs_url`        | `CHIHIRO_DOCS_URL`        | string | —         | External docs link shown in the UI.                                                                                                    |
| `allowed_origins` | `CHIHIRO_ALLOWED_ORIGINS` | string | —         | Comma-separated list of trusted origins for OAuth redirect host detection and WebSocket origin checks. Exact match only, no wildcards. |

```yaml
host: '0.0.0.0'
port: 8080
docs_url: 'https://docs.example.io/'
allowed_origins: 'https://dashboard.example.io,https://admin.example.io'
```

### OIDC

| Key                  | Env var                      | Type   | Description                                             |
| -------------------- | ---------------------------- | ------ | ------------------------------------------------------- |
| `oidc.issuer_url`    | `CHIHIRO_OIDC_ISSUER_URL`    | string | OIDC provider issuer URL.                               |
| `oidc.client_id`     | `CHIHIRO_OIDC_CLIENT_ID`     | string | OIDC client ID.                                         |
| `oidc.client_secret` | `CHIHIRO_OIDC_CLIENT_SECRET` | string | OIDC client secret. **Env only** — never in config.     |
| `oidc.redirect_url`  | `CHIHIRO_OIDC_REDIRECT_URL`  | string | OAuth callback URL. HTTPS auto-enables secure cookies.  |
| `session_key`        | `CHIHIRO_SESSION_KEY`        | string | Session encryption key, **min 32 bytes**. **Env only**. |

```yaml
oidc:
  issuer_url: 'https://your-issuer.com'
  client_id: 'your-client-id'
  redirect_url: 'http://localhost:8080/auth/callback'
```

```sh
export CHIHIRO_OIDC_CLIENT_SECRET="..."
export CHIHIRO_SESSION_KEY="$(openssl rand -base64 32)"
```

### Redis / sessions

| Key                 | Env var                  | Type   | Default          | Description                                                              |
| ------------------- | ------------------------ | ------ | ---------------- | ------------------------------------------------------------------------ |
| `redis.addr`        | `CHIHIRO_REDIS_ADDR`     | string | `localhost:6379` | Redis address for session storage.                                       |
| `redis.username`    | `CHIHIRO_REDIS_USERNAME` | string | `""`             | Redis username (optional).                                               |
| `redis.password`    | `CHIHIRO_REDIS_PASSWORD` | string | `""`             | Redis password. **Env only**.                                            |
| `redis.session_ttl` | `CHIHIRO_SESSION_TTL`    | int    | `3600`           | Session lifetime in seconds.                                             |
| `session.secure`    | `CHIHIRO_SESSION_SECURE` | bool   | auto             | Force the cookie `Secure` flag. Auto-enabled when redirect URL is HTTPS. |

```yaml
redis:
  addr: '127.0.0.1:6379'
  username: ''
  session_ttl: 7200
```

### Cluster

| Key                              | Env var                      | Type     | Description                                          |
| -------------------------------- | ---------------------------- | -------- | ---------------------------------------------------- |
| `cluster.domain`                 | `CHIHIRO_CLUSTER_DOMAIN`     | string   | Base domain used for generated clusters.             |
| `cluster.ca_namespace`           | `CHIHIRO_CLUSTER_CA_NAMESPACE` | string | Namespace with one ConfigMap `<namespace>.<name>` per cluster holding its public `ca.crt`. When set, Chihiro never reads Secrets. |
| `cluster.write_with_own_account` | `CHIHIRO_WRITE_WITH_OWN_ACCOUNT` | bool | Make changes with Chihiro's own account instead of the user's. Default `false`; see [Security](#security). |
| `cluster.port`                   | `CHIHIRO_CLUSTER_PORT`       | int      | API server port for generated kubeconfigs.           |
| `cluster.available_versions`     | `CHIHIRO_AVAILABLE_VERSIONS` | []string | Selectable Kubernetes versions (comma-sep in env).   |
| `cluster.admin_groups`           | `CHIHIRO_ADMIN_GROUPS`       | []string | OIDC groups with full access to all clusters/fields. |
| `cluster.creator_groups`         | `CHIHIRO_CREATOR_GROUPS`     | []string | OIDC groups allowed to create/edit/delete clusters.  |
| `cluster.limits.max_clusters`    | `CHIHIRO_MAX_CLUSTERS`       | int      | Max number of clusters.                              |
| `cluster.limits.max_total_nodes` | `CHIHIRO_MAX_TOTAL_NODES`    | int      | Max total worker nodes across clusters.              |
| `cluster.limits.max_total_cp`    | `CHIHIRO_MAX_TOTAL_CP`       | int      | Max total control plane replicas across clusters.    |

```yaml
cluster:
  domain: 'mgmt.example.lan'
  port: 443
  available_versions: ['v1.36.1', 'v1.35.4']
  admin_groups: [kube-admin]
  creator_groups: [kube-admin, cluster-creators]
  limits:
    max_clusters: 5
    max_total_nodes: 10
    max_total_cp: 9
```

The limits apply when creating a cluster and to every later change. A fleet
already over a limit can still shrink.

### Security

Chihiro protects itself, whatever it runs on:

- **Changes are made as the signed-in user**, with their own ID token. Kubernetes
  decides, and its audit log names the person. Chihiro's own account only needs to
  read, so breaking into Chihiro does not give power over the clusters. At startup
  it checks its own rights and warns about the ones it does not need.
- **The process locks itself down** (Landlock, Linux 5.13 or newer): once started
  it can neither run a program nor change a file.
- **Sessions are encrypted** and signed before they reach Redis. Someone with
  access to Redis can neither read, use, make up nor swap one.
- **Requests from other websites are refused**, and the page runs no inline script.
- `X-Forwarded-For` is only believed from private addresses, or those listed in
  `trusted_proxies`.

For the first point, the management cluster must accept Chihiro's ID tokens (same
OIDC issuer, client ID in the audience) and the people who manage clusters need
rights on `clusters.cluster.x-k8s.io` there. If yours cannot, set
`cluster.write_with_own_account: true` and give Chihiro's account `create`,
`update` and `delete` on clusters. The MCP endpoint has no signed-in user: it can
only read unless this is set.

### Read-only clusters

Clusters carrying the label `chihiro.io/readonly: "true"` are visible in the
dashboard but never mutated by chihiro. This exists so clusters owned by
another tool (GitOps, `clusterctl`, a different chihiro instance) can be
surfaced without handing chihiro write access.

Behaviour:

- **Visible**: the watcher discovers read-only clusters via a dedicated
  `List`/`Watch` and merges them into the same dashboard as managed ones.
- **No mutation**: every mutating endpoint is refused with HTTP 403, regardless
  of user role. The UI hides the Delete button and all per-field Edit buttons.
- **Kubeconfig still works**: the kubeconfig download issues a per-user OIDC
  exec credential and touches nothing on the cluster itself.
- **Quota excluded**: read-only clusters do not count toward
  `cluster.limits.max_clusters`, `max_total_nodes`, or `max_total_cp`.
- **Admin-only by default**: `canUserAccessCluster` denies non-admins when
  `chihiro.io/groups` is absent. To share a read-only cluster with a team,
  add the `chihiro.io/groups` annotation to it — the same annotation used on
  managed clusters.
- **Freezes a managed cluster**: adding the label to a cluster that chihiro
  created also freezes it. Removing the label restores full mutability.

Example:

```sh
kubectl label cluster my-foreign-cluster chihiro.io/readonly=true
```

The label key, value, and derived selectors are defined in
`internal/cluster/manager.go` (`ReadOnlyLabel`, `ReadOnlySelector`,
`MutableSelector`).

## MCP (Model Context Protocol)

Chihiro exposes an MCP endpoint at `/mcp` that lets LLM clients (Claude,
Cursor, OpenCode, etc.) manage clusters through natural language. The server
implements the Streamable HTTP transport.

### Configuration

| Key           | Env var                | Type   | Description                                                           |
| ------------- | ---------------------- | ------ | --------------------------------------------------------------------- |
| `mcp.api_key` | `CHIHIRO_MCP_API_KEY`  | string | API key for authenticating MCP requests. Leave empty to disable MCP. |

```yaml
mcp:
  api_key: 'your-secret-key'
```

```sh
export CHIHIRO_MCP_API_KEY="$(openssl rand -base64 32)"
```

> The API key is not a person, so by default MCP can only read. To let it change
> clusters, see [Security](#security).

> In devmode, MCP is always enabled and authentication is skipped — no API key
> required.

### Tools

The MCP server exposes these tools:

| Tool              | Description                                              |
| ----------------- | -------------------------------------------------------- |
| `list_clusters`   | List all clusters visible to the authenticated user.     |
| `describe_cluster`| Get detailed info about a cluster by name.               |
| `get_versions`    | List available Kubernetes versions.                      |
| `get_limits`      | Get fleet resource limits and current usage.             |
| `get_parameters`  | Discover template parameters for cluster creation.       |
| `preview_cluster` | Render cluster YAML without creating it.                 |
| `create_cluster`  | Create a new CAPI cluster with given options.            |
| `delete_cluster`  | Delete a cluster by name.                                |
| `edit_cluster`    | Edit a cluster field (version, nodes, CP, groups, etc.). |

### Connecting clients

#### OpenCode

Add to your `opencode.json`:

```json
{
  "mcp": {
    "chihiro": {
      "type": "http",
      "url": "http://localhost:8080/mcp"
    }
  }
}
```

In production, add the API key header:

```json
{
  "mcp": {
    "chihiro": {
      "type": "http",
      "url": "http://localhost:8080/mcp",
      "headers": {
        "Authorization": "Bearer your-secret-key"
      }
    }
  }
}
```

#### Claude Desktop

Add to `claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "chihiro": {
      "type": "streamableHttp",
      "url": "http://localhost:8080/mcp"
    }
  }
}
```

In production, add the API key header:

```json
{
  "mcpServers": {
    "chihiro": {
      "type": "streamableHttp",
      "url": "http://localhost:8080/mcp",
      "headers": {
        "Authorization": "Bearer your-secret-key"
      }
    }
  }
}
```

#### Claude Code

```sh
# Devmode (no auth)
claude mcp add --transport http chihiro http://localhost:8080/mcp

# Production (with API key)
claude mcp add --transport http chihiro http://localhost:8080/mcp \
  --header "Authorization: Bearer your-secret-key"
```

#### Cursor

Add to Settings > MCP Servers:

- **Type**: HTTP
- **URL**: `http://localhost:8080/mcp`
- **Headers** (production only): `Authorization: Bearer your-secret-key`

### Example workflow

Once connected, you can ask the LLM to manage clusters:

> "List all my clusters"
> "Create a cluster named staging-1 with 3 worker nodes running v1.31.2 for the platform-admins group"
> "How many clusters am I allowed to create?"
> "What Kubernetes versions are available?"
> "Show me the details of staging-1"
> "Scale staging-1 to 5 worker nodes"
> "Delete staging-1"

The LLM will call the appropriate MCP tools, which enforce the same
authorization rules as the web UI.

## Sveltos integration

Chihiro can show the add-on deployment status reported by
[Sveltos](https://projectsveltos.github.io/sveltos/) on each cluster card. The
integration is **opt-in** and read-only: chihiro never writes Sveltos objects.

| Key               | Env var                   | Type | Default | Description                                   |
| ----------------- | ------------------------- | ---- | ------- | --------------------------------------------- |
| `sveltos.enabled` | `CHIHIRO_SVELTOS_ENABLED` | bool | `false` | Watch Sveltos ClusterSummaries and show them. |

```yaml
sveltos:
  enabled: true
```

Sveltos creates one `ClusterSummary` (`config.projectsveltos.io/v1beta1`) per
(profile, cluster) pair, in the cluster's namespace. Chihiro watches them all
and turns each `ClusterProfile`/`Profile` targeting a CAPI cluster
(`spec.clusterType: Capi`) into an **add-on**, with every deployment the
profile defines — Helm charts (`helmCharts`), resources (`policyRefs`) and
Kustomize sources (`kustomizationRefs`) — and its Sveltos feature status
(`Provisioned`, `Provisioning`, `Failed`, …) and failure message. A Helm
release already managed by another profile shows as `Conflict`.

- **Dashboard cards** show an **Add-ons** row: one chip per add-on, coloured by
  state (failing first), with a `ready/failing/in progress` summary. Each chip
  opens that add-on on the cluster page.
- **Cluster page** (`/clusters/<namespace>/<name>`, see
  [Cluster page](#cluster-page)) lists every parameter and every add-on.
  Parameters that control an add-on show its state and link to it; each add-on
  card shows the parameter(s) controlling it (with their edit button), the
  profile's sync mode, tier and `dependsOn`, the state of each Sveltos feature
  (Helm, Resources, Kustomize) with its last apply time and retry count, the
  `ClusterSummary`, the label keys its cluster selector uses and each
  deployment (Helm repository, and a newer chart version when Sveltos reports
  one). An expandable **deployed resources** list shows what the profile
  actually applied, read from the cluster's Sveltos `ClusterConfiguration`.

#### Linking parameters to add-ons

Nothing is hardcoded: chihiro links a parameter to an add-on when

1. the parameter writes a cluster label (`path: metadata.labels.'<key>'`) and
   the add-on's cluster selector (`matchLabels`/`matchExpressions`) uses that
   label key — e.g. a `cilium` boolean writing
   `addons.example.io/cilium` is linked to the ClusterProfile selecting on
   `addons.example.io/cilium`; or
2. the parameter lists the add-on in `addons` — for parameters that don't
   write a label. Entries match an add-on by `name`, `<kind>/<name>` or
   `<namespace>/<name>`:

```yaml
parameters:
  imageName:
    type: select
    path: 'spec.topology.variables[2].value'
    addons: ['ClusterProfile/node-tuning']
```

A linked add-on is shown under the parameter's label, so users see "Cilium
CNI" rather than a profile name. The UI renders add-ons through a
provider-agnostic adapter (`ADDON_PROVIDERS` in `web/static/js/clusters.js`),
so another add-on provider can be plugged in by exposing its status on the
cluster object and adding an adapter.

The status is part of the cluster object, so it follows the same per-user
access rules and is also returned by the MCP `describe_cluster` tool. If the
ClusterSummary CRD is not installed, chihiro logs a warning and retries every
minute, so Sveltos can be installed after chihiro.

The service account needs read access to ClusterSummaries, and `get` on
ClusterConfigurations for the deployed resources list (both already included
in `manifests/rbacs/rbacs.yaml`; without the latter, the rest of the add-on
status still works):

```yaml
- apiGroups: ['config.projectsveltos.io']
  resources: ['clustersummaries']
  verbs: ['get', 'list', 'watch']
- apiGroups: ['config.projectsveltos.io']
  resources: ['clusterconfigurations']
  verbs: ['get']
```

## Browser terminals

A **Terminal** button on each cluster card and page opens a prompt on that
cluster with the signed-in user's own rights, exactly those of the kubeconfig
they can download. It only shows when the cluster itself says the user may do
something there, and the server checks again when it is opened.

The prompt is not a shell. It runs `kubectl`, `sofka`, `flux` and `sveltosctl`,
optionally joined with `|` to `jq`, `yq`, `grep`, `sed`, `awk`, `less`, `head`,
`tail`, `sort`, `uniq`, `wc`, `cut` and `tr`. Each session is a throwaway pod
with no shell and no Kubernetes identity of its own; only the programs of the
image can run in it (this needs Landlock in the servers' kernel).

On opening, and with `whoami`, it shows the user, groups and rights the cluster
itself reports. `k` is short for `kubectl` and `k9s` for `sofka`. Tab completes commands,
options and the names of things on the cluster.

| Config key | Env var | Default | Description |
|---|---|---|---|
| `terminal.image` | `CHIHIRO_TERMINAL_IMAGE` | empty (off) | Image built from `terminal/Dockerfile`. Without a tag, this build's commit is used. |
| `terminal.namespace` | `CHIHIRO_TERMINAL_NAMESPACE` | `chihiro-terminal` | Namespace of the management cluster the pods run in. |

The clusters must accept the ID token Chihiro receives: same OIDC issuer, and
their client ID in the token's audience (with Zitadel, both apps in the same
project). The namespace needs a deny-by-default NetworkPolicy that lets pods
reach DNS and the clusters' API servers, a quota, and a Role giving Chihiro
`pods` (get, list, create, delete) and `pods/exec` (get, create).

People signed in before the feature was enabled must sign out and in once.

## Cluster page

The dashboard shows one card per cluster: status, control plane and worker
readiness (from the CAPI v1beta2 `status.controlPlane`/`status.workers`
replica counts, or the spec counts on older clusters), the most important
unhealthy condition, add-on chips and access groups. The stat tiles and the
search box/status chips above the cards filter the list (**Issues** = a failing
condition or add-on).

Each cluster has its own page at `/clusters/<namespace>/<name>` (card name or
**More details**), with a section nav:

- **Overview** — ClusterClass, infrastructure and control plane providers,
  failure domains, worker groups, networking (with a copyable API endpoint),
  access groups, creator and the cluster's labels.
- **Health** — every CAPI condition with reason, message and age, problems
  first.
- **Machines** — the cluster's `Machine`s grouped by control plane and
  MachineDeployment: phase/readiness, version, node, OS, address, failure
  domain and age. Read on demand from `GET /api/clusters/<name>/details`
  (refreshed every 20s while the page is open), which applies the same access
  check as the cluster list.
- **Parameters** and **Add-ons** — see [Sveltos integration](#sveltos-integration).

## Cluster templating

`cluster.template` is the CAPI `Cluster` YAML rendered on creation. It contains
`{{ chihiro.<key> }}` placeholders that are filled from **parameters** (user
inputs) and **injections** (built-in fields). Worker groups have their own
schema and template.

### `cluster.parameters`

Each placeholder `{{ chihiro.<key> }}` in the template maps to a parameter that
becomes a form input.

| Field                        | Type     | Description                                                                                                                                                                      |
| ---------------------------- | -------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `label`                      | string   | UI label (defaults to a humanized key).                                                                                                                                          |
| `description`                | string   | Help text shown under the input.                                                                                                                                                 |
| `type`                       | string   | `string` \| `number` \| `select` \| `boolean`.                                                                                                                                   |
| `default`                    | scalar   | Pre-filled value. May reference other params, e.g. `{{ chihiro.version }}`.                                                                                                      |
| `options`                    | list     | Choices for `select`. Plain strings, or `{value, label, constrain}`.                                                                                                             |
| `required`                   | bool     | Field must be non-empty.                                                                                                                                                         |
| `min` / `max`                | int      | Numeric bounds for `number`.                                                                                                                                                     |
| `true_value` / `false_value` | string   | Strings substituted for a `boolean` when on/off (default `true`/`false`).                                                                                                        |
| `editable`                   | bool     | Expose a post-creation edit button. Requires `path`.                                                                                                                             |
| `path`                       | string   | YAML path on the live `Cluster` to write edits to.                                                                                                                               |
| `visible_groups`             | []string | Restrict who can see/edit, and set at creation. Empty = everyone. Admins always see.                                                                                             |
| `recompute_on`               | []string | List of fields whose change should re-resolve this parameter. Useful when a parameter depends on another but the dependency can't be inferred from `constrain` metadata.         |
| `implies`                    | list     | Declares fields this parameter sets when edited. Each entry is `{field, source}` where `field` is the target field and `source` is a map of allowed values to the value to push. |
| `addons`                     | []string | Add-ons this parameter controls, for the UI to link them (see [Linking parameters to add-ons](#linking-parameters-to-add-ons)). Label-writing parameters are linked automatically. |

```yaml
parameters:
  podCIDR:
    label: 'Pod CIDR'
    type: string
    default: '10.207.0.0/16'
  cilium:
    label: 'Cilium CNI'
    type: boolean
    default: true
    true_value: enabled
    false_value: disabled
    editable: true
    path: "metadata.labels.'sveltos.argus.rpcu.io/cilium'"
    visible_groups: [kube-admin]
```

`select` options can be **constrained** to certain values of another field
(any built-in injection or another parameter) via `constrain: { <field>:
[values] }`. An option is only valid while every constrained field holds one of
the listed values. This works in both directions:

- When the constrained field changes, this parameter is recomputed to the first
  compatible option (no `recompute_on` needed).
- When an option that pins a field to a single value is selected, that value is
  pushed back to the field.

```yaml
imageName:
  type: select
  options:
    - value: 'kaas-25.11-{{ chihiro.version }}'
      label: '25.11'
      constrain:
        version: ['v1.35.4']
    - value: 'kaas-26.05-{{ chihiro.version }}'
      label: '26.05'
      constrain:
        version: ['v1.36.1']
  editable: true
  path: 'spec.topology.variables[2].value'
```

Constraints are generic — you can constrain one parameter to another, e.g. a
driver valid only in certain regions:

```yaml
region:
  type: select
  options: [eu, us]
  default: eu
driver:
  type: select
  options:
    - value: 'eu-driver'
      constrain: { region: [eu] }
    - value: 'us-driver'
      constrain: { region: [us] }
  editable: true
  path: 'spec.topology.variables[3].value'
```

When `constrain` metadata is enough to express the dependency, Chihiro
auto-detects it. For cases where the dependency cannot be inferred from the
option constraints, use `recompute_on` to declare it explicitly:

```yaml
customImage:
  type: select
  options: [img-a, img-b]
  recompute_on: [version]
  editable: true
  path: 'spec.topology.variables[4].value'
```

The `implies` field lets a parameter push values to other fields when edited.
Each entry maps a target field to a set of allowed source values and the value
to write:

```yaml
region:
  type: select
  options: [eu, us]
  implies:
    - field: driver
      source:
        eu: 'eu-driver'
        us: 'us-driver'
  editable: true
  path: 'spec.topology.variables[0].value'
```

### `cluster.injections`

Built-in cluster fields written at a given YAML path after the template is
parsed. Keys are well-known: `name`, `version`, `serviceDomain`, `groups`,
`workerGroups`, `controlPlaneReplicas`.

| Field            | Type     | Description                                                 |
| ---------------- | -------- | ----------------------------------------------------------- |
| `path`           | string   | YAML path the value is written to (`groups` has none).      |
| `label`          | string   | UI label.                                                   |
| `editable`       | bool     | Expose a post-creation edit button.                         |
| `min` / `max`    | int      | Numeric bounds (e.g. control plane replicas).               |
| `visible_groups` | []string | Restrict who can edit. Empty = everyone with modify rights. |

```yaml
injections:
  version:
    path: spec.topology.version
    label: 'Kubernetes Version'
    editable: true
  controlPlaneReplicas:
    path: spec.topology.controlPlane.replicas
    label: 'Control Plane Replicas'
    editable: true
    min: 1
    max: 9
    visible_groups: [kube-admin]
```

### Worker groups

`cluster.worker_group_fields` defines the per-group inputs; the value of each
field lands wherever `worker_group_template` references it as
`{{ chihiro.field.<key> }}`. Fields = what the user types, template = the YAML
shape. The template is rendered once per group and appended to
`spec.topology.workers.machineDeployments`.

| Field            | Type     | Description                                       |
| ---------------- | -------- | ------------------------------------------------- |
| `label`          | string   | UI label.                                         |
| `type`           | string   | `string` \| `number` \| `select`.                 |
| `options`        | []string | Choices for `select`.                             |
| `default`        | string   | Pre-filled value.                                 |
| `required`       | bool     | Field must be non-empty.                          |
| `min` / `max`    | int      | Numeric bounds for `number`.                      |
| `order`          | int      | Left-to-right display order (ties broken by key). |
| `visible_groups` | []string | Restrict who can see/edit.                        |

```yaml
worker_group_fields:
  name:
    label: 'Group name'
    type: string
    required: true
    order: 0
  flavor:
    label: 'Flavor'
    type: select
    options: [small, medium, large]
    default: medium
    order: 1
  replicas:
    label: 'Replicas'
    type: number
    default: '1'
    min: 1
    max: 10
    order: 2
worker_group_template: |
  name: {{ chihiro.field.name }}
  replicas: {{ chihiro.field.replicas }}
  variables:
    overrides:
      - name: workerFlavor
        value: {{ chihiro.field.flavor }}
```

## Examples

- `manifests/config.yaml` — full config example, and the single source for the
  deployed ConfigMap. The repo-root `config.yaml` is a symlink to it, so
  `--config=config.yaml` keeps working for local runs.
- `manifests/kustomization.yaml` — generates the `chihiro-config` ConfigMap from
  that file via `configMapGenerator`, so the config is never duplicated.
- `manifests/secret-example.yaml` — secrets template (client secret, session key, redis password).
