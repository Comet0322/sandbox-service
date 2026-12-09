//go:build e2e

// End-to-end tests against the kind deployment (deploy/dev/up.sh), through
// port-forwards that run.sh opens: the lifecycle API, the gateway, real pods.
package e2e

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Comet0322/sandbox-service/internal/execd"
)

var (
	apiURL = env("E2E_API", "http://127.0.0.1:18090")
	keyA   = os.Getenv("E2E_KEY")
	keyB   = os.Getenv("E2E_KEY_OTHER")
)

func env(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

type client struct {
	t   *testing.T
	key string
}

type sandbox struct {
	ID     string `json:"id"`
	Status struct {
		State   string `json:"state"`
		Reason  string `json:"reason"`
		Message string `json:"message"`
	} `json:"status"`
	Extensions map[string]string `json:"extensions"`
	Metadata   map[string]string `json:"metadata"`
	ExpiresAt  string            `json:"expiresAt"`
}

func (c *client) do(method, path string, body any, hdr ...string) (int, []byte) {
	c.t.Helper()
	var r io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		r = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, apiURL+"/v1"+path, r)
	req.Header.Set("OPEN-SANDBOX-API-KEY", c.key)
	req.Header.Set("Content-Type", "application/json")
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	// The port-forward reconnects after a replica is killed: retry
	// connection errors for a while (the API calls are idempotent).
	var resp *http.Response
	var err error
	for i := 0; i < 60; i++ {
		if r != nil {
			b, _ := json.Marshal(body)
			req.Body = io.NopCloser(bytes.NewReader(b))
		}
		resp, err = http.DefaultClient.Do(req)
		if err == nil {
			break
		}
		time.Sleep(time.Second)
	}
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

func (c *client) create(body map[string]any, hdr ...string) *sandbox {
	c.t.Helper()
	code, out := c.do("POST", "/sandboxes", body, hdr...)
	if code != http.StatusAccepted {
		c.t.Fatalf("create: %d %s", code, out)
	}
	var sb sandbox
	_ = json.Unmarshal(out, &sb)
	c.t.Cleanup(func() { c.do("DELETE", "/sandboxes/"+sb.ID, nil) })
	return &sb
}

func (c *client) get(id string) (*sandbox, int) {
	c.t.Helper()
	code, out := c.do("GET", "/sandboxes/"+id, nil)
	var sb sandbox
	_ = json.Unmarshal(out, &sb)
	return &sb, code
}

func (c *client) wait(id, state string, within time.Duration) *sandbox {
	c.t.Helper()
	deadline := time.Now().Add(within)
	var sb *sandbox
	for time.Now().Before(deadline) {
		sb, _ = c.get(id)
		if sb.Status.State == state {
			return sb
		}
		if (sb.Status.State == "Failed" && state != "Failed") || (state == "Running" && sb.Status.Reason == "RESTORE_FAILED") {
			c.t.Fatalf("sandbox %s failed: %s %s", id, sb.Status.Reason, sb.Status.Message)
		}
		time.Sleep(500 * time.Millisecond)
	}
	c.t.Fatalf("sandbox %s is %s (%s) after %s, want %s", id, sb.Status.State, sb.Status.Message, within, state)
	return nil
}

type endpoint struct {
	Endpoint string            `json:"endpoint"`
	Headers  map[string]string `json:"headers"`
}

func (c *client) endpoint(id string, port int) endpoint {
	c.t.Helper()
	code, out := c.do("GET", fmt.Sprintf("/sandboxes/%s/endpoints/%d", id, port), nil)
	if code != http.StatusOK {
		c.t.Fatalf("endpoint: %d %s", code, out)
	}
	var ep endpoint
	_ = json.Unmarshal(out, &ep)
	return ep
}

// run runs a command through the gateway and returns its stdout.
func (c *client) run(id, command string) string {
	c.t.Helper()
	out, code, err := c.tryRun(id, command)
	if err != nil || code != 0 {
		c.t.Fatalf("command %q: exit %d, %v: %s", command, code, err, out)
	}
	return out
}

func (c *client) tryRun(id, command string) (string, int, error) {
	ep := c.endpoint(id, 44772)
	body, _ := json.Marshal(map[string]any{"command": command, "timeout": 60000})
	req, _ := http.NewRequest("POST", "http://"+ep.Endpoint+"/command", bytes.NewReader(body))
	for k, v := range ep.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 150 * time.Second}).Do(req)
	if err != nil {
		return "", -1, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		return string(b), -1, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	r, err := execd.ParseEvents(resp.Body)
	if err != nil {
		return "", -1, err
	}
	return r.Stdout + r.Stderr, r.ExitCode, nil
}

func kubectl(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("kubectl", args...).CombinedOutput()
	if err != nil {
		t.Logf("kubectl %s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

// adminPod reads the pod of a sandbox from the admin inventory.
func adminPod(t *testing.T, id string) string {
	t.Helper()
	raw := kubectl(t, "get", "--raw", "/api/v1/namespaces/sandbox-system/services/sandbox-service:admin/proxy/v1/admin/inventory")
	var inv struct {
		Pods []struct {
			Name, SandboxID, Phase string
		} `json:"pods"`
	}
	_ = json.Unmarshal([]byte(raw), &inv)
	for _, p := range inv.Pods {
		if p.SandboxID == id && p.Phase != "deleting" {
			return p.Name
		}
	}
	return ""
}

func newClients(t *testing.T) (*client, *client) {
	if keyA == "" || keyB == "" {
		t.Skip("E2E_KEY and E2E_KEY_OTHER are not set (run test/e2e/run.sh)")
	}
	return &client{t: t, key: keyA}, &client{t: t, key: keyB}
}

func TestCreateFromWarmPool(t *testing.T) {
	a, _ := newClients(t)
	start := time.Now()
	sb := a.create(map[string]any{"metadata": map[string]string{"test": "warm"}})
	got := a.wait(sb.ID, "Running", 60*time.Second)
	t.Logf("PASS-INFO: Running %s after create", time.Since(start).Round(time.Millisecond))
	ns := got.Extensions["namespace"]
	if ns == "sbx-c" || ns == "" {
		t.Fatalf("placed in %v; sbx-c has no RBAC and must be skipped", ns)
	}
	if got.Extensions["credential"] == "" {
		t.Fatal("no credential for a runtime that declares one")
	}
	if got.Metadata["test"] != "warm" {
		t.Fatalf("metadata %v", got.Metadata)
	}
}

func TestGatewayAndIsolation(t *testing.T) {
	a, b := newClients(t)
	sb := a.create(nil)
	a.wait(sb.ID, "Running", 60*time.Second)
	if out := a.run(sb.ID, "id -u; echo hi > /home/work/www/index.html"); !strings.Contains(out, "1001") {
		t.Fatalf("command ran as %q", out)
	}
	ep := a.endpoint(sb.ID, 8000)
	req, _ := http.NewRequest("GET", "http://"+ep.Endpoint+"/index.html", nil)
	for k, v := range ep.Headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.TrimSpace(string(body)) != "hi" {
		t.Fatalf("port 8000 served %q", body)
	}
	if _, code := b.get(sb.ID); code != http.StatusNotFound {
		t.Fatalf("another client read the sandbox: %d", code)
	}
	if code, _ := b.do("GET", "/sandboxes/"+sb.ID+"/endpoints/44772", nil); code != http.StatusNotFound {
		t.Fatalf("another client got an endpoint: %d", code)
	}
	for name, hdr := range map[string]map[string]string{
		"no token":            {},
		"tampered token":      {"Sandbox-Route-Token": ep.Headers["Sandbox-Route-Token"] + "x"},
		"8000 token on 44772": ep.Headers,
	} {
		req, _ := http.NewRequest("GET", "http://"+strings.Replace(ep.Endpoint, "/port/8000", "/port/44772", 1)+"/ping", nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("%s: HTTP %d, want 401", name, resp.StatusCode)
		}
	}
	if code, _ := a.do("GET", "/sandboxes/"+sb.ID+"/endpoints/44773", nil); code != http.StatusNotFound {
		t.Fatalf("the service's own execd port is exposed: %d", code)
	}
}

func TestCreateValidation(t *testing.T) {
	a, _ := newClients(t)
	cases := map[string]struct {
		body map[string]any
		code int
	}{
		"other image":      {map[string]any{"image": map[string]string{"uri": "evil:latest"}}, 403},
		"volumes":          {map[string]any{"volumes": []any{map[string]any{"name": "v"}}}, 400},
		"network policy":   {map[string]any{"networkPolicy": map[string]any{"defaultAction": "allow"}}, 400},
		"other entrypoint": {map[string]any{"entrypoint": []string{"sleep", "1"}}, 400},
		"secure access":    {map[string]any{"secureAccess": true}, 400},
		"too long":         {map[string]any{"timeout": 999999999}, 400},
		"other runtime":    {map[string]any{"extensions": map[string]any{"runtime": "oma"}}, 403},
		"short idle":       {map[string]any{"lifecycle": map[string]any{"idlePolicy": map[string]any{"idleTimeoutSeconds": 5}}}, 400},
		"sdk defaults ok":  {map[string]any{"image": map[string]string{"uri": "busybox:1.37.0"}, "entrypoint": []string{"tail", "-f", "/dev/null"}, "resourceLimits": map[string]string{"cpu": "1", "memory": "2Gi"}, "secureAccess": false, "env": map[string]string{}}, 202},
	}
	for name, c := range cases {
		code, out := a.do("POST", "/sandboxes", c.body)
		if code != c.code {
			t.Errorf("%s: HTTP %d, want %d: %s", name, code, c.code, out)
		}
		if code == 202 {
			var sb sandbox
			_ = json.Unmarshal(out, &sb)
			a.do("DELETE", "/sandboxes/"+sb.ID, nil)
		}
	}
	if code, _ := (&client{t: t, key: "wrong-key-wrong-key"}).do("GET", "/sandboxes", nil); code != http.StatusUnauthorized {
		t.Errorf("a wrong key got %d", code)
	}
}

func TestIdempotency(t *testing.T) {
	a, _ := newClients(t)
	key := fmt.Sprintf("idem-%d", time.Now().UnixNano())
	s1 := a.create(nil, "Idempotency-Key", key)
	s2 := a.create(nil, "Idempotency-Key", key)
	if s1.ID != s2.ID {
		t.Fatalf("two sandboxes for one idempotency key: %s %s", s1.ID, s2.ID)
	}
}

const workload = `set -e
cd /home/work
mkdir -p proj/.git/refs proj/src cache tmp
echo "unpushed" > proj/src/main.go
chmod 600 proj/src/main.go
ln -sf src/main.go proj/link
echo junk > cache/blob
echo junk > tmp/blob
echo ok`

const check = `cd /home/work
cat proj/src/main.go; stat -c %a proj/src/main.go; readlink proj/link
[ -e cache/blob ] && echo cache-present || echo cache-absent
[ -e tmp/blob ] && echo tmp-present || echo tmp-absent
echo "FOO=$FOO"`

func TestSnapshotPauseResume(t *testing.T) {
	t.Run("presigned", func(t *testing.T) { testSnapshotPauseResume(t, "generic") })
	t.Run("execd", func(t *testing.T) { testSnapshotPauseResume(t, "snapshot-execd") })
}

func testSnapshotPauseResume(t *testing.T, runtime string) {
	a, _ := newClients(t)
	sb := a.create(map[string]any{
		"env": map[string]string{"FOO": "bar"}, "extensions": map[string]string{"runtime": runtime},
	})
	run := a.wait(sb.ID, "Running", 60*time.Second)
	a.run(sb.ID, workload)
	cred1 := run.Extensions["credential"]
	pod1 := adminPod(t, sb.ID)
	if runtime == "snapshot-execd" {
		t.Log("checking direct object store reachability from the sandbox")
		minioService := kubectl(t, "-n", "sandbox-system", "get", "svc", "minio", "-o", "jsonpath={.spec.clusterIP}")
		minioPod := kubectl(t, "-n", "sandbox-system", "get", "pods", "-l", "app.kubernetes.io/name=minio", "-o", "jsonpath={.items[0].status.podIP}")
		for _, address := range []string{minioService, minioPod} {
			if net.ParseIP(address) == nil {
				t.Fatalf("invalid MinIO address: %q", address)
			}
			a.run(sb.ID, fmt.Sprintf(`unset http_proxy HTTP_PROXY https_proxy HTTPS_PROXY ALL_PROXY all_proxy
if wget -T 3 -qO- http://%s:9000/minio/health/live; then echo "reached object store"; exit 1; fi`, address))
		}
		a.run(sb.ID, "printf restored-before-start > /home/work/at-start")
	}

	// A client snapshot, then a pause.
	code, out := a.do("POST", "/sandboxes/"+sb.ID+"/snapshots", map[string]string{"name": "s1"})
	if code != http.StatusAccepted {
		t.Fatalf("snapshot: %d %s", code, out)
	}
	var snap struct {
		ID     string                 `json:"id"`
		Status struct{ State string } `json:"status"`
	}
	_ = json.Unmarshal(out, &snap)
	deadline := time.Now().Add(2 * time.Minute)
	for snap.Status.State != "Ready" && time.Now().Before(deadline) {
		time.Sleep(time.Second)
		_, out = a.do("GET", "/snapshots/"+snap.ID, nil)
		_ = json.Unmarshal(out, &snap)
		if snap.Status.State == "Failed" {
			t.Fatalf("snapshot failed: %s", out)
		}
	}
	if snap.Status.State != "Ready" {
		t.Fatalf("snapshot %s", out)
	}

	start := time.Now()
	if code, out := a.do("POST", "/sandboxes/"+sb.ID+"/pause", nil); code != http.StatusAccepted {
		t.Fatalf("pause: %d %s", code, out)
	}
	a.wait(sb.ID, "Paused", 2*time.Minute)
	t.Logf("PASS-INFO: paused in %s", time.Since(start).Round(time.Millisecond))
	if p := adminPod(t, sb.ID); p != "" {
		t.Fatalf("a paused sandbox still has pod %s", p)
	}

	start = time.Now()
	if code, out := a.do("POST", "/sandboxes/"+sb.ID+"/resume", nil); code != http.StatusAccepted {
		t.Fatalf("resume: %d %s", code, out)
	}
	res := a.wait(sb.ID, "Running", 3*time.Minute)
	t.Logf("PASS-INFO: resumed (cold, new pod) in %s", time.Since(start).Round(time.Millisecond))
	if pod2 := adminPod(t, sb.ID); pod2 == pod1 || pod2 == "" {
		t.Fatalf("resume reused pod %s", pod1)
	}
	if gen, _ := strconv.Atoi(res.Extensions["generation"]); gen != 2 || (cred1 != "" && res.Extensions["credential"] == cred1) {
		t.Fatalf("resume kept generation or credential: %v", res.Extensions)
	}
	if runtime == "snapshot-execd" {
		if proof := strings.TrimSpace(a.run(sb.ID, "cat /home/work/started-with")); proof != "restored-before-start" {
			t.Fatalf("workload started before restore: %q", proof)
		}
		spec := kubectl(t, "-n", "sbx-snapshot", "get", "pod", adminPod(t, sb.ID), "-o", "json")
		if spec == "" || strings.Contains(spec, "SNAPSHOT_URL") || strings.Contains(spec, "X-Amz-") {
			t.Fatal("restore pod spec missing or contains an object store URL")
		}
	}
	out2 := a.run(sb.ID, check)
	for _, want := range []string{"unpushed", "600", "src/main.go", "cache-absent", "tmp-absent", "FOO=bar"} {
		if !strings.Contains(out2, want) {
			t.Fatalf("after resume, missing %q in:\n%s", want, out2)
		}
	}

	// A new sandbox from the client snapshot, after the first is deleted.
	a.do("DELETE", "/sandboxes/"+sb.ID, nil)
	sb2 := a.create(map[string]any{
		"snapshotId": snap.ID, "extensions": map[string]string{"runtime": runtime},
	})
	a.wait(sb2.ID, "Running", 3*time.Minute)
	if out := a.run(sb2.ID, check); !strings.Contains(out, "unpushed") || !strings.Contains(out, "FOO=\n") && !strings.HasSuffix(strings.TrimSpace(out), "FOO=") {
		t.Fatalf("restored from snapshot:\n%s", out)
	}
	if code, _ := a.do("DELETE", "/snapshots/"+snap.ID, nil); code != http.StatusNoContent {
		t.Fatalf("delete snapshot: %d", code)
	}
	if code, _ := a.do("GET", "/snapshots/"+snap.ID, nil); code != http.StatusNotFound {
		t.Fatalf("a deleted snapshot still reads: %d", code)
	}
}

func TestIdlePauseAndWake(t *testing.T) {
	a, _ := newClients(t)
	sb := a.create(map[string]any{"lifecycle": map[string]any{"idlePolicy": map[string]any{"idleTimeoutSeconds": 60, "wakeOnAccess": true}}})
	a.wait(sb.ID, "Running", 60*time.Second)
	a.run(sb.ID, "echo kept > /home/work/kept")
	a.wait(sb.ID, "Paused", 4*time.Minute)
	t.Log("PASS-INFO: paused after its idle timeout")
	start := time.Now()
	out := a.run(sb.ID, "cat /home/work/kept")
	if !strings.Contains(out, "kept") {
		t.Fatalf("after wake: %q", out)
	}
	t.Logf("PASS-INFO: a request woke it and was served in %s", time.Since(start).Round(time.Millisecond))
	if s, _ := a.get(sb.ID); s.Status.State != "Running" {
		t.Fatalf("after wake: %s", s.Status.State)
	}
}

func TestExpiryAndRenew(t *testing.T) {
	a, _ := newClients(t)
	sb := a.create(map[string]any{"timeout": 60})
	a.wait(sb.ID, "Running", 60*time.Second)
	sb2 := a.create(map[string]any{"timeout": 60})
	a.wait(sb2.ID, "Running", 60*time.Second)
	at := time.Now().Add(10 * time.Minute).UTC().Format(time.RFC3339)
	if code, out := a.do("POST", "/sandboxes/"+sb2.ID+"/renew-expiration", map[string]string{"expiresAt": at}); code != 200 {
		t.Fatalf("renew: %d %s", code, out)
	}
	deadline := time.Now().Add(3 * time.Minute)
	for time.Now().Before(deadline) {
		if _, code := a.get(sb.ID); code == http.StatusNotFound {
			if s, code := a.get(sb2.ID); code != 200 || s.Status.State != "Running" {
				t.Fatalf("the renewed sandbox: %d %s", code, s.Status.State)
			}
			return
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatal("the sandbox did not expire")
}

func TestPodLost(t *testing.T) {
	a, _ := newClients(t)
	sb := a.create(nil)
	run := a.wait(sb.ID, "Running", 60*time.Second)
	ns := run.Extensions["namespace"]
	pod := adminPod(t, sb.ID)
	kubectl(t, "-n", ns, "delete", "pod", pod, "--wait=false")
	got := a.wait(sb.ID, "Failed", 60*time.Second)
	if got.Status.Reason != "POD_LOST" {
		t.Fatalf("reason %s", got.Status.Reason)
	}
}

func TestSoftCapSpill(t *testing.T) {
	a, _ := newClients(t)
	var ids []string
	for i := 0; i < 6; i++ {
		sb := a.create(nil)
		ids = append(ids, sb.ID)
	}
	seen := map[string]int{}
	for _, id := range ids {
		s := a.wait(id, "Running", 3*time.Minute)
		seen[s.Extensions["namespace"]]++
	}
	if seen["sbx-b"] == 0 || seen["sbx-c"] != 0 {
		t.Fatalf("placement %v: sbx-a has a soft cap of 4, sbx-c no RBAC", seen)
	}
	t.Logf("PASS-INFO: placement %v", seen)
}

func TestColdRuntime(t *testing.T) {
	a, _ := newClients(t)
	start := time.Now()
	sb := a.create(map[string]any{"extensions": map[string]any{"runtime": "generic-cold"}})
	a.wait(sb.ID, "Running", 3*time.Minute)
	t.Logf("PASS-INFO: Running %s after create with no warm pod", time.Since(start).Round(time.Millisecond))
}

func TestReplicaKilledDuringPause(t *testing.T) {
	t.Run("presigned", func(t *testing.T) { testReplicaKilledDuringPause(t, "generic") })
	t.Run("execd", func(t *testing.T) { testReplicaKilledDuringPause(t, "snapshot-execd") })
}

func testReplicaKilledDuringPause(t *testing.T, runtime string) {
	a, _ := newClients(t)
	sb := a.create(map[string]any{"extensions": map[string]string{"runtime": runtime}})
	a.wait(sb.ID, "Running", 60*time.Second)
	a.run(sb.ID, "echo survived > /home/work/ha")
	a.do("POST", "/sandboxes/"+sb.ID+"/pause", nil)
	// Kill every control replica at once: the lease of the pause outlives
	// them, and the new replicas finish it.
	kubectl(t, "-n", "sandbox-system", "delete", "pod", "-l", "app.kubernetes.io/component=control", "--wait=false")
	a.wait(sb.ID, "Paused", 5*time.Minute)
	a.do("POST", "/sandboxes/"+sb.ID+"/resume", nil)
	a.wait(sb.ID, "Running", 3*time.Minute)
	if out := a.run(sb.ID, "cat /home/work/ha"); !strings.Contains(out, "survived") {
		t.Fatalf("after failover: %q", out)
	}
}

// TestDeleteDuringOperations: a delete sent while a create or a pause is in
// flight wins; the sandbox and its pod go.
func TestDeleteDuringOperations(t *testing.T) {
	a, _ := newClients(t)
	gone := func(id string) {
		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			if _, code := a.get(id); code == http.StatusNotFound && adminPod(t, id) == "" {
				return
			}
			time.Sleep(time.Second)
		}
		s, code := a.get(id)
		t.Fatalf("sandbox %s still %d %s, pod %q", id, code, s.Status.State, adminPod(t, id))
	}
	sb := a.create(nil)
	a.do("DELETE", "/sandboxes/"+sb.ID, nil)
	gone(sb.ID)
	sb = a.create(nil)
	a.wait(sb.ID, "Running", 60*time.Second)
	a.run(sb.ID, "head -c 20000000 /dev/urandom > /home/work/big")
	a.do("POST", "/sandboxes/"+sb.ID+"/pause", nil)
	a.do("DELETE", "/sandboxes/"+sb.ID, nil)
	gone(sb.ID)
}

// podIP reads a pod's address in ns.
func podIP(t *testing.T, ns, pod string) string {
	t.Helper()
	return kubectl(t, "-n", ns, "get", "pod", pod, "-o", "jsonpath={.status.podIP}")
}

type resolved struct {
	SandboxID      string            `json:"sandboxId"`
	Client         string            `json:"client"`
	Runtime        string            `json:"runtime"`
	ServiceAccount string            `json:"serviceAccount"`
	Namespace      string            `json:"namespace"`
	Pod            string            `json:"pod"`
	Metadata       map[string]string `json:"metadata"`
	Generation     int               `json:"generation"`
	State          string            `json:"state"`
}

func (c *client) resolve(ns, ip string) (*resolved, int) {
	c.t.Helper()
	code, out := c.do("GET", "/resolve?namespace="+ns+"&ip="+ip, nil)
	var r resolved
	_ = json.Unmarshal(out, &r)
	return &r, code
}

// TestResolve: a gateway that knows only a caller's namespace and address
// finds the sandbox; nothing that is not a Running sandbox's live pod does.
func TestResolve(t *testing.T) {
	a, _ := newClients(t)
	keyR, keyOMA := os.Getenv("E2E_KEY_RESOLVER"), os.Getenv("E2E_KEY_OMA")
	if keyR == "" || keyOMA == "" {
		t.Skip("E2E_KEY_RESOLVER and E2E_KEY_OMA are not set (run test/e2e/run.sh)")
	}
	r := &client{t: t, key: keyR}
	oma := &client{t: t, key: keyOMA}

	// The keys do not cross over.
	if code, _ := r.do("GET", "/sandboxes", nil); code != http.StatusForbidden {
		t.Fatalf("resolver listed sandboxes: %d", code)
	}
	if code, _ := a.do("GET", "/resolve?namespace=sbx-a&ip=10.0.0.1", nil); code != http.StatusForbidden {
		t.Fatalf("a runtime client resolved: %d", code)
	}
	for _, q := range []string{"", "?namespace=sbx-a", "?namespace=sbx-a&ip=nope", "?namespace=Bad_NS&ip=10.0.0.1"} {
		if code, _ := r.do("GET", "/resolve"+q, nil); code != http.StatusBadRequest {
			t.Fatalf("resolve%s: %d", q, code)
		}
	}

	sb := a.create(map[string]any{"metadata": map[string]string{"oma-session-id": "sess-resolve"}})
	run := a.wait(sb.ID, "Running", 60*time.Second)
	ns := run.Extensions["namespace"]
	pod1 := adminPod(t, sb.ID)
	ip1 := podIP(t, ns, pod1)
	got, code := r.resolve(ns, ip1)
	if code != http.StatusOK || got.SandboxID != sb.ID || got.Client != "e2e" || got.Runtime != "generic" || got.Pod != pod1 ||
		got.Metadata["oma-session-id"] != "sess-resolve" || got.State != "Running" || got.ServiceAccount != "default" {
		t.Fatalf("resolve: %d %+v", code, got)
	}
	if _, code := r.resolve(ns, "10.255.255.254"); code != http.StatusNotFound {
		t.Fatalf("unknown address: %d", code)
	}
	if other := map[string]string{"sbx-a": "sbx-b", "sbx-b": "sbx-a"}[ns]; other != "" {
		if _, code := r.resolve(other, ip1); code != http.StatusNotFound {
			t.Fatalf("address in another namespace: %d", code)
		}
	}

	// A warm pod belongs to no sandbox.
	warm := kubectl(t, "-n", ns, "get", "pods", "-l", "sandbox-service/runtime=generic", "-o",
		`jsonpath={range .items[*]}{.metadata.name}{" "}{.status.podIP}{"\n"}{end}`)
	for _, line := range strings.Split(warm, "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[0] != pod1 && adminSandbox(t, f[0]) == "" {
			if _, code := r.resolve(ns, f[1]); code != http.StatusNotFound {
				t.Fatalf("warm pod %s resolved: %d", f[0], code)
			}
			break
		}
	}

	// Paused: no pod, nothing resolves. Resumed: the new pod does, same id.
	if code, out := a.do("POST", "/sandboxes/"+sb.ID+"/pause", nil); code != http.StatusAccepted {
		t.Fatalf("pause: %d %s", code, out)
	}
	a.wait(sb.ID, "Paused", 2*time.Minute)
	if _, code := r.resolve(ns, ip1); code != http.StatusNotFound {
		t.Fatalf("paused sandbox resolved: %d", code)
	}
	if code, out := a.do("POST", "/sandboxes/"+sb.ID+"/resume", nil); code != http.StatusAccepted {
		t.Fatalf("resume: %d %s", code, out)
	}
	res := a.wait(sb.ID, "Running", 3*time.Minute)
	ns2 := res.Extensions["namespace"]
	pod2 := adminPod(t, sb.ID)
	got2, code := r.resolve(ns2, podIP(t, ns2, pod2))
	if code != http.StatusOK || got2.SandboxID != sb.ID || got2.Generation <= got.Generation || got2.Metadata["oma-session-id"] != "sess-resolve" {
		t.Fatalf("resolve after resume: %d %+v (before %+v)", code, got2, got)
	}
	a.do("DELETE", "/sandboxes/"+sb.ID, nil)

	// OMA's pods run under their own service account, and say so.
	osb := oma.create(map[string]any{"image": map[string]string{"uri": omaImage(t)}, "entrypoint": []string{"tail", "-f", "/dev/null"}})
	orun := oma.wait(osb.ID, "Running", 3*time.Minute)
	ons := orun.Extensions["namespace"]
	opod := adminPod(t, osb.ID)
	if sa := kubectl(t, "-n", ons, "get", "pod", opod, "-o", "jsonpath={.spec.serviceAccountName}"); sa != "oma-sandbox" {
		t.Fatalf("oma pod service account %q", sa)
	}
	// OMA places Session file resources as the pod's non-root user: the
	// default upload root and the Multica bridge's /data/attachments.
	if out := kubectl(t, "-n", ons, "exec", opod, "-c", "workspace", "--", "sh", "-c",
		"mkdir -p /data/attachments /mnt/session/uploads/f && touch /data/attachments/a /mnt/session/uploads/f/b && echo ok"); strings.TrimSpace(out) != "ok" {
		t.Fatalf("oma pod cannot place file resources: %q", out)
	}
	// Egress is per runtime: an oma pod cannot reach the model gateway's
	// stand-in, a multica pod in the same namespace can (up.sh's
	// RUNTIME_EGRESS).
	const llm = "http://llm.sandbox-dev-llm.svc:8080/"
	if out := kubectl(t, "-n", ons, "exec", opod, "-c", "workspace", "--", "node", "-e",
		`fetch("`+llm+`",{signal:AbortSignal.timeout(5000)}).then(r=>r.text()).then(b=>console.log("reached "+b.trim()),e=>console.log("blocked "+(e.cause?.code??e.name)))`); !strings.HasPrefix(out, "blocked") {
		t.Fatalf("oma pod reached the model gateway stand-in: %q", out)
	}
	// A multica pod in the same namespace when there is one; else in another
	// sandbox namespace, whose bundle up.sh renders the same way.
	mns, mpod := ons, strings.Fields(kubectl(t, "-n", ons, "get", "pods", "-l", "sandbox-service/runtime=multica", "-o", "jsonpath={.items[*].metadata.name}"))
	if len(mpod) == 0 {
		mns = map[string]string{"sbx-a": "sbx-b", "sbx-b": "sbx-a"}[ons]
		mpod = strings.Fields(kubectl(t, "-n", mns, "get", "pods", "-l", "sandbox-service/runtime=multica", "-o", "jsonpath={.items[*].metadata.name}"))
	}
	if len(mpod) == 0 {
		t.Fatal("no multica pod to check the allowed side with")
	}
	if out := kubectl(t, "-n", mns, "exec", mpod[0], "-c", "daemon", "--", "curl", "-sS", "--max-time", "5", llm); out != "llm-ok" {
		t.Fatalf("multica pod %s/%s could not reach the model gateway stand-in: %q", mns, mpod[0], out)
	}
	ogot, code := r.resolve(ons, podIP(t, ons, opod))
	if code != http.StatusOK || ogot.SandboxID != osb.ID || ogot.Client != "oma" || ogot.ServiceAccount != "oma-sandbox" {
		t.Fatalf("resolve oma: %d %+v", code, ogot)
	}
	oma.do("DELETE", "/sandboxes/"+osb.ID, nil)
}

// adminSandbox reads which sandbox a pod is bound to, from the inventory.
func adminSandbox(t *testing.T, pod string) string {
	t.Helper()
	raw := kubectl(t, "get", "--raw", "/api/v1/namespaces/sandbox-system/services/sandbox-service:admin/proxy/v1/admin/inventory")
	var inv struct {
		Pods []struct{ Name, SandboxID string } `json:"pods"`
	}
	_ = json.Unmarshal([]byte(raw), &inv)
	for _, p := range inv.Pods {
		if p.Name == pod {
			return p.SandboxID
		}
	}
	return "?"
}

// omaImage is the image of the oma runtime's template.
func omaImage(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("../../deploy/dev/oma-pod.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "image:" {
			return f[1]
		}
	}
	t.Fatal("no image in oma-pod.yaml")
	return ""
}

func TestExecdRestoreRejectsBadChecksumAndRetries(t *testing.T) {
	a, _ := newClients(t)
	sb := a.create(map[string]any{"extensions": map[string]string{"runtime": "snapshot-execd"}})
	a.wait(sb.ID, "Running", 60*time.Second)
	a.run(sb.ID, "echo kept > /home/work/at-start")
	if code, body := a.do("POST", "/sandboxes/"+sb.ID+"/pause", nil); code != http.StatusAccepted {
		t.Fatalf("pause: %d %s", code, body)
	}
	a.wait(sb.ID, "Paused", 2*time.Minute)

	// The dev database deliberately reports the wrong checksum for this snapshot.
	if strings.Trim(sb.ID, "sbx0123456789abcdef") != "" {
		t.Fatalf("unexpected sandbox ID %q", sb.ID)
	}
	sql := func(statement string) string {
		t.Helper()
		return kubectl(t, "-n", "sandbox-system", "exec", "postgres-0", "--",
			"psql", "-XAt", "-v", "ON_ERROR_STOP=1", "-U", "sandbox", "-d", "sandbox", "-c", statement)
	}
	where := " WHERE kind = 'pause' AND sandbox_id = '" + sb.ID + "' AND state = 'Ready'"
	checksum := sql("SELECT sha256 FROM snapshots" + where)
	if len(checksum) != 64 || strings.Trim(checksum, "0123456789abcdef") != "" {
		t.Fatalf("unexpected snapshot checksum %q", checksum)
	}
	if got := sql("UPDATE snapshots SET sha256 = repeat('0', 64)" + where); got != "UPDATE 1" {
		t.Fatalf("could not change checksum: %q", got)
	}
	if code, body := a.do("POST", "/sandboxes/"+sb.ID+"/resume", nil); code != http.StatusAccepted {
		t.Fatalf("resume: %d %s", code, body)
	}

	deadline := time.Now().Add(time.Minute)
	for {
		now, _ := a.get(sb.ID)
		if now.Status.State == "Paused" && now.Status.Reason == "RESTORE_FAILED" {
			break
		}
		if now.Status.State == "Running" || time.Now().After(deadline) {
			t.Fatalf("bad snapshot was not rejected: %+v", now.Status)
		}
		time.Sleep(500 * time.Millisecond)
	}
	if got := adminPod(t, sb.ID); got != "" {
		t.Fatalf("failed restore still has bound pod %s", got)
	}
	if got := sql("UPDATE snapshots SET sha256 = '" + checksum + "'" + where); got != "UPDATE 1" {
		t.Fatalf("original snapshot was not kept: %q", got)
	}
	if code, body := a.do("POST", "/sandboxes/"+sb.ID+"/resume", nil); code != http.StatusAccepted {
		t.Fatalf("retry: %d %s", code, body)
	}
	a.wait(sb.ID, "Running", time.Minute)
	if got := strings.TrimSpace(a.run(sb.ID, "cat /home/work/started-with")); got != "kept" {
		t.Fatalf("retried workload did not start with the restored workspace: %q", got)
	}
}

func TestExecdSnapshotLargeArchive(t *testing.T) {
	for i := range 2 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			a, _ := newClients(t)
			sb := a.create(map[string]any{"extensions": map[string]string{"runtime": "snapshot-execd"}})
			a.wait(sb.ID, "Running", time.Minute)
			want := strings.TrimSpace(a.run(sb.ID, `set -e
dd if=/dev/urandom of=/home/work/payload bs=1M count=36 2>/dev/null
sha256sum /home/work/payload`))
			if code, body := a.do("POST", "/sandboxes/"+sb.ID+"/pause", nil); code != http.StatusAccepted {
				t.Fatalf("pause: %d %s", code, body)
			}
			a.wait(sb.ID, "Paused", 2*time.Minute)
			start := time.Now()
			if code, body := a.do("POST", "/sandboxes/"+sb.ID+"/resume", nil); code != http.StatusAccepted {
				t.Fatalf("resume: %d %s", code, body)
			}
			a.wait(sb.ID, "Running", 2*time.Minute)
			elapsed := time.Since(start)
			if got := strings.TrimSpace(a.run(sb.ID, "sha256sum /home/work/payload")); got == "" || got != want {
				t.Fatalf("restored payload checksum = %q, want %q", got, want)
			}
			t.Logf("36 MiB payload restored in %s", elapsed.Round(time.Millisecond))
		})
	}
}
