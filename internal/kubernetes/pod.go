package kubernetes

import (
	_ "embed"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/qoryai/integrations/contracts"
)

// wall is the program of the pod's first container, which tests that the network lets
// the pod reach the gateway and nothing else. It travels as an argument in the pod, so it
// contains nothing secret. Kubernetes expands $ in an argument, so it contains no $.
//
//go:embed wall.py
var wall string

// The labels of a run pod.
const (
	poolLabel     = "qory.dev/pool"
	dispatchLabel = "qory.dev/dispatch-id"
)

// The containers of a run pod.
const (
	wallContainer = "wall"
	runContainer  = "run"
)

// startDataFile is the file with the start data in the folder of startFolder.
const (
	startDataFile = "start-data"
	startFolder   = "/run/qory-machine-start"
)

// podShape is the name of a run pod, the machine's id. The adapter sends no request for
// another id.
var podShape = regexp.MustCompile(`^dp-[0-9a-z]{16}$`)

// podName is the name of the pod of a dispatch, and of the pod's Secret.
func podName(dispatchID string) string { return strings.Replace(dispatchID, "_", "-", 1) }

// object is a JSON object of a request.
type object = map[string]any

// podManifest is the pod of one run, of exactly the size of spec. The pod's form is the
// one tested with the sandbox that the README names.
func podManifest(s Settings, spec contracts.MachineSpec, pool, dispatchID string) object {
	name := podName(dispatchID)
	size := object{
		"cpu":               fmt.Sprint(spec.VCPUs),
		"memory":            fmt.Sprintf("%dMi", spec.MemoryMiB),
		"ephemeral-storage": fmt.Sprintf("%dGi", spec.DiskGiB),
	}
	// Requests equal limits, so a run gets the size of its machine type, and a full
	// cluster takes no more pods.
	resources := object{"requests": size, "limits": size}
	start := object{"name": "start", "mountPath": startFolder, "readOnly": true}
	podSpec := object{
		"runtimeClassName": s.RuntimeClass,
		// Root in the pod is another user on the node.
		"hostUsers":    false,
		"nodeSelector": object{"kubernetes.io/arch": s.Largest.Arch},
		// A run gets no key to the cluster and no addresses of other services.
		"automountServiceAccountToken": false,
		"enableServiceLinks":           false,
		// A run code works once.
		"restartPolicy": "Never",
		// After SIGTERM, the image pushes the agent's work, which takes over 30 seconds.
		"terminationGracePeriodSeconds": 60,
		// With the cluster's DNS, which the network blocks, a lookup in the pod's Docker
		// waits up to 64 seconds.
		"dnsPolicy": "None",
		"dnsConfig": object{"nameservers": []string{"127.0.0.1"}},
		"initContainers": []object{{
			"name":         wallContainer,
			"image":        s.Image,
			"command":      []string{"python3", "-I", "-c", wall},
			"env":          []object{{"name": "NODE_IP", "valueFrom": object{"fieldRef": object{"fieldPath": "status.hostIP"}}}},
			"resources":    resources,
			"volumeMounts": []object{start},
		}},
		"containers": []object{{
			"name":      runContainer,
			"image":     s.Image,
			"resources": resources,
			"volumeMounts": []object{
				start,
				{"name": "docker", "mountPath": "/var/lib/docker"},
				{"name": "state", "mountPath": "/var/lib/qory-machine"},
			},
		}},
		"volumes": []object{
			{"name": "start", "secret": object{"secretName": name, "defaultMode": 0o400}},
			{"name": "docker", "emptyDir": object{}},
			{"name": "state", "emptyDir": object{}},
		},
	}
	if s.ImagePullSecret != "" {
		podSpec["imagePullSecrets"] = []object{{"name": s.ImagePullSecret}}
	}
	return object{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": object{
			"name":   name,
			"labels": object{poolLabel: pool, dispatchLabel: dispatchID},
		},
		"spec": podSpec,
	}
}

// secretManifest is the Secret of the pod name with the id uid: the files of the folder
// run_files and the start data. The pod is its owner, so Kubernetes removes the Secret
// after the pod.
func secretManifest(name, uid string, files map[string][]byte, startData []byte) object {
	data := object{startDataFile: startData}
	for file, b := range files {
		data[file] = b
	}
	return object{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata": object{
			"name":            name,
			"ownerReferences": []object{{"apiVersion": "v1", "kind": "Pod", "name": name, "uid": uid}},
		},
		"type": "Opaque",
		"data": data,
	}
}

// maxRunFiles is the most bytes of the files of run_files together: a Secret has at most
// 1 MiB, and the start data takes up to contracts.MaxStartData of it.
const maxRunFiles = 1<<20 - contracts.MaxStartData

// fileShape is a file name that a Secret can have.
var fileShape = regexp.MustCompile(`^[-._a-zA-Z0-9]{1,253}$`)

// readRunFiles reads each file of the folder dir, by its name. It skips names that start
// with "..", the links that Kubernetes makes in a mounted folder. Its errors are failures
// of the kind defect and contain no part of a file.
func readRunFiles(dir string) (map[string][]byte, error) {
	failed := func(err error) error {
		cause, path := pathCause(err)
		return defect(fmt.Sprintf("Make the folder run_files of %s and its files readable by uid %d: reading them failed: %v%s", settingsFile, os.Geteuid(), cause, path))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, failed(err)
	}
	files, total := map[string][]byte{}, 0
	for _, e := range entries {
		name := e.Name()
		path := filepath.Join(dir, name)
		if strings.HasPrefix(name, "..") {
			continue
		}
		info, err := os.Stat(path)
		switch {
		case err != nil:
			return nil, failed(err)
		case name == startDataFile:
			return nil, defect("Remove the file " + startDataFile + " from the folder run_files of " + settingsFile + ": the adapter writes that file for each run.")
		case !info.Mode().IsRegular() || !fileShape.MatchString(name):
			return nil, defect("Keep only files in the folder run_files of " + settingsFile + ", with names of letters, digits, hyphens, dots and underscores.")
		}
		f, err := os.Open(path)
		if err != nil {
			return nil, failed(err)
		}
		b, err := io.ReadAll(io.LimitReader(f, int64(maxRunFiles-total)+1))
		f.Close()
		if err != nil {
			return nil, failed(err)
		}
		if total += len(b); total > maxRunFiles {
			return nil, defect("Shorten the files in the folder run_files of " + settingsFile + " to at most 1008 KiB together: a Secret of Kubernetes takes no more.")
		}
		files[name] = b
	}
	return files, nil
}

// pod is the part of a pod that the adapter reads.
type pod struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name    string            `json:"name"`
		UID     string            `json:"uid"`
		Labels  map[string]string `json:"labels"`
		Created time.Time         `json:"creationTimestamp"`
		Deleted time.Time         `json:"deletionTimestamp"`
	} `json:"metadata"`
	Status struct {
		Phase      string `json:"phase"`
		Reason     string `json:"reason"`
		Message    string `json:"message"`
		Conditions []struct {
			Type    string    `json:"type"`
			Status  string    `json:"status"`
			Message string    `json:"message"`
			Changed time.Time `json:"lastTransitionTime"`
		} `json:"conditions"`
		InitContainers []containerStatus `json:"initContainerStatuses"`
		Containers     []containerStatus `json:"containerStatuses"`
	} `json:"status"`
}

// containerStatus is the part of a container's status that the adapter reads.
type containerStatus struct {
	Name  string `json:"name"`
	State struct {
		Waiting *struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"waiting"`
		Running    *struct{} `json:"running"`
		Terminated *struct {
			ExitCode int       `json:"exitCode"`
			Reason   string    `json:"reason"`
			Message  string    `json:"message"`
			Finished time.Time `json:"finishedAt"`
		} `json:"terminated"`
	} `json:"state"`
}

// containers are the statuses of the pod's containers, in the order in which they run.
func (p pod) containers() []containerStatus {
	return append(append([]containerStatus(nil), p.Status.InitContainers...), p.Status.Containers...)
}

// scheduled is whether a node has taken the pod, and else the scheduler's message.
func (p pod) scheduled() (bool, string) {
	for _, c := range p.Status.Conditions {
		if c.Type == "PodScheduled" {
			return c.Status == "True", c.Message
		}
	}
	return false, ""
}

// logGrace is the time after the end of a pod's last container during which list returns
// the pod as running.
const logGrace = 90 * time.Second

// ended is the time at which the pod's last container ended, or the zero time. The run's
// container of an evicted pod can have no time of its end, so ended also reads the
// condition Ready, which turns False when the pod ends. When the run never started, that
// condition is older than the end of the network test.
func (p pod) ended() time.Time {
	var end time.Time
	for _, c := range p.containers() {
		if t := c.State.Terminated; t != nil && t.Finished.After(end) {
			end = t.Finished
		}
	}
	for _, c := range p.Status.Conditions {
		if c.Type == "Ready" && c.Changed.After(end) {
			end = c.Changed
		}
	}
	return end
}

// state is the pod's state in a list answer at the time now. A finished pod counts as
// running until its log was read, 90 seconds: the provisioner reads a running machine's
// log at each watch, a little over 60 seconds apart, and of a stopped machine it uploads
// the copy that it has.
func (p pod) state(now time.Time) string {
	switch {
	case !p.Metadata.Deleted.IsZero():
		return contracts.MachineDeleting
	case p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed":
		if end := p.ended(); end.IsZero() || now.Sub(end) >= logGrace {
			return contracts.MachineStopped
		}
		return contracts.MachineRunning
	case p.Status.Phase == "Running" || p.Status.Phase == "Unknown":
		return contracts.MachineRunning
	}
	return contracts.MachineStarting
}

// evicted is whether Kubernetes evicted the pod.
func (p pod) evicted() bool {
	return p.Status.Phase == "Failed" && p.Status.Reason == "Evicted"
}

// logContainer is the container whose log is the machine's log: wall when the network
// test failed, else run, or "" while run has not started.
func (p pod) logContainer() string {
	for _, c := range p.Status.InitContainers {
		if t := c.State.Terminated; c.Name == wallContainer && t != nil && t.ExitCode != 0 {
			return wallContainer
		}
	}
	for _, c := range p.Status.Containers {
		if c.Name == runContainer && (c.State.Running != nil || c.State.Terminated != nil) {
			return runContainer
		}
	}
	// A pod that ended can have no status of its containers.
	if p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed" {
		return runContainer
	}
	return ""
}

// cause is the line on why Kubernetes ended the pod or cannot start one of its
// containers, or "".
func (p pod) cause() string {
	line := func(fix, reason, message string) string {
		if message == "" {
			return fix + ": " + reason
		}
		return fix + ": " + reason + ": " + message
	}
	const notStarted, ended = "Kubernetes could not start the run", "Kubernetes ended the run"
	if p.Status.Phase == "Failed" && p.Status.Reason != "" {
		return line(ended, p.Status.Reason, p.Status.Message)
	}
	for _, c := range p.containers() {
		if w := c.State.Waiting; w != nil {
			switch w.Reason {
			case "", "PodInitializing", "ContainerCreating":
			default:
				return line(notStarted, w.Reason, w.Message)
			}
		}
		if t := c.State.Terminated; t != nil {
			switch t.Reason {
			case "", "Completed", "Error":
			case "StartError", "ContainerCannotRun":
				return line(notStarted, t.Reason, t.Message)
			default:
				return line(ended, t.Reason, t.Message)
			}
		}
	}
	return ""
}
