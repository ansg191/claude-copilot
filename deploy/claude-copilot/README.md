# claude-copilot Helm chart

Runs claude-copilot in a Kubernetes cluster with the
[k8s sandbox](../../README.md#kubernetes-sandbox), for a GitLab that runs
outside the cluster:

- GitLab sends its system hook and the project webhooks through an Ingress.
- Each job runs in a pod claimed from an agent-sandbox warm pool, in a
  namespace of its own (`<release namespace>-sandboxes`).
- Sandboxes reach Claude through claude-copilot's
  [Claude proxy](../../README.md#claude-proxy), so they never see your
  Anthropic credential. They reach GitLab over the network: the public
  internet, or the addresses in `sandbox.networkPolicy.gitlabCIDRs`.

## What you bring

- A Postgres database, or the
  [CloudNativePG](https://cloudnative-pg.io/) operator (see below).
- An ingress controller, and a hostname GitLab can reach.
- The [agent-sandbox](https://agent-sandbox.sigs.k8s.io/) controller and its
  extensions:

  ```sh
  kubectl apply -f https://github.com/kubernetes-sigs/agent-sandbox/releases/download/v1.0.14/sandbox-with-extensions.yaml
  ```

- A sandbox image with `sh`, git and Claude Code.
- A network plugin that enforces NetworkPolicy. Without one, the policies
  here do nothing.

## Install

Write your values to a file, say `my-values.yaml`:

```yaml
gitlab:
  url: https://gitlab.example.com
ingress:
  className: nginx
  host: claude-copilot.example.com
  tls:
    - secretName: claude-copilot-tls
      hosts: [claude-copilot.example.com]
sandbox:
  image:
    repository: ghcr.io/you/claude-sandbox
    tag: 1.2.3
  # If GitLab has a private address:
  # networkPolicy:
  #   gitlabCIDRs: [10.0.12.0/24]
```

The secrets go in a Secret you make yourself, so they stay out of your
values (see [.env.example](../../.env.example) for what each one is; use
`ANTHROPIC_API_KEY` in place of `CLAUDE_CODE_OAUTH_TOKEN` for an API key).
Make the system hook's secret with `openssl rand -hex 32` and keep it for
GitLab below:

```sh
kubectl create namespace claude-copilot
kubectl -n claude-copilot create secret generic claude-copilot-secrets \
  --from-literal=DATABASE_URL='postgres://user:password@host:5432/claude_copilot' \
  --from-literal=GITLAB_ADMIN_TOKEN='glpat-...' \
  --from-literal=SYSTEM_HOOK_SECRET='...' \
  --from-literal=CLAUDE_CODE_OAUTH_TOKEN='sk-ant-oat...'
```

Then install, naming that Secret:

```sh
helm install claude-copilot oci://ghcr.io/ansg191/claude-copilot/claude-copilot \
  -n claude-copilot --version 0.1.0 \
  -f my-values.yaml --set existingSecret=claude-copilot-secrets
```

The chart deploys the claude-copilot image from the same release. For a
build of main, pass `--version 0.0.0-git-` and the commit hash, such as
`--version 0.0.0-git-ff4122971b57`. To install from a checkout, pass
`deploy/claude-copilot` in place of the `oci://` URL; that deploys the
image tagged `main`.

Or put the secrets under `secrets:` in your values, and the chart makes the
Secret.

In GitLab, add a system hook (**Admin > System hooks**) with the URL
`https://claude-copilot.example.com/system-hook` and the same
`SYSTEM_HOOK_SECRET` as its secret token. Turn off its optional events (push,
tag push, merge request, repository update): claude-copilot needs only the
membership and project events, which every system hook sends. claude-copilot
then adds a webhook to each project where the bot is a Developer or above.

## Postgres with CloudNativePG

With `cnpg.enabled: true`, the chart makes a CloudNativePG `Cluster`
(`claude-copilot-postgres` for a release named `claude-copilot`), and
claude-copilot connects with the credentials CNPG makes for it. Leave `DATABASE_URL` out of your secrets. It
is off by default. Install the operator first:

```sh
helm repo add cnpg https://cloudnative-pg.github.io/charts
helm install cnpg cnpg/cloudnative-pg -n cnpg-system --create-namespace
```

`cnpg.instances` and `cnpg.storage` set its size. For backups and
anything else, see the [CloudNativePG docs](https://cloudnative-pg.io/docs/).
Uninstalling the release deletes the Cluster, and with it the database.

## The sandboxd token

claude-copilot sends sandboxd a token with every request, and sandbox pods
hold only its SHA-256 digest (see
[Kubernetes sandbox](../../README.md#kubernetes-sandbox)). The chart makes
the token on install and keeps it on upgrade by reading it back from the
cluster. `helm template` and Argo CD can't read it back, so they would make
a new one on every render. Each new token changes the Secret, replaces every
warm-pool sandbox and restarts claude-copilot, and Argo CD always shows the
app as out of sync.

To render the chart without a cluster, make the token yourself and keep it
out of your values. Put it in a Secret under the key `token`, such as one
from Sealed Secrets, External Secrets or the Vault Secrets Operator, or for
a start:

```sh
TOKEN=$(head -c 32 /dev/urandom | base64)
kubectl -n claude-copilot create secret generic claude-copilot-sandboxd \
  --from-literal=token="$TOKEN"
printf %s "$TOKEN" | sha256sum | cut -d' ' -f1
```

Then name the Secret and give the digest the last command printed. Sandbox
pods need only the digest, which is not a secret, so it can go in git:

```yaml
sandbox:
  existingSandboxdSecret: claude-copilot-sandboxd
  sandboxdTokenSha256: 3f1c...   # 64 hex characters
```

The chart then makes no sandboxd Secret and renders the same output every
time. To change the token, update the Secret and the digest together: the
new digest replaces the warm-pool sandboxes and restarts claude-copilot.

You can also set `sandbox.sandboxdToken` to the token itself, but that puts
it in your values in plain text.

## Values

See [values.yaml](values.yaml). Settings without a value of their own, such
as `CLAUDE_MODEL` or `WORKERS`, go under `env`.
