// Command repairplan-controller applies a repair policy to a Kubernetes
// cluster. Without -apply it only logs what it would do.
package main

import (
	"context"
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/trukhinyuri/repairplan/internal/controller"
	"github.com/trukhinyuri/repairplan/internal/plan"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("repairplan-controller", flag.ContinueOnError)
	policyFile := fs.String("policy", "", "repair policy (YAML), required")
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig file; the default is the same as for kubectl, or in-cluster")
	namespace := fs.String("namespace", "repairplan", "namespace for the lease and the ConfigMaps")
	apply := fs.Bool("apply", false, "change the cluster; without it, only log")
	listen := fs.String("listen", ":8080", "address for /metrics; empty means none")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *policyFile == "" {
		return errors.New("-policy is required")
	}
	policy, err := plan.LoadPolicy(*policyFile)
	if err != nil {
		return err
	}
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = *kubeconfig
	config, err := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, nil).ClientConfig()
	if err != nil {
		return err
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))

	factory := informers.NewSharedInformerFactory(client, 0)
	nodes := factory.Core().V1().Nodes()
	changed := make(chan struct{}, 1)
	notify := func() {
		select {
		case changed <- struct{}{}:
		default: // a pass is already due
		}
	}
	if _, err := nodes.Informer().AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc: func(any) { notify() }, UpdateFunc: func(any, any) { notify() }, DeleteFunc: func(any) { notify() },
	}); err != nil {
		return err
	}
	log.Info("reading the nodes", "server", config.Host) // the client retries in silence if nobody answers
	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), nodes.Informer().HasSynced) {
		return errors.New("stopped before the node cache was ready")
	}

	registry := prometheus.NewRegistry()
	registry.MustRegister(collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	metrics := controller.NewMetrics(registry)
	// Not earlier: a pod that cannot read the nodes must not count as ready.
	if *listen != "" {
		l, err := net.Listen("tcp", *listen)
		if err != nil {
			return fmt.Errorf("-listen: %w", err)
		}
		defer l.Close()
		mux := http.NewServeMux()
		mux.Handle("GET /metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
		server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go server.Serve(l) //nolint:errcheck // ends when the listener closes
	}

	c := &controller.Controller{
		Client: client, Nodes: nodes.Lister(), Policy: policy,
		Namespace: *namespace, Apply: *apply, Log: log, Metrics: metrics,
	}
	started := func() {
		log.Info("started", "version", version(), "policy", policy.Name, "apply", *apply)
	}
	if !*apply {
		// A dry run must not take the lease away from a working controller.
		started()
		c.Run(ctx, changed)
		return nil
	}

	// Two active controllers could each allow the last free place, so only the
	// leader works. It ends if it loses the lease.
	// The random part makes sure that a restarted process waits too.
	host, err := os.Hostname()
	if err != nil {
		return err
	}
	lead := make(chan context.Context, 1)
	elector, err := leaderelection.NewLeaderElector(leaderelection.LeaderElectionConfig{
		Lock: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Name: "repairplan", Namespace: *namespace},
			Client:     client.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: host + "-" + rand.Text()},
		},
		// The lease is not released at the end. The next leader waits until it
		// runs out, and by then no request of this one is on its way.
		LeaseDuration: 15 * time.Second, RenewDeadline: 10 * time.Second, RetryPeriod: 2 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) { lead <- ctx },
			OnStoppedLeading: func() {},
		},
	})
	if err != nil {
		return err
	}
	go elector.Run(ctx)
	select {
	case <-ctx.Done():
		return nil
	case leading := <-lead:
		started()
		c.Run(leading, changed)
	}
	if ctx.Err() == nil {
		return errors.New("lost the lease")
	}
	log.Info("stopped")
	return nil
}

func version() string {
	if info, ok := debug.ReadBuildInfo(); ok {
		return info.Main.Version
	}
	return "unknown"
}
