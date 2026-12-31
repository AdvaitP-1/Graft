# Team admission

Install one Helm release per trusted team. For team `alpha`, only `system:serviceaccount:graft-alpha-preview:graft-requester` can create branches in `graft-alpha-preview`. The requester can read and delete **every branch in its team**. Separate mutually untrusted repositories into separate installations. Request IDs help clients recognize retries. They confer no permissions.

The [admission policy](../charts/graft/templates/policy.yaml) matches branch creation by namespace. It rejects unknown templates, excessive TTLs, supplied finalizers and owner references. The manager can still update status and finalize existing requests after a policy change. Tightening an admission rule leaves existing branches intact. For a compromised generation, follow the [revocation procedure](../tools/m2/README.md).

| Chart setting | Default | Scope |
| --- | --- | --- |
| `policy.templates` | `[main-pg]` | Exact names of platform-approved DatabaseTemplates in the team runtime namespace |
| `policy.maxTTL` | `2h` | Whole seconds, minutes or hours between 10 seconds and 24 hours. The CRD defaults omitted TTLs to two hours even if the team cap is lower. |
| `policy.maxBranches` | `10` | All branch objects including pending, failed and terminating requests |
| `policy.storage` | `32Gi` | Sum of requested PVC capacities in the runtime namespace, including template and temporary claims |
| `policy.cpu` | `"4"` | Runtime CPU requests |
| `policy.memory` | `8Gi` | Runtime memory requests |

[Kubernetes quotas](https://kubernetes.io/docs/concepts/policy/resource-quotas/) enforce these budgets during admission. The runtime LimitRange supplies missing container requests of 100m CPU and 256Mi memory. Reserve space for seed and refresh jobs. A branch can occupy a slot while its claim or Pod is blocked. Storage quota tracks logical requests. Monitor physical pool consumption separately.

## Verify admission before handing out access

Use a platform administrator context with permission to create branches and impersonate the requester. Keep one branch slot free. The checks use server-side dry runs. They need no database or existing template.

In Kubernetes 1.36 the quota controller [checks discovery every 30 seconds](https://github.com/kubernetes/kubernetes/blob/v1.36.0/cmd/kube-controller-manager/app/core.go#L500-L507). A quota installed before the controller discovers DatabaseBranches can miss its first usage calculation and wait for the [five-minute resync](https://github.com/kubernetes/kubernetes/blob/v1.36.0/pkg/controller/resourcequota/config/v1alpha1/defaults.go). The [CRD installer](../tools/helm/crds.sh) allows one discovery interval plus a five-second margin from the branch CRD's establishment time. Established CRDs older than that incur no delay.

The [preflight](../tools/policy/check.sh) checks actual usage even after this delay. It logs the wait for each quota and stops after six minutes for branch counts or 90 seconds for runtime storage. If either times out, inspect the reported quota, CRD status and controller health. Repeat the check before enabling access. Never set quota status manually.

1. Install with `requesterEnabled=false`. Run `bash tools/policy/check.sh --before-enable alpha`. It waits for quota accounting to initialize and admission to reject an administrator and verifies that requester creation is disabled.
2. Upgrade with `requesterEnabled=true`. Run `bash tools/policy/check.sh alpha`. It checks the allowed TTL boundary, an excessive TTL where possible, an unapproved template, finalizers and owner references.
3. Issue short-lived requester credentials only after the checks pass. For custom values, append the template and TTL to both commands, for example `bash tools/policy/check.sh alpha billing-pg 30m`.

[Validating admission policies](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/) propagate asynchronously. A missing policy or binding offers no protection. Disable requester access before changing policy or removing a release. Wait for RBAC changes to propagate, then repeat the checks before restoring access. Keep permissions to change admission, quotas and RBAC restricted to the platform team.
