# multica-code-notifier

Relays [multica](https://github.com/multica-ai/multica) login codes to Telegram.

Multica's self-hosted login emails a six-digit code. With no email provider
configured, that code only exists in the multica backend's pod log — so every
login needs a `kubectl logs`. This watches the `verification_code` table
directly and messages the code to the right person's Telegram chat.

```
POST /auth/send-code ──▶ multica backend ──▶ INSERT verification_code
                                                    │
                              AFTER INSERT trigger ──┴─▶ pg_notify('multica_verification_code',
                                                             {email, code, code_hash, purpose, expires_at})
                                                            │
                                       LISTEN ──▶ multica-code-notifier ──▶ email → chat map ──▶ Bot API ──▶ the right person
```

It talks to Postgres rather than the multica API on purpose: the code never has
to be read out of a pod log, and nothing breaks when the multica Deployment is
rescheduled. One bot serves a whole team: `deploy/10-configmap.yaml` maps each
address to its own Telegram chat (or several), and an address that is not in the
map is skipped.

## multica 0.14.0 stores a digest, so the relay needs the key

Since `v0.2.0` multica changed how it stores the code, and that silently turned
this relay off:

| multica | `verification_code` | payload | relay |
|---|---|---|---|
| ≤ 0.12.0 | plaintext in `code` | `{email, code, …}` | publishes `code` |
| ≥ 0.14.0 (migration 757) | HMAC-SHA256 hex in `code_hash`, `code` is `''` | `{email, code_hash, …}` | **recovers the code from the digest** |
| ≥ 0.19.x (migration 1039) | as above, plus `purpose` (`login`, `account_deletion`, `two_factor`) | `{email, code_hash, purpose, …}` | derives the **per-purpose** HMAC key (v0.4.0) |

Because `code` is `''` on a new row, the trigger's old `code = '' ⇒ return`
guard fired and returned **without publishing anything** — no error, no message,
and no log line, which is why this looked like healthy pod and a broken user.

A six-digit code cannot be *decrypted*, but it does not need to be: the space is
`000000`–`999999`, so the notifier recomputes all one million HMACs and finds the
one that matches. A full scan costs ~140 ms on a 12-thread laptop and about a
second on a Pi-class core, once per login attempt.

That requires the key the backend hashed with, which is why **both sides need
`MULTICA_VERIFICATION_CODE_SECRET`**:

```bash
# one dedicated secret, in the same Secret the backend envFroms
kubectl -n multica patch secret multica-secrets --type=merge \
  -p "{\"stringData\":{\"MULTICA_VERIFICATION_CODE_SECRET\":\"$(openssl rand -hex 32)\"}}"
kubectl -n multica rollout restart deploy/multica-backend   # env is read at start
```

Set it **before** the first code is minted, and keep it: multica derives its HMAC
key as HKDF-SHA256 of this secret (info `multica:verification-code-hmac:v1`) and
falls back to `JWT_SECRET` when it is unset. Change or drop it and codes minted
under the old root stop verifying.

Use a **dedicated** secret rather than handing this pod `JWT_SECRET`: the relay
only ever needs to recognise a digest, and `JWT_SECRET` would let it mint session
tokens for any user. The notifier reads `JWT_SECRET` only as a documented
fallback, and `-show-config` tells you which one it is using (never the value):

```
code digest   MULTICA_VERIFICATION_CODE_SECRET (dedicated)
```

At startup the secret is **required** — without it every login would be dropped
while the pod reported healthy, which is the failure this releases fixes.

### Purpose-scoped codes (v0.4.0): two-step / passkey setup and account deletion

Multica 0.19.x added a `purpose` column to `verification_code` (migration `1039`)
and the backend now hashes each purpose under its own HKDF-SHA256 key, all from
the same `MULTICA_VERIFICATION_CODE_SECRET` root:

| purpose | HKDF info | where it comes from |
|---|---|---|
| `login` | `multica:verification-code-hmac:v1` | sign-in |
| `account_deletion` | `multica:verification-code-hmac:account-deletion:v1` | account deletion |
| `two_factor` | `multica:verification-code-hmac:two-factor:v1` | enabling two-step verification / registering a passkey |

v0.3.0 only ever derived the `login` key and the trigger did not publish
`purpose`, so a `two_factor` (or `account_deletion`) code produced
`no candidate matches code_hash ... not the one the backend hashed with` and
was dropped — the passkey enrolment screen waited forever for a code that was
sitting in the backend log.

v0.4.0 publishes `purpose` from the trigger (via
`COALESCE(to_jsonb(NEW)->>'purpose', 'login')`, so the trigger still installs on
pre-1039 schemas), derives the matching key for the row, and labels the Telegram
message with the purpose (e.g. **Multica two-step verification / passkey setup
code**). Empty or unknown purposes fall back to `login`, matching the backend's
`HashVerificationCodeFor` default branch. The trigger is reinstalled with the
new body on every notifier start — restart the pod after upgrading the image.

## Deploy

Runs as a single Deployment next to multica. It needs no Service, no Ingress
and no Kubernetes API access.

```bash
cp deploy/10-configmap.example.yaml deploy/10-configmap.yaml
# edit deploy/10-configmap.yaml: replace the example address/chat id
kubectl apply -f deploy/10-configmap.yaml  # email -> chat id routing
./deploy/secrets.sh                        # Telegram bot token only
kubectl apply -f deploy/20-deployment.yaml
```

The one extra prerequisite is the digest secret above
(`MULTICA_VERIFICATION_CODE_SECRET`, shared with the multica backend); the
Deployment reads it from `multica-secrets`.

`deploy/10-configmap.example.yaml` is only a template. The filled-in
`deploy/10-configmap.yaml` is gitignored on purpose: real addresses and chat ids
are deployment-specific and should not be published. `deploy/secrets.sh` needs a
Telegram bot token from one of:

| Source | How |
|---|---|
| A Secret already in the cluster | `TELEGRAM_SOURCE_NAMESPACE=<ns> TELEGRAM_SOURCE_SECRET=<name> ./deploy/secrets.sh` |
| A value you supply yourself | `TELEGRAM_BOT_TOKEN=<token> ./deploy/secrets.sh` |

Adjust `PGHOST` and the `multica-db-app` secret reference in
`deploy/20-deployment.yaml` to match your database.

Verify the resolved routing without sending anything:

```bash
kubectl -n multica exec deploy/multica-code-notifier -- \
  /ko-app/multica-code-notifier -show-config
# code digest  MULTICA_VERIFICATION_CODE_SECRET (dedicated)
# recipients   1 address(es)
#   you@example.com    123456789
```

Then send a real message to one mapped chat (the binary lives at `/ko-app/`
because the image is built with `ko --bare`):

```bash
kubectl -n multica exec deploy/multica-code-notifier -- \
  /ko-app/multica-code-notifier -send-test "routing test" \
  -send-test-email you@example.com
```

Finally, an end-to-end run — ask the login page for a code and watch it arrive:

```bash
curl -s -X POST "$MULTICA_API/auth/send-code" \
  -H 'Content-Type: application/json' -d '{"email":"you@example.com"}'

kubectl logs -n multica deploy/multica-code-notifier -f
# msg="new verification code" email=...
# msg="code delivered" email=... chat_id=...
```

## Licence

Apache 2.0 — see [`LICENSE`](LICENSE) and [`NOTICE`](NOTICE).

## Build

[ko](https://ko.build) cross-compiles a static binary and publishes a multi-arch
index (`linux/amd64` and `linux/arm64`) to ghcr.io. There is no Dockerfile.

```bash
KO_DOCKER_REPO=ghcr.io/<owner>/multica-code-notifier \
  ko build --sbom=none --bare --platform=linux/amd64,linux/arm64 --tags v0.4.0 .
```

Releases go through `.github/workflows/release.yaml`, which **cosign-signs
keylessly** via GitHub OIDC and verifies its own signature before reporting
success.

### Tags

| Trigger | Publishes | `latest` |
|---|---|---|
| push `v0.4.0` | `v0.4.0` | moved, if the version is stable |
| push `v0.2.0-rc.1` | `v0.2.0-rc.1` | untouched |
| push to `main` | `main` | untouched |

Tags are strict semver (`vMAJOR.MINOR.PATCH[-prerelease][+build]`, no leading
zeros); `v1.2` and `latest` are rejected. A published version tag is immutable,
and `latest` tracks the newest stable release only.

```bash
cosign verify \
  --certificate-identity-regexp '^https://github.com/<owner>/multica-code-notifier/' \
  --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
  ghcr.io/<owner>/multica-code-notifier:v0.4.0
```

### The image is public

The package is published **public**, so the kubelet pulls it anonymously and the
Deployment needs no `imagePullSecrets`.

## Dependencies

Two bots, split by what each is allowed to do — there is no `RENOVATE_TOKEN`
here, and no PAT to mint, rotate or leak:

| What | Who | Why |
|---|---|---|
| Go modules (`pgx`, `golang.org/x/text`, the `go` directive) | Renovate, `.github/workflows/renovate.yaml` | scheduled; runs on `GITHUB_TOKEN` with `contents`/`issues`/`pull-requests: write`, and its PRs get CI + lint like any other |
| `uses:` pins in `.github/workflows/*` | Dependabot, `.github/dependabot.yml` | `GITHUB_TOKEN` **cannot** push a commit that edits a workflow file — the `workflows` permission is not grantable to it — so Renovate has that manager disabled rather than parking pins on the dashboard forever |

So `github-actions` is deliberately absent from `renovate.json`, and Go modules
are deliberately absent from `dependabot.yml`.

```bash
gh workflow run renovate.yaml                       # don't wait for 04:00
gh workflow run renovate.yaml -f logLevel=debug
npx --yes --package renovate@45.12.1 renovate-config-validator renovate.json
```

Pull requests opened with `GITHUB_TOKEN` **do** get checks here: `ci.yaml` and
`lint.yaml` run on `pull_request` for `renovate/*` like any other PR. Verified
rather than assumed — PR #3 (opened by the Renovate workflow on `GITHUB_TOKEN`)
produced a `pull_request` run of **CI** (`go test`, `go test -race`) and of
**golangci-lint**, all green. What the token *does* suppress is the `push` event
for the branch it creates, so there is no duplicate run on the branch — which is
the behaviour that makes `pull_request` the right trigger for these.

`RENOVATE_VERSION` in the workflow is a plain pin (bumped by Dependabot) and the
`renovatebot/github-action` `uses:` is SHA-pinned, because that step holds a
write token.

**One repository setting is load-bearing and not in this repo:** Settings →
Actions → General → *Allow GitHub Actions to create and approve pull requests*
(API: `can_approve_pull_request_reviews`) must be **on**. With it off, Renovate
still creates the branch, then cannot open the PR — the run exits **0**, nothing
fails, and the dashboard quietly files the update under **Errored**. That is the
first thing to check if a dependency stops getting a PR:

```bash
gh api repos/loafoe/multica-code-notifier/actions/permissions/workflow
# {"can_approve_pull_request_reviews":true,"default_workflow_permissions":"read"}
```

`default_workflow_permissions: read` is deliberate (least privilege); the
workflow grants itself `contents`/`issues`/`pull-requests: write` per job.

**The checks report, they do not block.** `main` has no branch protection, so a
red `go test` is visible on a PR and still mergeable, and a direct push to `main`
skips the PR checks entirely (the `push` trigger runs them after the fact). To
make them a gate: Settings → Branches → require status checks `go test`,
`go test -race` and `lint` — at the cost of every change, including a one-line
doc fix, going through a pull request.

## Routing

The ConfigMap is mounted at `/etc/multica-code-notifier/chat-map.json`. It maps
a Multica email address to one Telegram chat id, or a list of them for an
address that should reach several people:

```json
{
  "you@example.com": "123456789",
  "team@example.com": ["111111", "222222"]
}
```

* Matching is case-insensitive; the map keys are normalised to lower case.
* Numeric ids may be JSON strings or bare numbers; group ids are negative.
* An address that is **not** in the map is skipped (logged, not delivered), so
  another user's code can never fall through to a default chat.
* A `TELEGRAM_CHAT_MAP` env var overrides the file, mainly for local runs.
* If neither the env var nor the file is present the process exits at startup
  rather than running with no recipients.

Keep real values out of git: copy `deploy/10-configmap.example.yaml` to the
gitignored `deploy/10-configmap.yaml` and edit that. Applying the example file
as-is points codes at a dummy chat.

After editing:

```bash
kubectl apply -f deploy/10-configmap.yaml
kubectl rollout restart -n multica deploy/multica-code-notifier
```

Chat ids are not credentials: without the bot token they cannot be used to send
anything. That is why routing lives in a ConfigMap while the token stays in
`Secret/telegram`.

## Configuration

| Env | Default | Notes |
|---|---|---|
| `PGHOST` | `postgres` | e.g. `<cluster>-rw.<ns>.svc.cluster.local` for CloudNativePG |
| `PGPORT` / `PGDATABASE` / `PGUSER` | `5432` / `multica` / `multica` | |
| `PGPASSWORD` | *(required)* | wire from the Secret the database operator owns |
| `PGSSLMODE` | `disable` | set `require` + a CA bundle for a managed database |
| `PG_SCHEMA` | `public` | |
| `TELEGRAM_BOT_TOKEN` | *(required)* | bot token; keep in a Secret |
| `TELEGRAM_CHAT_MAP_FILE` | `/etc/multica-code-notifier/chat-map.json` | mounted ConfigMap with the email -> chat id map |
| `TELEGRAM_CHAT_MAP` | *(empty)* | inline JSON override for the file (local dev) |
| `TELEGRAM_API_URL` | `https://api.telegram.org` | override to point at a Bot API proxy |

Flags: `-show-config` (redacted, prints every mapped address), `-setup-only`
(install the trigger and exit), `-send-test "<text>"` (send a message without
touching the database), `-send-test-email <address>` (required with `-send-test`
when more than one address is mapped), `-table`, `-channel`.

## Design notes / sharp edges

**Replicas must stay 1.** LISTEN/NOTIFY delivers each notification to *every*
listening session, so a second replica delivers a duplicate of every code to
each mapped chat. `strategy: Recreate` is set for the same reason — a
RollingUpdate briefly runs two pods. Scaling out needs deduplication (an
advisory lock keyed on the `verification_code` row id), which is not
implemented; do not simply raise `replicas`.

**The trigger is installed by the program, not by a migration.** On startup it
runs `CREATE OR REPLACE FUNCTION` plus `DROP TRIGGER IF EXISTS`/`CREATE TRIGGER`
in a single transaction, guarded by `pg_try_advisory_xact_lock` so replicas
racing at startup cannot interleave. LISTEN is issued *after* the trigger
exists, so the first code requested post-startup is already covered. A code
inserted while the pod was down is not replayed — LISTEN is not durable — but
the login page will mint another on request.

**The channel name is interpolated into DDL** and so is validated against
`^[a-z_][a-z0-9_]*$` before use; the table and schema go through
`pgx.Identifier.Sanitize()`. There is no injection path.

**Reconnect is the whole program.** LISTEN is bound to one connection, and the
database can be restarted, rescheduled or failed over at any time. Every session
end triggers a full-jitter exponential backoff up to 30s, then re-connects,
re-checks the trigger and re-LISTENs.

**Delivery is at-most-once per chat.** Telegram delivery is synchronous; if a
send fails for one recipient, that code is dropped for that chat and only
logged, while the remaining recipients still get it. The row is still in the
table, so a new code can be requested.

**Telegram errors.** A 400/401/403 (bad token, blocked bot, unknown chat) fails
fast instead of retrying; 429 honours `retry_after`; transient 5xx retries with
backoff. The bot token is never logged — `-show-config` masks it.

**No ServiceAccount token.** `automountServiceAccountToken: false`: the program
never talks to the Kubernetes API, so there is nothing for a compromised pod to
escalate with.
