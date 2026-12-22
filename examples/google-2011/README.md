# 29 days of a Google cluster

In 2011 Google published a trace of one of its clusters. It records when each of 12,583 machines left the cluster and when it came back. Machines left 8,957 times in 29 days, and 5,895 times the machine was back in less than half an hour.

So how long should you wait before you repair a machine?

```bash
repairplan sweep -fleet examples/google-2011/fleet.yaml -history examples/google-2011/history.jsonl.gz \
  -policy examples/google-2011/policy.yaml -vary rules.gone.for=5m,10m,20m,35m,1h,2h,4h,8h
```

```text
rules.gone.for  REPAIRS  NOT NEEDED  MOST IN REPAIR  NODE-HOURS LOST
5m              6620     5252        190             27022
10m             5509     4128        186             23109
20m             3007     1611        182             13890
35m             2677     1283        182             13285
1h              2576     1200        181             13977
2h              2176     880         81              14981
4h              1426     390         25              15769
8h              1036     174         22              19378

Notes
  The history does not say which nodes were really broken. A repair counts as not needed if the node was back before the repair would have finished. That includes nodes that people repaired at the time, so the real number can be lower, and the best waiting time shorter.
```

This policy says that a repair takes 4 hours. In that case waiting about 35 minutes costs the least, and anything from 20 minutes to an hour is almost as good.

## It depends on the repair

The 4 hours are my assumption. The same command with `-repair` gives another answer for another repair:

| A repair takes | Best wait | Node-hours lost | If you wait 5 minutes |
|---|---|---|---|
| 20 minutes | 1 minute | 2,847 | 3,029 |
| 1 hour | 20 minutes | 5,224 | 7,594 |
| 2 hours | 30 minutes | 8,151 | 14,302 |
| 4 hours | 35 minutes | 13,285 | 27,022 |
| 8 hours | 4 hours | 21,233 | 51,950 |

These are the best of ten waiting times from 1 minute to 8 hours. A quick reboot costs little even if it wasn't needed. If a repair takes 8 hours, it's worth waiting 4 hours first.

## What this can't tell you

- The trace doesn't say why a machine left. Some removals were planned maintenance, and some machines were back because Google had already repaired them. That's why the report says "back before the repair would have finished" and avoids the word "healthy".
- For the same reason the best wait here is an upper limit.
- The trace has no racks, so limits per rack can't be tested on it.

## Source

[Google cluster-usage traces, version 2](https://github.com/google/cluster-data/blob/master/ClusterData2011_2.md) by Google, [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/). I kept only removals and returns from the table `machine_events`, rounded the times to seconds and gave the machines short names. [tools/google2011](../../tools/google2011) creates these files from the original.
