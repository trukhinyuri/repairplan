# Terraform module

Installs the controller from [controller.yaml](../controller.yaml). It lets the
controller cordon nodes only with a policy that passed its replay, and refuses a
report that was made for another version of the policy. It works with Terraform
and OpenTofu.

First replay the policy. Use as many reports as you like, for example one for
your history and one for a zone that loses the network:

```bash
kubectl get nodes -o json > fleet.json
repairplan plan -fleet fleet.json -history history.jsonl -policy policy.yaml -o json > history-report.json
repairplan plan -fleet fleet.json -outage topology.kubernetes.io/zone=15m -policy policy.yaml -o json > outage-report.json
```

Then give the policy and the reports to the module. Replace `VERSION` with the
version of your `repairplan`:

```hcl
provider "kubernetes" {
  config_path = "~/.kube/config"
}

module "repairplan" {
  source = "github.com/trukhinyuri/repairplan//deploy/terraform?ref=VERSION"

  policy_file = "policy.yaml"
  reports     = ["history-report.json", "outage-report.json"]
  image       = "ghcr.io/trukhinyuri/repairplan-controller:VERSION"
  apply       = false # true lets the controller cordon nodes
}
```

`plan` stops with an error if

- a report didn't pass, or the policy has no `expect`,
- the policy file changed after a report was made,
- `apply` is true and there's no report.

## Before you use it

- The cluster must exist before `plan`. Create it in another configuration.
- If you installed `controller.yaml` with kubectl, delete that first.
- The module doesn't wait for the pods. Check them with
  `kubectl -n repairplan rollout status deployment/repairplan`.
- The module can't tell whether the fleet and the history in a report are really
  yours.
- Keep the reports in version control next to your configuration. Every command
  reads them, including `destroy`.
- `destroy` deletes the namespace, including the controller's history and the
  breaker. Cordoned nodes stay cordoned.

## Tests

```bash
tofu init && tofu test
```

They use a mock provider and need no cluster.
