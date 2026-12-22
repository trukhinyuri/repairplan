# Four failures, five policies

The histories are simulated: 1,000 GPU nodes, 20 in a rack, 100 on a power feed. A few nodes really break in each of them. In three of them many healthy nodes look broken at the same time.

The policies are in [examples/policies](../examples/policies):

| Policy | Limits |
|---|---|
| `no-limits` | none |
| `twenty-percent` | stops when more than 20% of all nodes look bad |
| `one-at-a-time` | one node in repair |
| `five-nodes` | five nodes that are bad or in repair |
| `per-rack` | two such nodes in a rack, 3% of all nodes, and a breaker |

All five have the same rules: repair a node after 5 minutes without contact, after 5 minutes with GPU memory errors, or after 1 minute with a dead GPU. A policy passes with no more than 5 repairs that weren't needed, no more than 5% of the nodes in repair, and no node held back for more than 4 hours.

To get these tables yourself:

```bash
repairplan compare -fleet examples/fleet.yaml -history examples/slow-recovery.jsonl \
  -policy examples/policies/no-limits.yaml -policy examples/policies/twenty-percent.yaml \
  -policy examples/policies/one-at-a-time.yaml -policy examples/policies/five-nodes.yaml \
  -policy examples/policies/per-rack.yaml
```

## Two racks lose their network for 12 minutes

```text
POLICY          REPAIRS  NOT NEEDED  MOST IN REPAIR  LONGEST WAIT  STILL WAITING  NODE-HOURS LOST  BREAKER  RESULT
no-limits       42       39          42              0s            0              51               -        FAIL
twenty-percent  42       39          42              0s            0              51               -        FAIL
one-at-a-time   3        0           1               7h58m         0              24               -        FAIL
five-nodes      5        2           5               9m18s         0              14               -        PASS
per-rack        3        0           3               18m19s        0              13               ok       PASS

Notes
  Rules not tested, because their check never fails in this history: gpu-memory
```

Three GPUs die during the outage, and those are the only repairs that are needed. Two racks are 4% of the nodes, so a 20% limit never applies.

## Twenty racks lose their network and come back one by one

```text
POLICY          REPAIRS  NOT NEEDED  MOST IN REPAIR  LONGEST WAIT  STILL WAITING  NODE-HOURS LOST  BREAKER  RESULT
no-limits       403      400         403             0s            0              412              -        FAIL
twenty-percent  200      197         200             34m2s         0              210              -        FAIL
one-at-a-time   4        1           1               8h39m         0              28               -        FAIL
five-nodes      5        2           5               52m18s        0              16               -        PASS
per-rack        3        0           3               50m11s        0              14               ok       PASS

Notes
  Rules not tested, because their check never fails in this history: gpu-memory
```

At first 40% of the nodes look bad, so the 20% limit holds and nothing is repaired. Then the racks come back one after another. As soon as no more than 20% look bad, the limit stops blocking, and every node that is still waiting for its network goes to repair at once.

The maintainers of Karpenter describe [the same effect](https://github.com/kubernetes-sigs/karpenter/blob/main/designs/making-node-repair-voluntary.md) for the fixed 20% limit, which was its only limit before v1.15.

## A new health check is wrong

```text
POLICY          REPAIRS  NOT NEEDED  MOST IN REPAIR  LONGEST WAIT  STILL WAITING  NODE-HOURS LOST  BREAKER  RESULT
no-limits       304      300         304             0s            0              1216             -        FAIL
twenty-percent  153      149         153             19m           0              612              -        FAIL
one-at-a-time   4        1           1               13h4m         1              50               -        FAIL
five-nodes      4        0           4               34m           0              17               -        PASS
per-rack        4        0           4               44m           0              18               ok       PASS

Notes
  Rules not tested, because their check never fails in this history: unreachable
```

A new version of a health check reports memory errors that don't exist, and it reaches 10 more nodes every minute. When the first wrong alarm is 5 minutes old, 51 nodes look bad. That's more than `five-nodes` and `per-rack` allow, so they repair nothing until the check is rolled back.

This works only because these limits use `count: unhealthy`. If the 3% limit counted only nodes in repair, 10 healthy nodes would go to repair before the breaker stopped everything. The breaker is there for the case where the limits are wrong.

## GPUs die, and nothing else happens

```text
POLICY          REPAIRS  NOT NEEDED  MOST IN REPAIR  LONGEST WAIT  STILL WAITING  NODE-HOURS LOST  BREAKER  RESULT
no-limits       30       0           3               0s            0              117              -        PASS
twenty-percent  30       0           3               0s            0              117              -        PASS
one-at-a-time   30       0           1               6h5m          0              170              -        FAIL
five-nodes      30       0           3               0s            0              117              -        PASS
per-rack        30       0           3               0s            0              117              ok       PASS

Notes
  Rules not tested, because their check never fails in this history: gpu-memory, unreachable
```

30 GPUs die in a week, and there are no false alarms. A limit can only slow the repairs down here. That's why you should also test every policy on a normal week: `one-at-a-time` looks like the safest choice, and it leaves a broken node in service for 6 hours.

## Is `per-rack` the best policy?

Not by much. It loses about 162 node-hours over all four histories, and `five-nodes`, which has one short limit, loses about 164. The longer policy differs in two places:

- **`healthyFor`**. In both network outages `five-nodes` repairs two healthy nodes. They are the last ones to come back, so they look like single failures. `per-rack` waits until their rack has been healthy for 10 minutes.
- **One rack doesn't stop the others.** A rack with 20 dead nodes uses up all of `max: 5`, and nothing else is repaired until it's back. With `per-rack` the other racks go on, as long as no more than 3% of all nodes are bad.

Start with the simplest policy that passes on your own history.
