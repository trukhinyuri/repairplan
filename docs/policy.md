# Policy and history files

## Policy

```yaml
name: per-rack
selector:                # which nodes; the default is all except the control plane
  matchLabels: {pool: gpu}
rules:                   # when to repair a node
  - name: gpu-lost
    check: GpuXid79
    for: 1m              # how long the problem must last
    repair: 4h           # from cordon to uncordon
  - name: unreachable
    check: Ready=Unknown
    for: 5m
    repair: 1h
limits:                  # every limit must allow the repair
  - label: rack
    max: 2
    count: unhealthy
    healthyFor: 10m
  - max: 3%              # no label means all nodes
    count: unhealthy
breaker:                 # stops all repairs until a person resets it
  max: 1%
  window: 10m
  resetAfter: 1h
expect:                  # the replay fails if the result is worse than this
  maxOut: 5%
  maxNotNeeded: 5
  maxWait: 4h
```

**`check`** is the name of a problem. For Kubernetes node conditions it's the type if `True` is bad, such as `GpuXid79` or `DiskPressure`. If another status is bad, add it: `Ready=Unknown`, `Ready=False`, `KernelReady=False`. Without the status the tool can't know, because some conditions are good when they are `True`. Kubernetes sets `Ready` and `DiskPressure` itself. A condition such as `GpuXid79` exists only if a tool on your nodes reports it, for example [node-problem-detector](https://github.com/kubernetes/node-problem-detector) with a rule for GPU errors.

**`repair`** is the whole time from the cordon to the uncordon. That includes the wait until the jobs have left the node, and on a GPU cluster this can take longer than the repair itself. The node counts toward the limits all that time, so also try a long value with `-repair`.

**`max`** is a number or a percentage. Percentages are rounded down, so 5% of 19 nodes is 0. A policy with a limit that blocks everything fails.

**`count`** says which nodes count toward a limit. The default is `out`: nodes in repair, and nodes that a person cordoned. `unhealthy` adds nodes that look bad but are still in service. Use it for limits that should notice an outage. If many nodes in a rack go bad at once, the limit is already full and none of them is repaired.

**`healthyFor`** goes with `count: unhealthy`. A node keeps counting until it has been healthy for this long. Without it, the last nodes of an outage look like single failures and go to repair just before their network is back.

**`resetAfter`** is only for the replay. It says how long your people need to find the cause and reset the breaker. The controller never resets the breaker itself.

**`expect`** is for the replay only:

- `maxOut` is the most nodes in repair at the same time.
- `maxNotNeeded` is a number of repairs, or a percentage of all repairs.
- `maxWait` is the longest time that the limits may hold back a repair.

Nodes that don't have a limit's label share one group, so a missing label makes the limit stricter and never turns it off. A label that no node has is an error, and so is an unknown field, or a policy whose rules match no problem in the history.

## Medik8s NodeHealthCheck

You can use a `NodeHealthCheck` object as a policy:

```bash
kubectl get nodehealthcheck workers -o yaml > workers.yaml
repairplan plan -fleet nodes.json -history history.jsonl -policy workers.yaml -repair 20m
```

It doesn't say how long a repair takes, so add `-repair`. Some things are different from the real controller, and the report tells you when they matter:

- `stormCooldownDuration` is close but not exact.
- `escalatingRemediations`, `controlPlaneRemediation`, `healthyDelay` and `pauseRequests` are ignored.
- A node that a person cordoned counts toward the limit here and isn't repaired. Medik8s ignores cordons, so it can repair more nodes.
- `minHealthy` must be a percentage. `maxUnhealthy` can be a number too.
- There's no `expect`, so the result is never PASS or FAIL.

In `sweep` the limit is called `limits.fleet.max`. For `minHealthy: 51%` its value is 49%.

I ran the real controller (v5.8.1) in three test cases with a fake API and a simulated clock. The replay repaired the same number of nodes. Those cases had no cordoned nodes.

Cluster API's `MachineHealthCheck` isn't supported yet.

## Fleet

Use the output of `kubectl get nodes -o json`. Only names and labels are read.

For a cluster that doesn't exist yet, describe it:

```yaml
groups:
  - name: gpu
    count: 1000
    labels: {pool: gpu}
    every: {rack: 20, power: 100}   # a new rack every 20 nodes
```

## History

One JSON object per line, in any order. The file can be gzipped:

```json
{"time":"2026-03-02T00:00:00Z"}
{"time":"2026-03-02T10:00:00Z","node":"gpu-0046","check":"GpuXid79","status":"unhealthy","node_broken":true}
{"time":"2026-03-02T14:00:00Z","node":"gpu-0046","check":"GpuXid79","status":"healthy"}
{"time":"2026-03-03T00:00:00Z"}
```

- A line with only a time marks the start or the end of the history. Every policy is replayed over this whole period.
- `node_broken` is what you found out later. It belongs to the line with `unhealthy`. Leave it out if you don't know. In that case a repair counts as not needed if the node was back before the repair would have finished. `false` means that the node was healthy and only looked broken, so this time doesn't count as sick or as waiting.
- The check `Cordoned` means that a person took the node out of service. The node counts toward the limits.
