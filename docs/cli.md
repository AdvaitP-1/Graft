# Request a PostgreSQL branch

Build the CLI from the repository root with `go install ./cmd/graft`. Put the Go installation's binary directory on your PATH. The example uses Bash and jq. It assumes an approved `main-pg` template, the team preview namespace and a trusted kubeconfig for that team's requester.

```bash
set -euo pipefail
ns=graft-alpha-preview
request=repo-42:pr-412:run-1
created=$(graft create pr-412 --namespace "$ns" --template main-pg \
    --request-id "$request" --ttl 2h --output json)
branch_uid=$(jq -er '.uid | select(length > 0)' <<<"$created")
graft wait pr-412 --namespace "$ns" --uid "$branch_uid" --timeout 90s
graft status pr-412 --namespace "$ns"
graft list --namespace "$ns"
```

Once the preview is finished, use the UID saved when it was created.

```bash
graft delete pr-412 --namespace "$ns" --uid "$branch_uid" --request-id "$request"
```

## Command contract

Put the branch name before the flags. Every command requires an explicit `--namespace`, even if the Kubernetes context has a default namespace. Use `--kubeconfig FILE` and `--context NAME` to select credentials and a cluster. Otherwise the client follows standard Kubernetes configuration loading. The requester needs only `get`, `list`, `create` and `delete` on DatabaseBranches. The CLI reads no Secrets.

| Command | Behavior |
| --- | --- |
| `create NAME --template TEMPLATE` | Submit a request or return the existing one with the same template, TTL and request ID. It never patches an existing branch or extends its lifetime. The TTL defaults to 2h. The API accepts 10s through 24h and the team may set a lower maximum. |
| `wait NAME` | Poll once a second for a current Ready condition, Secret reference and endpoint. Pin the first observed UID when `--uid` is omitted. Stop on replacement, deletion or a current Failed phase. A later retry may succeed after the operator recovers. |
| `status NAME` | Return the current state. Use `--uid` or `--request-id` to require a match. |
| `list` | Return branches in the selected namespace. |
| `delete NAME --uid UID` | Verify identity and send a deletion with UID and resource version preconditions. Deleting means cleanup is pending. An absent branch returns Deleted. Retry a conflict with the original UID only. |

The optional `--request-id` on create records a **public** identifier in the `graft.dev/request-id` annotation. Use up to 253 ASCII characters beginning with a letter or digit, followed by letters, digits or `.-_:/`. Supply it unchanged on retries. Wait, status and delete check it when provided. It helps trusted callers correlate a request. Kubernetes authorization controls access for the whole team. Use a new identity for a reopened PR and preserve the original UID across workflow steps. Looking up the latest UID by name alone before handling an old close event can delete a newer branch.

## Output and failures

The default output is a human-readable table. With `--output json`, successful commands return one object on stdout. List returns an array, including `[]` when empty. Keys are always present. TTL uses Go duration syntax and expiresAt is a UTC timestamp or null. The Secret name and endpoint are empty until Ready.

```json
{
  "namespace": "graft-alpha-preview",
  "name": "pr-412",
  "uid": "4a17d1cc-8b90-4409-91c3-d764e443b83f",
  "requestId": "repo-42:pr-412:run-1",
  "template": "main-pg",
  "ttl": "2h0m0s",
  "phase": "Ready",
  "secretName": "graft-4a17d1cc-8b90-4409-91c3-d764e443b83f",
  "endpoint": "graft-4a17d1cc-8b90-4409-91c3-d764e443b83f.graft-alpha-db.svc",
  "expiresAt": "2026-01-01T12:00:00Z"
}
```

Diagnostics go to stderr. Each invocation accepts `--timeout` with a positive duration, defaulting to 90s. An interrupted request may already have reached the API. Retry with the same inputs and let TTL cover abandoned branches.

| Exit | Meaning |
| ---: | --- |
| 0 | Success |
| 1 | Configuration, validation, provisioning, transport or output failure |
| 2 | Invalid arguments |
| 3 | Requested resource missing |
| 4 | Identity, spec or resource version conflict, or deletion in progress during create or wait |
| 5 | Authentication, authorization, policy or quota denial |
| 6 | Deadline or API timeout |
| 130 | Canceled by SIGINT or SIGTERM |
