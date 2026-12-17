# Configuration

Cattery reads a YAML configuration file. Pass its path with `cattery server -c /path/to/config.yaml`; without `-c`, cattery looks for `config.yaml` first in `/etc/cattery/` and then in the working directory, and uses the first one found.

### Example:

```yaml
server:
  listenAddress: "0.0.0.0:5137"
  statusListenAddress: "0.0.0.0:5138"
  advertiseUrl: https://example.org

database:
  uri: mongodb://localhost:27017/
  database: cattery

stale:
  pollInterval: 1m
  thresholds:
    creating: 5m
    registering: 5m
    registered: 15m
    deleting: 15m

coordination:
  backend: memory

github:
  - name: my-org
    appId: 123456
    appClientId: Iv123abC
    installationId: 987654321
    privateKeyPath: my-app.private-key.pem

providers:
  - name: docker-local
    type: docker

  - name: gce-prod
    type: google
    project: my-gcp-project
    credentialsFile: my-gcp-creds.json

  - name: nomad-scw
    type: nomad
    address: https://nomad.internal:4646
    token: <nomad-acl-token>
    namespace: runners

trayTypes:
  - name: cattery-docker-local
    provider: docker-local
    shutdown: false
    runnerGroupId: 1
    githubOrg: my-org
    maxTrays: 3
    maxParallelCreation: 5
    config:
      image: cattery-runner-tiny:latest

  - name: cattery-gce-prod
    provider: gce-prod
    shutdown: true
    githubOrg: my-org
    runnerGroupId: 3
    maxTrays: 10
    extraMetadata:
      cattery-agent-version: 0.0.4
    config:
      zones:
        - europe-west1-c
        - europe-west1-d
      machineType: e2-standard-4
      instanceTemplate: global/instanceTemplates/cattery-default

  - name: cattery-nomad
    provider: nomad-scw
    githubOrg: my-org
    runnerGroupId: 3
    maxTrays: 5
    shutdown: true
    config:
      jobId: scw-cattery-runner-tray
      runnerFolder: /cattery
      script: |
        echo "extra setup for $TRAY_NAME"
```

### Config sections

#### server

| Key                  | Type   | Required | Description                                                                                                              |
|----------------------|--------|----------|--------------------------------------------------------------------------------------------------------------------------|
| listenAddress        | string | yes      | Host:port for the HTTP server to bind (e.g., 0.0.0.0:5137).                                                             |
| statusListenAddress  | string | no       | Separate host:port for the /status and /metrics endpoints. If empty or equal to listenAddress, served on the agent port. |
| advertiseUrl         | string | yes      | Public base URL where the server is reachable. Passed to agents.                                                         |
| agentAuth            | bool   | no       | Require each tray's own token on its `/agent/*` requests. Defaults to `true`. See [Agent authorization](#agent-authorization). |
| agentBinaries        | object | no       | The `/agent/download` endpoint: whether it is served, and where the server finds cattery binaries for platforms other than its own. See [Serving agent binaries](#serving-agent-binaries). |

##### Agent authorization

Every tray gets its own token when it is created. The provider hands the token to the machine, the agent sends it with each request as `Authorization: Bearer <token>`, and the server accepts a request for a tray only with that tray's token. A tray's id is also its runner name and is not secret; with the check on, knowing it is no longer enough to register as that tray, delete it or re-run its job.

What the token does and does not protect:

- It is not hidden from the job. A job runs as root on its tray and can read the token. The token only lets its holder act on that one tray.
- A tray registers once. After its agent has received a runner registration, the token cannot get another one (`409`), so a token copied out of a job cannot be used to start a runner somewhere else.
- The server stores a SHA-256 hash of the token, not the token.
- `/agent/download`, `/status` and `/metrics` are not covered.

How the token reaches the agent:

| Provider | Where the provider puts the token                    | What you have to do                                                                                  |
|----------|------------------------------------------------------|------------------------------------------------------------------------------------------------------|
| docker   | `--token` argument of the container command          | Nothing, but the image's cattery binary must know `--token` (this version or later).                 |
| google   | Instance metadata `cattery-agent-token`              | The image's startup script must pass it to the agent as `--token`.                                   |
| nomad    | Dispatch meta `bootstrap_token` (`$BOOTSTRAP_TOKEN`) | Nothing, unless your `script` replaces the generated `exec`: then pass `--token "$BOOTSTRAP_TOKEN"`. |

Anything else on the tray that calls the server must send the same header. The usual case is a preemption hook that calls `POST /agent/interrupt/<tray-id>`. For a GCE image:

```bash
md() { curl -fsS -H 'Metadata-Flavor: Google' "http://metadata.google.internal/computeMetadata/v1/instance/attributes/$1"; }

# startup script
cattery agent -i "$(md cattery-agent-id)" -s "$(md cattery-url)" --token "$(md cattery-agent-token)" --runner-folder /action-runner

# preemption hook
curl -fsS -X POST -H "Authorization: Bearer $(md cattery-agent-token)" "$(md cattery-url)/agent/interrupt/$(md cattery-agent-id)"
```

On GCE, instance metadata can also be read through the Compute API by anyone with `compute.instances.get` in the project. Do not grant that to the service account attached to runner VMs, or a job on one tray could read another tray's token.

Responses: `401` for a missing or wrong token, `409` for a second registration.

**Turning the check on for an existing installation.** `agentAuth` only controls the check; trays are given their token either way. With the check on, a tray whose agent sends no token never registers and is removed as stale, and trays created before the upgrade have no token at all. So update in this order:

1. Put an agent binary of this version or later on the trays: rebuild the docker runner image, rebuild the GCE image. Do this before upgrading the server. The upgraded server starts docker containers with `--token`, whatever `agentAuth` is set to, and an older agent does not know that flag and exits. The new agent works with an older server. Nomad trays that run the generated payload download the binary from the server and need nothing.
2. Upgrade the server with `agentAuth: false`.
3. Make whatever starts the agent pass the token, using the table above.
4. Remove `agentAuth: false` once the trays created before step 3 are gone.

##### Serving agent binaries

A tray can fetch the cattery binary it runs its agent from straight from the server:

```bash
curl -fsSL "$CATTERY_URL/agent/download?os=$(uname -s)&arch=$(uname -m)" -o /usr/local/bin/cattery
```

`os` and `arch` select the platform. Both are optional and default to the server's own, and both are case-insensitive. Besides Go's names they accept what a machine reports about itself, so the values can be passed through unchanged:

| Parameter | Accepted values                                                   |
|-----------|-------------------------------------------------------------------|
| os        | `linux`, `darwin` (or `macos`), `windows` (or `Windows_NT`)       |
| arch      | `amd64` (or `x86_64`, `x64`), `arm64` (or `aarch64`)              |

Always pass both when the trays may differ from the server: without them the answer depends on the machine the server happens to run on.

The server resolves the binary in this order:

1. Its own platform is served from its own executable.
2. Any other platform is looked up in `agentBinaries.dir`, under the release asset name for the server's own version: `cattery_<os>_<arch>_<version>`, plus `.exe` on windows (for example `cattery_linux_arm64_0.4.0`). Files for another version are ignored, so a folder that outlives an upgrade never serves a stale agent.
3. If the file is missing and `agentBinaries.download` is on, the server downloads that asset from the [GitHub release](https://github.com/paritytech/cattery/releases) matching its version, stores it in the folder and serves it.

The official image ships both linux binaries: its own, plus the other architecture already placed in the default folder. An amd64 server therefore serves arm64 linux trays (and the other way round) with no configuration. macOS and windows binaries are not in the image; drop them into the folder or turn `download` on.

The endpoint is not authenticated and is meant for a private network. Where the agent port is reachable from untrusted networks, set `agentBinaries.enabled: false` and put the binary on the trays some other way (bake it into the image, or download it from the GitHub release). The endpoint then answers `404`. The nomad provider's bootstrap script downloads the agent from this endpoint, so keep it on for nomad tray types.

| Key      | Type   | Required | Description                                                                                         |
|----------|--------|----------|-----------------------------------------------------------------------------------------------------|
| enabled  | bool   | no       | Serve `GET /agent/download`. Defaults to `true`.                                                    |
| dir      | string | no       | Folder holding the binaries. Defaults to `/var/lib/cattery/agents`.                                 |
| download | bool   | no       | Download a binary missing from `dir` from the GitHub release matching the server version. Defaults to `false`. |

Responses: `400` for an unknown `os`/`arch`, `404` when the server has no binary for the platform, `502` when the on-demand download fails.

On-demand download has three requirements:

- **A released version.** Only releases have assets. A server built from a commit (pull request and `main` images are versioned by commit SHA) has nothing to download and answers `404`.
- **Egress** from the server to `github.com` and to `release-assets.githubusercontent.com`, where GitHub redirects release downloads.
- **A writable folder.** The default folder in the official image is writable by the cattery user. With a read-only root filesystem, mount a volume (an `emptyDir` is enough) at `dir`; this hides the binary shipped in the image, which is then downloaded like the others.

macOS and windows agents register and run jobs, but `shutdown: true` only powers off linux machines.

#### database

| Key      | Type   | Required | Description                                                   |
|----------|--------|----------|---------------------------------------------------------------|
| uri      | string | yes      | MongoDB connection string (e.g., mongodb://localhost:27017/). |
| database | string | yes      | Database name (e.g., cattery).                                |

#### stale
Optional. Configures the cleanup loop that deletes trays stuck in a non-running status. A tray whose status has not changed for longer than its threshold is deleted (the provider resource is cleaned up and the record removed). `running` trays are never stale.

| Key          | Type                    | Required | Description                                                                                                                                     |
|--------------|-------------------------|----------|-------------------------------------------------------------------------------------------------------------------------------------------------|
| pollInterval | duration                | no       | How often stale trays are looked for. Default `1m`.                                                                                             |
| thresholds   | map[status]duration     | no       | Per-status age after which a tray is stale. Keys: `creating`, `registering`, `registered`, `deleting`. Defaults: `5m`, `5m`, `15m`, `15m`. Statuses missing from the map are not checked. |

Durations use Go syntax (`30s`, `5m`, `1h30m`). Independently of this loop, an agent whose tray has sat in `registered` (idle, no job) for 15 minutes is told to shut down on its next ping.

A `registered` tray is removed only after its runner has been deregistered from GitHub. GitHub refuses that while the runner is executing a job, which happens when the job-started message has not reached the server yet. Such a tray is kept and tried again on the next pass, and so is one whose runner GitHub could not be asked about.

#### coordination
Optional. Selects the leader-election backend for running more than one server replica. Each tray type's scale set poller (the GitHub session), the workflow restarter and the stale tray cleanup each run on exactly one replica at a time; every replica serves the agent HTTP API regardless.

| Key                         | Type     | Required | Description                                                                                                                      |
|-----------------------------|----------|----------|----------------------------------------------------------------------------------------------------------------------------------|
| backend                     | enum     | no       | `memory` (default), `mongo` or `k8s`. `memory` always leads and is correct **only for a single replica**. `mongo` stores leases in the configured database. `k8s` uses `coordination.k8s.io` Leases and must run in-cluster with RBAC to get/create/update leases. |
| lease.ttl                   | duration | no       | Lease validity; bounds worst-case failover after a leader dies. Default `30s`. Ignored by `memory`.                              |
| lease.renewInterval         | duration | no       | How often a leader renews. Default `ttl/3`. Must stay well below `ttl`.                                                          |
| lease.retryInterval         | duration | no       | How often a non-leader retries acquisition. Default `5s`.                                                                        |
| kubernetes.namespace        | string   | no       | `k8s` only. Namespace for Lease objects. Defaults to the pod's namespace.                                                        |
| kubernetes.leaseNamePrefix  | string   | no       | `k8s` only. Prefix prepended to the sanitized lease key to form the Lease name.                                                  |

Lease keys are the tray type names plus `cattery-restarter` and `cattery-stale-trays`; do not name a tray type after those two.

#### github
A list of GitHub organizations/accounts the server manages via a GitHub App.

| Key            | Type   | Required | Description                                             |
|----------------|--------|----------|---------------------------------------------------------|
| name           | string | yes      | Name of the GitHub organization                         |
| appId          | int    | yes      | GitHub App ID                                           |
| appClientId    | string | yes      | GitHub App Client ID                                    |
| installationId | int    | yes      | Installation ID of that App in the organization/account |
| privateKeyPath | string | no       | Path to the App private key PEM on disk                 |

#### providers
Providers define how trays (runner machines) are provisioned. At least one provider is required.

Common fields for all providers:

| Key  | Type   | Required | Description                                         |
|------|--------|----------|-----------------------------------------------------|
| name | string | yes      | Provider name to reference from trayTypes.          |
| type | enum   | yes      | Provider type. Currently implemented: docker, google (GCE), nomad. |

Provider-specific fields:

- docker

  The docker provider has no extra fields.

- google (GCE)
  
  | Key             | Type   | Required | Description                                  |
  |-----------------|--------|----------|----------------------------------------------|
  | project         | string | yes      | GCP project ID                               |
  | credentialsFile | string | no       | Path to GCP service account JSON credentials. If omitted, uses Application Default Credentials. |

- nomad

  Cattery dispatches each tray as a child of a **parameterized parent job** that must already be registered in your Nomad cluster. The provider supplies `tray_name`, `bootstrap_token` (the tray's [agent token](#agent-authorization)) and `cattery_url` as dispatch meta plus a generated bash payload that downloads and execs the cattery agent. Resources, driver and constraints come from the parent job spec — Nomad does not allow overriding them at dispatch time, so use distinct parameterized jobs for distinct resource shapes.

  | Key       | Type   | Required | Description                                                                                       |
  |-----------|--------|----------|---------------------------------------------------------------------------------------------------|
  | address   | string | yes      | Nomad agent HTTP(S) address, e.g. `https://nomad.internal:4646`.                                  |
  | token     | string | no       | Nomad ACL token. Needs `dispatch-job` (StartDeploy), `read-job` (WaitDeploy reads the evaluation), `list-jobs` (CleanTray's leaked-child recovery scan), and `deregister-job`/`purge-job` (CleanTray purges the dispatched child) on the parent job's namespace. See [Nomad ACL policies](https://developer.hashicorp.com/nomad/docs/secure/acl/policies) for the exact capability names in your Nomad version. |
  | namespace | string | no       | Nomad namespace to dispatch into. Defaults to `default`.                                          |
  | region    | string | no       | Nomad region. Defaults to the agent's region.                                                     |
  | tlsCaFile | string | no       | Path to a PEM CA bundle for verifying the Nomad agent's TLS certificate.                          |
  | insecure  | bool   | no       | Skip TLS verification. Dev-only. Accepts `true`/`false`, quoted or not.                          |

#### trayTypes
Defines one or more tray "profiles" that the Tray Manager can maintain.

| Key                 | Type               | Required | Description                                                                    |
|---------------------|--------------------|----------|--------------------------------------------------------------------------------|
| name                | string             | yes      | Unique name for the tray type. Also used as the runner scale set name/label.   |
| description         | string             | no       | Free-text description shown on the status page (Tray Types tab). Use it to document what the type provides: machine size, image, intended workloads. |
| provider            | string             | yes      | Name of a provider defined in `providers`.                                     |
| runnerGroupId       | int                | yes      | GitHub Runner Group ID to register runners into.                               |
| githubOrg           | string             | yes      | The GitHub org key, matching one of the entries under `github`.                |
| shutdown            | bool               | no       | Whether instances should self-terminate when the job completes.                |
| maxTrays            | int                | yes      | Maximum number of concurrent trays of this type. Also the scale set's runner capacity reported to GitHub. Must be greater than 0: with the default of 0 no trays are ever created. |
| maxParallelCreation | int                | no       | Maximum number of trays to create in parallel. Defaults to 10.                 |
| extraMetadata       | map[string]string  | no       | Extra key-value metadata passed to the provider (GCE instance metadata, Nomad dispatch meta; ignored by docker). Keys are lowercased when the file is read. |
| config              | provider-dependent | yes      | Provider-specific configuration for how to create a tray (see below).          |

Provider-specific config under trayType.config:

- docker config

  Containers are named after the tray id and started as `<image> /action-runner/cattery/cattery agent -i <tray-id> -s <advertiseUrl> --token <agent-token> --runner-folder /action-runner` with `host.docker.internal` mapped to the host, so the image must contain the cattery binary and the Actions runner at those paths (see [examples/Dockerfile-cattery-tiny](../examples/Dockerfile-cattery-tiny)).

  | Key        | Type   | Required | Description                                                                 |
  |------------|--------|----------|-----------------------------------------------------------------------------|
  | image      | string | yes      | Docker image to run for the agent/runner (e.g., cattery-runner-tiny:latest) |

- google (GCE) config

  Instances are named after the tray id and receive `cattery-url` (the `advertiseUrl`), `cattery-agent-id` (the tray id) and `cattery-agent-token` (the tray's [agent token](#agent-authorization)) as instance metadata, plus any `extraMetadata`. The image's startup script reads them and starts the agent. The GCP project comes from the provider.

  | Key              | Type     | Required | Description                                                                     |
  |------------------|----------|----------|---------------------------------------------------------------------------------|
  | zones            | []string | yes      | List of zones to create instances in (e.g. `europe-west1-c`); one is picked at random per tray |
  | machineType      | string   | yes      | Instance machine type (e.g. `e2-standard-4`)                                    |
  | instanceTemplate | string   | yes      | Template to base instances on (e.g. `global/instanceTemplates/cattery-default`) |

- nomad config

  | Key          | Type   | Required | Description                                                                                          |
  |--------------|--------|----------|------------------------------------------------------------------------------------------------------|
  | jobId        | string | yes      | ID of a parameterized parent job already registered in Nomad. Cattery dispatches one child per tray. |
  | runnerFolder | string | no       | Path inside the guest where the GitHub Actions runner distribution lives. Passed as `--runner-folder` to `cattery agent`. Defaults to `/cattery`. |
  | script       | string | no       | Inline bash, executed after the agent binary is downloaded and before the agent is exec'd. Use YAML's `\|` block scalar for multi-line. |

  **Bootstrap composition.** The provider builds the dispatched payload from three pieces:

  1. A fixed prelude that downloads the cattery agent binary for the guest's own platform from `$CATTERY_URL/agent/download?os=$(uname -s)&arch=$(uname -m)` to `/usr/local/bin/cattery` (see [Serving agent binaries](#serving-agent-binaries)).
  2. The optional `script` field, executed as a pre-agent hook.
  3. An `exec /usr/local/bin/cattery agent -i "$TRAY_NAME" -s "$CATTERY_URL" --token "$BOOTSTRAP_TOKEN" --runner-folder <runnerFolder>`, where `<runnerFolder>` defaults to `/cattery`.

  To take over the agent invocation entirely (e.g. when the image starts the agent itself via systemd), put your own `exec ...` at the end of `script` — the default exec emitted afterwards becomes unreachable. Your own invocation must pass `--token "$BOOTSTRAP_TOKEN"` too.

  **Parent-job contract.** The parameterized parent job must declare the `parameterized` stanza at the job level *and* materialize the dispatched payload at the task level via `dispatch_payload`. Without `dispatch_payload`, Nomad accepts the dispatch but never writes the payload bytes anywhere the task can read.

  ```hcl
  job "my-runner-tray" {
    type = "batch"

    parameterized {
      payload       = "required"
      meta_required = ["tray_name", "bootstrap_token", "cattery_url"]
    }

    group "g" {
      task "t" {
        // Nomad writes the dispatched payload to ${NOMAD_TASK_DIR}/bootstrap.sh
        // before the task starts.
        dispatch_payload {
          file = "bootstrap.sh"
        }

        // ... driver, config, resources ...
      }
    }
  }
  ```

  The dispatched bytes land at `${NOMAD_TASK_DIR}/bootstrap.sh`. Your task is responsible for executing that file *with the dispatch meta values exported as env vars* — the script generated by cattery references `$CATTERY_URL`, `$TRAY_NAME` and `$BOOTSTRAP_TOKEN`. Two common ways to wire that up:

  - For raw_exec / exec drivers running directly on the host: source a small env file and exec the payload, e.g.
    ```
    set -a; . /etc/cattery/bootstrap.env; set +a
    bash "$NOMAD_TASK_DIR/bootstrap.sh"
    ```
  - For VM-style drivers (qemu, firecracker, custom `nomad-runner-vm` wrappers): render a cloud-init userdata template that uses `write_files` to drop the meta values into an env file (e.g. `/etc/cattery/bootstrap.env`) and a `runcmd` that sources it before exec'ing the dispatched payload. The wrapper bakes the rendered userdata into the guest's cidata seed iso.

  Either approach must produce an environment where `TRAY_NAME`, `BOOTSTRAP_TOKEN` and `CATTERY_URL` are exported when the payload script runs.

  **Lifecycle.**

  - Cattery dispatches the parent job with `idPrefixTemplate = tray.Id` and `IdempotencyToken = tray.Id`, and stores `dispatchedJobId` + `evalId` + `parentJobId` in the tray's provider data. The provider stages `parentJobId` and `namespace` in memory before the dispatch call; the trayManager persists provider data once `StartDeploy` returns (success path) or right before cleanup (error path). This recovers the case where Dispatch creates the child but the HTTP response is lost — it does *not* recover a process crash mid-dispatch (parentJobId never reaches the database in that window).
  - Cattery blocks until the dispatch evaluation leaves `pending`. `complete` → success; `blocked` → returned as `ErrCapacityBlocked` (Nomad has no capacity for this alloc); `failed`/`canceled` → error.
  - On tray cleanup, the dispatched child job is deregistered with `purge=true`. If `dispatchedJobId` is missing (e.g., the dispatch response was lost in transit), cattery lists the parent's dispatched children with the prefix `<parentJobId>/dispatch-` and deregisters any whose ID starts with `<parentJobId>/dispatch-<trayId>-` (the shape Nomad assigns when `idPrefixTemplate = tray.Id`).

  **Resource shapes.** Resources, driver, constraints and reschedule policy are baked into the parent job spec — they cannot be set per-dispatch. To run trays at different sizes, register multiple parameterized parent jobs and reference them by `jobId` from different trayTypes.

  **`extraMetadata` and Nomad meta.** Any keys in the trayType's `extraMetadata` are forwarded as Nomad dispatch meta alongside `tray_name` / `bootstrap_token` / `cattery_url`. The provider-owned keys are written *last* and cannot be clobbered by `extraMetadata`. Nomad rejects dispatch meta keys that are not declared in the parent job's `meta_required` or `meta_optional`, so any keys you add via `extraMetadata` must also be declared `meta_optional` in the parameterized parent job.


Notes:
- Ensure runnerGroupId corresponds to an existing Runner Group in your GitHub org and that your GitHub App has permission to register runners.
  To find the runner group id go to org Settings -> Actions -> Runner Groups -> your runner group, the id will be in the page URL: `https://github.com/organizations/<org_name>/settings/actions/runner-groups/<group_id>`
- Ensure that the repository/workflow has access to the runner group (runner group repository access).
