package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// From nothing to an answer: the output of kubectl, the metrics and a policy.
func TestHistoryThenPlan(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("the server got %q", got)
		}
		start, _ := strconv.Atoi(r.FormValue("start"))
		end, _ := strconv.Atoi(r.FormValue("end"))
		metric := `{"node":"n1"}`
		if strings.HasPrefix(r.FormValue("query"), "max") { // bad for 20 minutes
			metric, start, end = `{"node":"n1","condition":"Ready","status":"unknown"}`, start+1800, start+2940
		}
		var values []string
		for i := start; i <= end; i += 60 {
			values = append(values, fmt.Sprintf(`[%d,"1"]`, i))
		}
		fmt.Fprintf(w, `{"status":"success","data":{"result":[{"metric":%s,"values":[%s]}]}}`, metric, strings.Join(values, ","))
	}))
	defer server.Close()
	dir := t.TempDir()
	write := func(name, text string) string {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}
	code, out, stderr := exec("history", "-prometheus", server.URL, "-last", "2h", "-token-file", write("token", "secret\n"))
	if code != exitOK || !strings.Contains(stderr, "Ready=Unknown  1         20m") {
		t.Fatalf("exit code %d, stderr:\n%s", code, stderr)
	}
	nodes := write("nodes.json", `{"kind":"List","items":[{"metadata":{"name":"n1"}}]}`)
	_, out, stderr = exec("plan", "-fleet", nodes, "-history", write("history.jsonl", out), "-policy", examples+"policies/no-limits.yaml")
	if !strings.Contains(out, "back after 15m") {
		t.Errorf("the plan does not know the problem:\n%s%s", out, stderr)
	}
}
