# Forge

[![Artifact Hub](https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/forge)](https://artifacthub.io/packages/search?repo=forge)

Forge is an internal developer platform. This repo holds the `forge` CLI, the
Forge API (`forge-api`) and the Protobuf contract they share.

**Status (October 2026):** the catalog, templates and `forge create`, preview
environments, deploys with promotion and rollback, versions and releases, the
audit log, public addresses and the web dashboard
([`showmino/forge-web`](https://github.com/showmino/forge-web)) are built and
live. Resources (databases) are built and switched off on the cluster;
TechDocs is designed. [`docs/index.md`](docs/index.md) has the design.

**Working on Forge**, as a person or as a coding agent: read
[`AGENTS.md`](AGENTS.md) first. It has the rules (what needs the owner's OK, merging, secrets),
the commands and the conventions, and where an install's runbook lives.

## Install

Download the archive for your OS from the
[latest release](https://github.com/showmino/forge/releases/latest), put
`forge` on your `PATH`, point it at your Forge's API and log in:

```sh
forge context set mine --api https://forge.example.com --use
forge auth login
```

`FORGE_API_URL` or `--api-url` name an API for one command instead.

After that, `forge upgrade` brings the CLI to the API's version on Linux,
macOS and Windows: the API serves the release's archives at
`/cli/releases/v<version>/<file>`, so no GitHub access is needed, and the
download is checked against the release's checksums (`--check` only looks).
When the API is on plain HTTP (not `localhost`), the checksums come from the
release on GitHub over HTTPS instead, so that one needs GitHub.

```
cmd/forge/          CLI entry point; maps errors to exit codes
cmd/forge-api/      API server entry point
internal/cli/       command tree, one file per noun
internal/config/    layered config and kubeconfig-style contexts
internal/auth/      OIDC device flow, keyring storage, token refresh
internal/output/    table, json, yaml and name printers (golden-tested)
internal/manifest/  forge.yaml schema and validation
internal/server/    API handlers: catalog, auth, OIDC verification
internal/store/     catalog storage: memory or PostgreSQL (pgx, embedded migrations)
pkg/client/         Connect client wrapper: auth, retries, request IDs, version headers
proto/forge/v1/     API contract
gen/                buf-generated code (committed; CI checks it is current)
deploy/dex/         Dex for local development
deploy/k3s/         Dex + forge-api manifests for k3s
```

## Quick start (no identity provider)

```sh
make build
make api-dev                       # forge-api on :8080, accepts the token "dev"

# in another shell
export FORGE_TOKEN=dev
bin/forge context set local --api http://localhost:8080 --use
bin/forge service register payments --team billing --owner you@example.com --lifecycle production
bin/forge service list
bin/forge service get payments -o yaml
bin/forge doctor
```

## Local login with Dex

```sh
make dex                           # Dex on :5556 (docker compose)
make api                           # forge-api verifying Dex ID tokens

unset FORGE_TOKEN
bin/forge context set local --api http://localhost:8080 --use
bin/forge auth login               # open the URL, log in as admin@example.com / password
bin/forge auth status
```

The API keeps its data in PostgreSQL at `--database-url` (or
`FORGE_DATABASE_URL`) and does not start without it. `make api` and
`make api-dev` pass `--in-memory` (`FORGE_IN_MEMORY=1`) instead: for
development only, everything is lost when forge-api stops. `make db` starts a
local PostgreSQL on port 55432 for a real database and for the store tests:
`FORGE_TEST_DATABASE_URL='postgres://postgres:forge@localhost:55432/postgres?sslmode=disable' make test`.

The CLI asks the API which issuer and client ID to use (`AuthService.GetServerInfo`)
and runs the OIDC device flow. The API verifies ID tokens with the CLI's
client ID as audience.

### Sessions

A login does not last on its own: the identity provider's tokens are short,
and with GitHub behind Dex the refresh dies as soon as GitHub revokes the
token of that login (it keeps ten per person, and every sign-in anywhere makes
one). So right after the login the CLI trades the ID token for a session of
Forge's own (`AuthService.CreateSession`) and keeps only that, in the OS
keychain (a 0600 file on headless Linux):

- **How long:** a CLI session ends when it has not been used for 90 days; a
  dashboard session ends 7 days after the sign-in. `forge auth logout` ends
  one at once, `forge auth session list` shows yours on every machine, and
  `forge auth session revoke <id>` ends another one.
- **Who:** forge-api asks GitHub about hourly, with its own App (Members:
  read), whether the person is still in the organization and in the writer
  teams. Leaving a team takes the permission away within the hour; leaving
  the organization ends the session. If GitHub cannot be asked, a session
  goes on with what was last known for at most a day.
- **What is stored:** the SHA-256 of the token, never the token
  (`fgs_...`), in the `sessions` table. A session is made only from a login
  less than ten minutes old, once per login, and never from another session
  or a CI token. With sessions the CLI asks for no refresh token, and a new
  login on a machine ends the session that machine had.

forge-api keeps sessions only when it has the GitHub App, because that is how
it knows a person has left (`GetServerInfo` says `sessions: true`). Without
it, and against an older API, `CreateSession` answers `Unimplemented` and the
CLI keeps the ID and refresh tokens, as before.

### Personal tokens

For CI and scripts, a person makes a token of their own (`fgp_...`) and the
script sends it as `FORGE_TOKEN`:

```sh
forge token create ci-deploys --scope deploy --expires 30d   # printed once
forge token list
forge token revoke ci-deploys
```

A token is a session of kind `token` (`AuthService.CreateToken`,
`ListTokens`, `DeleteToken`): only its hash is kept, it acts as its person
with their current role (memberships are rechecked hourly; leaving the
organization ends it), and it expires after 1 to 365 days, or never. Its
scopes limit it further, per call, in the auth interceptor
(`tokenMayCall` in `internal/server/tokens.go`): `read` (always) allows every
read, `deploy` adds deploy, promote, rollback, previews and cancelling an
operation (a deploy-only token cancels only deploys and previews, and sends
no new chart values), `settings` every other change. A token never makes or
ends a session or a token: only a Forge session made from a login makes one,
never an ID token or a CI job. And no token approves or rejects a production
run, asks for or revokes an exception, or sets a rule's mode:
those stay a person's own decisions.
Each audit event of a call made with one names it (detail `token`). One person
has at most 20.

## On k3s

> This section is for a throwaway single-node k3s of your own. **The
> `showmino` cluster is production and is not set up this way:** its images
> come from `ghcr.io`, and every change to it follows the rollout procedure in
> showmino's private ops repo with the owner's OK.

On a single-node k3s with the bundled Traefik ingress, import a local image:

```sh
make image
docker save forge-api:dev | sudo k3s ctr images import -
FORGE_GITHUB_ORG=<org> deploy/k3s/render.sh <node-ip>.nip.io | kubectl apply -f -

forge context set k3s --api http://forge.<node-ip>.nip.io --use
forge auth login
```

`FORGE_INGRESS_CLASS` (default `traefik`) picks a different `IngressClass`
for a cluster whose ingress controller isn't Traefik.

On a cluster without Traefik, or when you are not on the node, push the image
to a registry and give Dex and forge-api their own LoadBalancer IPs (MetalLB):

```sh
docker build -t ghcr.io/showmino/forge-api:$(git rev-parse --short HEAD) .
docker push ghcr.io/showmino/forge-api:$(git rev-parse --short HEAD)
FORGE_API_IMAGE=ghcr.io/showmino/forge-api:$(git rev-parse --short HEAD) FORGE_GITHUB_ORG=<org> \
  deploy/k3s/render.sh --lb <dex-ip> <api-ip> | kubectl apply -f -
# private image: copy a dockerconfigjson pull secret into 'forge', then
kubectl -n forge patch serviceaccount default -p '{"imagePullSecrets":[{"name":"<secret>"}]}'
kubectl -n forge rollout restart deploy/forge-api

forge context set k3s --api http://forge.<api-ip>.nip.io --use
forge auth login
```

Without MetalLB (a cloud provider's own LoadBalancer implementation, or
`minikube tunnel`), use `--cloud-lb <dex-host> <api-host>` instead of `--lb`:
hostnames you already control, not an IP MetalLB would annotate. Point them
at whatever address the cluster assigns afterward — and make sure they
resolve from inside the cluster too (the same requirement the nip.io modes
already have, below): forge-api's pod discovers Dex's OIDC issuer at
startup and fails to start if it can't resolve the Dex hostname.

```sh
FORGE_GITHUB_ORG=<org> deploy/k3s/render.sh --cloud-lb dex.example.com forge.example.com | kubectl apply -f -
```

For templates and `forge create`, run forge-api as a GitHub App. Put the App's key
in the Secret `forge-github-app` (key `github_app_private_key`), or let the
1Password operator create it, and render with the App ID:

```sh
kubectl -n forge create secret generic forge-github-app --from-file=github_app_private_key=<key.pem>
FORGE_GITHUB_ORG=<org> FORGE_GITHUB_APP_ID=<app-id> FORGE_API_IMAGE=<image> deploy/k3s/render.sh --lb <dex-ip> <api-ip> | kubectl apply -f -
# or, with the 1Password operator instead of the manual Secret:
#   FORGE_ONEPASSWORD_ITEM=vaults/<vault>/items/<item> FORGE_GITHUB_ORG=<org> FORGE_GITHUB_APP_ID=<app-id> ...
```

`FORGE_GITHUB_ORG` is required by every render (Dex's GitHub connector needs
it regardless of the App). `FORGE_TEMPLATES_REPO`, `FORGE_REPO` and
`FORGE_DEPLOY_REPO` default to `<org>/forge-templates`, `<org>/forge` and
`<org>/forge-deploys`; set them to point at different repos.

Preview environments (`forge env`) need the App too, plus a free LoadBalancer IP
for their Gateway (Gateway API with Istio's `istio` class, `FORGE_GATEWAY_CLASS`
to use a different implementation) and a dockerconfigjson
pull secret in namespace `forge` that can read the services' images:

```sh
FORGE_GITHUB_ORG=<org> FORGE_PREVIEW_IP=<gateway-ip> FORGE_PREVIEW_PULL_SECRET=<secret> FORGE_GITHUB_APP_ID=<app-id> ... \
  deploy/k3s/render.sh --lb <dex-ip> <api-ip> | kubectl apply -f -
```

Previews are then reached at `http://<env>.preview.<gateway-ip>.nip.io`.

Without MetalLB, `FORGE_GATEWAY_DOMAIN` replaces `FORGE_PREVIEW_IP` (set only
one of the two): the cluster's own LoadBalancer implementation assigns the
Gateway's address, with no requested-IP annotation, and previews are reached
at `http://<env>.preview.<domain>` instead — point that hostname (and
`staging.`/`production.` once deploys are on) at the assigned address
yourself, the same way `--cloud-lb`'s hostnames are.

Deploys (`forge deploy`) need previews, the GitOps repo (`FORGE_DEPLOY_REPO`,
default `<org>/forge-deploys`; private, with an initial commit), and the
published deploy chart's version: a `vX.Y.Z` release tag publishes
`deploy/argocd/chart` to `oci://ghcr.io/<org>/forge-chart` (`FORGE_CHART_REPO`
picks a different path), and `FORGE_DEPLOY_CHART_REVISION` is that version
without the leading `v` (e.g. `0.20.0`, not a commit SHA):

```sh
FORGE_GITHUB_ORG=<org> FORGE_DEPLOYS=1 FORGE_DEPLOY_CHART_REVISION=0.20.0 FORGE_PREVIEW_IP=<gateway-ip> ... \
  deploy/k3s/render.sh --lb <dex-ip> <api-ip> | kubectl apply -f -
```

This adds the Argo CD AppProject and ApplicationSet `forge-services`, a Role
that lets forge-api read Applications, and the Gateway listeners for
`http://<service>.staging.<gateway-ip>.nip.io` and `.production.`. Argo CD's
repo credentials must be able to read both the values repo and the (possibly
private) OCI registry the chart is published to.

Once deploys are on, every re-render must include `FORGE_DEPLOYS=1` and the current `FORGE_DEPLOY_CHART_REVISION` (read it with `kubectl -n argocd get applicationset forge-services -o jsonpath='{.spec.template.spec.sources[0].targetRevision}'`); a render without them removes the staging and production routes. Changing the revision re-renders every deployed service.

Both the CLI and the forge-api pod must reach Dex at the same issuer URL
(`http://dex.<node-ip or dex-ip>.nip.io/dex`), which is why Dex is exposed
outside the cluster rather than called by its Service name. On k3s you log in
through GitHub: only members of `FORGE_DEX_GITHUB_ORG` (default the GitHub org)
can log in. The teams in `FORGE_WRITER_GROUPS` (default
`<org>:platform-engineering`) are admins, who may do everything; forge-api
reads them as `FORGE_ADMIN_GROUPS`, its newer name, when that is unset. Create a
GitHub OAuth App owned by the org with the callback
`http://dex.<dex-ip>.nip.io/dex/callback`, and put its `client_id` and
`client_secret` in the Secret `dex-github`, or in a 1Password item named by
`FORGE_DEX_ONEPASSWORD_ITEM`. `FORGE_DEX_THEME=1` gives Dex's pages (the sign-in page, the CLI's device code, errors) the dashboard's look: the files in `deploy/platform/chart/files/dex-theme` (styles, logo, header, fonts) become the ConfigMap `dex-theme`, mounted beside Dex's own files. The render also creates the CloudNativePG cluster
`forge-db` (2 instances), which holds the service catalog
and Dex's logins; it needs the CloudNativePG operator. `FORGE_DB_STORAGE_CLASS`
names its StorageClass explicitly (showmino uses `longhorn-retain`, so its
volumes outlive an accidental delete); left unset, the cluster's own default
StorageClass is used. There are no backups yet.

`forge service delete <name>` (and Delete in the dashboard) removes a service
and everything it runs: its previews, its staging and production deployments
with their namespaces, and last its catalog entry. The GitHub repo is kept. If
it fails half way the service stays in the catalog and the delete can be run
again.

A service belongs to a team of the GitHub organization. `forge team list` (and
the dashboard's Create form) read the teams from GitHub as the App, which needs
the organization permission "Members: read" for it; the list shows how many
members each team has.

A service also says how critical it is and what it promises: `tier` (1
critical, 2 high, 3 medium) and `slo` (its availability target, such as
`99.9%`). Both come from forge.yaml's `service` at create or register, and its
team changes them with `forge service update payments --tier 1 --slo 99.95%`
(`--tier 0` and `--slo ""` clear them). `forge service get` shows them.

Services that belong together (a web app, its API, its worker) are grouped
into an **application**. A service is a part of one when its `application`
names it: `service.application` in forge.yaml at create or register, or
`forge service update shop-worker --application shop` (`--application ""`
takes it out). Every part of an application has the same team, and an
application shares its name with one of its own parts or with no service.
`forge application list` shows the applications and `forge application get
shop` each part with what it runs in staging and production. An application
exists while a service names it; nothing else is stored.

A part reaches another part of its application through `run.links` in its
forge.yaml: `links: [shop-api]` gives its pods `SHOP_API_URL` (the name in
capitals, `-` as `_`, then `_URL`), the address of `shop-api` inside the
cluster in the same environment, such as `http://shop-api.shop-api-staging.svc`.
Forge works the address out at every deploy and promote, so production links
to production. A link is refused unless both services are parts of the same
application in the catalog; whether the linked part runs yet is not checked.
A part that runs a chart can be linked to (the address is its `chart.expose`
Service) but cannot have links itself. Previews get no links, as they get no
`run.env`. The service chart sets the variables from its value `links`, so
the service chart (`deploys.chartRevision`) must be at this release too.

The parts of an application go to production together. `forge application
promote shop` promotes, as one operation, every part whose staging differs
from production, a part after the parts it links to and otherwise by name,
one at a time. Each part is promoted as `forge deploy promote` would: the
same rules, its own version, its own deploy commit. If a part fails, it and
the parts promoted before it are put back to what they ran (a rollback of
each), also when the operation is cancelled; a part that was new in
production has nothing to go back to and stays. A promotion that succeeds
records a **release**: a number, and for every part in production its
version, commit and deploy commit (`forge application releases shop`; the
table `application_releases`). `forge application rollback shop [--to <n>]`
returns every part to release `n` or, without a number, to the newest
release that is not what production runs: the one before the newest, or the
newest itself when production has moved since it was recorded. It records
that as a new release; a part that joined the application since is left
alone. If a part fails there, the rollback stops and is run again.

While either runs, production of every part of the application is locked,
also of the parts it does not change, so the release it records is what
production runs. Both check, once they hold the locks, that no part changed
since they were planned, and do nothing if one did. What they cannot undo:
a version tag cut for a part stays in its repo after the part is put back
(the next promotion of that commit reuses it), and an operation lives in
forge-api's memory, so a restart of forge-api in the middle leaves the parts
as far as it got, with no put back and no release; `forge application get`
shows it, and the promotion or a rollback is run again.
Staging stays per part, and a single part can still be promoted or rolled
back on its own; the releases then do not say so until the next one. Both
calls need what a part's promote and rollback need, membership of the
owning team; a personal token needs the deploy scope; a CI workload cannot
call them.

A part that serves nothing, such as a queue consumer, is a **worker**:
`run.worker: true` in its forge.yaml. It has no port, no health check and no
address (`run.port`, `run.health`, `run.domain`, `run.host` and `run.staging`
are refused with it), the service chart makes no Service, no route and no DNS
record for it and sets no `PORT`, and its pod is ready when its process runs
and restarted when that exits. Everything else is as for any service:
deploys, versions, promote and rollback, replicas, autoscaling, env, secrets,
jobs, links, restart and scale. A worker cannot be linked to, has no address
to set (`forge service address`), and has no preview: `forge env create`
refuses it, since a preview is an address to look at. A service that runs a
chart cannot be a worker. The service chart must be at this release: an
older one would give the worker a Service, a route and HTTP probes.

A part can also use another part's database. The owning part says so in its
forge.yaml (`resources: [{name: main, type: postgres, share: true}]`) and is
deployed; the other part names it, `run.links: [shop-api/main]`, and gets
`DATABASE_URL` for it, the same credentials the owner has. A service has one
database: its own or a linked one. A pod cannot read a Secret of another
namespace, so at every deploy of the linking part forge-api copies the URL
(the Secret's `fqdn-uri`, and nothing else) from the owner's Secret into the
Secret `forge-linked-database` in the linking part's namespace. A changed
password therefore reaches the linking part at its next deploy. The copy
goes when it is no longer due, each time once the deploy stands: after a
deploy of the linking part without the link (tried again at every later
deploy if it fails), and, for every part that linked, after a deploy of the
owner without `share: true`. A service cannot change application while what
it runs has links or shares its database, so it never keeps what the
application gave it.

forge-api's access to Secrets for this is three things. It creates the copy
with the `secrets: create` it already has cluster-wide (for the pull
secret). The service chart (`templates/database-access.yaml`, from the value
`forgeApi` the `forge` chart sets) lets it replace and delete the one Secret
`forge-linked-database` in every service's namespace, and read the one
Secret of a database in the namespace of a service that shares it. It can
read no other Secret. The services' Argo CD project allows `Role` and
`RoleBinding` for it; a service that runs someone else's chart has a project
of its own, which does not. Not checked by Forge: that a pod of one
namespace reaches PostgreSQL in another, which is the cluster's network
policy to allow. The older `deploy/k3s` manifests do not
have this.

The owner team also gets the role `maintain` on the service's repo, when
forge-api has a GitHub App: `forge create` gives it right after making the
repo (step `grant_team`; if that fails the repo is deleted again),
`forge service register` before it registers, and moving a service to
another team or repo gives the new team the repo and takes it from the old
one (unless another service of that repo still belongs to the old team).
If GitHub refuses, nothing is registered or moved. A team that already has a
higher role (admin) keeps it, and a move only takes away the role
`maintain`. Only repos in the
organization are touched; deleting a service leaves the repo and its access
as they are.

Who may do what follows the team. Every member of the organization can read
everything. The members of a service's owner team may update it, deploy,
promote and roll it back, manage its previews and plan and apply its
resources outside production, and create services for their own teams. Only
an admin may delete a service, change its address, register an existing
repo or point a service at another repo, create a service for another team,
move a service to another team or apply resources in production. A refusal names the action and the team it
needs. `forge auth can deploy.promote payments` prints yes or no (exit 0 or
5), `forge auth status` shows your role and `forge service get` what you may
do on that service.

A service's docs are Markdown under `docs/` in its repo, with `docs/index.md`
as the start page (Phase 7). forge-api reads them from the repo's default
branch as the App (the "Contents: read" it has already), at most once a minute
per service, and nothing is built: `forge docs list`, `forge docs get payments
runbook.md`, `forge docs search restart queue` (pages holding every word,
across all services or one with `--service`), and `forge docs lint` in a repo
to check them before a push. An optional `docs:` list in forge.yaml sets the
order and titles of the pages.

The web dashboard (Phase 6) calls forge-api from the browser. Render with
`FORGE_WEB_ORIGINS`, its addresses separated by commas
(`http://forge-web.staging.<domain>,http://forge-web.production.<domain>`), to
add Dex's public client `forge-web` and to let those pages, and no others, call
the API (`FORGE_CORS_ORIGINS`, `FORGE_OIDC_WEB_CLIENT_ID` on forge-api). Restart
Dex after changing it. Without it, nothing of the dashboard is rendered.
Phase 1 serves plain
HTTP; add TLS (cert-manager) before real use.

## Using the CLI

Commands follow `forge <noun> <verb>`:

| Group | Verbs |
| --- | --- |
| `service` | `list`, `get`, `register`, `update`, `owners`, `deps`, `delete` |
| `template` | `list`, `get`, `lint` |
| `create` | scaffold a service from a template: repo, first commit, catalog entry |
| `context` | `list`, `use`, `current`, `set` |
| `auth` | `login`, `logout`, `status`, `token` |
| `audit` | `list`, `get` |
| utilities | `init`, `doctor`, `version`, `completion` |

Every command takes `-o table|json|yaml|name`. JSON is the API resource
itself. Settings resolve flags > `FORGE_*` env > `forge.yaml` > user config >
defaults. Inside a repo with a `forge.yaml` (`forge init --team <team>`),
service commands default to that service.

Exit codes: 0 ok, 1 unexpected, 2 usage, 3 not found, 4 not authenticated,
5 permission denied, 6 conflict, 7 operation failed, 8 timed out.

When Cloudflare answers a request with a challenge for a browser
(`cf-mitigated: challenge`, often from a company network or VPN), the CLI
says so with the Ray ID and exits 1, not 5: Forge never saw the request. Find
the Ray ID under Security > Events in Cloudflare to see which rule fired.

## Templates

Templates live in [`showmino/forge-templates`](https://github.com/showmino/forge-templates):
one directory per template with a `template.yaml` (typed parameters) and a
`skeleton/` rendered with Go `text/template`, released by repo-wide semver
tags.

`forge template list` and `forge template get <name>[@version]` show the
templates of a release (the newest by default). forge-api reads them from
GitHub as the Forge GitHub App (`--github-app-id`, `--github-app-key-file`,
`--github-org`, `--templates-repo`), or from a local checkout with
`--templates-dir` (served as version `dev`).
`forge create <name> --template <template> --team <team>` asks forge-api to
render the template, create the private repo `github.com/<org>/<name>` as the
Forge GitHub App, give the owner team `maintain` on it, push the first commit (which starts its CI) and register the
service. `--set name=value` sets parameters, `--dry-run` lists the files
without creating anything, and a failure after the repo exists deletes it again.
A template's `options:` list (in `template.yaml`, e.g. `options: [replicas,
env, secrets, jobs]`) names the run options its create form offers;
`forge create` sets them with `--replicas`, `--resources`, `--env`,
`--secret`, `--job` and `--autoscaling-max`, and forge-api writes them into
the new repo's `forge.yaml` (see "Run options").
A file template (`type: file`, `target: <owner>/<repo>` in `template.yaml`)
makes no repo: `forge create <name> --template <template> --team <team>`
renders it and opens a pull request that adds its files to the target repo,
and prints the pull request's URL. It refuses when a file is there already.
`forge create <name> --image <image> --team <team>` makes a service without a
repo, which runs an image someone else built (`nginx:1.27`,
`ghcr.io/acme/tool:2.3`): its `forge.yaml`, with `run.image`, lives in the
deploy repo at `services/<name>/forge.yaml`, and `--port` and `--health` say
where the image listens and what is probed (every run option may be set).
Every service runs as a non-root user with a read-only root filesystem, so
the image must name a non-root user by number (its `USER`): forge-api reads
it from the registry and refuses a root image, or one whose user is a name,
before anything is written (use `nginxinc/nginx-unprivileged`, not `nginx`).
`--writable` (`run.writable` in `forge.yaml`) names folders it writes besides
`/tmp`, up to 8, each an empty folder, such as `/var/cache/nginx`.
forge then deploys it to staging and watches the deploy (`--deploy=false`
does not). A deploy pins the tag to its digest, so promoting moves exactly
what staging ran; the version is the tag. `forge deploy start <name> --env
staging --ref 1.28` runs another tag and, once it is deployed, writes it
into that `forge.yaml`; a rollback leaves `forge.yaml` as it is.
Such a service has no previews (they are made from a branch), and deleting it
also removes its `forge.yaml` from the deploy repo. See
`docs/specs/2026-10-29-deploy-sources-design.md`, phase 9.
`forge create <name> --chart <chart> --chart-repo <repo> --chart-version
<version> --expose <service>:<port> --team <team>` makes a service without a
repo that runs a published Helm chart (`oci://ghcr.io/stefanprodan/charts`,
`podinfo`, `6.7.1`); `--values`, `--staging-values` and `--production-values`
are YAML files of its values. Its `forge.yaml`, with `chart`, lives in the
deploy repo. forge-api checks the chart rules (`policy/charts.rego`: the
repositories `--allowed-chart-repos` allows) and finds the version in its
repository. A deploy writes the environment's `values.yaml` (Forge's own
chart then makes only the address, the quota, the DNS record and the
chart's Argo CD project), labels the namespace so that Kubernetes refuses
privileged pods (`pod-security.kubernetes.io/enforce: baseline`), then
writes `chart.json` and `chart-values.yaml`, which the `forge-charts`
ApplicationSet turns into `<name>-<env>-chart` in the project
`forge-chart-<name>-<env>`: in that namespace only, and only workload kinds
(ConfigMap, Secret, Service, ServiceAccount, PersistentVolumeClaim, Pod,
Deployment, StatefulSet, DaemonSet, ReplicaSet, Job, CronJob, HPA, PDB,
NetworkPolicy; no RBAC, routes or Endpoints). The admission policy
`forge-service-addresses` keeps every Service in a service's namespace a
plain ClusterIP. A chart that needs more fails its deploy with
`chart_not_allowed`, naming the object. The
release is named after the service, and `--expose` names its Service that
gets the address. `forge deploy start <name> --env staging --ref 6.8.0`
upgrades it, and `--values <file>` there deploys new values; both are written
into `forge.yaml` once deployed. Promote copies the version and the shared
values, with production's own values from `forge.yaml`; rollback restores
both. forge-api runs it with `--charts` (`FORGE_CHARTS=1`, the chart's
`deploys.charts.enabled`). See
`docs/specs/2026-10-30-phase-11-helm-charts-design.md`.
With the chart's `repositories.enabled` (forge-api `--repositories-config`),
every repository Forge creates from a template gets a Crossplane
`RepositoryRuleset`: `main` requires a pull request, without administrator
or App bypass, and refuses force pushes and deletion. Merging also requires
one approval from the service's owning team, which Forge makes the sole
`CODEOWNERS` team for all files. The initial scaffold is written before
protection is installed. On startup Forge backfills existing successful
template creates from its audit log; connected repos are not adopted without
an explicitly reviewed adoption record. Rules live independently in
`repositories/<name>/rules.yaml` in the deploy repo and stay after catalog
deletion. An admin-reviewed `review-exceptions/<name>.yaml` can name one
alternate reviewer team that already has `maintain` access; it does not waive
the approval requirement. Infrastructure repos also require the shared
workflow's `infrastructure / pr-checks` check, with the branch up to date.
Enable protection only after installing the GitHub provider's namespaced
`RepositoryRuleset` CRD.
`forge create <name> --template opentofu --target <target> [--environments
production] --team <team>` makes an infrastructure repo from a template of
`type: infrastructure` (its `forge.yaml` has `infrastructure.tool`, and no
`chart` or `resources`): a repo of Bicep or OpenTofu code that its own GitHub
Actions deploy to a target, a set of cloud accounts (one per environment)
the platform team sets up in the chart's `infrastructure.targets`
(forge-api `--infrastructure-config`). forge-api checks the target rules
(`policy/targets.rego`: the target's teams, its environments, `maxRepos`),
makes the repo's OIDC subject name the workflow first (`job_workflow_ref`,
`repo`, `context`), and writes `infrastructure/<name>/` in the deploy repo:
`target.yaml` and, per environment, Crossplane objects for the GitHub
environment (production only from `main`), its secrets (from the target's
Secret) and variables, and the target's `access` (for Azure a federated
credential whose subject is the shared workflow's), and the repo variable
`FORGE_ENVIRONMENTS` (`staging,production`) that the shared workflow reads
so no job names an environment the repo does not have. The
`forge-infrastructure` ApplicationSet syncs them into
`infrastructure.namespace`. The OIDC subject is GitHub's immutable one
(`repo:<org>@<org id>/<repo>@<repo id>`), so a repo deleted and made again
under the same name is not trusted; `target.yaml` keeps the IDs. When
forge-api starts it writes every infrastructure repo's folder again from the
current targets (only what changed), so a changed target reaches the repos
made before. Forge never deploys the infrastructure code; deleting the repo
removes the folder. If the template's `forge.yaml` also has `run` (the
`nextjs-infra` template), the repo holds an app as well, which Forge deploys
like any service's: CI to staging, previews, promote and rollback, the
template's run options at create. The service's `infrastructure.runs` says
so. Forge deploys only a commit whose `forge.yaml` has `run`, and deleting
the service takes down its deploys and then the folder
(`docs/specs/2026-11-08-app-with-infrastructure-design.md`). Every chosen target environment needs `plan` with a separate
`secret`, `githubSecrets`, `githubVariables` and `access`, shaped like the
deployment settings. Crossplane publishes these as repository settings
`FORGE_PLAN_<ENV>_*`, plus the JSON array `FORGE_PLAN_ENVIRONMENTS`. The
plan access template's `.Subject` ends in `:pull_request` and does not name a
GitHub environment. A target with `objects: template` instead lets each
environment's `access` template make every object (for example one instance
of a kro ResourceGraphDefinition that makes the GitHub environment, its
secrets and variables, the plan settings and the cloud access); Forge then
writes only that, plus `FORGE_ENVIRONMENTS` and `FORGE_PLAN_ENVIRONMENTS`,
refuses `secret`, `githubSecrets`, `githubVariables` and `plan` on the
target, and
leaves production's main-only rule and the separate plan identity to the
template. Every PR runs a plan/what-if for each chosen account,
including production-only repos, without creating preview environments.
The Azure plan identity has Reader and ARM what-if/validation permissions,
not deploy permissions, and Storage Blob Data Reader on the state container.
Terraform PR plans read a state snapshot into a local backend and do not
acquire a remote state lock or initialize remote state. Deployment still
locks and replans after merge. Bicep what-if uses `validation-level: providerNoRbac`.
`Azure/bicep-deploy@v2.5.0` runs Bicep what-if and deployment; deployments
use stacks with `delete` for unmanaged resources and resource groups and
`denyDelete` for managed resources. Removing a resource from a template can
therefore delete it during an approved deployment.
Its production runs wait in Forge: the shared workflow
runs `forge approval request` with the job's token (only that workflow may),
a member of the owning team who did not start the run approves it (`forge
approval list --state pending`, `forge approval approve <id>`, the action
`approval.decide`; with `infrastructure.allowSelfApproval`, forge-api
`--allow-self-approval`, any member may, the one who pushed or started the run
included), and Forge starts the repo's `deploy.yml`
(`infrastructure.repoWorkflow`) with the input `approval`; that run's
`forge approval claim <id>` prints the commit to deploy, once. A newer
commit's request supersedes a waiting one. A team of one asks the platform
team for an exception with `forge approval exception request <name> --reason
...`: a pull request in the deploy repo that adds `exceptions/<name>.yaml`
(action `approval.exception`). It holds only once that file's last change
on `main` is the squash (or rebase) merge of a pull request whose last commit
a member of an admin team (the `--admin-groups` that are `<org>:<team>`)
other than the requester approved, and it names the service's current team,
asked after the service was made; forge-api checks that on GitHub, so the
file alone is not enough and forge-api never writes there. Then the team may approve its own runs, and its pull requests to `main` need no approving
review (they still need a pull request and its checks). Any other service
whose repository Forge protects may have an exception too, for its pull
requests alone: a team of one cannot approve its own pull request on GitHub,
so without one it can never merge. The dashboard asks for and revokes it in
the service's settings. `forge approval exception
list` shows each and whether it holds; `revoke` opens the pull request that
removes it. See
`docs/specs/2026-11-03-phase-12-infrastructure-repos-design.md`.
`forge service connect github.com/<org>/<repo> --team <team>` connects an
existing repo of the organization that has a Dockerfile, or Go, Node or
Python code Forge proposes one for: forge-api registers the service and opens
a pull request in the repo (branch `forge/connect`) that adds `forge.yaml`,
Forge's workflow `.github/workflows/forge.yml` (build
`<registry>/<org>/<service>:<sha7>`, then on `main` `forge deploy start --env
staging` with the job's OIDC token) and `forge-release.yml`. Merging it is
the first deploy. When the repo's own Dockerfile sets no `USER`, runs as
root or names its user, the pull request says so: a deploy (or preview) of
an image CI built that runs as root, or as a named user, fails before
anything is written (`image_runs_as_root`), as its pod would not start. The
owning team must be able to write to the repo (an admin
may connect any); Forge changes no one's access to it. The workflow's runners
are forge-api's `--ci-runner` and `--ci-deploy-runner` (the chart's
`ci.runner` and `ci.deployRunner`, default `ubuntu-latest`); the deploy
runner must reach the API at the organization variable `FORGE_API_URL`. See
`docs/specs/2026-10-30-phase-10-source-deploy-design.md`.
Parameters can carry a `label`, `placeholder` and `group` for forms, an int
`min` and `max`, and the type `list` (several of `values`, comma-separated);
see `docs/specs/2026-10-14-file-templates-design.md`.
`forge op list`, `forge op watch <id>` and `forge op cancel <id>` show and stop long-running work on the API (operations). Phase 3's environments are the first to use them.
`forge template lint [dir]` checks templates locally, with no API or login;
see `docs/specs/2026-10-08-phase-2-templates-design.md` for the format.

`forge env create <name> --service <service>` runs the service's CI image for
`--ref` (default `main`) in its own namespace with a URL, until `--ttl` (default
24h) runs out; `forge env list / get / extend / destroy` manage them. forge-api
serves them with `--previews` (see the k3s section).

`forge deploy start <service> --env staging|production` commits the service's
version to the deploy repo, which Argo CD then rolls out; `forge deploy status`,
`history`, `rollback` and `promote` follow and change it, and `forge deploy
remove <service> --env <env>` takes one environment down (`DeleteDeployment`).
forge-api serves them with `--deploys`.

A service has staging, production or both (`Service.environments`; empty, as
for every service made before the choice, is both). `forge create
--environments` picks them for any kind of service, and the owning team
changes them with `forge service update --environments`; an environment that
still runs something must be removed first, and an infrastructure repo keeps
the ones it was made with. Deploys and rollbacks go only to the service's
environments, and a promote needs both. A service with production only is
deployed by a person (`forge deploy start --env production`, which cuts the
final version): its CI deploys nothing. Templates see `.Service.Staging` and
`.Service.Production`, so a skeleton leaves out the CI job that deploys to
staging; `forge service connect` does the same with the workflow it writes
(`docs/specs/2026-11-09-service-environments-design.md`).

A promotion goes ahead only when staging is ready: Argo CD reports it Synced
and Healthy, at its latest deploy. Otherwise `forge deploy promote` (and its
`--dry-run`) is refused for everyone, admins too, with the reasons (exit 5):
`staging is Degraded; it must be Healthy to be promoted`. Repair staging, or
wait for the deploy to sync, and promote again. A rollback is never checked,
so production can always be rolled back. The rules are `policy/deploys.rego`
(package `forge.deploys`), built into forge-api like the resource rules; the
audit log records `policy: passed` or `denied` on each promotion.

The image of a service without a repo is checked by `policy/images.rego`
(package `forge.images`) when the service is created and on every deploy: the
tag `latest` is refused (it moves), and so is an image from a registry outside
forge-api's `--allowed-registries` (`FORGE_ALLOWED_REGISTRIES`, comma
separated hosts such as `ghcr.io,docker.io`; the platform chart's
`allowedRegistries`; empty allows any). Two more rules hold whatever that
list says: an image under `<image registry>/<org>/`, where the services' own
CI pushes, is refused (with the platform's pull secret it would let any team
run another team's private image; deploy it from its repo), and a registry
named by an address or a one-word name (`localhost:5000`, `10.0.0.5`) only
runs when the list names it. A refused create or deploy exits 6 with the
rule's message.

Some rules an admin may soften. `forge policy list` (`PolicyService.ListRules`)
shows every rule and its mode; `forge policy set images.pinned-version --mode
warn` (`UpdateRule`, admins, audited as `rule.update`) changes one. **enforce**
refuses the action, **warn** lets it go ahead and records the rule's message
in the audit event as `policy_warnings` (a resource plan shows it among its
warnings), **off** does not check it. The switchable rules are
`images.pinned-version`, `images.allowed-registries`, `charts.allowed-repos`,
`promotion.healthy-staging`, `resources.storage-limit`,
`resources.production-ha`, `resources.instance-limit` (all enforce by default)
and `resources.staging-single` (warn). The others guard Forge itself (a plan
touches only the declared database, the promotion ships the deploy that was
checked, no other service's CI image, no internal registry, a target of the
team) and are always enforced. Modes are kept in the table `rule_modes`; a
rule set back to its default keeps no row. When the modes cannot be read,
every switchable rule is enforced. An audit event that checked rules records
`policy_modes` (the modes that differ from the defaults) next to
`policy_rules`, and a resource plan's policy result has them as `modes`.

From GitHub Actions, `forge deploy start --env staging` needs no secret: with
`permissions: id-token: write`, the CLI requests the job's OIDC token
(audience `forge`) and forge-api accepts it when `--deploys` is on. The token
only lets the job deploy its own repo's service to staging, at the commit it
runs at (`GITHUB_SHA`), from the default branch, and follow that deploy.
Production stays with humans (`forge deploy promote`). The runner must reach
the API (`FORGE_API_URL`). forge-api checks the token's audience against
`FORGE_GITHUB_OIDC_AUDIENCE` (default `forge`).
forge-api serves the matching CLI for Linux at `$FORGE_API_URL/cli/forge-linux-amd64`
(and `-arm64`), so a job needs no token for the forge repo.

### Run options

`forge.yaml`'s `run:` section also says how a service runs in staging and
production. Every field is optional; without them a service runs one pod with
the namespace's default resources:

```yaml
run:
  replicas: 3                 # production (1 to 10); staging always runs one
  resources:
    requests: {cpu: 100m, memory: 128Mi}
    limits: {cpu: 500m, memory: 512Mi}
  env: {LOG_LEVEL: info}      # plain environment variables
  secrets:                    # secret items, as environment variables
    - name: stripe
      item: vaults/Apps/items/stripe
      env: {STRIPE_KEY: credential}   # variable: field of the item
  jobs:                       # cron jobs: the service's image, env and secrets
    - name: cleanup
      schedule: "0 3 * * *"
      command: [node, scripts/cleanup.js]
  autoscaling: {max: 6}       # production grows from replicas to max on CPU
```

`forge service options check` checks them and shows what each environment
gets, without the API; `forge service options set replicas=3 env.LOG_LEVEL=debug`
changes them in `forge.yaml`, keeping its comments. forge-api checks them again when it deploys. Everything
that may run at once in an environment must fit the namespace's quota
(requests 2 CPU / 2Gi, limits 4 CPU / 4Gi, 15 pods): the replicas or the
autoscaling maximum, one more pod while a rollout replaces them, one per cron
job, and the database's instances. `item` is `vaults/<vault>/items/<item>` by
default (1Password, `--secret-backend`'s default); a Forge instance
configured with a different `--secret-backend` also accepts the generic
`<group>/<item>` form, and something other than the 1Password Connect
operator is then expected to populate the Secret. Either way a secret must
come from a group forge-api allows (`--secret-vaults`, none by default), may
not be one of the items forge-api denies (`--secret-denied-items`, the
platform's own credentials), and must be named by its title, not an opaque
ID; it becomes the Secret `<name>-secret`. A change applies at
the next deploy (staging) or promote (production). A forge-api older than
these fields refuses a `forge.yaml` that has them.

Between deploys, the service's team can restart and scale an environment:

```sh
forge service restart payments --env production          # new pods, one at a time; same version
forge service scale payments --env production --replicas 4
```

Both commit to the deploy repo and wait until Argo CD has the pods healthy;
neither is a deploy, so the history and a rollback skip them (the audit log
has them). A scale (1 to 10 pods) lasts until the next deploy, promote or
rollback, which runs `run.replicas` again: set it in `forge.yaml` to keep the
count. An autoscaled environment and a service that runs a chart refuse a
scale; a chart also refuses a restart. A restart needs the service chart of
the same release (`deploys.chartRevision`'s default): an older one ignores
the restart's mark, and the pods stay.

### Addresses

Where a service is reached depends on whether the platform has public
domains (`--public-domains`, e.g. `showmino.com=showmino-com,deogratias.cloud=deogratias-cloud`:
each domain with the name of its DNS zone, the default first).

- **Without them** a service has an internal address,
  `http://<service>.<env>.<deploy domain>`.
- **With them** a service has a public one, over HTTPS:
  `https://payments.showmino.com` in production and
  `https://payments-staging.showmino.com` in staging. One label under the
  domain, because the edge's certificate for `*.showmino.com` covers nothing
  deeper.
- **A service chooses** in `forge.yaml`:

  ```yaml
  run:
    domain: deogratias.cloud   # another of the platform's domains
    # domain: none             # no public address: the internal one
    host: shop                 # the name before the domain, when it is
                               # not the service's own: shop.<domain>
                               # and shop-staging.<domain>
  ```

  `run.host` cannot be the name of another service in the catalog, and like
  every new address it must not resolve yet.

  To keep staging on the internal address while production is public:

  ```yaml
  run:
    staging:
      public: false            # staging: http://<service>.staging.<deploy domain>
  ```

  Production keeps its public address, and an address set in Forge (below)
  still names it; staging gets no DNS record. It is kept with each deploy, so
  a promotion or rollback carries it (a rollback never makes an internal
  staging public), and it applies at the next staging deploy, which says the
  public staging address stops working. A forge-api
  older than this field rejects a `forge.yaml` that has it.

  A new service can start either way, with every service template:
  `forge create <name> ... --internal` (in the dashboard's Visibility step:
  "Private") writes `run.domain: none` into its forge.yaml, and
  `--internal-staging` (in the dashboard: "Public production") writes
  `run.staging.public: false`.

  It can also pick its domain: `forge create <name> ... --domain forgegate.io`
  (in the dashboard's Visibility step: the Domain list) writes
  `run.domain: forgegate.io`. `forge domain list` shows the domains this
  Forge API offers, the default first; a domain it does not offer is refused
  before anything is created, and `--domain` with `--internal` is refused.

A writer can also set a service's address in Forge, where it wins over
`run.host` and `run.domain` (in the dashboard: Settings, Danger zone, Change
address). It is meant for the rare move, for example a service that takes
over a domain of its own:

```sh
forge service address deogratias --host @ --domain deogratias.cloud --dry-run
forge service address deogratias --host @ --domain deogratias.cloud --claim deogratias.cloud
forge service address deogratias --clear      # back to forge.yaml
```

`--host @` is the domain itself: production at `https://deogratias.cloud`,
staging at `https://staging.deogratias.cloud`. Forge makes no DNS record for
the root of a domain; the domain's owner points it at the cluster. An address
that already resolves is taken over only when named with `--claim`, and the
claim is kept in the service and the audit log. Like `run.host`, the setting
applies at the next deploy of each environment.

The deploy chart makes the DNS record with the deployment: a
`CloudflareRecordsApplication` (the platform's own kind; a Crossplane `Record`
underneath, a proxied CNAME to the cluster's Cloudflare tunnel). It is removed
with the service, and replaced when the service moves to another domain. The
tunnel sends the domains' hosts to Forge's Gateway, which has one listener
per domain (`public-<zone>`): it takes only hosts under that domain, and only
routes from the namespaces of Forge deployments. Previews keep their internal
addresses.

What to know before switching it on:

- **A service moves when it is next deployed or promoted**, not before, and
  the operation says so in an `address` step: the new address, that it is
  reachable from the internet, and the old address that stops working (a
  route has one host). A service that must stay internal needs
  `run.domain: none` first, and forge-api must already know the field: an
  older one rejects a `forge.yaml` that has it.
- **A name in use is refused** before anything is written: a new address must
  not resolve in DNS yet. If DNS cannot be asked, the deploy is refused too
  and can be run again. A service called `<something>-staging` gets no public
  address, because that is another service's staging address.
- **A rollback restores the commit, not the address.** The address is worked
  out again from the domain that commit asked for, so rolling back to a deploy
  from before public addresses does not take the service off the internet.
- **The chart revision must make DNS records** (`render.sh` checks it), or
  deployments would report success and be reachable nowhere.
- **Not checked:** whether the DNS record itself became ready. Argo CD has no
  health rule for the kind, so a deploy can finish a few seconds before the
  name resolves, and a record the platform could not create shows up only in
  the `CloudflareRecordsApplication`'s status.
- **Switching it off again** strands what is public: those services are
  refused on their next deploy until `run.domain` is removed or set to `none`.

### Versions

Every commit Forge deploys gets a version, as a tag and a GitHub release in
the service's repo:

- **Staging:** a release candidate, `v0.3.1-rc.2`, published as a GitHub
  pre-release. Deploying the same commit again keeps its number.
- **Production:** the final version, `v0.3.1`, on the same commit, marked
  Latest, with notes since the last final version. A promotion is a patch
  unless you pick more: `forge deploy promote payments --bump minor` (or
  `major`). A commit that was released before keeps its version, so a
  rollback shows the version it restores. A service's first release is
  `v0.1.0`.

`forge deploy status` and `forge deploy history` show the version next to the
commit, and `--dry-run` says which version a deploy or promotion would cut.

Pods keep running the image CI built for the commit (`:<sha7>`). The
`release.yml` workflow that comes with every template adds the version to
that same image when Forge pushes the tag, so `ghcr.io/<org>/<service>:v0.3.1`
is the image production runs. Forge cuts versions with its GitHub App
(contents: write). The tag is the version: a deploy fails with
`release_failed` before it changes anything if the tag cannot be made, so run
it again. A GitHub release that cannot be made does not stop the deploy; the
operation says so and the next deploy of the commit makes it. `--bump` is for
production: a staging deploy refuses it.

The image a deploy or preview waits for and runs is
`<registry>/<owner>/<service>:<sha7>`. The registry is `ghcr.io` unless
forge-api runs with `--image-registry` (`FORGE_IMAGE_REGISTRY`, a host and an
optional path such as `myregistry.azurecr.io`; the platform chart's
`imageRegistry`). The pull secret (`--preview-pull-secret`) needs a login for
that registry: forge-api uses it to check that the image exists, and asks the
registry where to log in (its `WWW-Authenticate` challenge), so ghcr.io and an
Azure Container Registry both work. The login only goes to a token service in
the registry's own domain. Docker Hub works too: its images are named
`docker.io/...` and its API is asked at `registry-1.docker.io`. When the pull
secret has no login for a registry (or forge-api has no pull secret), forge-api
asks it anonymously, which public images need; a pull secret that cannot be
read is reported as such.

### Audit log

Every write call to the Forge API is recorded, refused calls included, with
who made it (a user's email, a CI repository, `system` for forge-api itself,
or `anonymous`), the service, the target and the result. Long-running work
adds a second row with its outcome. Every member can read the log; nothing
can change it.

```sh
forge audit list --service payments --since 7d
forge audit list --actor ana@example.com --failed
forge audit get 1234
forge audit adoption            # people, deploys, self-served changes: last 30 days and the 30 before
forge audit adoption --weekly   # the last 12 weeks
```

A person's event records their role as the detail `role` (`admin` or
`member`, since 0.54.0). `forge audit adoption` (`AuditService.GetAdoption`,
kept five minutes) counts from the log: the people who changed something, the
deploys, promotions and rollbacks started (by people and CI), and the share of
people's changes made by members outside the admin groups (only changes with
a recorded role count). Dry runs and refused calls do not count.

Events live in Forge's PostgreSQL (`--database-url`), or in memory with
`--in-memory`.

### Cluster capacity

Admins can see how much room the cluster has left: its nodes, their
conditions, how much of their CPU and memory is in use (from metrics-server)
and, with Prometheus, their disks and every persistent volume, tied to its
Forge service when it has one. The status is the worst problem: a node
condition first, then CPU, memory, disk or a volume from 80% used.

```sh
forge cluster list
forge cluster get default
forge cluster get default -o json | jq '.nodes[] | select(.condition != "Ready")'
```

It is off unless forge-api runs with `--clusters` (`FORGE_CLUSTERS=1`) and may
list nodes, pods and `metrics.k8s.io` nodes; on k3s, `render.sh` adds that
role with `FORGE_CLUSTERS=1`. `--cluster-name` names the cluster (default
`default`) and `--grafana-url` adds a link to Grafana. Without metrics-server
the nodes are still shown, without usage figures. `--prometheus-url`
(`FORGE_PROMETHEUS_URL`) adds disks and volumes; forge-api then also lists
namespaces, to tie volumes to services.

Other clusters Argo CD knows can be shown too: `--remote-clusters`
(`FORGE_REMOTE_CLUSTERS`) names Argo CD cluster Secrets in namespace `argocd`,
comma-separated, and forge-api reads each cluster with the credential in its
Secret (a bearer token or client certificate over verified TLS; exec plugins,
cloud logins and `insecure` are refused). `render.sh` then adds a Role that
may `get` exactly those Secrets. A cluster that cannot be read is listed as
`Unavailable`, with the reason.

## The API

One Protobuf contract served with [ConnectRPC](https://connectrpc.com): gRPC,
gRPC-Web and plain JSON over HTTP/1.1 from the same handlers.

```sh
curl -s localhost:8080/forge.v1.AuthService/GetServerInfo -H 'Content-Type: application/json' -d '{}'
curl -s localhost:8080/forge.v1.ServiceCatalogService/ListServices \
  -H 'Content-Type: application/json' -H "Authorization: Bearer $(forge auth token)" -d '{}'
```

## Development

```sh
make tools        # buf, protoc-gen-go, protoc-gen-connect-go
make generate     # after editing proto/
make test lint
make update-golden
```

CI runs tests with `-race`, golangci-lint, govulncheck, `buf lint`,
`buf breaking` against the base branch, a check that `gen/` is current, and
`goreleaser check`. Tagging `v*` releases binaries for Linux, macOS and Windows
(amd64, arm64) to GitHub Releases and a Homebrew tap, with checksums, cosign
signatures and SBOMs, plus a `ghcr.io/showmino/forge-api` image and, from a
separate job, `deploy/argocd/chart` packaged and pushed as a Helm/OCI
artifact to `ghcr.io/showmino/forge-chart` at the same version (no leading
`v`).

Releases need a `HOMEBREW_TAP_GITHUB_TOKEN` secret with write access to
`showmino/homebrew-tap`.

## License

Apache License 2.0: see [LICENSE](LICENSE). To report a vulnerability, see [SECURITY.md](SECURITY.md).
