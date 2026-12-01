# atlas-api

Core of the Atlas Golden Path. Receives a service creation intent over an HTTP/JSON API, validates
it against the contract and platform guardrails, and registers it in a queryable catalog. The
catalog is a projection — **not** the source of truth for the desired state (that is `atlas-gitops`).

When a `GITHUB_TOKEN` is configured, a valid `POST /services` also **provisions**. It:

1. creates the application repository (template from `atlas-templates`, initial commit, guardrails baked in);
2. **opens a Pull Request in `atlas-infra`** with the service's Terraform (namespace, plus PostgreSQL when `database.enabled`);
3. **opens a Pull Request in `atlas-gitops`** with the Argo CD `Application` (multi-source: base chart from `atlas-templates` + per-service values via `$values`) and a `values.yaml` that **pins the base image** (built from the service's initial commit, `tag` = commit SHA) and the requested `replicaCount` — so merging brings up the base version. Later releases go through the day-2 Deploy job.

The API never merges or applies — human review of each PR is the gate. The `Application` does not create
the namespace (owned by `atlas-infra`), keeping the infra/GitOps merge order independent. The response and
catalog expose `repoUrl`, `infraPrUrl` and `gitopsPrUrl`. Without a token the API runs in register-only mode.

`DELETE /services/{name}` **deprovisions** a service — the inverse of provisioning. It opens a Pull
Request removing `apps/<name>/` from `atlas-gitops` (once merged, Argo CD prunes the `Application`, whose
cascade-deletion finalizer removes the workloads) and another removing `services/svc-<name>.tf` from
`atlas-infra` (Terraform destroys the namespace, the `ghcr-pull` secret and the database), then **archives**
the application repository (reversible; history preserved) and **deletes the container package** from GHCR
(so an orphan cannot block recreating the service; needs `delete:packages` on the token). It returns
`202 Accepted` with the teardown PR URLs and drops the catalog row so the name can be recreated — the audit
trail lives in Git. Merge order is indifferent; the human merge is the gate. `DELETE /services/{name}?force=true`
**permanently deletes** the repository instead of archiving it (testing/cleanup; needs `delete_repo` on the token).

## API

| Method | Path | Description |
| --- | --- | --- |
| `POST` | `/services` | Validate the intent, register the service and (with a token) provision it asynchronously (`202`) |
| `GET` | `/services` | List services in the catalog |
| `GET` | `/services/{name}` | Get one service |
| `DELETE` | `/services/{name}` | Deprovision: teardown PRs + delete package, archive the repo (`202`; `?force=true` deletes the repo) |
| `POST` | `/services/{name}/conformance` | Day-2 conformance check of a proposed change (`{ image, replicas }`); `422` if the gate fails |
| `GET` | `/services/{name}/events` | Audit events for one service (most recent first) |
| `POST` | `/services/{name}/events` | Ingest an external event (`deploy.*` / `infra.*` only) |
| `GET` | `/events` | Audit feed for all services |
| `GET` | `/healthz` | Liveness |

### Contract (`POST /services`)

```json
{
  "name": "payments",
  "language": "go",
  "replicas": 2,
  "database": { "enabled": true, "type": "postgres" },
  "env": [
    { "name": "LOG_LEVEL", "value": "info" },
    { "name": "FEATURE_X", "value": "true" }
  ]
}
```

Guardrails: `name` is a DNS-1035 label (starts with a letter, since it is also a Terraform module name); `language` must be `go`; `replicas` is 1–10 (default 1);
`database.type` must be `postgres` when `database.enabled` is true; each `env[].name` is a valid
environment variable name and unique. The provided `env` flows into the generated repo's
`deploy/values.yaml` (plus `DB_TYPE` when a database is enabled). Invalid input returns `422` with a
list of `{ field, reason }`.

**Idempotency** (keyed by name): re-posting an identical spec is a safe replay — `200` (no-op) if the
service is already provisioned, or a resume if a previous run failed partway. The same name with a
*different* spec returns `409`. Git operations are idempotent too (an existing repo/PR is reused, not
duplicated), so the Golden Path can be re-run without diverging.

## Stack

- Go 1.26 (`net/http`)
- SQLite via `modernc.org/sqlite` (pure Go, no CGO)

## Run

Configuration comes from environment variables, optionally loaded from a `.env` file at startup
(real environment variables take precedence; `.env` is gitignored). Copy `.env.example` to `.env` and
set `GITHUB_TOKEN`:

```bash
cp .env.example .env      # then edit .env and set GITHUB_TOKEN

go run ./cmd/atlas-api    # loads .env; provisioning enabled when GITHUB_TOKEN is set

curl -s -X POST localhost:8081/services \
  -d '{"name":"payments","language":"go","replicas":2}'
curl -s localhost:8081/services
```

Without a `GITHUB_TOKEN` the API runs in register-only mode. Variables: `GITHUB_TOKEN`,
`PORT` (8081), `ATLAS_DB` (`atlas.db`), `ATLAS_ORG` (`atlas-platform-tcc`),
`ATLAS_TEMPLATES_REPO`/`ATLAS_TEMPLATES_REF`/`ATLAS_TEMPLATE_DIR`, `ATLAS_INFRA_REPO` (`atlas-infra`),
`ATLAS_GITOPS_REPO` (`atlas-gitops`), `ATLAS_GITOPS_REF` (`main`), `ATLAS_CHART_PATH` (`charts/base`),
`ATLAS_INGRESS_DOMAIN` (`127.0.0.1.nip.io` — the wildcard domain each service host is derived from),
`ATLAS_ENV_FILE` (`.env`), `ATLAS_POLICY_FILE` (embedded `policy.yaml`), `ATLAS_POLICY_MODE`
(`audit` | `enforce`).

Optional observed state (ADR atlas-api/0012): set `ARGOCD_ADDR` (e.g. `https://localhost:8083`) and
`ARGOCD_TOKEN` (a read-only Argo CD token) to have `GET /services` and `GET /services/{name}` attach
each service's `sync`/`health`. `ARGOCD_INSECURE` (`true`) skips TLS verification for the default
self-signed Argo CD server. Unset → the catalog serves the projected (git) state only.

## Observed state (Argo CD)

The API can attach each service's **Argo CD status** (`sync`/`health`) next to the application status
kept in the catalog. It is **optional and read-only** — Git remains the source of truth
(ADR atlas-api/0012). When enabled, a poller also turns status transitions into `argocd.*` audit
events every `ATLAS_OBSERVE_INTERVAL` (`30s`).

The API only needs read access, so it uses a dedicated `atlas` account with read-only RBAC over
`Applications` instead of the `admin` account. `atlas-infra/bootstrap.sh` creates the account and its
RBAC. Only the token is generated by hand, because it is a secret:

```bash
# 1-3. Account 'atlas' (apiKey) + read-only RBAC: done by atlas-infra/bootstrap.sh.

# 4. Expose the Argo CD API (running inside kind). Keep it running in another terminal:
kubectl -n argocd port-forward svc/argocd-server 8083:443

# 5. Generate a token for the 'atlas' account (REST API through its own port-forward; the
#    argocd CLI's gRPC attempt resets kubectl port-forward). 1 year by default.
TOKEN=$(../atlas-infra/argocd-token.sh)
```

```bash
# 6. Configure .env (gitignored — never commit the token):
#    ARGOCD_ADDR=https://localhost:8083
#    ARGOCD_TOKEN=<value of $TOKEN>
#    ARGOCD_INSECURE=true
# 7. Restart the API; the log confirms: "observed state enabled (argocd https://localhost:8083)".
# 8. Verify (for a service whose Application already exists in the cluster, i.e. after the gitops PR is merged):
curl -s localhost:8081/services/<name> | jq '{sync,health}'   # → {"sync":"Synced","health":"Healthy"}
```

Notes: `sync`/`health` only appear **after the gitops PR is merged** (before that the `Application`
does not exist → 404 → empty fields, no error); keep the `port-forward` running (if it drops, the API
degrades and serves only the projected state); the `atlas` account token expires according to
`--expires-in` (here, 1 year).

## Test

```bash
go mod tidy   # first time, to fetch dependencies
go test ./...
```

## Evaluation harness (`atlas-eval`)

`cmd/atlas-eval` measures the Golden Path end to end against the real API, GitHub and the local
cluster. It replaces the `measure.sh` used for the first evaluation run, which no longer measures the
right thing since provisioning became asynchronous (`POST /services` answers `202` at once).

```bash
go build -o bin/atlas-eval ./cmd/atlas-eval      # stamps the git revision into the results

# One full run on a clean cluster (new name each time), back to zero services at the end:
bin/atlas-eval run --name eval02 --db --teardown

bin/atlas-eval summary                    # n, mean, median, min, max, std dev per metric
bin/atlas-eval summary --markdown --comma # pt-BR Markdown table for the thesis
bin/atlas-eval summary --argocd-config 10s/0s # deploy/teardown rows of one Argo CD setting only
```

Requires the API running with `GITHUB_TOKEN`, `kubectl` pointing at the cluster, and the Terraform
runner online. The harness reads `GITHUB_TOKEN` from the environment or `.env`. The teardown
(`teardown`, or `run --teardown`) calls `DELETE ?force=true` by default, which **deletes** the
service repository and its GHCR package. Pass `--archive` to archive the repository instead.

### What is measured

| Metric | From → to | How |
| --- | --- | --- |
| `provision.ack_s` | `POST` sent → `202` received | client, monotonic clock |
| `provision.prs_ready_s` | `POST` sent → catalog status `provisioned` (repo + both PRs exist) | polls `GET /services/{name}` every 100 ms (`--poll`) |
| `provision.server_s` | work inside the API | `provisionMs` reported by the API, no polling error |
| `replay_s` | identical `POST` → `200` no-op | client |
| `deploy.merge_to_namespace_active_s` | merge → namespace created by Terraform | `kubectl --watch` events |
| `deploy.merge_to_app_created_s` | merge → Argo CD discovers the `Application` | `kubectl --watch` events |
| `deploy.merge_to_app_synced_s` / `..._healthy_s` | merge → first `Synced` / `Healthy` | `kubectl --watch` events |
| `deploy.merge_to_ready_s` | merge → `Synced` **and** `Healthy` | `kubectl --watch` events |
| `teardown.merge_to_gone_s` | teardown merge → `Application` and namespace deleted | `kubectl --watch` events |

**Start of the deploy interval (t0).** With `--merge auto` (default) the operator reviews the PR links
and presses Enter. That keystroke is the human gate. The harness then merges both PRs (infra first)
and t0 is the instant the last merge call returns. Nothing happens between the merge and the start of
the measurement. With `--merge manual` the operator merges on GitHub and t0 is the `merged_at` of the
last merge. That value comes from GitHub's clock and has 1 s resolution. The detection delay is
recorded as `detectLagS`.

**Cluster observation** uses `kubectl get --watch --output-watch-events`, so a milestone is
timestamped when the API server reports it. There is no polling interval.

Each run writes `eval-results/<run-id>.json`, which holds every timestamp, both `merged_at`, the
conformance report, the harness revision and, for context, the GitHub Actions runs of the Terraform
apply and of the service's first CI build. The record is saved after every phase, so a failed run
keeps its partial data. The metrics are appended to `eval-results/results.csv` (`--out` changes the
directory).

**Limits that remain.** `provision.prs_ready_s` is up to `--poll` late. Use `provision.server_s` for
the exact duration. `--merge manual` adds up to 1 s from GitHub's timestamp resolution, plus any skew
between the local clock and GitHub's. Argo CD discovers new `Application`s by polling Git every 10 s
with no jitter (set by `atlas-infra/bootstrap.sh`; no webhook reaches kind), so up to 10 s of
merge→app.created is that interval, not Atlas. Runs are comparable only under the same setting:
each run records the setting it ran under (`harness.argoReconcile`, read from `argocd-cm`, also the
`argocd_reconcile` column of `results.csv`), and `summary` aggregates deploy/teardown metrics within
one setting only: it fails on a mix and `--argocd-config 10s/0s` picks one. Rows from before the
setting was recorded are labeled `unknown`. Provision and replay metrics do not depend on Argo CD and
are always aggregated. The deploy refuses to start if the namespace or `Application` already exists, so every run
starts from a clean cluster.
