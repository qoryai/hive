package kubernetes

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/qoryai/hive/internal/adapterio"
	"github.com/qoryai/integrations/contracts"
)

// TestRefusals pins the kind of each status of the API, and a message that starts with the
// fix, has Kubernetes' message on one line at its end, and is cut.
func TestRefusals(t *testing.T) {
	const token = "Make a new token for Hive: the Kubernetes API refused the one in the kubeconfig."
	long := "example\nmessage\t" + strings.Repeat("ü", 300)
	for _, tc := range []struct {
		code                  int
		reason, message, kind string
		want                  string
	}{
		{400, "BadRequest", long, contracts.FailureDefect, "Correct kubernetes.json or the namespace's rules: create pods failed: example message ü"},
		{401, "Unauthorized", "Unauthorized", contracts.FailureDefect, token},
		{403, "Forbidden", `pods is forbidden: User "example" cannot create resource "pods" in API group ""`, contracts.FailureDefect,
			"Give Hive's service account the rights that the README lists, in this namespace: create pods failed: pods is forbidden: "},
		{403, "Forbidden", `pods "example" is forbidden: exceeded quota: example, requested: pods=1`, contracts.FailureLimit,
			"Wait until runs end, or raise the quota of the namespace: create pods failed: pods "},
		{403, "Forbidden", `pods "example" is forbidden: pod rejected: RuntimeClass "example" not found`, contracts.FailureDefect,
			"Correct kubernetes.json or the namespace's rules: create pods failed: pods "},
		{404, "NotFound", `namespaces "example-runs" not found`, contracts.FailureDefect,
			`Set namespace in kubernetes.json to a namespace of the cluster: create pods failed: namespaces "example-runs" not found`},
		{409, "Conflict", "example", contracts.FailureRetry, "Check the Kubernetes API if this repeats: create pods failed: example"},
		{422, "Invalid", "example", contracts.FailureDefect, "Correct kubernetes.json or the namespace's rules: create pods failed: example"},
		{429, "TooManyRequests", "example", contracts.FailureRetry, "Check the Kubernetes API if this repeats: create pods failed: example"},
		{500, "InternalError", "", contracts.FailureRetry, "Check the Kubernetes API if this repeats: create pods failed: InternalError"},
		{503, "ServiceUnavailable", testToken, contracts.FailureRetry, "Check the Kubernetes API if this repeats: create pods failed: [token]"},
		{413, "RequestEntityTooLarge", "example", contracts.FailureOther, "Check the Kubernetes API: create pods failed: example"},
	} {
		f := newAPI(t)
		h, stderr := testHandler()
		h.undoing = 20 * time.Millisecond
		f.hook = func(w http.ResponseWriter, _ *http.Request) bool {
			status(w, tc.code, tc.reason, tc.message)
			return true
		}
		code, out := serve(t, h, stderr, "make", f.settings(t), makeRequest())
		wantFailure(t, code, out, tc.kind, tc.want)
	}
}

// TestNoAnswer pins retry for an API that is not there or too slow, other for a server
// that is not Kubernetes, and that an answer without end is not read to its end.
func TestNoAnswer(t *testing.T) {
	f := newAPI(t)
	h, stderr := testHandler()
	path := f.settings(t)
	f.setHook(func(w http.ResponseWriter, _ *http.Request) bool {
		_, _ = io.WriteString(w, "<html>"+testToken)
		return true
	})
	code, out := serve(t, h, stderr, "list", path, listRequest)
	host := strings.TrimPrefix(f.srv.URL, "https://")
	wantFailure(t, code, out, contracts.FailureOther, "Check that "+host+" is the Kubernetes API: list pods failed: the answer has another form")
	f.setHook(func(w http.ResponseWriter, _ *http.Request) bool { _, _ = io.WriteString(w, "{}"); return true })
	code, out = serve(t, h, stderr, "list", path, listRequest)
	wantFailure(t, code, out, contracts.FailureOther, "Check that "+host+" is the Kubernetes API: ")

	h.request = 50 * time.Millisecond
	f.setHook(func(_ http.ResponseWriter, r *http.Request) bool { <-r.Context().Done(); return true })
	code, out = serve(t, h, stderr, "list", path, listRequest)
	wantFailure(t, code, out, contracts.FailureRetry, "Check that Hive reaches the Kubernetes API at "+host+": list pods failed: no answer in time")

	h.request = 10 * time.Second
	f.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		w.WriteHeader(500)
		for r.Context().Err() == nil {
			if _, err := w.Write(make([]byte, 64<<10)); err != nil {
				break
			}
		}
		return true
	})
	start := time.Now()
	code, out = serve(t, h, stderr, "list", path, listRequest)
	wantFailure(t, code, out, contracts.FailureRetry, "Check the Kubernetes API if this repeats: list pods failed: HTTP status 500")
	if time.Since(start) > 5*time.Second {
		t.Error("the adapter reads an answer without end")
	}

	f.srv.Close()
	code, out = serve(t, h, stderr, "list", path, listRequest)
	wantFailure(t, code, out, contracts.FailureRetry, "Check that Hive reaches the Kubernetes API at "+host+": list pods failed: dial tcp ")
}

// TestInCluster pins the access of Hive's pod: the address of the environment, a token
// that is read again at each command, and the errors.
func TestInCluster(t *testing.T) {
	f := newAPI(t)
	h, stderr := testHandler()
	path := settings(t, "")
	h.account = t.TempDir()
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(h.account, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{}
	h.getenv = func(name string) string { return env[name] }
	code, out := serve(t, h, stderr, "list", path, listRequest)
	wantFailure(t, code, out, contracts.FailureDefect, "Set kubeconfig in kubernetes.json, or run Hive in the cluster of the run pods: ")
	u, err := url.Parse(f.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	env["KUBERNETES_SERVICE_HOST"], env["KUBERNETES_SERVICE_PORT"] = u.Hostname(), u.Port()
	code, out = serve(t, h, stderr, "list", path, listRequest)
	wantFailure(t, code, out, contracts.FailureDefect, "Let Hive's pod mount the token of its service account: reading token failed: no such file or directory: ")

	write("token", testToken+"\n")
	write("ca.crt", string(f.authority()))
	if code, out = serve(t, h, stderr, "list", path, listRequest); code != 0 {
		t.Fatalf("exit status %d, output %s", code, out)
	}
	f.token = testToken + "2"
	code, out = serve(t, h, stderr, "list", path, listRequest)
	wantFailure(t, code, out, contracts.FailureDefect, "Make a new token for Hive: the Kubernetes API refused the one in Hive's pod, /var/run/secrets/kubernetes.io/serviceaccount/token.")
	write("token", testToken+"2")
	if code, out = serve(t, h, stderr, "list", path, listRequest); code != 0 {
		t.Errorf("with the renewed token: exit status %d, output %s", code, out)
	}
	for _, broken := range []string{"", "two words"} {
		write("token", broken)
		code, out = serve(t, h, stderr, "list", path, listRequest)
		wantFailure(t, code, out, contracts.FailureDefect, "Restart Hive's pod: token or ca.crt in ")
	}
	write("token", testToken)
	write("ca.crt", "example")
	code, out = serve(t, h, stderr, "list", path, listRequest)
	wantFailure(t, code, out, contracts.FailureDefect, "Restart Hive's pod: ca.crt in ")
}

// TestKubeconfig pins each kubeconfig that the adapter refuses, with no request and no
// part of the file in the error.
func TestKubeconfig(t *testing.T) {
	f := newAPI(t)
	h, stderr := testHandler()
	good, user := f.cluster(), "token: "+testToken
	otherAuthority := base64.StdEncoding.EncodeToString([]byte("example"))
	for _, tc := range []struct{ name, config, want string }{
		{"not YAML", "\t" + testToken + ": {", msgKubeconfig},
		{"a list", "[" + testToken + "]", msgKubeconfig},
		{"empty", " ", msgKubeconfig},
		{"no current context", strings.Replace(kubeconfig(good, user), "current-context: runs", "", 1), msgKubeconfig},
		{"another current context", strings.Replace(kubeconfig(good, user), "current-context: runs", "current-context: other", 1), msgKubeconfig},
		{"a name twice", strings.Replace(kubeconfig(good, user), "users: [", "users: [{name: hive, user: {token: a}}, ", 1), msgKubeconfig},
		{"no server", kubeconfig("tls-server-name: example.com", user), msgCluster},
		{"http", kubeconfig("server: \"http://127.0.0.1:1\"", user), msgCluster},
		{"a user in the address", kubeconfig("server: \"https://a:b@127.0.0.1\"", user), msgCluster},
		{"a query", kubeconfig("server: \"https://127.0.0.1?a=b\"", user), msgCluster},
		{"skip TLS", kubeconfig(good+", insecure-skip-tls-verify: true", user), msgCluster},
		{"skip TLS false", kubeconfig(good+", insecure-skip-tls-verify: false", user), msgCluster},
		{"proxy", kubeconfig(good+", proxy-url: \"http://127.0.0.1:1\"", user), msgCluster},
		{"authority file", kubeconfig(good+", certificate-authority: /example", user), msgCluster},
		{"a number as name", kubeconfig(good+", tls-server-name: 7", user), msgCluster},
		{"authority not base64", kubeconfig("server: \"https://127.0.0.1\", certificate-authority-data: \"*\"", user), msgCertData},
		{"authority empty", kubeconfig("server: \"https://127.0.0.1\", certificate-authority-data: \"\"", user), msgCertData},
		{"authority not PEM", kubeconfig("server: \"https://127.0.0.1\", certificate-authority-data: "+otherAuthority, user), msgCertData},
		{"no token", kubeconfig(good, ""), msgSignIn},
		{"token not text", kubeconfig(good, "token: 7"), msgSignIn},
		{"token with a line", kubeconfig(good, `token: "a\nb"`), msgSignIn},
		{"exec", kubeconfig(good, "exec: {command: example}"), msgSignIn},
		{"token and exec", kubeconfig(good, user+", exec: {command: example}"), msgSignIn},
		{"client certificate", kubeconfig(good, user+", client-certificate-data: a"), msgSignIn},
		{"token file", kubeconfig(good, "tokenFile: /example"), msgSignIn},
		{"password", kubeconfig(good, user+", username: a, password: b"), msgSignIn},
	} {
		code, out := serve(t, h, stderr, "list", settings(t, tc.config), listRequest)
		if got := wantFailure(t, code, out, contracts.FailureDefect, tc.want); got != tc.want {
			t.Errorf("%s: message %q, want %q", tc.name, got, tc.want)
		}
	}
	if len(f.requests) != 0 {
		t.Errorf("requests %q, want none", f.requests)
	}
	missing := strings.Replace(document(t, "kubeconfig", filepath.Join(t.TempDir(), "none")), "/etc/example", t.TempDir(), 1)
	code, out := serve(t, h, stderr, "list", writeFile(t, "kubernetes.json", missing), listRequest)
	wantFailure(t, code, out, contracts.FailureDefect, "Write the kubeconfig to the path in kubernetes.json: reading it failed: no such file or directory: ")
}

// TestTLS pins that the adapter checks the API's certificate against the given authority
// alone and for the given name, and sends nothing to a server whose certificate fails.
func TestTLS(t *testing.T) {
	const fix = "Correct certificate-authority-data or tls-server-name in the kubeconfig: x509: "
	f := newAPI(t)
	h, stderr := testHandler()
	user := "token: " + testToken
	for _, cluster := range []string{
		"server: \"" + f.srv.URL + "\"",
		f.cluster() + ", tls-server-name: other.example.org",
	} {
		code, out := serve(t, h, stderr, "list", settings(t, kubeconfig(cluster, user)), listRequest)
		wantFailure(t, code, out, contracts.FailureDefect, fix)
	}
	if len(f.requests) != 0 {
		t.Errorf("requests %q, want none", f.requests)
	}
	// The certificate of the fake API is also for example.com.
	if code, out := serve(t, h, stderr, "list", settings(t, kubeconfig(f.cluster()+", tls-server-name: example.com", user)), listRequest); code != 0 {
		t.Errorf("with tls-server-name: exit status %d, output %s", code, out)
	}
}

// TestTokenStays pins that the token goes to no other server: the adapter follows no
// redirect and uses no proxy of the environment.
func TestTokenStays(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("another server got %s %s", r.Method, r.URL)
	}))
	defer other.Close()
	t.Setenv("HTTPS_PROXY", other.URL)
	f := newAPI(t)
	h, stderr := testHandler()
	f.hook = func(w http.ResponseWriter, r *http.Request) bool {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
		return true
	}
	path := f.settings(t)
	for command, request := range map[string]string{"list": listRequest, "make": makeRequest(), "check": checkRequest} {
		code, out := serve(t, h, stderr, command, path, request)
		wantFailure(t, code, out, contracts.FailureOther, "Check the Kubernetes API: ")
	}
	c, err := h.connect(mustSettings(t, path))
	if err != nil {
		t.Fatal(err)
	}
	// Go uses no proxy for a loopback address, so the request alone does not show it.
	if c.http.Transport.(*http.Transport).Proxy != nil {
		t.Error("the client uses a proxy")
	}
}

// mustSettings reads the settings file at path.
func mustSettings(t *testing.T, path string) Settings {
	t.Helper()
	s, err := ReadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// TestMessagesFit checks that each fixed message, before Kubernetes' part, has at most
// adapterio.MaxMessage characters, with a long address.
func TestMessagesFit(t *testing.T) {
	c := &client{token: testToken, host: net.JoinHostPort("2001:db8:1111:2222:3333:4444:5555:6666", "65535"), inCluster: true}
	logs := call{verb: "delete", resource: "pods/log"}
	for _, err := range []error{
		defect(msgKubeconfig), defect(msgCluster), defect(msgSignIn), defect(msgCertData), defect(msgUnknownMember), errDeleted,
		c.broken(logs, context.DeadlineExceeded, true),
		c.broken(logs, errKind, true),
		c.refused(logs, &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(""))}),
	} {
		var f *adapterio.Failure
		if !errors.As(err, &f) {
			t.Fatalf("error %#v", err)
		}
		if n := len([]rune(f.Message)); n >= adapterio.MaxMessage {
			t.Errorf("%d characters: %s", n, f.Message)
		}
	}
	spec := contracts.MachinesMake{DispatchID: testDispatchID, Pool: testPool, MachineSpec: contracts.MachineSpec{VCPUs: 1024, MemoryMiB: 8388608, DiskGiB: 65536, Arch: "arm64", Virtualization: true}}
	f := newAPI(t)
	h, _ := testHandler()
	_, err := h.Make(context.Background(), f.settings(t), spec, testData)
	if got := failureOf(t, err).Message; !strings.HasSuffix(got, "with virtualization") {
		t.Errorf("the message is cut: %s", got)
	}
}
