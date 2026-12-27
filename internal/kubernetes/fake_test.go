package kubernetes

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/qoryai/hive/internal/adapterio"
	"github.com/qoryai/integrations/contracts"
)

// Neutral example values of the requests.
const (
	testDispatchID = "dp_0123456789abcdef"
	testPool       = "np_0123456789abcdef"
	testPod        = "dp-0123456789abcdef"
	testToken      = "example-token-7f3a.part-two.part-three"
	testImage      = "registry.example.com/qory/machine@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	podsPath       = "/api/v1/namespaces/example-runs/pods"
	secretsPath    = "/api/v1/namespaces/example-runs/secrets"
)

// testData is start data with a run code.
var testData = []byte(`{"version":1,"run_code":"qecr_0123456789ABCDEFGHJKMNPQRS.abcdefghijklmnopqrstuv","gateway":{"url":"https://gateway.example.com:8443","address":"192.0.2.10"},"max_lifetime_minutes":60}`)

// testFile is the content of the one file in run_files.
const testFile = "example-run-file-content-5b1c"

// fakeAPI is a Kubernetes API with the pods and Secrets of one namespace, on TLS.
type fakeAPI struct {
	srv *httptest.Server
	mu  sync.Mutex
	// pods and secrets are the objects by name.
	pods, secrets map[string]map[string]any
	// requests are the method, path and query of each request, in order.
	requests []string
	// full is whether no node takes a new pod.
	full bool
	// token is the token that the API accepts.
	token string
	// logs are the logs by container.
	logs map[string]string
	// hook answers a request instead of the fake when it returns true. It runs without
	// the lock.
	hook func(w http.ResponseWriter, r *http.Request) bool
	uids int
}

func newAPI(t *testing.T) *fakeAPI {
	t.Helper()
	f := &fakeAPI{pods: map[string]map[string]any{}, secrets: map[string]map[string]any{}, token: testToken, logs: map[string]string{}}
	f.srv = httptest.NewUnstartedServer(f)
	f.srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	f.srv.StartTLS()
	t.Cleanup(f.srv.Close)
	return f
}

// setHook changes the hook after the first request.
func (f *fakeAPI) setHook(hook func(http.ResponseWriter, *http.Request) bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hook = hook
}

// status writes a failure as Kubernetes does.
func status(w http.ResponseWriter, code int, reason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "message": message, "reason": reason, "code": code})
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	line := r.Method + " " + r.URL.Path
	if r.URL.RawQuery != "" {
		line += "?" + r.URL.RawQuery
	}
	f.requests = append(f.requests, line)
	hook := f.hook
	f.mu.Unlock()
	if hook != nil && hook(w, r) {
		return
	}
	f.serve(w, r)
}

// serve answers r as Kubernetes does.
func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer "+f.token {
		status(w, 401, "Unauthorized", "Unauthorized")
		return
	}
	var body map[string]any
	if b, _ := io.ReadAll(r.Body); len(b) > 0 {
		if err := json.Unmarshal(b, &body); err != nil {
			status(w, 400, "BadRequest", "the body is not JSON")
			return
		}
	}
	dry := r.URL.Query().Get("dryRun") == "All"
	write := func(code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	missing := func(name string) { status(w, 404, "NotFound", fmt.Sprintf("pods %q not found", name)) }
	name := strings.TrimPrefix(r.URL.Path, podsPath+"/")
	switch {
	case r.Method == "POST" && (r.URL.Path == podsPath || r.URL.Path == secretsPath):
		objects, kind := f.pods, "pods"
		if r.URL.Path == secretsPath {
			objects, kind = f.secrets, "secrets"
		}
		meta := body["metadata"].(map[string]any)
		name := meta["name"].(string)
		if objects[name] != nil {
			status(w, 409, "AlreadyExists", fmt.Sprintf("%s %q already exists", kind, name))
			return
		}
		f.uids++
		meta["uid"] = fmt.Sprintf("uid-%d", f.uids)
		meta["creationTimestamp"] = "2026-01-02T03:04:05Z"
		if kind == "pods" {
			condition := map[string]any{"type": "PodScheduled", "status": "True"}
			if f.full {
				condition = map[string]any{"type": "PodScheduled", "status": "False", "message": "0/1 nodes are available: 1 Insufficient cpu."}
			}
			body["status"] = map[string]any{"phase": "Pending", "conditions": []any{condition}}
		}
		if !dry {
			objects[name] = body
		}
		write(201, body)
	case r.Method == "GET" && r.URL.Path == podsPath:
		pool, _ := strings.CutPrefix(r.URL.Query().Get("labelSelector"), poolLabel+"=")
		items := []any{}
		for _, p := range f.pods {
			if labels, _ := p["metadata"].(map[string]any)["labels"].(map[string]any); labels[poolLabel] == pool {
				items = append(items, p)
			}
		}
		write(200, map[string]any{"kind": "PodList", "apiVersion": "v1", "items": items})
	case r.Method == "GET" && strings.HasSuffix(name, "/log"):
		if name = strings.TrimSuffix(name, "/log"); f.pods[name] == nil {
			missing(name)
			return
		}
		_, _ = io.WriteString(w, f.logs[r.URL.Query().Get("container")])
	case r.Method == "GET" && f.pods[name] != nil:
		write(200, f.pods[name])
	case r.Method == "DELETE" && f.pods[name] != nil:
		if p, _ := body["preconditions"].(map[string]any); p != nil && p["uid"] != f.pods[name]["metadata"].(map[string]any)["uid"] {
			status(w, 409, "Conflict", "Precondition failed: UID in precondition")
			return
		}
		p := f.pods[name]
		if phase := p["status"].(map[string]any)["phase"]; phase == "Running" && !dry {
			// The pod stays for its grace period.
			p["metadata"].(map[string]any)["deletionTimestamp"] = "2026-01-02T03:05:05Z"
		} else if !dry {
			delete(f.pods, name)
			delete(f.secrets, name)
		}
		write(200, p)
	default:
		missing(name)
	}
}

// set stores the pod name with the labels of a run pod and the status of the JSON text.
func (f *fakeAPI) set(t *testing.T, name, dispatchID, podStatus string) map[string]any {
	t.Helper()
	var st map[string]any
	if err := json.Unmarshal([]byte(podStatus), &st); err != nil {
		t.Fatal(err)
	}
	p := map[string]any{"kind": "Pod", "metadata": map[string]any{
		"name": name, "uid": "uid-of-" + name, "creationTimestamp": "2026-01-02T03:04:05Z",
		"labels": map[string]any{poolLabel: testPool, dispatchLabel: dispatchID},
	}, "status": st}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pods[name] = p
	return p
}

// count is the number of requests that start with prefix.
func (f *fakeAPI) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			n++
		}
	}
	return n
}

// on returns a hook that answers each request of the method and path with answer, and
// leaves the others to the fake.
func on(method, path string, answer func(http.ResponseWriter, *http.Request)) func(http.ResponseWriter, *http.Request) bool {
	return func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != method || r.URL.Path != path {
			return false
		}
		answer(w, r)
		return true
	}
}

// kubeconfig is a kubeconfig with the members of the cluster and of the user.
func kubeconfig(cluster, user string) string {
	return "apiVersion: v1\nkind: Config\ncurrent-context: runs\n" +
		"contexts: [{name: other, context: {cluster: other, user: other}}, {name: runs, context: {cluster: runs, user: hive}}]\n" +
		"clusters: [{name: runs, cluster: {" + cluster + "}}]\nusers: [{name: hive, user: {" + user + "}}]\n"
}

// authority is the certificate of the fake API in PEM.
func (f *fakeAPI) authority() []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.srv.Certificate().Raw})
}

// cluster is the members of the fake API's cluster in a kubeconfig.
func (f *fakeAPI) cluster() string {
	return fmt.Sprintf("server: %q, certificate-authority-data: %s", f.srv.URL, base64.StdEncoding.EncodeToString(f.authority()))
}

// writeFile writes content to a file name in a temporary folder and returns its path.
func writeFile(t *testing.T, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// settings writes a settings file for the fake API, with the kubeconfig text config, and
// returns its path. An empty config leaves the member kubeconfig out.
func settings(t *testing.T, config string) string {
	t.Helper()
	doc := map[string]any{
		"namespace": "example-runs", "image": testImage, "runtime_class": "example-class", "architecture": "arm64",
		"largest_machine": map[string]any{"vcpus": 8, "memory_mib": 16384, "disk_gib": 80},
		"run_files":       filepath.Dir(writeFile(t, "example.yaml", testFile)),
	}
	if config != "" {
		doc["kubeconfig"] = writeFile(t, "kubeconfig", config)
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return writeFile(t, "kubernetes.json", string(b))
}

// settings returns the path of a settings file with the access to the fake API.
func (f *fakeAPI) settings(t *testing.T) string {
	t.Helper()
	return settings(t, kubeconfig(f.cluster(), "token: "+testToken))
}

// testHandler returns a handler with short times and its log.
func testHandler() (*Handler, *bytes.Buffer) {
	var stderr bytes.Buffer
	h := New(&stderr)
	h.work, h.request, h.room, h.poll = 5*time.Second, time.Second, 100*time.Millisecond, time.Millisecond
	return h, &stderr
}

// makeRequest is a make request for a machine of 4 vCPUs, 8192 MiB and 40 GiB.
func makeRequest() string {
	return fmt.Sprintf(`{"version": 1, "dispatch_id": "%s", "pool": "%s", "machine_spec": {"vcpus": 4, "memory_mib": 8192, "disk_gib": 40, "arch": "arm64", "virtualization": false}, "start_data": "%s"}`,
		testDispatchID, testPool, base64.StdEncoding.EncodeToString(testData))
}

// The requests of the other commands.
const (
	checkRequest = `{"version": 1}`
	listRequest  = `{"version": 1, "pool": "` + testPool + `"}`
	idRequest    = `{"version": 1, "id": "` + testPod + `"}`
)

// serve runs command through adapterio.Serve and returns the exit status and standard
// output. It fails t when standard output or the log contains the token, the start data or
// the content of a file of run_files, raw or in base64.
func serve(t *testing.T, h *Handler, stderr *bytes.Buffer, command, path, request string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	code := adapterio.Serve(context.Background(), []string{command, "--settings", path}, strings.NewReader(request), &out, h)
	wantNoSecret(t, out.String()+stderr.String())
	return code, out.String()
}

// wantNoSecret fails t when text contains the token, the start data or a run file.
func wantNoSecret(t *testing.T, text string) {
	t.Helper()
	for _, secret := range []string{testToken, string(testData), testFile} {
		if strings.Contains(text, secret) || strings.Contains(text, base64.StdEncoding.EncodeToString([]byte(secret))) {
			t.Errorf("the output contains a secret: %s", text)
		}
	}
	if adapterio.ContainsSecret(text, testData) {
		t.Errorf("the output contains a piece of the start data: %s", text)
	}
}

// wantFailure fails t unless the command wrote the error document of kind, with a message
// that starts with prefix and has at most adapterio.MaxMessage characters. It returns the
// message.
func wantFailure(t *testing.T, code int, out, kind, prefix string) string {
	t.Helper()
	doc, err := adapterio.DecodeError([]byte(strings.TrimSuffix(out, "\n")))
	if code != adapterio.ExitFailure || err != nil {
		t.Fatalf("exit status %d, output %q: %v", code, out, err)
	}
	if doc.Error.Kind != kind || !strings.HasPrefix(doc.Error.Message, prefix) {
		t.Errorf("error %s: %s\nwant %s: %s", doc.Error.Kind, doc.Error.Message, kind, prefix)
	}
	return doc.Error.Message
}

// wantMade fails t unless make returned the pod of the test's dispatch.
func wantMade(t *testing.T, code int, out string) {
	t.Helper()
	if want := `{"id":"` + testPod + `"}` + "\n"; code != 0 || out != want {
		t.Fatalf("exit status %d, output %s, want %s", code, out, want)
	}
}

// failureOf returns the failure in err's chain, and fails t when there is none or its
// message is longer than adapterio.MaxMessage.
func failureOf(t *testing.T, err error) *adapterio.Failure {
	t.Helper()
	f, ok := err.(*adapterio.Failure)
	if e, is := err.(*callError); is {
		f, ok = &e.failure, true
	}
	if !ok {
		t.Fatalf("error %#v, want a failure", err)
	}
	if n := utf8.RuneCountInString(f.Message); n > adapterio.MaxMessage || !slices.Contains([]string{contracts.FailureLimit, contracts.FailureRetry, contracts.FailureDefect, contracts.FailureOther}, f.Kind) {
		t.Errorf("kind %s, %d characters: %s", f.Kind, n, f.Message)
	}
	return f
}
