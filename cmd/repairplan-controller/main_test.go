package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The Kubernetes client says nothing when nobody answers at the address.
func TestItSaysWhichServerItWaitsFor(t *testing.T) {
	const server = "https://127.0.0.1:1"
	dir := t.TempDir()
	kubeconfig, policy := filepath.Join(dir, "kubeconfig"), filepath.Join(dir, "policy.yaml")
	for name, text := range map[string]string{
		kubeconfig: `{current-context: c, contexts: [{name: c, context: {cluster: c}}], clusters: [{name: c, cluster: {server: "` + server + `"}}]}`,
		policy:     "name: p\nrules: [{name: r, check: Bad, repair: 1h}]",
	} {
		if err := os.WriteFile(name, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out, err := os.Create(filepath.Join(dir, "log"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close() // Windows can't delete an open file
	defer func(old *os.File) { os.Stdout = old }(os.Stdout)
	os.Stdout = out

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := run(ctx, []string{"-listen=", "-kubeconfig", kubeconfig, "-policy", policy}); err == nil {
		t.Error("want an error, there is no server")
	}
	log, err := os.ReadFile(out.Name())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(log), server) {
		t.Errorf("the log does not name the server:\n%s", log)
	}
}
