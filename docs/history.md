# Get a history from Prometheus

If kube-state-metrics runs in your cluster and Prometheus keeps its metrics, you already have a history:

```bash
kubectl -n monitoring port-forward svc/prometheus 9090 &
repairplan history -prometheus http://localhost:9090 -last 30d > history.jsonl
```

Your namespace and service may have other names. The command only reads. It needs two metrics, `kube_node_status_condition` and `kube_node_spec_unschedulable`.

| Flag | Meaning |
|---|---|
| `-last 30d` | How far to look back. The default is 14 days. Prometheus keeps 15 days unless you changed its retention. |
| `-step 1m` | Time between samples. Use your scrape interval. |
| `-match 'cluster="prod"'` | Picks one cluster if the server has data from several. Without it, nodes with the same name are mixed up. |
| `-header "X-Scope-OrgID: team"` | An extra HTTP header, for example the tenant in Mimir. |
| `-token-file FILE` | A file with a bearer token, or with a complete `Authorization` value such as `Basic dXNlcjpwYXNz`. |

The token only goes to an https address or to your own computer, and the command doesn't follow redirects.

## The report

The history goes to standard output, and a report about it to standard error. This one is from a small test cluster:

```text
Data for 0.2 of the last 3.0 days: 2026-12-21 00:00 to 2026-12-21 06:04 UTC, up to 9 nodes

CHECK              PROBLEMS  HALF ENDED IN  90% ENDED IN  LONGEST  NOT ENDED  LEFT OUT
Cordoned           2         1h             1h            1h       0          0
GpuXid79           2         10m            10m           10m      0          1
KernelReady=False  1         -              -             -        1          0
Ready=False        1         5m             5m            5m       0          0
Ready=Unknown      4         20m            25m           25m      1          0
```

After the table come notes, for example about gaps in the data. The table helps you choose `for`. Here half of the `Ready=Unknown` problems were over in 20 minutes, so a rule that waits 5 minutes would repair nodes that come back.

## What to know before you trust it

- **Times are late** by up to one step plus the scrape interval. Shorter problems can be missing.
- **Old problems are left out.** If a node was already bad when its data began, the real start is unknown. If all of those problems started at the first sample, they would look like one big outage. Cordons are the exception: they stay in and start at the first sample.
- **A gap in the data never ends a problem.** The report says how long the gaps are.
- **GPU errors need a node condition**, for example from node-problem-detector. DCGM metrics aren't read.
- **Past repairs are in the data.** If something rebooted your nodes, the problems look shorter than they would have been.
- **Replaced nodes drop out.** `plan` compares the history with the nodes you have today. If broken nodes are replaced under a new name in your cluster, real failures are undercounted. To keep them, save the output of `kubectl get nodes -o json` once a day and use an old one.
- **You get the whole history or none.** If the server fails partway through, the command stops and writes nothing. It doesn't retry.
