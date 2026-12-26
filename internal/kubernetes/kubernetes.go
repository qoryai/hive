// Package kubernetes is the Kubernetes machine adapter, qory-machines-kubernetes: a
// [adapterio.Handler] that makes, lists, reads and deletes pods, one for each run. Each
// command reads the adapter's settings file kubernetes.json and signs in to the
// Kubernetes API with the kubeconfig of the settings, or with the service account of the
// pod that it runs in. A run pod tests its network before the run starts, with the
// program wall.py. The start data and the files of each run are in a Secret whose owner is
// the pod.
package kubernetes

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/qoryai/hive/internal/adapterio"
	"github.com/qoryai/integrations/contracts"
)

// The placeholder values of check, in the shapes of a pool id and a dispatch id. No pod
// has them.
const (
	checkPool       = "np_0000000000000000"
	checkDispatchID = "dp_0000000000000000"
	checkUID        = "00000000-0000-0000-0000-000000000000"
)

// The time limits. The provisioner ends make after 120 seconds and each other command
// after 60.
const (
	// commandTime is the time limit of check, list, log and delete.
	commandTime = 50 * time.Second
	// makeTime is the time limit of the work of make. undoTime comes after it, for the
	// delete of the pod after a failure.
	makeTime = 95 * time.Second
	undoTime = 14 * time.Second
	// requestTime is the time limit of one request, and undoRequestTime of one request
	// of that delete.
	requestTime     = 15 * time.Second
	undoRequestTime = 4 * time.Second
	// roomTime is the time in which a node must take a pod.
	roomTime = 90 * time.Second
	// pollTime is the time between two reads of a pod.
	pollTime = time.Second
)

// Handler runs the commands of the Kubernetes machine adapter.
type Handler struct {
	log    *slog.Logger
	getenv func(string) string
	// account is the folder with the token and the certificate authority of Hive's pod.
	account string
	now     func() time.Time
	// The times of the constants makeTime, undoTime, requestTime, roomTime and pollTime.
	work, undoing, request, room, poll time.Duration
}

var _ adapterio.Handler = (*Handler)(nil)

// New returns the handler. It writes its log lines to stderr.
func New(stderr io.Writer) *Handler {
	return &Handler{
		log:     slog.New(slog.NewTextHandler(stderr, nil)),
		getenv:  os.Getenv,
		account: accountFolder,
		now:     time.Now,
		work:    makeTime, undoing: undoTime, request: requestTime, room: roomTime, poll: pollTime,
	}
}

// open reads the settings file at path and returns the client of its settings.
func (h *Handler) open(path string) (Settings, *client, error) {
	s, err := ReadSettings(path)
	if err != nil {
		return s, nil, err
	}
	c, err := h.connect(s)
	return s, c, err
}

// Check reads the settings, the access and the files of run_files, and shows with
// requests that change nothing that the cluster takes the pod of the largest machine and
// a Secret of the largest size, and that Hive has each right that the adapter uses. It
// makes no machine. The answer has one offer, the largest machine, because Qory Apiary
// uses offers only to test whether one fits. Check does not show that the image can be
// pulled, that the network blocks run pods, or that a node is large enough: Hive has no
// right to read these.
func (h *Handler) Check(ctx context.Context, path string, _ contracts.MachinesCheck) (contracts.MachinesCheckAnswer, error) {
	none := contracts.MachinesCheckAnswer{}
	ctx, cancel := context.WithTimeout(ctx, commandTime)
	defer cancel()
	s, c, err := h.open(path)
	if err != nil {
		return none, err
	}
	files, err := readRunFiles(s.RunFiles)
	if err != nil {
		return none, err
	}
	if _, err := c.createPod(ctx, podManifest(s, s.Largest, checkPool, checkDispatchID, rand.Text()), dryRun()); err != nil {
		return none, err
	}
	name := podName(checkDispatchID)
	if err := c.createSecret(ctx, secretManifest(name, checkUID, files, make([]byte, contracts.MaxStartData)), dryRun()); err != nil {
		return none, err
	}
	if _, err := c.listPods(ctx, checkPool); err != nil {
		return none, err
	}
	// Kubernetes checks the right before it looks for the pod, so NotFound shows the right.
	for _, probe := range []func() error{
		func() error { _, err := c.getPod(ctx, name); return err },
		func() error { _, _, err := c.podLog(ctx, name, runContainer); return err },
		func() error { return c.deletePod(ctx, name, "", dryRun()) },
	} {
		if err := probe(); err != nil && !failedWith(err, reasonNotFound) {
			return none, err
		}
	}
	return contracts.MachinesCheckAnswer{Offers: []contracts.MachineSpec{s.Largest}}, nil
}

// Make creates the pod of the dispatch, of exactly the size of the request's machine
// spec, then its Secret with the start data and the files of run_files, and returns the
// pod's name once a node has taken the pod. The pod's name comes from the dispatch id, so
// a second make finds the pod of the first, creates the Secret when it is missing, and
// never replaces it. When no node takes the pod in 90 seconds, Make fails with the kind
// limit. A spec that the largest machine does not fit is a defect, with no request.
//
// After a failure, Make deletes the pod that it created, also when its context has ended,
// and never one that another make created.
func (h *Handler) Make(ctx context.Context, path string, req contracts.MachinesMake, startData []byte) (contracts.MachinesMakeAnswer, error) {
	none := contracts.MachinesMakeAnswer{}
	work, cancel := context.WithTimeout(ctx, h.work)
	defer cancel()
	s, c, err := h.open(path)
	if err != nil {
		return none, err
	}
	if want := req.MachineSpec; !s.Largest.Fits(want) {
		virt := ""
		if want.Virtualization {
			virt = ", with virtualization"
		}
		return none, defect(fmt.Sprintf("Run check again, or report this defect in the provisioner: %s in %s does not fit %d vCPUs, %d MiB, %d GiB, %s%s", largestMember, settingsFile, want.VCPUs, want.MemoryMiB, want.DiskGiB, want.Arch, virt))
	}
	files, err := readRunFiles(s.RunFiles)
	if err != nil {
		return none, err
	}
	name, mark := podName(req.DispatchID), rand.Text()
	p, err := c.createPod(work, podManifest(s, req.MachineSpec, req.Pool, req.DispatchID, mark), nil)
	mine := err == nil
	if failedWith(err, reasonExists) {
		if p, err = c.getPod(work, name); failedWith(err, reasonNotFound) {
			return none, errDeleted
		}
	}
	if err != nil {
		var e *callError
		if errors.As(err, &e) && e.unsure {
			h.undo(ctx, c, name, "", mark)
		}
		return none, err
	}
	if err := h.complete(ctx, work, c, p, secretManifest(name, p.Metadata.UID, files, startData)); err != nil {
		if mine {
			h.undo(ctx, c, name, p.Metadata.UID, mark)
		}
		return none, err
	}
	return contracts.MachinesMakeAnswer{ID: name}, nil
}

// errDeleted is the failure of a make whose pod was deleted by another program.
var errDeleted = &adapterio.Failure{Kind: contracts.FailureRetry, Message: "Find out what deletes run pods if this repeats: the pod was deleted before the run started."}

// complete creates the Secret of the pod p when it is missing, and waits until a node has
// taken p. work ends no later than ctx.
func (h *Handler) complete(ctx, work context.Context, c *client, p pod, secret object) error {
	if !p.Metadata.Deleted.IsZero() {
		return errDeleted
	}
	if err := c.createSecret(work, secret, nil); err != nil && !failedWith(err, reasonExists) {
		return err
	}
	room, cancel := context.WithTimeout(work, h.room)
	defer cancel()
	// last is the error of the last read of the pod, when a later one may succeed.
	var last error
	for {
		done, message := p.scheduled()
		if done {
			return nil
		}
		select {
		case <-room.Done():
			switch {
			case ctx.Err() != nil:
				return &adapterio.Failure{Kind: contracts.FailureRetry, Message: "Run the command again: make ended before a node took the pod."}
			case last != nil:
				return last
			}
			return &adapterio.Failure{Kind: contracts.FailureLimit, Message: c.clean("Wait until runs end, lower the pool's Machine limit, or add a node: no node took the pod in 90 seconds: " + cmp.Or(message, "Kubernetes gives no reason"))}
		case <-time.After(h.poll):
		}
		next, err := c.getPod(room, p.Metadata.Name)
		var e *adapterio.Failure
		switch {
		case err != nil && room.Err() != nil:
			// The wait ended during the read, so the pod is as the last read shows it.
		case failedWith(err, reasonNotFound):
			return errDeleted
		case errors.As(err, &e) && e.Kind == contracts.FailureRetry:
			last = err
		case err != nil:
			return err
		case next.Metadata.UID != p.Metadata.UID || !next.Metadata.Deleted.IsZero():
			return errDeleted
		default:
			p, last = next, nil
		}
	}
}

// undo deletes the pod name that this make created. Without a uid, the answer to the
// create was lost, and undo first reads the pod and deletes it only when its annotation is
// mark. The delete is for the pod's id, so it never deletes a later pod of that name. undo
// has a time limit of its undoing time, also when ctx has ended, and tries again until
// then.
func (h *Handler) undo(ctx context.Context, c *client, name, uid, mark string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), h.undoing)
	defer cancel()
	short := *c
	short.timeout = min(c.timeout, undoRequestTime)
	for {
		var err error
		if uid == "" {
			var p pod
			p, err = short.getPod(ctx, name)
			if err == nil && p.Metadata.Annotations[makeAnnotation] != mark {
				return
			}
			if err == nil {
				uid = p.Metadata.UID
			}
		}
		if err == nil {
			err = short.deletePod(ctx, name, uid, nil)
		}
		if err == nil || failedWith(err, reasonNotFound) || failedWith(err, reasonConflict) {
			return
		}
		select {
		case <-ctx.Done():
			h.log.Warn("Delete the pod if it stays: make failed, and the delete of the pod that it created failed too", "pod", name, "error", err)
			return
		case <-time.After(h.poll):
		}
	}
}

// List lists the pool's pods, with the state of [pod.state] and the time of their
// creation. It leaves out a pod whose labels are not those of a run pod and a pod with no
// time of creation, each with a log line.
func (h *Handler) List(ctx context.Context, path string, req contracts.MachinesList) (contracts.MachinesListAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTime)
	defer cancel()
	_, c, err := h.open(path)
	if err != nil {
		return contracts.MachinesListAnswer{}, err
	}
	pods, err := c.listPods(ctx, req.Pool)
	if err != nil {
		return contracts.MachinesListAnswer{}, err
	}
	a := contracts.MachinesListAnswer{Machines: []contracts.Machine{}}
	for _, p := range pods {
		id := p.Metadata.Labels[dispatchLabel]
		if adapterio.CheckDispatchID(id) != nil || podName(id) != p.Metadata.Name {
			h.log.Warn("Remove the label "+poolLabel+" from the pod: list leaves out a pod whose name does not fit a dispatch id in the label "+dispatchLabel, "pod", p.Metadata.Name)
			continue
		}
		if p.Metadata.Created.IsZero() {
			h.log.Warn("Check the pod in Kubernetes: list leaves out a pod with no time of creation", "pod", p.Metadata.Name)
			continue
		}
		a.Machines = append(a.Machines, contracts.Machine{ID: p.Metadata.Name, DispatchID: id, State: p.state(h.now()), Started: contracts.FormatTime(p.Metadata.Created)})
	}
	return a, nil
}

// Log reads the log of the run, or of the network test when that failed, and keeps the
// end that fits a log answer, as adapterio.LogAnswer cuts it. The log is empty before the
// run starts. When Kubernetes ended the pod or cannot start it, the last line is the
// cause; it is the whole log when Kubernetes has no log of the pod any more.
func (h *Handler) Log(ctx context.Context, path string, req contracts.MachinesLog) (contracts.MachinesLogAnswer, error) {
	none := contracts.MachinesLogAnswer{}
	ctx, cancel := context.WithTimeout(ctx, commandTime)
	defer cancel()
	_, c, err := h.open(path)
	if err != nil {
		return none, err
	}
	if !podShape.MatchString(req.ID) {
		return none, &adapterio.Failure{Kind: contracts.FailureOther, Message: "Check " + settingsFile + " and the pool: the machine's id is not the name of a run pod."}
	}
	p, err := c.getPod(ctx, req.ID)
	if err != nil {
		return none, err
	}
	cause := p.cause()
	var tail []byte
	var cut bool
	if container := p.logContainer(); container != "" {
		tail, cut, err = c.podLog(ctx, req.ID, container)
		var e *callError
		if err != nil && cause != "" && errors.As(err, &e) && (e.code == 400 || e.code == 404 || e.code >= 500) {
			// The pod's node has no log of it any more.
			tail, cut, err = nil, true, nil
		}
		if err != nil {
			return none, err
		}
	}
	text := string(tail)
	if cause != "" {
		if text != "" && !strings.HasSuffix(text, "\n") {
			text += "\n"
		}
		text += c.clean(cause) + "\n"
	}
	return adapterio.LogAnswer(text, cut), nil
}

// Delete deletes the pod with its grace period and does not wait for its end. Kubernetes
// then removes the pod's Secret. A pod that does not exist, and an id that is not the name
// of a run pod, return gone.
func (h *Handler) Delete(ctx context.Context, path string, req contracts.MachinesDelete) (contracts.MachinesDeleteAnswer, error) {
	ctx, cancel := context.WithTimeout(ctx, commandTime)
	defer cancel()
	_, c, err := h.open(path)
	if err != nil {
		return contracts.MachinesDeleteAnswer{}, err
	}
	gone := contracts.MachinesDeleteAnswer{State: contracts.MachineGone}
	if !podShape.MatchString(req.ID) {
		return gone, nil
	}
	switch err := c.deletePod(ctx, req.ID, "", nil); {
	case failedWith(err, reasonNotFound):
		return gone, nil
	case err != nil:
		return contracts.MachinesDeleteAnswer{}, err
	}
	return contracts.MachinesDeleteAnswer{State: contracts.MachineDeleting}, nil
}
