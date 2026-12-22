//go:build lab

package lab

// This test needs a real Kubernetes API server. It checks the same as the test
// of the controller with random histories, but without a fake: 1000 nodes, a
// watch, and only the rights from deploy/controller.yaml.
//
//	hack/lab.sh up
//	go test -tags lab ./internal/lab
//	hack/lab.sh down

import (
	"context"
	"encoding/json"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	authv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corelisters "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/trukhinyuri/repairplan/internal/controller"
	"github.com/trukhinyuri/repairplan/internal/gate"
	"github.com/trukhinyuri/repairplan/internal/plan"
	"github.com/trukhinyuri/repairplan/internal/sim"
)

const (
	root      = "../../"
	namespace = "repairplan"

	// The policy per-rack without its limits, which are too good for the
	// breaker to trip.
	onlyBreaker = "only-breaker"
)

func TestKubernetesDoesWhatTheReplaySays(t *testing.T) {
	for _, history := range []string{"rack-network-blip", "slow-recovery", "bad-check-release", "real-gpu-failures"} {
		for _, policy := range []string{"no-limits", "twenty-percent", "one-at-a-time", "five-nodes", "per-rack", onlyBreaker} {
			t.Run(history+"/"+policy, func(t *testing.T) {
				in := load(t, history, policy)
				res, err := sim.Run(in)
				if err != nil {
					t.Fatal(err)
				}
				var want []string
				for _, r := range res.Removals {
					want = append(want, r.Time.UTC().Format(time.RFC3339)+" "+r.Node)
				}
				slices.Sort(want)
				got, trips := Play(in, newRealCluster(t, in))
				if len(want) == 0 || !slices.Equal(got, want) {
					t.Errorf("Kubernetes removed %d nodes, the replay %d\ngot  %v\nwant %v", len(got), len(want), got, want)
				}
				if !slices.EqualFunc(trips, res.BreakerTrips, time.Time.Equal) {
					t.Errorf("the breaker tripped at %v, in the replay at %v", trips, res.BreakerTrips)
				}
				if policy == onlyBreaker && history == "bad-check-release" && len(trips) == 0 {
					t.Error("the breaker did not trip, so this test does not check it")
				}
				t.Logf("%d removals, %d breaker trips", len(got), len(trips))
			})
		}
	}
}

func load(t *testing.T, history, policy string) *plan.Input {
	data, err := plan.LoadData(root+"examples/fleet.yaml", root+"examples/"+history+".jsonl")
	if err != nil {
		t.Fatal(err)
	}
	file := policy
	if policy == onlyBreaker {
		file = "per-rack"
	}
	p, err := plan.LoadPolicy(root + "examples/policies/" + file + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	if policy == onlyBreaker {
		p.Limits = nil
	}
	in, err := data.With(p)
	if err != nil {
		t.Fatal(err)
	}
	return in
}

// realCluster is a World with a real API server.
type realCluster struct {
	t       *testing.T
	policy  *plan.Policy
	admin   kubernetes.Interface
	limited kubernetes.Interface // what the controller may do
	nodes   corelisters.NodeLister
	k       *controller.Controller
	passes  int
}

func newRealCluster(t *testing.T, in *plan.Input) *realCluster {
	config, err := clientcmd.BuildConfigFromFlags("", root+".lab/kubeconfig")
	if err != nil {
		t.Fatalf("no cluster, run hack/lab.sh up: %v", err)
	}
	config.QPS = -1 // no limit
	w := &realCluster{t: t, policy: in.Policy, admin: kubernetes.NewForConfigOrDie(config)}
	token, err := w.admin.CoreV1().ServiceAccounts(namespace).CreateToken(t.Context(), "repairplan", &authv1.TokenRequest{}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	limited := rest.AnonymousClientConfig(config)
	limited.BearerToken = token.Status.Token
	w.limited = kubernetes.NewForConfigOrDie(limited)

	// Start clean, whatever the last run left behind.
	w.delete(controller.BreakerName)
	w.delete(controller.HistoryName)
	old, err := w.admin.CoreV1().Nodes().List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	inParallel(t, slices.Values(old.Items), func(n corev1.Node) error {
		return w.admin.CoreV1().Nodes().Delete(t.Context(), n.Name, metav1.DeleteOptions{})
	})
	inParallel(t, slices.Values(in.Fleet.Nodes), func(n gate.Node) error {
		_, err := w.admin.CoreV1().Nodes().Create(t.Context(), &corev1.Node{
			Name: n.Name, Labels: n.Labels,
		}, metav1.CreateOptions{})
		return err
	})

	factory := informers.NewSharedInformerFactory(w.limited, 0)
	w.nodes = factory.Core().V1().Nodes().Lister()
	factory.Start(t.Context().Done())
	factory.WaitForCacheSync(t.Context().Done())
	return w
}

// Set waits until the cache has these changes. It does not wait for what the
// controller wrote: the controller must know that itself.
func (w *realCluster) Set(changes map[string]*Change) {
	inParallel(w.t, maps.Keys(changes), func(name string) error {
		change := changes[name]
		n, err := w.patch(name, map[string]any{"status": map[string]any{"conditions": change.Conditions}}, "status")
		if err == nil && change.Unschedulable != nil {
			n, err = w.patch(name, map[string]any{"spec": map[string]any{"unschedulable": *change.Unschedulable}})
		}
		if err != nil {
			return err
		}
		return wait.PollUntilContextTimeout(w.t.Context(), time.Millisecond, time.Minute, true, func(context.Context) (bool, error) {
			cached, err := w.nodes.Get(name)
			if err != nil {
				return false, err
			}
			age, err := resourceversion.CompareResourceVersion(cached.ResourceVersion, n.ResourceVersion)
			return age >= 0, err
		})
	})
}

func (w *realCluster) patch(node string, change any, subresources ...string) (*corev1.Node, error) {
	body, err := json.Marshal(change)
	if err != nil {
		return nil, err
	}
	return w.admin.CoreV1().Nodes().Patch(w.t.Context(), node, types.StrategicMergePatchType, body, metav1.PatchOptions{}, subresources...)
}

func (w *realCluster) Reconcile(now time.Time) time.Time {
	if w.passes%50 == 0 { // now and then a new leader takes over
		w.k = &controller.Controller{
			Client: w.limited, Nodes: w.nodes, Policy: w.policy, Namespace: namespace, Apply: true,
			Log: slog.New(slog.DiscardHandler), Metrics: controller.NewMetrics(prometheus.NewRegistry()),
		}
	}
	w.passes++
	var next time.Time
	for range 2 { // the second pass is so soon that the cache is often behind
		var err error
		if next, err = w.k.Reconcile(w.t.Context(), now); err != nil {
			// Nobody else writes to these nodes, so even a conflict is a bug.
			w.t.Fatalf("%s: %v", now.UTC(), err)
		}
	}
	return next
}

func (w *realCluster) Removed(now time.Time) map[string]string {
	out, err := w.admin.CoreV1().Nodes().List(w.t.Context(), metav1.ListOptions{FieldSelector: "spec.unschedulable=true"})
	if err != nil {
		w.t.Fatal(err)
	}
	reasons := map[string]string{}
	for _, n := range out.Items {
		if n.Annotations[controller.RemovedAt] == now.UTC().Format(time.RFC3339) {
			reasons[n.Name] = n.Annotations[controller.Reason]
		}
	}
	return reasons
}

func (w *realCluster) BreakerTripped() bool {
	_, err := w.admin.CoreV1().ConfigMaps(namespace).Get(w.t.Context(), controller.BreakerName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		w.t.Fatal(err)
	}
	return err == nil
}

func (w *realCluster) ResetBreaker() { w.delete(controller.BreakerName) }

func (w *realCluster) delete(configMap string) {
	err := w.admin.CoreV1().ConfigMaps(namespace).Delete(w.t.Context(), configMap, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		w.t.Fatal(err)
	}
}

func inParallel[T any](t *testing.T, items iter.Seq[T], do func(T) error) {
	var wg sync.WaitGroup
	slots := make(chan struct{}, 32)
	for item := range items {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if err := do(item); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
}
