# Incidents behind this project

All of these are public reports. Most of these systems don't repair Kubernetes nodes, but they all had to make the same decision: can this machine be taken out of service now?

The last column says whether a replay could have shown the problem. It doesn't claim that `repairplan` would have prevented it.

| Incident | What happened | What was missing | Would a replay show it? |
|---|---|---|---|
| [Datadog, 2023](https://www.datadoghq.com/blog/engineering/2023-03-08-deep-dive-into-platform-level-impact/) | A system update cut more than 60% of the instances off the network. On AWS, auto scaling replaced about 60% of a region in two hours. | A limit on replacements | Yes, how many nodes would go. It wouldn't show the lost local data |
| [AWS load balancers, 2025](https://aws.amazon.com/message/101925/) | Health checks failed on healthy nodes. Failover took working capacity away until engineers turned it off. | A rate limit. AWS announced one | Partly. It models nodes and has no load balancers |
| [Jetstack on GKE, 2019](https://web.archive.org/web/20230321015918/https://blog.jetstack.io/blog/gke-webhook-outage/) | Nodes couldn't report to the API server. Auto-repair rebuilt all of them, again and again. | A limit that stops repairs when all nodes look dead at once | Yes, the first round |
| [Amazon Kinesis, 2024](https://aws.amazon.com/message/073024/) | Status messages came late. Healthy hosts were declared dead, and moving their work caused an overload. | Pacing when many hosts go silent | Partly. It doesn't model the overload |
| [Azure, 2012](https://azure.microsoft.com/en-us/blog/summary-of-windows-azure-service-disruption-on-feb-29th-2012/) | A date bug looked like broken hardware. Auto-healing moved virtual machines to healthy servers, and those failed too, until a threshold stopped it. | A better diagnosis. The threshold worked, but late | Partly. It doesn't model a repair that breaks the next machine |
| [GitHub, 2012](https://github.blog/2012-12-26-downtime-last-saturday/) | The network stopped for 90 seconds. File servers in a pair switched each other off. | A limit of one server per pair that also holds when the network is down | Yes, if the pair is a label |

## The limits that products ship with

| Product | Limit | Can you change it? |
|---|---|---|
| [EKS Auto Mode, and Karpenter before v1.15](https://docs.aws.amazon.com/eks/latest/userguide/node-repair.html) | stops when more than 20% of a node pool looks bad | no |
| [Karpenter v1.15 and later](https://github.com/kubernetes-sigs/karpenter/blob/v1.15.3/pkg/controllers/disruption/repair.go) | the same 20%, plus a disruption budget of 10% by default | the budget, not the 20% |
| [EKS managed node groups](https://docs.aws.amazon.com/eks/latest/userguide/node-repair.html) | stops when more than 20% of a group of more than five nodes look bad | yes |
| [Medik8s NodeHealthCheck](https://github.com/medik8s/node-healthcheck-operator/blob/main/docs/configuration.md) | you choose `minHealthy` or `maxUnhealthy` | yes |
| [Azure scale sets](https://learn.microsoft.com/en-us/azure/virtual-machine-scale-sets/virtual-machine-scale-sets-automatic-instance-repairs) | repairs up to 5% at a time | the page shows no setting |
| [Google managed instance groups](https://docs.cloud.google.com/compute/docs/instance-groups/autohealing-instances-in-migs) | repairs up to 30% per zone at a time | the page shows no setting |
| [GKE node auto-repair](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/node-auto-repair) | several nodes in parallel, no number published | no |

Checked in December 2026.

A limit for all nodes can't tell a bad rack from a few bad nodes. The table below shows different values of such a limit on the simulated `slow-recovery` history, where only 3 of 403 bad nodes are really broken:

```bash
repairplan sweep -fleet examples/fleet.yaml -history examples/slow-recovery.jsonl \
  -policy examples/policies/twenty-percent.yaml -vary limits.fleet.max=1%,5%,10%,20%,30%,50%
```

```text
limits.fleet.max  REPAIRS  NOT NEEDED  MOST IN REPAIR  LONGEST WAIT  STILL WAITING  NODE-HOURS LOST  RESULT
1%                10       7           10              52m11s        0              21               FAIL
5%                49       46          49              48m12s        0              60               FAIL
10%               98       95          98              44m4s         0              109              FAIL
20%               200      197         200             34m2s         0              210              FAIL
30%               300      297         300             24m3s         0              310              FAIL
50%               403      400         403             0s            0              412              FAIL

Notes
  Rules not tested, because their check never fails in this history: gpu-memory
```
