package kubernetes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/qoryai/hive/internal/adapterio"
	"github.com/qoryai/integrations/contracts"
)

// normal is v as decoded JSON.
func normal(t *testing.T, v any) any {
	t.Helper()
	b, ok := v.([]byte)
	if !ok {
		var err error
		if b, err = json.Marshal(v); err != nil {
			t.Fatal(err)
		}
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestManifests pins the pod and the Secret of a run, member for member.
func TestManifests(t *testing.T) {
	s := Settings{Namespace: "example-runs", Image: testImage, ImagePullSecret: "example-pull", RuntimeClass: "example-class", Largest: contracts.MachineSpec{Arch: "arm64"}}
	got := podManifest(s, contracts.MachineSpec{VCPUs: 4, MemoryMiB: 8192, DiskGiB: 40, Arch: "arm64"}, testPool, testDispatchID, "example-mark")
	size := `{"cpu": "4", "memory": "8192Mi", "ephemeral-storage": "40Gi"}`
	program, _ := json.Marshal(wall)
	want := `{
	  "apiVersion": "v1", "kind": "Pod",
	  "metadata": {
	    "name": "dp-0123456789abcdef",
	    "labels": {"qory.dev/pool": "np_0123456789abcdef", "qory.dev/dispatch-id": "dp_0123456789abcdef"},
	    "annotations": {"qory.dev/make": "example-mark"}
	  },
	  "spec": {
	    "runtimeClassName": "example-class", "hostUsers": false,
	    "nodeSelector": {"kubernetes.io/arch": "arm64"},
	    "automountServiceAccountToken": false, "enableServiceLinks": false,
	    "restartPolicy": "Never", "terminationGracePeriodSeconds": 60,
	    "dnsPolicy": "None", "dnsConfig": {"nameservers": ["127.0.0.1"]},
	    "imagePullSecrets": [{"name": "example-pull"}],
	    "initContainers": [{
	      "name": "wall", "image": "` + testImage + `", "command": ["python3", "-I", "-c", ` + string(program) + `],
	      "env": [{"name": "NODE_IP", "valueFrom": {"fieldRef": {"fieldPath": "status.hostIP"}}}],
	      "resources": {"requests": ` + size + `, "limits": ` + size + `},
	      "volumeMounts": [{"name": "start", "mountPath": "/run/qory-machine-start", "readOnly": true}]
	    }],
	    "containers": [{
	      "name": "run", "image": "` + testImage + `",
	      "resources": {"requests": ` + size + `, "limits": ` + size + `},
	      "volumeMounts": [
	        {"name": "start", "mountPath": "/run/qory-machine-start", "readOnly": true},
	        {"name": "docker", "mountPath": "/var/lib/docker"},
	        {"name": "state", "mountPath": "/var/lib/qory-machine"}
	      ]
	    }],
	    "volumes": [
	      {"name": "start", "secret": {"secretName": "dp-0123456789abcdef", "defaultMode": 256}},
	      {"name": "docker", "emptyDir": {}},
	      {"name": "state", "emptyDir": {}}
	    ]
	  }
	}`
	if got, want := normal(t, got), normal(t, []byte(want)); !reflect.DeepEqual(got, want) {
		t.Errorf("pod\n%v\nwant\n%v", got, want)
	}
	s.ImagePullSecret = ""
	if p := podManifest(s, s.Largest, testPool, testDispatchID, "x"); p["spec"].(object)["imagePullSecrets"] != nil {
		t.Error("without image_pull_secret, the pod has one")
	}

	want = `{
	  "apiVersion": "v1", "kind": "Secret", "type": "Opaque",
	  "metadata": {"name": "dp-0123456789abcdef", "ownerReferences": [{"apiVersion": "v1", "kind": "Pod", "name": "dp-0123456789abcdef", "uid": "example-uid"}]},
	  "data": {"start-data": "` + base64.StdEncoding.EncodeToString(testData) + `", "example.yaml": "` + base64.StdEncoding.EncodeToString([]byte(testFile)) + `"}
	}`
	secret := secretManifest(testPod, "example-uid", map[string][]byte{"example.yaml": []byte(testFile)}, testData)
	if got, want := normal(t, secret), normal(t, []byte(want)); !reflect.DeepEqual(got, want) {
		t.Errorf("Secret\n%v\nwant\n%v", got, want)
	}
}

// TestMake pins the requests of a make, in order, and that the Secret's owner is the pod
// as the API created it.
func TestMake(t *testing.T) {
	f := newAPI(t)
	h, stderr := testHandler()
	code, out := serve(t, h, stderr, "make", f.settings(t), makeRequest())
	wantMade(t, code, out)
	if want := []string{"POST " + podsPath, "POST " + secretsPath}; !reflect.DeepEqual(f.requests, want) {
		t.Errorf("requests %q, want %q", f.requests, want)
	}
	owner := f.secrets[testPod]["metadata"].(map[string]any)["ownerReferences"].([]any)[0].(map[string]any)["uid"]
	if uid := f.pods[testPod]["metadata"].(map[string]any)["uid"]; owner != uid {
		t.Errorf("the Secret's owner is %v, want the pod %v", owner, uid)
	}
	if b, _ := json.Marshal(f.pods[testPod]); adapterio.ContainsSecret(string(b), testData) || strings.Contains(string(b), testFile) {
		t.Error("the pod contains the start data or a run file")
	}
}

// TestMakeRepeated pins that a make after one that ended before its Secret creates the
// Secret for the first pod, and that a make after a complete one changes nothing.
func TestMakeRepeated(t *testing.T) {
	f := newAPI(t)
	h, stderr := testHandler()
	path := f.settings(t)
	f.set(t, testPod, testDispatchID, `{"phase": "Pending", "conditions": [{"type": "PodScheduled", "status": "True"}]}`)
	code, out := serve(t, h, stderr, "make", path, makeRequest())
	wantMade(t, code, out)
	first := f.secrets[testPod]
	if first == nil || first["metadata"].(map[string]any)["ownerReferences"].([]any)[0].(map[string]any)["uid"] != "uid-of-"+testPod {
		t.Fatalf("the Secret after the first repeat: %v", first)
	}
	code, out = serve(t, h, stderr, "make", path, makeRequest())
	wantMade(t, code, out)
	if len(f.pods) != 1 || !reflect.DeepEqual(f.secrets[testPod], first) || f.count("DELETE") != 0 {
		t.Errorf("after both: %d pods, Secret %v, %d deletes", len(f.pods), f.secrets[testPod], f.count("DELETE"))
	}
}

// TestMakeTwice pins that two makes of one dispatch at once return one pod with one
// Secret.
func TestMakeTwice(t *testing.T) {
	f := newAPI(t)
	path := f.settings(t)
	var group sync.WaitGroup
	for range 2 {
		h, stderr := testHandler()
		group.Go(func() {
			code, out := serve(t, h, stderr, "make", path, makeRequest())
			if code != 0 || !strings.Contains(out, testPod) {
				t.Errorf("exit status %d, output %s", code, out)
			}
		})
	}
	group.Wait()
	if len(f.pods) != 1 || len(f.secrets) != 1 || f.count("DELETE") != 0 {
		t.Errorf("%d pods, %d Secrets, %d deletes, want 1, 1, 0", len(f.pods), len(f.secrets), f.count("DELETE"))
	}
}

// TestMakeSecretRefused pins that make deletes the pod that it created when the Secret
// fails, keeps a pod of another make, and shows Kubernetes' reason and not its message.
func TestMakeSecretRefused(t *testing.T) {
	for _, tc := range []struct {
		code            int
		reason, message string
		kind, want      string
	}{
		{422, "Invalid", "data " + string(testData) + " " + testFile, contracts.FailureDefect, "Correct kubernetes.json or the namespace's rules: create secrets failed: Invalid"},
		{403, "Forbidden", `secrets is forbidden: User "x" cannot create resource "secrets" in API group ""`, contracts.FailureDefect, "Give Hive's service account the rights that the README lists, in this namespace: create secrets failed: Forbidden"},
		{403, "Forbidden", "exceeded quota: example", contracts.FailureLimit, "Wait until runs end, or raise the quota of the namespace: create secrets failed: Forbidden"},
		{500, "Bad reason: " + testFile, "x", contracts.FailureRetry, "Check the Kubernetes API if this repeats: create secrets failed: HTTP status 500"},
		{409, "Conflict", "the quota changed", contracts.FailureRetry, "Check the Kubernetes API if this repeats: create secrets failed: Conflict"},
	} {
		for _, other := range []bool{false, true} {
			f := newAPI(t)
			h, stderr := testHandler()
			f.hook = on("POST", secretsPath, func(w http.ResponseWriter, _ *http.Request) { status(w, tc.code, tc.reason, tc.message) })
			if other {
				f.set(t, testPod, testDispatchID, `{"phase": "Pending"}`)
			}
			code, out := serve(t, h, stderr, "make", f.settings(t), makeRequest())
			if got := wantFailure(t, code, out, tc.kind, tc.want); got != tc.want {
				t.Errorf("message %q, want %q", got, tc.want)
			}
			if stays := f.pods[testPod] != nil; stays != other {
				t.Errorf("%d, the pod is of another make: %t, and it stays: %t", tc.code, other, stays)
			}
		}
	}
}

// TestMakeNoRoom pins that a pod that no node takes is deleted and fails with the kind
// limit and the scheduler's message, that a pod of another make stays, and that a pod that
// a node takes later is returned.
func TestMakeNoRoom(t *testing.T) {
	const want = "Wait until runs end, lower the pool's Machine limit, or add a node: no node took the pod in 90 seconds: 0/1 nodes are available: 1 Insufficient cpu."
	for _, other := range []bool{false, true} {
		f := newAPI(t)
		f.full = true
		h, stderr := testHandler()
		if other {
			f.set(t, testPod, testDispatchID, `{"phase": "Pending", "conditions": [{"type": "PodScheduled", "status": "False", "message": "0/1 nodes are available: 1 Insufficient cpu."}]}`)
		}
		code, out := serve(t, h, stderr, "make", f.settings(t), makeRequest())
		if got := wantFailure(t, code, out, contracts.FailureLimit, want); got != want {
			t.Errorf("message %q", got)
		}
		if stays := f.pods[testPod] != nil; stays != other {
			t.Errorf("the pod is of another make: %t, and it stays: %t", other, stays)
		}
	}

	f := newAPI(t)
	f.full = true
	h, stderr := testHandler()
	h.room = time.Minute
	reads := 0
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != "GET" {
			return false
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch reads++; reads {
		case 1:
			// A read that fails for a moment does not end the wait.
			status(w, 503, "ServiceUnavailable", "try later")
			return true
		case 3:
			f.pods[testPod]["status"] = map[string]any{"conditions": []any{map[string]any{"type": "PodScheduled", "status": "True"}}}
		}
		return false
	}
	code, out := serve(t, h, stderr, "make", f.settings(t), makeRequest())
	wantMade(t, code, out)
}

// TestMakeLostAnswer pins that make deletes the pod that it created when the answer to
// the create was lost, and tries a failed delete again, but keeps a pod that another make
// created in the meantime.
func TestMakeLostAnswer(t *testing.T) {
	for _, other := range []bool{false, true} {
		f := newAPI(t)
		h, stderr := testHandler()
		deletes := 0
		f.hook = func(w http.ResponseWriter, r *http.Request) bool {
			switch {
			case r.Method == "POST" && r.URL.Path == podsPath:
				if other {
					f.set(t, testPod, testDispatchID, `{"phase": "Pending"}`)
				} else {
					f.serve(nullWriter{}, r)
				}
				panic(http.ErrAbortHandler)
			case r.Method == "DELETE":
				if deletes++; deletes == 1 {
					status(w, 500, "InternalError", "example")
					return true
				}
			}
			return false
		}
		code, out := serve(t, h, stderr, "make", f.settings(t), makeRequest())
		wantFailure(t, code, out, contracts.FailureRetry, "Check that Hive reaches the Kubernetes API at 127.0.0.1:")
		if stays := f.pods[testPod] != nil; stays != other {
			t.Errorf("the pod is of another make: %t, and it stays: %t", other, stays)
		}
	}
}

// nullWriter drops an answer.
type nullWriter struct{}

func (nullWriter) Header() http.Header         { return http.Header{} }
func (nullWriter) Write(b []byte) (int, error) { return len(b), nil }
func (nullWriter) WriteHeader(int)             {}

// TestMakeContextEnds pins that make deletes its pod also when its context ends during the
// wait, and that a delete that keeps failing writes one log line and ends in time.
func TestMakeContextEnds(t *testing.T) {
	f := newAPI(t)
	f.full = true
	h, _ := testHandler()
	h.room = time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	f.hook = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.Method == "GET" {
			cancel()
		}
		return false
	}
	req, data, err := adapterio.DecodeMake([]byte(makeRequest()))
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Make(ctx, f.settings(t), req, data)
	if e := failureOf(t, err); e.Kind != contracts.FailureRetry || len(f.pods) != 0 {
		t.Errorf("error %s: %s, %d pods left", e.Kind, e.Message, len(f.pods))
	}

	f = newAPI(t)
	h, stderr := testHandler()
	h.undoing = 50 * time.Millisecond
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == "DELETE" || r.URL.Path == secretsPath {
			status(w, 500, "InternalError", "example")
			return true
		}
		return false
	}
	code, out := serve(t, h, stderr, "make", f.settings(t), makeRequest())
	wantFailure(t, code, out, contracts.FailureRetry, "Check the Kubernetes API if this repeats: create secrets failed: ")
	if got := strings.Count(stderr.String(), "\n"); got != 1 || !strings.Contains(stderr.String(), "Delete the pod if it stays") {
		t.Errorf("log %q", stderr)
	}
}

// TestMakeTimes pins that the work and the delete of a make, and one request of the
// delete, fit in the 2 minutes of the provisioner, and the other commands in 1 minute.
func TestMakeTimes(t *testing.T) {
	if makeTime+undoTime > 110*time.Second || roomTime > makeTime || undoRequestTime > undoTime/2 || commandTime >= time.Minute {
		t.Error("a command can run longer than the provisioner lets it")
	}
}

// TestMakeRefusesPods pins that make returns retry for a pod that is being deleted, that
// was deleted or replaced during the wait, and a defect with no request for a spec that
// the largest machine does not fit.
func TestMakeRefusesPods(t *testing.T) {
	f := newAPI(t)
	h, stderr := testHandler()
	p := f.set(t, testPod, testDispatchID, `{"phase": "Running"}`)
	p["metadata"].(map[string]any)["deletionTimestamp"] = "2026-01-02T03:05:05Z"
	code, out := serve(t, h, stderr, "make", f.settings(t), makeRequest())
	wantFailure(t, code, out, contracts.FailureRetry, "Find out what deletes run pods if this repeats")
	if f.count("POST "+secretsPath) != 0 {
		t.Error("make created a Secret for a pod that is being deleted")
	}

	for _, replace := range []bool{false, true} {
		f = newAPI(t)
		f.full = true
		f.hook = func(_ http.ResponseWriter, r *http.Request) bool {
			if r.Method == "GET" {
				if replace {
					f.set(t, testPod, testDispatchID, `{"phase": "Pending"}`)
				} else {
					f.mu.Lock()
					delete(f.pods, testPod)
					f.mu.Unlock()
				}
			}
			return false
		}
		code, out = serve(t, h, stderr, "make", f.settings(t), makeRequest())
		wantFailure(t, code, out, contracts.FailureRetry, "Find out what deletes run pods if this repeats")
		if replace && f.pods[testPod] == nil {
			t.Error("make deleted the pod of another make")
		}
	}

	f = newAPI(t)
	for _, change := range [][2]string{{`"vcpus": 4`, `"vcpus": 9`}, {`8192`, `16385`}, {`"disk_gib": 40`, `"disk_gib": 81`}, {`arm64`, `amd64`}, {`false`, `true`}} {
		code, out = serve(t, h, stderr, "make", f.settings(t), strings.Replace(makeRequest(), change[0], change[1], 1))
		wantFailure(t, code, out, contracts.FailureDefect, "Run check again, or report this defect in the provisioner: largest_machine in kubernetes.json does not fit ")
	}
	if len(f.requests) != 0 {
		t.Errorf("requests %q, want none", f.requests)
	}
}

// TestCheck pins the requests of check, all without effect, and its one offer.
func TestCheck(t *testing.T) {
	f := newAPI(t)
	h, stderr := testHandler()
	var secret int64
	f.hook = func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == secretsPath {
			secret = r.ContentLength
		}
		return false
	}
	code, out := serve(t, h, stderr, "check", f.settings(t), checkRequest)
	if want := `{"offers":[{"vcpus":8,"memory_mib":16384,"disk_gib":80,"arch":"arm64","virtualization":false}]}` + "\n"; code != 0 || out != want {
		t.Fatalf("exit status %d, output %s", code, out)
	}
	const none = "/dp-0000000000000000"
	want := []string{
		"POST " + podsPath + "?dryRun=All",
		"POST " + secretsPath + "?dryRun=All",
		"GET " + podsPath + "?labelSelector=qory.dev%2Fpool%3Dnp_0000000000000000",
		"GET " + podsPath + none,
		"GET " + podsPath + none + "/log?container=run",
		"DELETE " + podsPath + none + "?dryRun=All",
	}
	if !reflect.DeepEqual(f.requests, want) {
		t.Errorf("requests\n%s\nwant\n%s", strings.Join(f.requests, "\n"), strings.Join(want, "\n"))
	}
	if len(f.pods)+len(f.secrets) != 0 {
		t.Error("check made a pod or a Secret")
	}
	if least := int64(contracts.MaxStartData * 4 / 3); secret < least {
		t.Errorf("the Secret of check has %d bytes, want at least %d", secret, least)
	}

	// Each missing right fails check, with the right in the message.
	for i, right := range []string{"create pods", "create secrets", "list pods", "get pods", "get pods/log", "delete pods"} {
		f := newAPI(t)
		n := 0
		verb, resource, _ := strings.Cut(right, " ")
		f.hook = func(w http.ResponseWriter, _ *http.Request) bool {
			if n++; n != i+1 {
				return false
			}
			status(w, 403, "Forbidden", fmt.Sprintf(`%s is forbidden: User "system:serviceaccount:example:hive" cannot %s resource %q in API group "" in the namespace "example-runs"`, resource, verb, resource))
			return true
		}
		code, out := serve(t, h, stderr, "check", f.settings(t), checkRequest)
		wantFailure(t, code, out, contracts.FailureDefect, "Give Hive's service account the rights that the README lists, in this namespace: "+right+" failed: ")
	}
}

// TestList pins each row of the state table, the time of the start, and the pods that
// list leaves out.
func TestList(t *testing.T) {
	f := newAPI(t)
	h, stderr := testHandler()
	now := time.Date(2026, 1, 2, 4, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	ended := func(phase string, ago time.Duration) string {
		at := now.Add(-ago).Format(time.RFC3339)
		return `{"phase": "` + phase + `", "initContainerStatuses": [{"name": "wall", "state": {"terminated": {"exitCode": 0, "finishedAt": "2026-01-02T03:05:00Z"}}}],
		  "containerStatuses": [{"name": "run", "state": {"terminated": {"exitCode": 1, "finishedAt": "` + at + `"}}}]}`
	}
	want := map[string]string{}
	for i, tc := range []struct{ status, state string }{
		{`{"phase": "Pending"}`, contracts.MachineStarting},
		{`{}`, contracts.MachineStarting},
		{`{"phase": "Running"}`, contracts.MachineRunning},
		{`{"phase": "Unknown"}`, contracts.MachineRunning},
		{ended("Succeeded", 89*time.Second), contracts.MachineRunning},
		{ended("Failed", 89*time.Second), contracts.MachineRunning},
		{ended("Succeeded", 90*time.Second), contracts.MachineStopped},
		{ended("Failed", time.Hour), contracts.MachineStopped},
		{`{"phase": "Failed", "reason": "Evicted"}`, contracts.MachineStopped},
		{`{"phase": "Failed", "initContainerStatuses": [{"name": "wall", "state": {"terminated": {"exitCode": 1, "finishedAt": "2026-01-02T03:59:30Z"}}}]}`, contracts.MachineRunning},
	} {
		id := fmt.Sprintf("dp_%016d", i)
		f.set(t, podName(id), id, tc.status)
		want[podName(id)] = tc.state
	}
	p := f.set(t, "dp-000000000000000d", "dp_000000000000000d", ended("Succeeded", time.Hour))
	p["metadata"].(map[string]any)["deletionTimestamp"] = "2026-01-02T03:05:05Z"
	want["dp-000000000000000d"] = contracts.MachineDeleting
	f.set(t, "example-pod", "example", `{"phase": "Running"}`)
	f.set(t, "example-other", "dp_000000000000000e", `{"phase": "Running"}`)
	p = f.set(t, "dp-000000000000000f", "dp_000000000000000f", `{"phase": "Running"}`)
	delete(p["metadata"].(map[string]any), "creationTimestamp")

	code, out := serve(t, h, stderr, "list", f.settings(t), listRequest)
	a, err := adapterio.DecodeListAnswer([]byte(out))
	if code != 0 || err != nil {
		t.Fatalf("exit status %d, output %s: %v", code, out, err)
	}
	got := map[string]string{}
	for _, m := range a.Machines {
		got[m.ID] = m.State
		if m.Started != "2026-01-02T03:04:05Z" || podName(m.DispatchID) != m.ID {
			t.Errorf("machine %+v", m)
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("states %v\nwant %v", got, want)
	}
	if n := strings.Count(stderr.String(), "\n"); n != 3 {
		t.Errorf("%d log lines, want 3: %s", n, stderr)
	}
}

// TestLog pins the log of the network test and of the run, the line on the cause, and the
// failures.
func TestLog(t *testing.T) {
	const run = `"containerStatuses": [{"name": "run", "state": {"running": {}}}]`
	const wallFailed = `{"phase": "Failed", "initContainerStatuses": [{"name": "wall", "state": {"terminated": {"exitCode": 1, "reason": "Error"}}}], "containerStatuses": [{"name": "run", "state": {"waiting": {"reason": "PodInitializing"}}}]}`
	const killed = `{"phase": "Failed", "containerStatuses": [{"name": "run", "state": {"terminated": {"exitCode": 137, "reason": "OOMKilled"}}}]}`
	const evicted = `{"phase": "Failed", "reason": "Evicted", "message": "Pod ephemeral local storage usage exceeds the total limit of containers 40Gi. "}`
	logFails := func(code int, reason string) func(http.ResponseWriter, *http.Request) bool {
		return on("GET", podsPath+"/"+testPod+"/log", func(w http.ResponseWriter, _ *http.Request) { status(w, code, reason, "example") })
	}
	for _, tc := range []struct {
		name, status, log, want string
		truncated               bool
		hook                    func(http.ResponseWriter, *http.Request) bool
	}{
		{"running", `{"phase": "Running", ` + run + `}`, "line\n", "line\n", false, nil},
		{"wall runs", `{"phase": "Pending", "initContainerStatuses": [{"name": "wall", "state": {"running": {}}}], "containerStatuses": [{"name": "run", "state": {"waiting": {"reason": "PodInitializing"}}}]}`, "x", "", false, nil},
		{"wall failed", wallFailed, "x", "wall line\n", false, nil},
		{"image", `{"phase": "Pending", "initContainerStatuses": [{"name": "wall", "state": {"waiting": {"reason": "ImagePullBackOff", "message": "Back-off\npulling image"}}}]}`, "x",
			"Kubernetes could not start the run: ImagePullBackOff: Back-off pulling image\n", false, nil},
		{"start error", `{"phase": "Failed", "containerStatuses": [{"name": "run", "state": {"terminated": {"exitCode": 128, "reason": "StartError", "message": "no such file"}}}]}`, "",
			"Kubernetes could not start the run: StartError: no such file\n", false, nil},
		{"killed", killed, "no line feed", "no line feed\nKubernetes ended the run: OOMKilled\n", false, nil},
		{"evicted", evicted, "line\n", "line\nKubernetes ended the run: Evicted: Pod ephemeral local storage usage exceeds the total limit of containers 40Gi. \n", false, nil},
		{"evicted, no log left", evicted, "", "Kubernetes ended the run: Evicted: Pod ephemeral local storage usage exceeds the total limit of containers 40Gi. \n", true, logFails(400, "BadRequest")},
		{"NUL", `{"phase": "Running", ` + run + `}`, "a\x00b\xff", "a\uFFFDb\uFFFD", false, nil},
	} {
		f := newAPI(t)
		h, stderr := testHandler()
		f.set(t, testPod, testDispatchID, tc.status)
		f.logs = map[string]string{"run": tc.log, "wall": "wall line\n"}
		f.hook = tc.hook
		code, out := serve(t, h, stderr, "log", f.settings(t), idRequest)
		a, err := adapterio.DecodeLogAnswer([]byte(out))
		if code != 0 || err != nil || a.Log != tc.want || a.Truncated != tc.truncated {
			t.Errorf("%s: exit status %d, log %q, truncated %t, error %v; want %q", tc.name, code, a.Log, a.Truncated, err, tc.want)
		}
	}

	// A longer log keeps its end and the cause.
	f := newAPI(t)
	h, stderr := testHandler()
	f.set(t, testPod, testDispatchID, killed)
	f.logs["run"] = strings.Repeat("0123456789abcde\n", 200<<10)
	code, out := serve(t, h, stderr, "log", f.settings(t), idRequest)
	a, err := adapterio.DecodeLogAnswer([]byte(out))
	if code != 0 || err != nil || !a.Truncated || len(a.Log) != adapterio.MaxLog || !strings.HasSuffix(a.Log, "abcde\nKubernetes ended the run: OOMKilled\n") {
		t.Errorf("a long log: exit status %d, %d bytes, truncated %t, error %v", code, len(a.Log), a.Truncated, err)
	}

	// A long cause is cut to one message.
	f.set(t, testPod, testDispatchID, `{"phase": "Failed", "reason": "Evicted", "message": "`+strings.Repeat("ü", 500)+`"}`)
	f.logs["run"] = ""
	_, out = serve(t, h, stderr, "log", f.settings(t), idRequest)
	if a, err := adapterio.DecodeLogAnswer([]byte(out)); err != nil || utf8.RuneCountInString(a.Log) != adapterio.MaxMessage+1 {
		t.Errorf("a long cause: %d characters, error %v", utf8.RuneCountInString(a.Log), err)
	}

	// Without a cause, or without the right, a failed read of the log is a failure.
	for _, tc := range []struct {
		status string
		code   int
		reason string
		kind   string
	}{
		{`{"phase": "Running", ` + run + `}`, 500, "InternalError", contracts.FailureRetry},
		{killed, 401, "Unauthorized", contracts.FailureDefect},
		{killed, 429, "TooManyRequests", contracts.FailureRetry},
	} {
		f.set(t, testPod, testDispatchID, tc.status)
		f.setHook(logFails(tc.code, tc.reason))
		code, out := serve(t, h, stderr, "log", f.settings(t), idRequest)
		wantFailure(t, code, out, tc.kind, "")
	}

	f = newAPI(t)
	code, out = serve(t, h, stderr, "log", f.settings(t), idRequest)
	wantFailure(t, code, out, contracts.FailureOther, "Check the Kubernetes API: get pods failed: ")
	code, out = serve(t, h, stderr, "log", f.settings(t), `{"version": 1, "id": "../secrets/example"}`)
	wantFailure(t, code, out, contracts.FailureOther, "Check kubernetes.json and the pool: ")
	if f.count("GET") != 1 {
		t.Errorf("requests %q, want none for another id", f.requests)
	}
}

// TestDelete pins deleting, then gone, that the request sets no grace period,
// and that an id that is not the name of a run pod is gone with no request.
func TestDelete(t *testing.T) {
	f := newAPI(t)
	h, stderr := testHandler()
	path := f.settings(t)
	f.set(t, testPod, testDispatchID, `{"phase": "Running"}`)
	for _, want := range []string{"deleting", "gone", "gone"} {
		if code, out := serve(t, h, stderr, "delete", path, idRequest); code != 0 || out != `{"state":"`+want+`"}`+"\n" {
			t.Errorf("exit status %d, output %s, want %s", code, out, want)
		}
	}
	if want := "DELETE " + podsPath + "/" + testPod; len(f.requests) != 3 || f.requests[0] != want {
		t.Errorf("requests %q, want 3 times %q", f.requests, want)
	}
	for _, id := range []string{"i-0123456789abcdef0", "..", "dp-0123456789abcdef/log"} {
		if code, out := serve(t, h, stderr, "delete", path, `{"version": 1, "id": "`+id+`"}`); code != 0 || out != `{"state":"gone"}`+"\n" {
			t.Errorf("%s: exit status %d, output %s", id, code, out)
		}
	}
	if len(f.requests) != 3 {
		t.Errorf("requests for another id: %q", f.requests[3:])
	}

	// A 404 that is not Kubernetes' does not say that the pod is gone.
	f.setHook(func(w http.ResponseWriter, _ *http.Request) bool { http.Error(w, "example page", 404); return true })
	code, out := serve(t, h, stderr, "delete", path, idRequest)
	wantFailure(t, code, out, contracts.FailureOther, "Check the Kubernetes API: delete pods failed: HTTP status 404")
}
