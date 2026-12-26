package kubernetes

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/qoryai/hive/internal/adapterio"
	"github.com/qoryai/integrations/contracts"
)

// accountFolder is the folder in Hive's pod with the token and the certificate authority
// of its service account.
const accountFolder = "/var/run/secrets/kubernetes.io/serviceaccount"

// The most bytes that the adapter reads of a kubeconfig, a token, a certificate
// authority, and an answer of the API that is not a log.
const (
	maxAccess = 1 << 20
	maxAnswer = 32 << 20
)

// The texts about the access to the API. None contains a part of the kubeconfig.
const (
	msgKubeconfig = "Write the kubeconfig as YAML with a current-context, and the context, the cluster and the user that it refers to, each once."
	msgCluster    = "Keep only server, an https address, certificate-authority-data and tls-server-name in the kubeconfig's cluster."
	msgSignIn     = "Write a token into the kubeconfig and remove other ways to sign in, such as a program or a client certificate."
	msgCertData   = "Correct certificate-authority-data or tls-server-name in the kubeconfig: certificate-authority-data is not a certificate in base64"
)

// client sends requests to the Kubernetes API, about the pods and Secrets of one
// namespace.
type client struct {
	http *http.Client
	// base is the address of the namespace's objects.
	base string
	// host is the API's host and port, for an error.
	host  string
	token string
	// inCluster is whether the access comes from Hive's pod, not from a kubeconfig.
	inCluster bool
	// timeout is the time limit of one request, its answer included.
	timeout time.Duration
}

// access is where the API is and how to sign in.
type access struct {
	server     string
	authority  []byte
	serverName string
	token      string
}

// connect returns the client of the settings s: with the kubeconfig when s has one, and
// else with the environment and the service account of Hive's pod. It reads the token at
// each call, so it uses a renewed one. The client checks the API's certificate, against
// the given certificate authority alone when there is one, uses no proxy and follows no
// redirect, so the token goes only to the configured server.
func (h *Handler) connect(s Settings) (*client, error) {
	var a access
	var err error
	if s.Kubeconfig != "" {
		a, err = readKubeconfig(s.Kubeconfig)
	} else {
		a, err = h.podAccess()
	}
	if err != nil {
		return nil, err
	}
	conf := &tls.Config{ServerName: a.serverName}
	if len(a.authority) > 0 {
		conf.RootCAs = x509.NewCertPool()
		if !conf.RootCAs.AppendCertsFromPEM(a.authority) {
			if s.Kubeconfig != "" {
				return nil, defect(msgCertData)
			}
			return nil, defect("Restart Hive's pod: ca.crt in " + accountFolder + " is not a certificate")
		}
	}
	u, err := url.Parse(a.server)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(a.server, "?#") {
		return nil, defect(msgCluster)
	}
	return &client{
		http: &http.Client{
			Transport:     &http.Transport{TLSClientConfig: conf, MaxResponseHeaderBytes: 64 << 10},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		base:      strings.TrimSuffix(a.server, "/") + "/api/v1/namespaces/" + s.Namespace,
		host:      u.Host,
		token:     a.token,
		inCluster: s.Kubeconfig == "",
		timeout:   h.request,
	}, nil
}

// podAccess is the access that Kubernetes gives Hive's pod.
func (h *Handler) podAccess() (access, error) {
	host, port := h.getenv("KUBERNETES_SERVICE_HOST"), h.getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return access{}, defect("Set " + kubeconfigMember + " in " + settingsFile + ", or run Hive in the cluster of the run pods: KUBERNETES_SERVICE_HOST or KUBERNETES_SERVICE_PORT is not set.")
	}
	read := func(name string) ([]byte, error) {
		b, err := readFile(filepath.Join(h.account, name))
		if err != nil {
			cause, path := pathCause(err)
			return nil, defect(fmt.Sprintf("Let Hive's pod mount the token of its service account: reading %s failed: %v%s", name, cause, path))
		}
		return b, nil
	}
	token, err := read("token")
	if err != nil {
		return access{}, err
	}
	authority, err := read("ca.crt")
	if err != nil {
		return access{}, err
	}
	a := access{server: "https://" + net.JoinHostPort(host, port), authority: authority, token: strings.TrimSpace(string(token))}
	if !tokenShape.MatchString(a.token) || len(authority) == 0 {
		return access{}, defect("Restart Hive's pod: token or ca.crt in " + accountFolder + " is empty or damaged")
	}
	return a, nil
}

// tokenShape is a token that an HTTP header can have.
var tokenShape = regexp.MustCompile(`^[!-~]+$`)

// readFile reads the file at path, of at most maxAccess bytes.
func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxAccess+1))
	if err == nil && len(b) > maxAccess {
		err = errors.New("the file is larger than 1 MiB")
	}
	return b, err
}

// readKubeconfig reads the access of the current context of the kubeconfig at path. The
// context's cluster has a server, and optionally certificate-authority-data and
// tls-server-name; its user has a token. Any other member of the two is refused, so
// that the adapter never signs in or connects in another way than the file says.
func readKubeconfig(path string) (access, error) {
	b, err := readFile(path)
	if err != nil {
		cause, at := pathCause(err)
		if errors.Is(err, fs.ErrPermission) {
			return access{}, defect(fmt.Sprintf("Make the kubeconfig readable by uid %d: reading it failed: %v%s", os.Geteuid(), cause, at))
		}
		return access{}, defect(fmt.Sprintf("Write the kubeconfig to the path in %s: reading it failed: %v%s", settingsFile, cause, at))
	}
	var doc struct {
		Current  string `yaml:"current-context"`
		Contexts []struct {
			Name    string `yaml:"name"`
			Context struct {
				Cluster string `yaml:"cluster"`
				User    string `yaml:"user"`
			} `yaml:"context"`
		} `yaml:"contexts"`
		Clusters []struct {
			Name    string         `yaml:"name"`
			Cluster map[string]any `yaml:"cluster"`
		} `yaml:"clusters"`
		Users []struct {
			Name string         `yaml:"name"`
			User map[string]any `yaml:"user"`
		} `yaml:"users"`
	}
	// An error of the YAML package can quote the file, so no message has it.
	if yaml.Unmarshal(b, &doc) != nil || doc.Current == "" {
		return access{}, defect(msgKubeconfig)
	}
	var clusterName, userName string
	var cluster, user map[string]any
	var contexts, clusters, users int
	for _, c := range doc.Contexts {
		if c.Name == doc.Current {
			clusterName, userName, contexts = c.Context.Cluster, c.Context.User, contexts+1
		}
	}
	for _, c := range doc.Clusters {
		if c.Name == clusterName {
			cluster, clusters = c.Cluster, clusters+1
		}
	}
	for _, u := range doc.Users {
		if u.Name == userName {
			user, users = u.User, users+1
		}
	}
	if contexts != 1 || clusters != 1 || users != 1 {
		return access{}, defect(msgKubeconfig)
	}
	var a access
	for name, v := range cluster {
		s, ok := v.(string)
		switch name {
		case "server":
			a.server = s
		case "tls-server-name":
			a.serverName = s
		case "certificate-authority-data":
			if a.authority, err = base64.StdEncoding.DecodeString(s); err != nil || len(a.authority) == 0 {
				return access{}, defect(msgCertData)
			}
		default:
			ok = false
		}
		if !ok {
			return access{}, defect(msgCluster)
		}
	}
	a.token, _ = user["token"].(string)
	if len(user) != 1 || !tokenShape.MatchString(a.token) {
		return access{}, defect(msgSignIn)
	}
	return a, nil
}

// call is one request: its verb and resource as Kubernetes' rights name them, the method,
// and the path and query after the namespace.
type call struct {
	verb, resource string
	method, path   string
	query          url.Values
}

// callError is a failed request.
type callError struct {
	failure adapterio.Failure
	// code is the HTTP status, or 0 when no complete answer arrived.
	code int
	// reason is Kubernetes' word for the failure, such as AlreadyExists, or "".
	reason string
	// unsure is whether the API may have done what the request says.
	unsure bool
}

func (e *callError) Error() string { return e.failure.Message }

// Unwrap returns the failure, whose kind and message adapterio.Serve writes.
func (e *callError) Unwrap() error { return &e.failure }

// failedWith is whether err is a request that Kubernetes answered with reason.
func failedWith(err error, reason string) bool {
	var e *callError
	return errors.As(err, &e) && e.reason == reason
}

// Kubernetes' reasons that the adapter acts on.
const (
	reasonExists   = "AlreadyExists"
	reasonNotFound = "NotFound"
	reasonConflict = "Conflict"
)

// maxStatus is the most bytes that the adapter reads of an answer to a failed request.
const maxStatus = 64 << 10

// lenient reads what Kubernetes sends also where a text is not UTF-8.
var lenient = jsontext.AllowInvalidUTF8(true)

// send sends one request, with body as JSON when it is not nil, and calls read with the
// answer's body when the status is 2xx. The time limit covers read. Each error is a
// *callError.
func (c *client) send(ctx context.Context, r call, body any, read func(io.Reader) error) error {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var b []byte
	if body != nil {
		var err error
		if b, err = jsonv2.Marshal(body); err != nil {
			return c.broken(r, errors.New("the request cannot be written as JSON"), false)
		}
	}
	address := c.base + r.path
	if len(r.query) > 0 {
		address += "?" + r.query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, r.method, address, bytes.NewReader(b))
	if err != nil {
		return c.broken(r, errors.New("the API's address is not valid"), false)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json, */*")
	req.Header.Set("User-Agent", "qory-machines-kubernetes")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return c.broken(r, err, true)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return c.refused(r, res)
	}
	if err := read(res.Body); err != nil {
		return c.broken(r, err, true)
	}
	return nil
}

// decode reads an answer of at most maxAnswer bytes into out.
func decode(out any) func(io.Reader) error {
	return func(body io.Reader) error {
		return jsonv2.UnmarshalRead(io.LimitReader(body, maxAnswer), out, lenient)
	}
}

// drain reads an answer that the adapter does not use, so that the next request uses the
// same connection.
func drain(body io.Reader) error {
	_, _ = io.Copy(io.Discard, io.LimitReader(body, maxAnswer))
	return nil
}

// reasonShape is the form of Kubernetes' reasons.
var reasonShape = regexp.MustCompile(`^[A-Za-z]{1,64}$`)

// refused is the error of a request that the API answered with a status other than 2xx.
// For a Secret, its message has Kubernetes' reason and not its message, which can quote
// the request.
func (c *client) refused(r call, res *http.Response) error {
	var st struct {
		Kind    string `json:"kind"`
		Message string `json:"message"`
		Reason  string `json:"reason"`
	}
	b, _ := io.ReadAll(io.LimitReader(res.Body, maxStatus))
	if jsonv2.Unmarshal(b, &st, lenient) != nil || st.Kind != "Status" || !reasonShape.MatchString(st.Reason) {
		st.Message, st.Reason = "", ""
	}
	code := res.StatusCode
	shown := st.Message
	if r.resource == "secrets" || shown == "" {
		shown = st.Reason
	}
	if shown == "" {
		shown = fmt.Sprintf("HTTP status %d", code)
	}
	kind, fix := contracts.FailureOther, "Check the Kubernetes API"
	switch {
	case code == http.StatusUnauthorized:
		where := "in the kubeconfig"
		if c.inCluster {
			where = "in Hive's pod, " + accountFolder + "/token"
		}
		return &callError{code: code, reason: st.Reason, failure: adapterio.Failure{Kind: contracts.FailureDefect,
			Message: "Make a new token for Hive: the Kubernetes API refused the one " + where + "."}}
	case code == http.StatusForbidden && strings.Contains(st.Message, "exceeded quota"):
		kind, fix = contracts.FailureLimit, "Wait until runs end, or raise the quota of the namespace"
	case code == http.StatusForbidden && strings.Contains(st.Message, " cannot "+r.verb+" resource "):
		kind, fix = contracts.FailureDefect, "Give Hive's service account the rights that the README lists, in this namespace"
	case code == http.StatusNotFound && r.verb == "create":
		kind, fix = contracts.FailureDefect, "Set "+namespaceMember+" in "+settingsFile+" to a namespace of the cluster"
	case code == http.StatusBadRequest || code == http.StatusForbidden || code == http.StatusUnprocessableEntity:
		kind, fix = contracts.FailureDefect, "Correct "+settingsFile+" or the namespace's rules"
	case code == http.StatusConflict || code == http.StatusTooManyRequests || code >= 500:
		kind, fix = contracts.FailureRetry, "Check the Kubernetes API if this repeats"
	}
	return &callError{code: code, reason: st.Reason, unsure: code >= 500,
		failure: adapterio.Failure{Kind: kind, Message: c.message(fix, r, shown)}}
}

// broken is the error of a request with no complete answer, for the cause err. sent is
// whether the request may have left.
func (c *client) broken(r call, err error, sent bool) error {
	var address *url.Error
	if errors.As(err, &address) {
		err = address.Err
	}
	var certificate *tls.CertificateVerificationError
	if errors.As(err, &certificate) {
		fix := "Correct certificate-authority-data or tls-server-name in the kubeconfig: "
		if c.inCluster {
			fix = "Correct the certificate of the Kubernetes API, which ca.crt in Hive's pod does not fit: "
		}
		return &callError{failure: adapterio.Failure{Kind: contracts.FailureDefect, Message: c.clean(fix + certificate.Err.Error())}}
	}
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" {
		sent = false
	}
	cause := err.Error()
	if errors.Is(err, context.DeadlineExceeded) {
		cause = "no answer in time"
	}
	kind, fix := contracts.FailureRetry, "Check that Hive reaches the Kubernetes API at "+c.host
	var syntax *jsontext.SyntacticError
	var semantic *jsonv2.SemanticError
	if !errors.Is(err, io.ErrUnexpectedEOF) && (errors.As(err, &syntax) || errors.As(err, &semantic) || errors.Is(err, errKind)) {
		// The error of a decoder can quote the answer.
		kind, fix, cause = contracts.FailureOther, "Check that "+c.host+" is the Kubernetes API", "the answer has another form"
	}
	return &callError{unsure: sent, failure: adapterio.Failure{Kind: kind, Message: c.message(fix, r, cause)}}
}

// errKind is the error of an answer that is not the object of the request.
var errKind = errors.New("the answer has another kind")

// message is the message of a failed request.
func (c *client) message(fix string, r call, cause string) string {
	return c.clean(fix + ": " + r.verb + " " + r.resource + " failed: " + cause)
}

// clean is text on one line, without the token, cut to adapterio.MaxMessage characters.
func (c *client) clean(text string) string {
	text = strings.ReplaceAll(text, c.token, "[token]")
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(text, "\uFFFD"))
	if r := []rune(text); len(r) > adapterio.MaxMessage {
		text = string(r[:adapterio.MaxMessage])
	}
	return text
}

// dryRun is the query of a request that changes nothing.
func dryRun() url.Values { return url.Values{"dryRun": {"All"}} }

// createPod creates the pod of manifest and returns it as the API has it.
func (c *client) createPod(ctx context.Context, manifest object, query url.Values) (pod, error) {
	return c.pod(ctx, call{"create", "pods", http.MethodPost, "/pods", query}, manifest)
}

// getPod reads the pod name.
func (c *client) getPod(ctx context.Context, name string) (pod, error) {
	return c.pod(ctx, call{"get", "pods", http.MethodGet, "/pods/" + name, nil}, nil)
}

// pod sends a request whose answer is a pod.
func (c *client) pod(ctx context.Context, r call, body any) (pod, error) {
	var p pod
	err := c.send(ctx, r, body, func(b io.Reader) error {
		if err := decode(&p)(b); err != nil {
			return err
		}
		if p.Kind != "Pod" || p.Metadata.UID == "" {
			return errKind
		}
		return nil
	})
	return p, err
}

// listPods reads the pods of the pool.
func (c *client) listPods(ctx context.Context, pool string) ([]pod, error) {
	var list struct {
		Kind  string `json:"kind"`
		Items []pod  `json:"items"`
	}
	query := url.Values{"labelSelector": {poolLabel + "=" + pool}}
	err := c.send(ctx, call{"list", "pods", http.MethodGet, "/pods", query}, nil, func(b io.Reader) error {
		if err := decode(&list)(b); err != nil {
			return err
		}
		if list.Kind != "PodList" {
			return errKind
		}
		return nil
	})
	return list.Items, err
}

// createSecret creates the Secret of manifest. It does not use the answer, which has the
// Secret's data.
func (c *client) createSecret(ctx context.Context, manifest object, query url.Values) error {
	return c.send(ctx, call{"create", "secrets", http.MethodPost, "/secrets", query}, manifest, drain)
}

// deletePod deletes the pod name with its grace period, and with uid only when the pod
// has that id.
func (c *client) deletePod(ctx context.Context, name, uid string, query url.Values) error {
	var body any
	if uid != "" {
		body = object{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": object{"uid": uid}}
	}
	return c.send(ctx, call{"delete", "pods", http.MethodDelete, "/pods/" + name, query}, body, drain)
}

// podLog reads the log of a container of the pod name. It returns the last
// adapterio.MaxLog bytes and whether the log is longer.
func (c *client) podLog(ctx context.Context, name, container string) (tail []byte, cut bool, err error) {
	query := url.Values{"container": {container}}
	err = c.send(ctx, call{"get", "pods/log", http.MethodGet, "/pods/" + name + "/log", query}, nil, func(body io.Reader) error {
		chunk := make([]byte, 64<<10)
		for {
			n, err := body.Read(chunk)
			tail = append(tail, chunk[:n]...)
			if len(tail) > 2*adapterio.MaxLog {
				tail, cut = append([]byte(nil), tail[len(tail)-adapterio.MaxLog:]...), true
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				return err
			}
		}
		if len(tail) > adapterio.MaxLog {
			tail, cut = tail[len(tail)-adapterio.MaxLog:], true
		}
		return nil
	})
	return tail, cut, err
}
