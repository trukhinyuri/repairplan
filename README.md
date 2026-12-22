# repairplan

[![ci](https://github.com/trukhinyuri/repairplan/actions/workflows/ci.yml/badge.svg)](https://github.com/trukhinyuri/repairplan/actions/workflows/ci.yml)
[![release](https://img.shields.io/github/v/release/trukhinyuri/repairplan)](https://github.com/trukhinyuri/repairplan/releases)

**Test a node repair policy on your past failures before you turn it on.**

Auto-repair takes broken servers out of service without asking anyone. When a network outage makes 400 healthy servers look broken, it takes those out too.

`repairplan` replays the failures you've already had against a repair policy. It tells you how many nodes the policy would have repaired, how many of them didn't need it, and what that would have cost. It works with Kubernetes node conditions and can read Medik8s `NodeHealthCheck` files.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/waiting-time-dark.svg">
  <img alt="Node-hours lost by waiting time, if a repair takes 4 hours. Repair after 5 minutes: 27,022. After 35 minutes: 13,285, the lowest. After 8 hours: 19,378." src="docs/waiting-time-light.svg">
</picture>

This is real data: 12,583 machines in a Google cluster over 29 days in May 2011. If a repair takes 4 hours, repairing after 5 minutes costs twice as many node-hours as waiting for 35, because most machines were back before the repair would have finished. If the repair is a 20-minute reboot, waiting hardly pays off at all. [The numbers for both](examples/google-2011/README.md).

**[Try it in your browser](https://trukhinyuri.github.io/repairplan/)**. Move a slider, and the page replays all 29 days.

## What it tells you

This policy looks fine: repair a node after 5 minutes without contact, and stop if more than 20% of all nodes look bad. Here is what it does when two racks lose their network for 12 minutes and three GPUs really die:

```bash
repairplan plan -fleet examples/fleet.yaml -history examples/rack-network-blip.jsonl \
  -policy examples/policies/twenty-percent.yaml
```

```text
Policy "twenty-percent" on 1000 nodes, 2026-03-02 00:00:00 to 2026-03-03 00:00:00 UTC

  Repairs           42, 39 of them not needed
  Most in repair    42 of 1000 nodes at 2026-03-02 10:05:19
  Node-hours lost   51: 51 in repair and 0 sick
  Longest wait      0s
  Still waiting     0 nodes

First 5 repairs
  2026-03-02 10:03:00  gpu-0904  GpuXid79
  2026-03-02 10:04:00  gpu-0046  GpuXid79
  2026-03-02 10:05:00  gpu-0055  Ready=Unknown  not needed: the node was healthy
  2026-03-02 10:05:00  gpu-0072  Ready=Unknown  not needed: the node was healthy
  2026-03-02 10:05:00  gpu-0513  GpuXid79

Notes
  Rules not tested, because their check never fails in this history: gpu-memory

FAIL
  repairs that were not needed: 39, allowed 5
```

The limit didn't help, because two racks are only 4% of the nodes. With a limit per rack, the same outage causes 3 repairs, and all 3 are needed. [Five policies on four failures](docs/examples.md) shows more, such as a 20% limit that works until half of the racks are back and then sends 197 healthy nodes to repair.

A node-hour is lost when a node is in repair, or when it's really sick and still in service. A policy that repairs too early and a policy that waits too long both raise this number.

## Use it on your cluster

Get a binary from [the latest release](https://github.com/trukhinyuri/repairplan/releases/latest), or build it with Go 1.27:

```bash
go install github.com/trukhinyuri/repairplan/cmd/repairplan@latest
```

You don't need a history to start. Download [cloud.yaml](examples/policies/cloud.yaml) (it's also in the release archive) and ask what happens when your biggest zone loses the network for 15 minutes:

```bash
kubectl get nodes -o json > nodes.json
repairplan plan -fleet nodes.json -outage topology.kubernetes.io/zone=15m -policy cloud.yaml
```

This only shows whether the policy leaves healthy nodes alone. To see whether broken nodes get repaired, replay a history. If Prometheus scrapes kube-state-metrics, you already have one:

```bash
repairplan history -prometheus http://localhost:9090 -last 30d > history.jsonl
repairplan plan -fleet nodes.json -history history.jsonl -policy cloud.yaml
```

[More about `history`](docs/history.md), or write the file yourself: it's [one JSON line per event](docs/policy.md#history).

Everything runs on your machine. The only server that `repairplan` talks to is your Prometheus.

## Write a policy

```yaml
name: gpu-nodes
rules:
  - name: gpu-lost
    check: GpuXid79         # a node condition, here set by your GPU monitoring
    for: 1m                 # how long it must last
    repair: 4h              # from cordon to uncordon
  - name: unreachable
    check: Ready=Unknown
    for: 5m
    repair: 1h
limits:
  - label: topology.kubernetes.io/zone    # any label, for example your racks
    max: 2
    count: unhealthy        # bad nodes in service count too
    healthyFor: 10m
  - max: 5                  # in the whole fleet, 3% works too
    count: unhealthy
breaker:                    # stops all repairs until a person resets it
  max: 10
  window: 1h
expect:                     # the replay fails if the result is worse
  maxNotNeeded: 5
  maxWait: 4h
```

See [all settings](docs/policy.md), including how a `NodeHealthCheck` is read. To find a good value, try several at once:

```bash
repairplan sweep -fleet nodes.json -history history.jsonl -policy policy.yaml \
  -vary limits.topology.kubernetes.io/zone.max=1,2,3,5
```

## Check every policy change

`plan` and `compare` exit with 2 if a policy doesn't meet its `expect` section. A policy change that would have sent 300 healthy nodes to repair fails in CI:

```yaml
- run: repairplan plan -fleet nodes.json -history outage-2026-03.jsonl -policy policy.yaml
```

## What it can't tell you

- **It only knows past failures.** A policy that passes on your last ten outages can still fail on the next one.
- **It takes your history at face value.** If people or tools fixed nodes at the time, those repairs count as not needed too. So the best waiting time you find is an upper limit.
- **Replaced nodes are missing.** The fleet is the list of nodes you have today. If broken nodes were replaced under a new name, their failures are left out. The report says how many.
- **It assumes that every repair works** and takes as long as the policy says.
- **It counts nodes, not jobs.** One lost node can stop a training job on 250 others.

[Design](docs/design.md) has the full list and the reasons behind the decisions. [Incidents](docs/incidents.md) lists public outages where the same decision went wrong.

## The controller

The repository also has a small Kubernetes [controller](docs/controller.md) that makes its decisions with the same code. It only logs until you add `-apply`. After that it cordons nodes and adds annotations that say why. It doesn't drain, restart or replace anything. To stop all repairs, create one ConfigMap.

CI checks that the controller decides like the replay. It plays the example failures in fast-forward on a real API server with 1,000 simulated nodes ([KWOK](https://kwok.sigs.k8s.io)), and the controller has to cordon the same nodes at the same simulated time. No real nodes or GPUs are involved. [How it's built and tested](docs/ci.md).

The [Terraform module](deploy/terraform) lets the controller cordon nodes only with a policy that passed its replay, and refuses a report that was made for another version of the policy.

## License

[Apache 2.0](LICENSE). The Google data is [CC BY 4.0](examples/google-2011/README.md#source). Questions and [contributions](CONTRIBUTING.md) are welcome.
