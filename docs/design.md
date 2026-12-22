# Design

## The problem

Repair automation makes one decision again and again: may this node leave service now? It can be wrong in two ways.

- **Too eager.** Healthy nodes go to repair, jobs restart, capacity drops.
- **Too careful.** Broken nodes stay in service and slow down every job they're part of.

A limit trades one for the other. You can't see how much without trying it on real failures, and production is a bad place to try.

`repairplan` puts both mistakes into one number: node-hours lost. That's the time when nodes were in repair, plus the time when they were sick and still in service.

## How it works

```text
fleet    ─┐
history  ─┼─> replay ──> engine ──> gate ──> report
policy   ─┘     ^      who needs    may it
                │      a repair?    go now?
                └────── the node comes back

cluster  ───> controller ──> engine ──> gate ──> cordon
```

| Package | Job |
|---|---|
| `internal/gate` | Counts and limits: may this node go now? Knows no clock, files or Kubernetes. |
| `internal/engine` | Which nodes does a rule want to repair, and in what order? |
| `internal/sim` | The replay. Jumps from event to event. |
| `internal/controller` | The same decisions on a live cluster. |
| `internal/plan` | Reads files and finds mistakes in them. |
| `internal/lab` | Plays a history against the controller and compares it with the replay. |
| `web` | The replay as WebAssembly. |

## Decisions

**One gate for the replay and the controller.** Two implementations would drift apart, and the replay would no longer predict what the controller does. The code around the gate is still different, so tests compare them: 200 random histories against a fake API on every run, and the example histories in fast-forward against a real API server with 1,000 simulated nodes.

**Everything that happens in one second is applied before the gate decides.** When a rack fails, the order of the lines in the file must not matter.

**The node that has waited longest goes first.** It's simple and predictable. It ignores how much work each node is holding up.

**The breaker doesn't reset itself.** Many repairs in a short time usually have one cause, and time alone doesn't fix it.

**A rule names the status that is bad.** `NetworkingReady=True` is good and `DiskPressure=True` is bad. The Kubernetes conventions say that you can't tell from the outside, so the tool doesn't guess.

**A repair that didn't help isn't repeated.** If a problem started before the last repair and is still there, the node is left alone and a person has to look.

**Mistakes in files are errors.** `limitz:` or a limit for a label that no node has would quietly turn a safety limit off. If no rule matches a problem in the history, that's an error too: a replay of nothing would always pass. For the same reason a policy with a limit that never allows a repair fails, and the report names the rules that a history didn't test.

## The controller

**It only cordons.** Whoever repairs the node uncordons it. So the controller needs no permission to delete anything. Your repair process has to look for the annotation and uncordon the node when it's done.

**It remembers in the cluster.** The nodes carry the time of their last repair, and the ConfigMap `repairplan-history` keeps nodes that were deleted. A new leader reads both, so a restart doesn't make a limit looser.

**It doesn't trust its cache after its own write.** The cache is a little behind. A controller that has just cordoned a node may not see that yet and would cordon one node too many. It keeps its own writes until the cache has caught up. If a write fails without a clear answer, or because the node has changed, it reads the nodes from the API server before it decides again.

**It writes only if the node hasn't changed.** Each patch carries the resource version that the decision was based on.

**A new node doesn't count as a recovery.** A node becomes ready a minute or two after it joins. `healthyFor` ignores this first change to ready. Without that, a growing cluster would block its own repairs.

**A breaker trip is saved first.** The breaker is a ConfigMap. The controller can create it but can't delete it.

**Only one controller is active at a time.** Two could each cordon a node when the limit has room for one. They use a lease, and the leader doesn't release it when it stops: the next one waits until it expires. A lease isn't a perfect lock. A process that was frozen could wake up and finish one write.

## What the replay leaves out

- Every repair works and takes as long as the policy says. After the repair the node is healthy, unless `node_broken: false` says that the node was never the problem.
- `repair` is one fixed time. In a real cluster it depends on how long the jobs need to leave the node. Try a long value with `-repair` before you trust a limit per rack.
- The number of nodes doesn't change. Nodes that aren't in the fleet file any more are left out, and with them the failures that ended in a replacement.
- Nodes that fail a few seconds apart are separate events. Set `for` long enough for the whole outage to become visible.
- Restarting a node and replacing it look the same.
- A repair never breaks another node. If bad software moves along with the work, the replay doesn't show it.
- If something was already repairing nodes at the time, the history shows only what remained. A repair that was really needed then looks as if the node came back alone, so the replay argues for waiting longer than you should.

## Speed

29 days of a cluster with 12,583 machines and 17,817 events take less than 0.1 seconds on a laptop, reading the files included. The browser page uses that to replay on every move of a slider. The slowest case is a whole fleet that comes back node by node while a limit holds it: a few seconds for 10,000 nodes.
