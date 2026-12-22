# The controller

`repairplan-controller` applies a policy to a Kubernetes cluster. It watches node conditions, and when a rule matches and all limits allow it, it cordons the node. It doesn't drain, restart or replace anything.

It's small on purpose. Its job is to show that a cluster behaves the way the replay says. If you already use Medik8s, keep it and use `repairplan` to choose its limits. The same goes for the disruption budget of Karpenter v1.15 and later. Its other limit, 20% of a node pool, is fixed.

So far it has only run in tests: on 1,000 simulated nodes and on small [kind](https://kind.sigs.k8s.io) clusters. It hasn't been used on real GPU servers. Let it log for a while and compare that with your own decisions before you add `-apply`.

## Install

```bash
kubectl apply -f https://github.com/trukhinyuri/repairplan/releases/latest/download/install.yaml
kubectl -n repairplan logs -l app=repairplan -f
```

At first it only logs what it would do, as `would cordon`. Both replicas do that, so you see every line twice.

To let it cordon nodes, download `install.yaml`, put your policy into the ConfigMap `repairplan-policy`, add `-apply` to the arguments of the Deployment, and apply the file again. Keep it in version control: if you apply the released file later, for example to upgrade, it resets both. The controller reads the policy only when it starts, so after a later change of the policy run `kubectl -n repairplan rollout restart deployment/repairplan`.

There's also a [Terraform module](../deploy/terraform). It lets the controller cordon nodes only with a policy that passed its replay.

## What it leaves on a node

| Annotation | Meaning |
|---|---|
| `repairplan.trukhin.com/removed-at` | The controller cordoned this node and it's still out. This is what your repair tool should look for. |
| `repairplan.trukhin.com/reason` | The rule and the check, such as `gpu-lost: GpuXid79`. |
| `repairplan.trukhin.com/last-removed-at` | Stays after the node is back. |
| `repairplan.trukhin.com/ignore: "true"` | Set it yourself to keep the controller away from a node. The node still counts toward the limits. |

When the repair is done, uncordon the node. The controller sees that, and the node stops counting toward the limits. Your repair process has to do this. No existing tool looks for these annotations.

If the problem never went away, the controller doesn't cordon the node again. It logs `still broken after its repair`, and a person has to look. If the problem went away and came back later, it counts as a new one, and the node can be cordoned again.

## Stop and start all repairs

When the breaker trips, the controller creates the ConfigMap `repairplan-breaker` and repairs nothing until you delete it:

```bash
kubectl -n repairplan delete configmap repairplan-breaker
```

You can also create it yourself, for example before network maintenance:

```bash
kubectl -n repairplan create configmap repairplan-breaker
```

The controller notices both within about 30 seconds. Don't delete the other ConfigMap, `repairplan-history`: without it the controller doesn't know that you reset the breaker, and can trip it again.

## Two replicas

With `-apply` one replica works and the other waits. If the first one stops, the second takes over in 15 to 20 seconds. A dry run doesn't save the breaker. If the log says that it would trip, restart the pods to go on.

## Metrics

Port 8080, `/metrics`:

| Metric | Meaning |
|---|---|
| `repairplan_breaker_tripped` | 1 while all repairs are stopped |
| `repairplan_nodes_in_repair` | nodes that the controller cordoned and that are still out of service |
| `repairplan_nodes_overdue` | nodes in repair for longer than the policy expects |
| `repairplan_nodes_waiting{reason}` | nodes with a problem that aren't repaired, because of a limit, the breaker, or because a repair didn't help |
| `repairplan_removals_total{rule}` | repairs so far. Without `-apply`, the ones it would have started |
| `repairplan_last_pass_timestamp_seconds` | when it last checked all nodes without an error |

Four alerts to start with:

```yaml
groups:
  - name: repairplan
    rules:
      - alert: RepairsStopped
        expr: max(repairplan_breaker_tripped) == 1
        annotations: {summary: "Too many repairs in a short time. Find the cause, then delete the ConfigMap repairplan-breaker."}
      - alert: RepairTakesTooLong
        expr: max(repairplan_nodes_overdue) > 0
        for: 1h
      - alert: NodesWaitForRepair
        expr: sum(max by (reason) (repairplan_nodes_waiting)) > 0
        for: 4h
      - alert: RepairplanIsBlind
        expr: absent(repairplan_last_pass_timestamp_seconds) or time() - max(repairplan_last_pass_timestamp_seconds) > 300
        for: 5m
```

## Permissions

It can read and patch nodes, create ConfigMaps in its own namespace, read the breaker, and update its history and its lease. It can't delete anything. Kubernetes has no permission for cordoning alone, so the controller has to be allowed to patch nodes in general.
