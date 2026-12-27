package loop_test

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/qoryai/hive/internal/adapter"
	"github.com/qoryai/hive/internal/adapterio"
	"github.com/qoryai/hive/internal/journal"
	"github.com/qoryai/hive/internal/loop"
	"github.com/qoryai/integrations/contracts"
)

// dispatched is the dispatched entry of the dispatch id and the machine id.
func dispatched(id, machine string) journal.Entry {
	return journal.Entry{DispatchID: id, Phase: journal.PhaseDispatched, MachineID: machine, MaxLifetimeMinutes: lifetime}
}

// typed is e with the machine type of the fake adapter's machines.
func typed(e journal.Entry) journal.Entry {
	e.MachineType = madeType
	return e
}

// deleting is the entry of the dispatch id in the phase deleting, with the machine id.
func deleting(id, machine string) journal.Entry {
	return journal.Entry{DispatchID: id, Phase: journal.PhaseDeleting, MachineID: machine, MaxLifetimeMinutes: lifetime}
}

// TestTheWatchSendsDispatchedAgain sends dispatched for each dispatched machine at
// each watch, reads the log of each machine, and changes nothing else.
func TestTheWatchSendsDispatchedAgain(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.claim(newClaim(dispatchA))
	h.claim(newClaim(dispatchB))
	h.apiary.takeCalls()
	h.machines.takeCalls()
	for range 2 {
		h.tick()
		equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{
			"dispatched " + dispatchA + " " + machineID(1) + " " + madeType,
			"dispatched " + dispatchB + " " + machineID(2) + " " + madeType,
		})
		equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "log " + machineID(2)})
		equal(t, "the journal", h.entries(), []journal.Entry{typed(dispatched(dispatchA, machineID(1))), typed(dispatched(dispatchB, machineID(2)))})
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestA410KeepsTheMachineUntilItStops keeps a running machine whose repeated
// dispatched returns 410 gone, and keeps the other machine. Each watch reads the log of
// each running machine. At the watch where the machine is stopped, the log read while
// it ran is uploaded, the machine is deleted and gone is sent, with no dispatched.
func TestA410KeepsTheMachineUntilItStops(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.claim(newClaim(dispatchA))
	h.claim(newClaim(dispatchB))
	h.apiary.takeCalls()
	h.machines.takeCalls()
	h.apiary.setDispatched(dispatchA, fmt.Errorf("Qory Apiary answered: %w", loop.ErrGone))
	h.machines.setLogAnswers(logAnswer{text: "the end of the run\n"})
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{
		"dispatched " + dispatchA + " " + machineID(1) + " " + madeType,
		"dispatched " + dispatchB + " " + machineID(2) + " " + madeType,
	})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "log " + machineID(2)})
	equal(t, "the journal", h.entries(), []journal.Entry{typed(dispatched(dispatchA, machineID(1))), typed(dispatched(dispatchB, machineID(2)))})
	if len(h.find("the dispatch ended, and the machine stays until it stops")) != 1 {
		t.Error("the log has no line for the machine that stays")
	}
	h.stopped(machineID(1))
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{
		"machine-log " + dispatchA + " false",
		"machine-end " + dispatchA + " gone",
		"dispatched " + dispatchB + " " + machineID(2) + " " + madeType,
	})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "delete " + machineID(1), "log " + machineID(2)})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchA, "the end of the run\n", false}})
	equal(t, "the journal", h.entries(), []journal.Entry{typed(dispatched(dispatchB, machineID(2)))})
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestA410CleansUpAfterTheStopWait keeps a machine that still runs after its
// dispatched returned 410 gone, and reads its log at each watch, until StopWait has
// passed since the first 410. At that watch, the log read before dispatched is
// uploaded, the machine is deleted and gone is sent.
func TestA410CleansUpAfterTheStopWait(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.claim(newClaim(dispatchA))
	h.apiary.takeCalls()
	h.machines.takeCalls()
	h.apiary.setDispatched(dispatchA, loop.ErrGone)
	for range loop.StopWait / loop.WatchInterval {
		h.tick()
		equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"dispatched " + dispatchA + " " + machineID(1) + " " + madeType})
		equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1)})
		equal(t, "the journal", h.entries(), []journal.Entry{typed(dispatched(dispatchA, machineID(1)))})
	}
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{
		"dispatched " + dispatchA + " " + machineID(1) + " " + madeType,
		"machine-log " + dispatchA + " false",
		"machine-end " + dispatchA + " gone",
	})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "log " + machineID(1), "delete " + machineID(1)})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchA, "boot\n", false}})
	equal(t, "the journal", h.entries(), nil)
	if len(h.find("the dispatch ended")) != 1 {
		t.Error("the log has no line for the ended dispatch")
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAStoppedMachineIsCleanedUp cleans up a stopped machine without sending
// dispatched.
func TestAStoppedMachineIsCleanedUp(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.claim(newClaim(dispatchA))
	h.apiary.takeCalls()
	h.machines.takeCalls()
	h.machines.setState(machineID(1), contracts.MachineStopped)
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-log " + dispatchA + " false", "machine-end " + dispatchA + " gone"})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "delete " + machineID(1)})
	equal(t, "the journal", h.entries(), nil)
	lines := h.find("the machine stopped")
	if len(lines) != 1 || lines[0]["state"] != "stopped" || lines[0]["machine_id"] != machineID(1) || lines[0]["dispatch_id"] != dispatchA {
		t.Errorf("the log lines are %v", lines)
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAnEntryWhoseMachineIsDeletingIsCleanedUp sends delete with no read of the log,
// and removes the entry once delete returns gone.
func TestAnEntryWhoseMachineIsDeletingIsCleanedUp(t *testing.T) {
	h := newHarness(t)
	h.setEntries(dispatched(dispatchA, "i-a"))
	h.machines.add("i-a", dispatchA, contracts.MachineRunning, epoch)
	h.start()
	h.machines.setState("i-a", contracts.MachineDeleting)
	h.machines.takeCalls()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-end " + dispatchA + " gone"})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"delete i-a"})
	equal(t, "the journal", h.entries(), nil)
	lines := h.find("the machine is deleting")
	if len(lines) != 1 || lines[0]["state"] != "deleting" {
		t.Errorf("the log lines are %v", lines)
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// ticksInGrace is the number of watches inside the list grace of a make at the start
// of a test: the watches at 60 s to 300 s.
const ticksInGrace = int(loop.ListGrace / loop.WatchInterval)

// TestANotListedMachineIsKeptInsideTheGrace keeps the entry of a made machine that the
// adapter's list does not contain, for 5 minutes after the make, and sends dispatched
// for it at each watch.
func TestANotListedMachineIsKeptInsideTheGrace(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.claim(newClaim(dispatchA))
	h.machines.drop(machineID(1))
	h.apiary.takeCalls()
	h.machines.takeCalls()
	for range ticksInGrace {
		h.tick()
		equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"dispatched " + dispatchA + " " + machineID(1) + " " + madeType})
		equal(t, "the adapter's calls", h.machines.takeCalls(), nil)
		equal(t, "the journal", h.entries(), []journal.Entry{typed(dispatched(dispatchA, machineID(1)))})
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestANotListedMachineIsCleanedUpAfterTheGrace sends delete at the first watch more
// than 5 minutes after the make, and after the start for an entry that the journal
// had at the start, with no read of the log. Delete returns gone for an id that the
// vendor does not know, so the entries leave.
func TestANotListedMachineIsCleanedUpAfterTheGrace(t *testing.T) {
	h := newHarness(t)
	h.setEntries(dispatched(dispatchB, "i-b"))
	h.start()
	h.claim(newClaim(dispatchA))
	h.machines.drop(machineID(1))
	for range ticksInGrace {
		h.tick()
	}
	equal(t, "the journal", h.entries(), []journal.Entry{dispatched(dispatchB, "i-b"), typed(dispatched(dispatchA, machineID(1)))})
	h.apiary.takeCalls()
	h.machines.takeCalls()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-end " + dispatchB + " gone", "machine-end " + dispatchA + " gone"})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"delete i-b", "delete " + machineID(1)})
	equal(t, "the journal", h.entries(), nil)
	lines := h.find("the machine is still not listed 5 minutes after its make")
	if len(lines) != 2 || lines[0]["dispatch_id"] != dispatchB || lines[1]["dispatch_id"] != dispatchA {
		t.Errorf("the log lines are %v", lines)
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAMachineListedLateIsNotAStray lists a made machine only from the second watch
// on. The loop keeps its entry, never deletes the machine, and keeps reading its log
// and sending dispatched once it is listed.
func TestAMachineListedLateIsNotAStray(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.claim(newClaim(dispatchA))
	h.machines.drop(machineID(1))
	h.apiary.takeCalls()
	h.machines.takeCalls()
	h.tick()
	h.machines.add(machineID(1), dispatchA, contracts.MachineRunning, epoch)
	for range ticksInGrace + 2 {
		h.tick()
	}
	equal(t, "the adapter's calls", h.machines.takeCalls(), slices.Repeat([]string{"log " + machineID(1)}, ticksInGrace+2))
	calls := h.apiary.takeCalls()
	if len(calls) != ticksInGrace+3 || slices.ContainsFunc(calls, func(c string) bool { return c != "dispatched "+dispatchA+" "+machineID(1)+" "+madeType }) {
		t.Errorf("Qory Apiary's calls are %q", calls)
	}
	equal(t, "the journal", h.entries(), []journal.Entry{typed(dispatched(dispatchA, machineID(1)))})
	if n := len(h.find("found a machine with no journal entry")); n != 0 {
		t.Errorf("the log has %d lines for a stray", n)
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAMachinePastItsLifetimeIsCleanedUp cleans up a machine that has run longer than
// its lifetime and 15 minutes, counted from its start time in the list, and sends
// dispatched for a machine that is exactly at that bound.
func TestAMachinePastItsLifetimeIsCleanedUp(t *testing.T) {
	h := newHarness(t)
	short := func(e journal.Entry) journal.Entry { e.MaxLifetimeMinutes = 15; return e }
	h.setEntries(short(dispatched(dispatchA, "i-a")), short(dispatched(dispatchB, "i-b")))
	// The watch runs at epoch + 60 s. The bound is the start time + 30 minutes.
	at := epoch.Add(loop.WatchInterval - 30*time.Minute)
	h.machines.add("i-a", dispatchA, contracts.MachineRunning, at.Add(-time.Second))
	h.machines.add("i-b", dispatchB, contracts.MachineRunning, at)
	h.start()
	h.machines.takeCalls()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{
		"machine-log " + dispatchA + " false",
		"machine-end " + dispatchA + " gone",
		"dispatched " + dispatchB + " i-b -",
	})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-a", "log i-a", "delete i-a", "log i-b"})
	equal(t, "the journal", h.entries(), []journal.Entry{short(dispatched(dispatchB, "i-b"))})
	lines := h.find("the machine ran longer than its lifetime and 15 minutes")
	if len(lines) != 1 || lines[0]["machine_id"] != "i-a" || lines[0]["level"] != "WARN" {
		t.Errorf("the log lines are %v", lines)
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAStrayIsCleanedUp cleans up a listed machine whose dispatch id has no journal
// entry and whose dispatch ended, once it stops, with its dispatch_id as the dispatch
// id, and leaves a
// deleting stray whose dispatch_id is not a dispatch id as it is, with no entry and no
// machine-end.
func TestAStrayIsCleanedUp(t *testing.T) {
	h := newHarness(t)
	h.machines.logText = "stray log"
	h.apiary.setDispatched(dispatchC, loop.ErrGone)
	h.start()
	h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch)
	h.machines.add("i-d", "not-a-dispatch", contracts.MachineDeleting, epoch)
	h.machines.takeCalls()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s")})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	h.stopped("i-s")
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-log " + dispatchC + " false", "machine-end " + dispatchC + " gone"})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s", "delete i-s"})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchC, "stray log", false}})
	equal(t, "the journal", h.entries(), nil)
	lines := h.find("found a machine with no journal entry")
	if len(lines) != 1 || lines[0]["dispatch_id"] != dispatchC || lines[0]["machine_id"] != "i-s" || lines[0]["state"] != "running" {
		t.Errorf("the log lines are %v", lines)
	}
	// The other stray is deleting, so the next watch leaves it too.
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAMachineInFlightIsNotAStray runs a watch while a make is in flight and the
// adapter already lists its machine. The claimed entry keeps the machine, and the
// claim path then records it.
func TestAMachineInFlightIsNotAStray(t *testing.T) {
	h := newHarness(t)
	h.machines.makeStarted = make(chan struct{})
	h.machines.makeGate = make(chan struct{})
	h.start()
	h.send(claimResult{claim: newClaim(dispatchA), ok: true})
	select {
	case <-h.machines.makeStarted:
	case <-time.After(patience):
		t.Fatal("the make did not start")
	}
	h.machines.add("i-early", dispatchA, contracts.MachineStarting, epoch)
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"check"})
	close(h.machines.makeGate)
	h.idle()
	equal(t, "the journal", h.entries(), []journal.Entry{typed(dispatched(dispatchA, "i-early"))})
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAFailedDeleteIsTriedAgain moves the entry to the phase deleting after a failed
// delete. The next watch deletes the machine again, without a second upload of its log.
func TestAFailedDeleteIsTriedAgain(t *testing.T) {
	h := newHarness(t)
	h.machines.logText = "log"
	h.machines.deleteErr = []error{&adapter.Error{Command: "delete", Kind: contracts.FailureRetry, Message: "Try again later: the vendor throttled the call"}}
	h.start()
	h.claim(newClaim(dispatchA))
	h.machines.setState(machineID(1), contracts.MachineStopped)
	h.apiary.takeCalls()
	h.machines.takeCalls()
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "delete " + machineID(1)})
	equal(t, "the journal", h.entries(), []journal.Entry{typed(deleting(dispatchA, machineID(1)))})
	lines := h.find("deleting a machine failed")
	if len(lines) != 1 || !strings.HasPrefix(lines[0]["error"].(string), "Try again later") {
		t.Errorf("the log lines are %v", lines)
	}
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"delete " + machineID(1)})
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{
		"machine-log " + dispatchA + " false",
		"machine-end " + dispatchA + " delete_failed",
		"machine-end " + dispatchA + " gone",
	})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAFailedReadOfTheLogDeletesTheMachine fails the log's read. The machine is
// deleted and the entry removed all the same.
func TestAFailedReadOfTheLogDeletesTheMachine(t *testing.T) {
	h := newHarness(t)
	h.machines.logErr = &adapter.Error{Command: "log", Kind: contracts.FailureOther, Message: "Check the vendor"}
	h.apiary.setDispatched(dispatchA, loop.ErrGone)
	h.start()
	h.claim(newClaim(dispatchA))
	h.stopped(machineID(1))
	if len(h.apiary.uploads) != 0 {
		t.Errorf("the uploads are %v", h.apiary.uploads)
	}
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{
		"check",
		"make " + dispatchA + " " + pool,
		"log " + machineID(1),
		"delete " + machineID(1),
	})
	equal(t, "the journal", h.entries(), nil)
	if len(h.find("reading a machine's log failed")) != 1 {
		t.Error("the log has no line for the failed read")
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAnEmptyLogIsReadAgain reads the log of a machine whose dispatch ended, once it
// stops. While the reads return an empty log, the loop deletes nothing and reads the
// log again at the next watch, at most 3 reads in all, and then uploads the log and
// deletes the machine. The watch does not wait for the next read.
func TestAnEmptyLogIsReadAgain(t *testing.T) {
	for _, c := range []struct {
		name  string
		texts []string
		want  string
	}{
		{"second read", []string{"", "late boot\n"}, "late boot\n"},
		{"no output", []string{"", "", ""}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			for _, text := range c.texts {
				h.machines.logAnswers = append(h.machines.logAnswers, logAnswer{text: text})
			}
			h.apiary.setDispatched(dispatchA, loop.ErrGone)
			h.start()
			h.claim(newClaim(dispatchA))
			h.stopped(machineID(1))
			for range len(c.texts) - 1 {
				equal(t, "the machine logs", h.apiary.takeUploads(), nil)
				h.tick()
			}
			equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchA, c.want, false}})
			reads := slices.Repeat([]string{"log " + machineID(1)}, len(c.texts))
			equal(t, "the adapter's calls", h.machines.takeCalls(), slices.Concat([]string{"check", "make " + dispatchA + " " + pool}, reads, []string{"delete " + machineID(1)}))
			if got := len(h.find("the machine's log is empty, and the next watch reads it again")); got != len(c.texts)-1 {
				t.Errorf("the log has %d lines for an empty read, want %d", got, len(c.texts)-1)
			}
			if err := h.stop(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAStrayWithAnEmptyLogIsReadAgain leaves a stray whose dispatch_id is not a
// dispatch id while its log is empty, reads the log again at each next watch, and at
// the third empty read uploads the empty log and deletes the stray.
func TestAStrayWithAnEmptyLogIsReadAgain(t *testing.T) {
	h := newHarness(t)
	h.machines.logText = ""
	h.start()
	h.machines.add("i-s", "not-a-dispatch", contracts.MachineRunning, epoch)
	h.machines.takeCalls()
	for range loop.EmptyLogReads - 1 {
		h.tick()
		equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	}
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s", "delete i-s"})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{"not-a-dispatch", "", false}})
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAStrayThatLeavesTheListLosesItsEmptyReads drops the count of empty reads of a
// stray that is no longer listed, so a stray listed again gets EmptyLogReads reads
// before its delete.
func TestAStrayThatLeavesTheListLosesItsEmptyReads(t *testing.T) {
	h := newHarness(t)
	h.machines.logText = ""
	h.start()
	stray := contracts.Machine{ID: "i-s", DispatchID: "not-a-dispatch", State: contracts.MachineRunning}
	h.machines.add(stray.ID, stray.DispatchID, stray.State, epoch)
	h.machines.takeCalls()
	h.tick()
	h.machines.drop("i-s")
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	h.machines.add(stray.ID, stray.DispatchID, stray.State, epoch)
	for range loop.EmptyLogReads - 1 {
		h.tick()
		equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	}
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s", "delete i-s"})
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestTheLogReadWhileTheMachineRunsIsUploaded uploads the log that a watch read while
// the machine ran, with its truncated mark, once the machine stops. The adapter does not
// mark the log of the stopped machine final, as EC2, so that log, which contains only the
// boot, is not uploaded.
func TestTheLogReadWhileTheMachineRunsIsUploaded(t *testing.T) {
	h := newHarness(t)
	h.machines.setLogAnswers(logAnswer{text: "the end of the run\n", truncated: true})
	h.start()
	h.claim(newClaim(dispatchA))
	h.apiary.takeCalls()
	h.machines.takeCalls()
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1)})
	h.stopped(machineID(1))
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "delete " + machineID(1)})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchA, "the end of the run\n", true}})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAnEmptyOrFailedReadKeepsTheEarlierLog keeps the log read while the machine ran
// when a later read returns an empty log or fails. Neither read is logged, and the
// upload once the machine stops is the earlier log.
func TestAnEmptyOrFailedReadKeepsTheEarlierLog(t *testing.T) {
	h := newHarness(t)
	h.machines.setLogAnswers(
		logAnswer{text: "the end of the run\n"},
		logAnswer{text: ""},
		logAnswer{err: errors.New("the vendor did not answer")},
	)
	h.start()
	h.claim(newClaim(dispatchA))
	h.machines.takeCalls()
	for range 3 {
		h.tick()
		equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1)})
	}
	h.stopped(machineID(1))
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "delete " + machineID(1)})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchA, "the end of the run\n", false}})
	if n := len(h.find("reading a machine's log failed")) + len(h.find("the machine's log is empty, and the next watch reads it again")); n != 0 {
		t.Errorf("the log has %d lines for a read while the machine ran", n)
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAFinalLogIsUploadedInPlaceOfTheEarlierOne uploads the log of a stopped machine that
// the adapter marks final in place of the one read while the machine ran, when it has
// text. A failed read keeps the earlier log and writes one log line. An empty read keeps it
// too, and does not leave the machine for the next watch.
func TestAFinalLogIsUploadedInPlaceOfTheEarlierOne(t *testing.T) {
	const earlier = "the run works\n"
	for name, c := range map[string]struct {
		last  logAnswer
		want  upload
		warns int
	}{
		"final":       {logAnswer{text: "the end of the run\n", truncated: true, final: true}, upload{dispatchA, "the end of the run\n", true}, 0},
		"final empty": {logAnswer{final: true}, upload{dispatchA, earlier, false}, 0},
		"not final":   {logAnswer{text: "boot\n"}, upload{dispatchA, earlier, false}, 0},
		"empty":       {logAnswer{}, upload{dispatchA, earlier, false}, 0},
		"failed":      {logAnswer{final: true, err: errors.New("the vendor did not answer")}, upload{dispatchA, earlier, false}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.machines.setLogAnswers(logAnswer{text: earlier}, c.last)
			h.start()
			h.claim(newClaim(dispatchA))
			h.tick()
			h.machines.takeCalls()
			h.stopped(machineID(1))
			equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "delete " + machineID(1)})
			equal(t, "the machine logs", h.apiary.takeUploads(), []upload{c.want})
			equal(t, "the journal", h.entries(), nil)
			if n := len(h.find("reading a machine's log failed")); n != c.warns {
				t.Errorf("the log has %d lines for a failed read, want %d", n, c.warns)
			}
			if err := h.stop(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAFinalLogIsReadOnce fails the uploads of a final log. The next watches upload the
// same log with no read, which could fail, also when no watch read the log while the
// machine ran.
func TestAFinalLogIsReadOnce(t *testing.T) {
	for _, earlier := range []string{"the run works\n", ""} {
		h := newHarness(t)
		h.apiary.logErr = errors.New("no answer from Qory Apiary")
		h.machines.setLogAnswers(logAnswer{text: earlier}, logAnswer{text: "the end of the run\n", final: true})
		h.start()
		h.claim(newClaim(dispatchA))
		h.tick()
		h.machines.takeCalls()
		h.stopped(machineID(1))
		for range loop.LogUploads - 1 {
			h.tick()
		}
		equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "delete " + machineID(1)})
		equal(t, "the machine logs", h.apiary.takeUploads(), slices.Repeat([]upload{{dispatchA, "the end of the run\n", false}}, loop.LogUploads))
		if err := h.stop(); err != nil {
			t.Error(err)
		}
	}
}

// TestAStoppedMachineWithNoKeptLogIsReadOnce reads the log of a stopped machine once
// when each read while it ran returned an empty log or failed, and uploads that log.
func TestAStoppedMachineWithNoKeptLogIsReadOnce(t *testing.T) {
	h := newHarness(t)
	h.machines.setLogAnswers(logAnswer{text: ""}, logAnswer{err: errors.New("the vendor did not answer")})
	h.start()
	h.claim(newClaim(dispatchA))
	h.tick()
	h.tick()
	h.machines.takeCalls()
	h.stopped(machineID(1))
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "delete " + machineID(1)})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchA, "boot\n", false}})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestTheKeptLogIsDroppedAfterTheUpload uploads the log read while the machine ran,
// and then drops it: a later stray with the same machine id gets a read of its log.
func TestTheKeptLogIsDroppedAfterTheUpload(t *testing.T) {
	h := newHarness(t)
	h.machines.setLogAnswers(logAnswer{text: "the end of the run\n"})
	h.start()
	h.claim(newClaim(dispatchA))
	h.tick()
	h.stopped(machineID(1))
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchA, "the end of the run\n", false}})
	h.machines.add(machineID(1), dispatchC, contracts.MachineStopped, epoch)
	h.machines.takeCalls()
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + machineID(1), "delete " + machineID(1)})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchC, "boot\n", false}})
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestTheKeptLogIsDroppedWhenTheMachineLeaves drops the log read from a running stray
// once the list no longer has the stray: when the list has the machine id again,
// stopped, the cleanup reads its log.
func TestTheKeptLogIsDroppedWhenTheMachineLeaves(t *testing.T) {
	h := newHarness(t)
	h.apiary.setDispatched(dispatchC, errors.New("no answer from Qory Apiary"))
	h.machines.setLogAnswers(logAnswer{text: "the run of the stray\n"})
	h.start()
	h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch)
	h.tick()
	h.machines.drop("i-s")
	h.tick()
	h.machines.add("i-s", dispatchC, contracts.MachineStopped, epoch)
	h.machines.takeCalls()
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s", "delete i-s"})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchC, "boot\n", false}})
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAnEmptyLogDefersTheCleanup reads an empty log on each path that cleans up a
// machine: stopped, past its lifetime, a first dispatched refused 409 lease_expired,
// and a stray with a dispatch id. Until the read number EmptyLogReads, each watch reads
// the log again and sends no dispatched, no machine log and no machine-end, and the
// journal stays as it was after the first read. That read uploads the empty log,
// deletes the machine and sends gone once.
func TestAnEmptyLogDefersTheCleanup(t *testing.T) {
	short := func(e journal.Entry) journal.Entry { e.MaxLifetimeMinutes = 15; return e }
	for _, c := range []struct {
		name, dispatchID, machineID string
		// first makes the first read of the log.
		first func(h *harness)
	}{
		{"stopped", dispatchA, "i-a", func(h *harness) {
			h.setEntries(dispatched(dispatchA, "i-a"))
			h.machines.add("i-a", dispatchA, contracts.MachineStopped, epoch)
			h.start()
			h.tick()
		}},
		{"lifetime", dispatchA, "i-a", func(h *harness) {
			h.setEntries(short(dispatched(dispatchA, "i-a")))
			h.machines.add("i-a", dispatchA, contracts.MachineRunning, epoch.Add(loop.WatchInterval-30*time.Minute-time.Second))
			h.start()
			h.tick()
		}},
		{"lease_expired", dispatchA, machineID(1), func(h *harness) {
			h.apiary.setDispatched(dispatchA, fmt.Errorf("Qory Apiary answered: %w", loop.ErrLeaseExpired))
			h.start()
			h.claim(newClaim(dispatchA))
		}},
		{"stray", dispatchC, "i-s", func(h *harness) {
			h.apiary.setDispatched(dispatchC, loop.ErrGone)
			h.start()
			h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch)
			h.tick()
			h.stopped("i-s")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.machines.logText = ""
			c.first(h)
			entries := h.entries()
			for i := 1; i < loop.EmptyLogReads; i++ {
				calls := h.machines.takeCalls()
				if len(calls) == 0 || calls[len(calls)-1] != "log "+c.machineID || slices.Contains(calls, "delete "+c.machineID) {
					t.Errorf("read %d: the adapter's calls are %v, want a read and no delete", i, calls)
				}
				for _, call := range h.apiary.takeCalls() {
					if strings.HasPrefix(call, "machine-") || i > 1 && strings.HasPrefix(call, "dispatched ") {
						t.Errorf("read %d: Qory Apiary got %q", i, call)
					}
				}
				equal(t, "the journal", h.entries(), entries)
				h.tick()
			}
			equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + c.machineID, "delete " + c.machineID})
			equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-log " + c.dispatchID + " false", "machine-end " + c.dispatchID + " gone"})
			equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{c.dispatchID, "", false}})
			equal(t, "the journal", h.entries(), nil)
			if err := h.stop(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAReadErrorAfterAnEmptyLog runs the cleanup on after a failed read that follows an
// empty read: the machine is deleted with no machine log, and gone is sent.
func TestAReadErrorAfterAnEmptyLog(t *testing.T) {
	h := newHarness(t)
	h.machines.logAnswers = []logAnswer{{}, {err: errors.New("the vendor's answer was lost")}}
	h.setEntries(dispatched(dispatchA, "i-a"))
	h.machines.add("i-a", dispatchA, contracts.MachineStopped, epoch)
	h.start()
	h.machines.takeCalls()
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-a"})
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-a", "delete i-a"})
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-end " + dispatchA + " gone"})
	if len(h.find("reading a machine's log failed")) != 1 {
		t.Error("the log has no line for the failed read")
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAFailedUploadIsTriedAgain fails each upload of a machine's log on each path that
// cleans up a machine: a stopped machine at a watch, a machine whose dispatch ended at
// the claim path's dispatched and that then stops, and a stray with a dispatch id. Each
// failed upload leaves the machine for the next watch, which uploads the log again and
// sends no machine-end, and the journal stays as it was after the first upload. The
// next watch reads the log again, because no read was final. The upload number
// LogUploads fails too, and the machine is deleted and gone sent in that watch.
func TestAFailedUploadIsTriedAgain(t *testing.T) {
	for _, c := range []struct {
		name, dispatchID, machineID string
		// first makes the first upload of the log.
		first func(h *harness)
	}{
		{"stopped", dispatchA, "i-a", func(h *harness) {
			h.setEntries(dispatched(dispatchA, "i-a"))
			h.machines.add("i-a", dispatchA, contracts.MachineStopped, epoch)
			h.start()
			h.tick()
		}},
		{"claim", dispatchA, machineID(1), func(h *harness) {
			h.apiary.setDispatched(dispatchA, loop.ErrGone)
			h.start()
			h.claim(newClaim(dispatchA))
			h.stopped(machineID(1))
		}},
		{"stray", dispatchC, "i-s", func(h *harness) {
			h.apiary.setDispatched(dispatchC, loop.ErrGone)
			h.start()
			h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch)
			h.tick()
			h.machines.takeCalls()
			h.stopped("i-s")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.apiary.logErr = errors.New("no answer from Qory Apiary")
			c.first(h)
			entries := h.entries()
			for i := 1; i < loop.LogUploads; i++ {
				calls := h.machines.takeCalls()
				if len(calls) == 0 || calls[len(calls)-1] != "log "+c.machineID || slices.Contains(calls, "delete "+c.machineID) {
					t.Errorf("upload %d: the adapter's calls are %v, want a read and no delete", i, calls)
				}
				for _, call := range h.apiary.takeCalls() {
					if strings.HasPrefix(call, "machine-end ") || i > 1 && strings.HasPrefix(call, "dispatched ") {
						t.Errorf("upload %d: Qory Apiary got %q", i, call)
					}
				}
				equal(t, "the journal", h.entries(), entries)
				h.tick()
			}
			equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log " + c.machineID, "delete " + c.machineID})
			equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-log " + c.dispatchID + " false", "machine-end " + c.dispatchID + " gone"})
			equal(t, "the machine logs", h.apiary.takeUploads(), slices.Repeat([]upload{{c.dispatchID, "boot\n", false}}, loop.LogUploads))
			equal(t, "the journal", h.entries(), nil)
			if got := len(h.find("uploading a machine's log failed, and the next watch uploads it again")); got != loop.LogUploads-1 {
				t.Errorf("the log has %d lines for a failed upload that is tried again, want %d", got, loop.LogUploads-1)
			}
			if len(h.find("uploading a machine's log failed")) != 1 {
				t.Error("the log has no line for the last failed upload")
			}
			if err := h.stop(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAnUploadRefusalDeletesTheMachine refuses the upload of a stopped machine's log
// with 409 machine_log_exists, which counts as uploaded, or with a signed 403
// forbidden, which a later upload gets too. The machine is deleted and gone sent in
// that watch, with no upload tried again.
func TestAnUploadRefusalDeletesTheMachine(t *testing.T) {
	for _, c := range []struct {
		name, msg string
		err       error
		warn      bool
	}{
		{"409 machine_log_exists", "the dispatch has a machine log already", loop.ErrMachineLogExists, false},
		{"403 forbidden", "uploading a machine's log failed", loop.ErrForbidden, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.apiary.logErr = fmt.Errorf("Qory Apiary answered: %w", c.err)
			h.setEntries(dispatched(dispatchA, "i-a"))
			h.machines.add("i-a", dispatchA, contracts.MachineStopped, epoch)
			h.start()
			h.machines.takeCalls()
			h.tick()
			equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-a", "delete i-a"})
			equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-log " + dispatchA + " false", "machine-end " + dispatchA + " gone"})
			equal(t, "the journal", h.entries(), nil)
			lines := h.find(c.msg)
			if len(lines) != 1 || (lines[0]["level"] == "WARN") != c.warn {
				t.Errorf("the log lines %q are %v, want one with a warning %t", c.msg, lines, c.warn)
			}
			if len(h.find("uploading a machine's log failed, and the next watch uploads it again")) != 0 {
				t.Error("the log has a line for an upload that is tried again")
			}
			if err := h.stop(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAnUploadAfterAFailedOne uploads the log of a stopped machine at the next watch
// after a failed upload, and then deletes the machine.
func TestAnUploadAfterAFailedOne(t *testing.T) {
	h := newHarness(t)
	h.apiary.logErr = errors.New("no answer from Qory Apiary")
	h.setEntries(dispatched(dispatchA, "i-a"))
	h.machines.add("i-a", dispatchA, contracts.MachineStopped, epoch)
	h.start()
	h.machines.takeCalls()
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-a"})
	h.apiary.mu.Lock()
	h.apiary.logErr = nil
	h.apiary.mu.Unlock()
	h.apiary.takeCalls()
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-a", "delete i-a"})
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-log " + dispatchA + " false", "machine-end " + dispatchA + " gone"})
	equal(t, "the machine logs", h.apiary.takeUploads(), slices.Repeat([]upload{{dispatchA, "boot\n", false}}, 2))
	equal(t, "the journal", h.entries(), nil)
	if len(h.find("uploaded a machine's log")) != 1 {
		t.Error("the log has no line for the upload")
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestALogAtTheBoundIsTruncated uploads a log of the adapter's 768 KiB bound as
// truncated, a shorter one as whole, and a short one that the answer marks truncated
// as truncated.
func TestALogAtTheBoundIsTruncated(t *testing.T) {
	for _, c := range []struct {
		size           int
		cut, truncated bool
	}{
		{adapterio.MaxLog, false, true},
		{adapterio.MaxLog - 1, false, false},
		{70 << 10, true, true},
	} {
		t.Run(fmt.Sprint(c.size), func(t *testing.T) {
			h := newHarness(t)
			h.machines.logAnswers = []logAnswer{{text: strings.Repeat("a", c.size), truncated: c.cut}}
			h.apiary.setDispatched(dispatchA, loop.ErrGone)
			h.start()
			h.claim(newClaim(dispatchA))
			h.stopped(machineID(1))
			if len(h.apiary.uploads) != 1 || len(h.apiary.uploads[0].log) != c.size || h.apiary.uploads[0].truncated != c.truncated {
				t.Errorf("the upload is not %d bytes with truncated %t", c.size, c.truncated)
			}
			if err := h.stop(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAListFailureSkipsTheWatch logs the failure, changes nothing, and lists again at
// the next watch.
func TestAListFailureSkipsTheWatch(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.claim(newClaim(dispatchA))
	h.apiary.takeCalls()
	h.machines.mu.Lock()
	h.machines.listErr = &adapter.Error{Command: "list", Kind: contracts.FailureRetry, Message: "Try again later"}
	h.machines.mu.Unlock()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), nil)
	equal(t, "the journal", h.entries(), []journal.Entry{typed(dispatched(dispatchA, machineID(1)))})
	if len(h.find("listing the pool's machines failed")) != 1 {
		t.Error("the log has no line for the failed list")
	}
	h.machines.mu.Lock()
	h.machines.listErr = nil
	h.machines.mu.Unlock()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"dispatched " + dispatchA + " " + machineID(1) + " " + madeType})
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAFailedFolderSyncStillRemovesTheEntry cleans up a stopped machine, and the
// removal of its entry returns the error of a failed sync of the folder after
// the entry left the journal. The entry counts as removed, the log has the failed
// removal, and the loop claims again.
func TestAFailedFolderSyncStillRemovesTheEntry(t *testing.T) {
	h := newHarness(t)
	failing := &syncFailure{}
	h.wrap = func(j loop.Journal) loop.Journal { failing.Journal = j; return failing }
	h.start()
	h.claim(newClaim(dispatchA))
	failing.setFail()
	h.stopped(machineID(1))
	equal(t, "the journal", h.entries(), nil)
	h.idle()
	if len(h.find("removing a dispatch from the journal failed")) != 1 {
		t.Error("the log has no line for the failed removal")
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// machineExists is the error of a release that returns 409 machine_exists.
var machineExists = fmt.Errorf("Qory Apiary answered: %w", loop.ErrMachineExists)

// TestAMakeFailureWithAMachineThatExistsKeepsTheEntry fails a make after the vendor
// made the machine, and the release returns 409 machine_exists. The claimed entry
// stays, the next watch adopts the listed machine and sends dispatched, and after a
// later 410 gone, the machine is cleaned up once it stops.
func TestAMakeFailureWithAMachineThatExistsKeepsTheEntry(t *testing.T) {
	h := newHarness(t)
	h.machines.makeErr = &adapter.Error{Command: "make", Kind: contracts.FailureRetry, Message: "Try again later: the vendor's answer was lost"}
	h.apiary.releaseErr = machineExists
	h.start()
	h.send(claimResult{claim: newClaim(dispatchA), ok: true})
	h.clock.waitPending(t, loop.ShortWait, loop.WatchInterval)
	claimed := journal.Entry{DispatchID: dispatchA, Phase: journal.PhaseClaimed, MaxLifetimeMinutes: lifetime}
	equal(t, "the journal", h.entries(), []journal.Entry{claimed})
	if len(h.find("the release returned machine_exists: a machine redeemed the run code")) != 1 || len(h.find("released a dispatch")) != 0 {
		t.Error("the log has no line for machine_exists, or a line for a release")
	}
	h.machines.add("i-late", dispatchA, contracts.MachineRunning, epoch)
	h.apiary.takeCalls()
	h.machines.takeCalls()
	h.clock.Advance(loop.ShortWait)
	h.idle()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"dispatched " + dispatchA + " i-late -"})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-late"})
	equal(t, "the journal", h.entries(), []journal.Entry{dispatched(dispatchA, "i-late")})
	lines := h.find("adopted the machine of a claimed dispatch")
	if len(lines) != 1 || lines[0]["machine_id"] != "i-late" {
		t.Errorf("the log lines are %v", lines)
	}
	h.apiary.setDispatched(dispatchA, loop.ErrGone)
	h.tick()
	h.stopped("i-late")
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-late", "log i-late", "delete i-late"})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestARestartReleaseWithAMachineThatExistsKeepsTheEntry restarts with a claimed
// entry whose machine the list does not have yet, and the release returns 409
// machine_exists. The entry stays, and once the list has the machine, the watch adopts
// it and never deletes it as a stray.
func TestARestartReleaseWithAMachineThatExistsKeepsTheEntry(t *testing.T) {
	h := newHarness(t)
	claimed := journal.Entry{DispatchID: dispatchA, Phase: journal.PhaseClaimed, MaxLifetimeMinutes: lifetime}
	h.setEntries(claimed)
	h.apiary.releaseErr = machineExists
	h.start()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"release " + dispatchA + " " + journal.ReasonRestarted})
	equal(t, "the journal", h.entries(), []journal.Entry{claimed})
	h.tick()
	equal(t, "the journal", h.entries(), []journal.Entry{claimed})
	h.machines.add("i-late", dispatchA, contracts.MachineRunning, epoch)
	h.machines.takeCalls()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"dispatched " + dispatchA + " i-late -"})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-late"})
	equal(t, "the journal", h.entries(), []journal.Entry{dispatched(dispatchA, "i-late")})
	if len(h.find("found a machine with no journal entry")) != 0 {
		t.Error("the machine was taken for a stray")
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAKeptClaimedEntryGetsGoneAfterItsLifetime keeps a claimed entry whose release
// returned 409 machine_exists while no list has its machine, until its lifetime and
// 15 minutes have passed since the claim. Then it posts gone with no delete and removes
// the entry. When the post fails, the entry is ended with no machine id, and the watch
// sends gone again until the post is accepted.
func TestAKeptClaimedEntryGetsGoneAfterItsLifetime(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
	}{
		{"accepted", nil},
		{"failed, then accepted", endFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.machines.makeErr = &adapter.Error{Command: "make", Kind: contracts.FailureRetry, Message: "Try again later"}
			h.apiary.releaseErr = machineExists
			h.apiary.setEnd("gone", c.err)
			h.start()
			claim := newClaim(dispatchA)
			claim.MaxLifetimeMinutes = 15
			h.send(claimResult{claim: claim, ok: true})
			h.clock.waitPending(t, loop.ShortWait, loop.WatchInterval)
			h.clock.Advance(loop.ShortWait)
			h.idle()
			// The claim was at epoch and the clock is at 15 s, so the watches run at
			// 75 s, 135 s and so on. The bound is epoch + 30 minutes: 29 watches keep
			// the entry, and the 30th, at 1815 s, posts gone.
			for range 29 {
				h.tick()
			}
			equal(t, "the journal", h.entries(), []journal.Entry{{DispatchID: dispatchA, Phase: journal.PhaseClaimed, MaxLifetimeMinutes: 15}})
			h.apiary.takeCalls()
			h.tick()
			equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-end " + dispatchA + " gone"})
			if len(h.find("no machine is listed for the claimed dispatch after its lifetime and 15 minutes")) != 1 {
				t.Error("the log has no line for the end of the dispatch")
			}
			if c.err != nil {
				equal(t, "the journal", h.entries(), []journal.Entry{{DispatchID: dispatchA, Phase: journal.PhaseEnded, MaxLifetimeMinutes: 15}})
				h.apiary.setEnd("gone", nil)
				h.tick()
				equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-end " + dispatchA + " gone"})
			}
			equal(t, "the journal", h.entries(), nil)
			equal(t, "the adapter's calls", slices.DeleteFunc(h.machines.takeCalls(), func(c string) bool { return c == "check" || strings.HasPrefix(c, "make ") }), nil)
			if err := h.stop(); err != nil {
				t.Error(err)
			}
		})
	}
}

// keptClaimed is the claimed entry of dispatchA with a lifetime of 15 minutes, so that
// the watch sends its gone once more than 30 minutes have passed since the start.
var keptClaimed = journal.Entry{DispatchID: dispatchA, Phase: journal.PhaseClaimed, MaxLifetimeMinutes: 15}

// TestARestartReleaseThatFailsKeepsTheEntry keeps a claimed entry that the journal had
// at the start when its release returns 410 gone or fails. The watch posts gone with no
// delete once the lifetime and 15 minutes have passed since the start.
func TestARestartReleaseThatFailsKeepsTheEntry(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
	}{
		{"410 gone", fmt.Errorf("Qory Apiary answered: %w", loop.ErrGone)},
		{"no answer", errors.New("no answer from Qory Apiary")},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.setEntries(keptClaimed)
			h.apiary.releaseErr = c.err
			h.start()
			equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"release " + dispatchA + " " + journal.ReasonRestarted})
			equal(t, "the journal", h.entries(), []journal.Entry{keptClaimed})
			h.tick()
			equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), nil)
			equal(t, "the journal", h.entries(), []journal.Entry{keptClaimed})
			h.clock.Advance(30 * time.Minute)
			h.clock.waitPending(t, loop.WatchInterval)
			equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-end " + dispatchA + " gone"})
			equal(t, "the journal", h.entries(), nil)
			equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"check"})
			if err := h.stop(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAMakeFailureWhoseReleaseFailsKeepsTheEntry keeps the claimed entry when the
// release after a failed make fails, uploads no make error, and posts gone with no
// delete once the lifetime and 15 minutes have passed since the claim.
func TestAMakeFailureWhoseReleaseFailsKeepsTheEntry(t *testing.T) {
	h := newHarness(t)
	h.machines.makeErr = &adapter.Error{Command: "make", Kind: contracts.FailureRetry, Message: "Try again later"}
	h.apiary.releaseErr = errors.New("no answer from Qory Apiary")
	h.start()
	h.send(claimResult{claim: newClaim(dispatchA), ok: true})
	h.clock.waitPending(t, loop.ShortWait, loop.WatchInterval)
	h.clock.Advance(loop.ShortWait)
	h.idle()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"release " + dispatchA + " " + loop.ReasonRetry})
	equal(t, "the journal", h.entries(), []journal.Entry{{DispatchID: dispatchA, Phase: journal.PhaseClaimed, MaxLifetimeMinutes: lifetime}})
	h.clock.Advance(lifetime*time.Minute + loop.LifetimeGrace)
	h.clock.waitPending(t, loop.WatchInterval)
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-end " + dispatchA + " gone"})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestTheNoRecordGoneWaitsForAList sends no gone for a kept claimed entry past its
// lifetime and 15 minutes while the list fails, because a failed list is no proof that
// no machine exists. The next list that succeeds leads to gone.
func TestTheNoRecordGoneWaitsForAList(t *testing.T) {
	h := newHarness(t)
	h.setEntries(keptClaimed)
	h.apiary.releaseErr = machineExists
	h.start()
	h.apiary.takeCalls()
	h.machines.mu.Lock()
	h.machines.listErr = &adapter.Error{Command: "list", Kind: contracts.FailureRetry, Message: "Try again later"}
	h.machines.mu.Unlock()
	h.clock.Advance(31 * time.Minute)
	h.clock.waitPending(t, loop.WatchInterval)
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), nil)
	equal(t, "the journal", h.entries(), []journal.Entry{keptClaimed})
	h.machines.mu.Lock()
	h.machines.listErr = nil
	h.machines.mu.Unlock()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-end " + dispatchA + " gone"})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestTheNoRecordGoneCountsFromTheList sends no gone for a kept claimed entry when the
// list arrived at its lifetime and 15 minutes, though the check runs a minute later:
// the post of gone for an ended entry before it in the journal takes that minute. The
// next list, which arrives after the limit, leads to gone.
func TestTheNoRecordGoneCountsFromTheList(t *testing.T) {
	h := newHarness(t)
	h.setEntries(journal.Entry{DispatchID: dispatchB, Phase: journal.PhaseEnded, MachineID: "i-b", MaxLifetimeMinutes: lifetime}, keptClaimed)
	h.apiary.releaseErr = machineExists
	var once sync.Once
	h.apiary.onEnd = func() { once.Do(func() { h.clock.Advance(time.Minute) }) }
	h.start()
	h.apiary.takeCalls()
	h.clock.Advance(30 * time.Minute)
	h.clock.waitPending(t, loop.WatchInterval)
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-end " + dispatchB + " gone"})
	equal(t, "the journal", h.entries(), []journal.Entry{keptClaimed})
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-end " + dispatchA + " gone"})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// strayDispatched is the dispatched that the watch sends for the listed machine of the
// dispatch id when the journal has no entry for it: with no machine type, because the
// list has none.
func strayDispatched(id, machine string) string { return "dispatched " + id + " " + machine + " -" }

// takenBack is the entry of a machine that the watch took back for the dispatch id,
// with the longest lifetime, 10080 minutes.
func takenBack(id, machine string) journal.Entry {
	return journal.Entry{DispatchID: id, Phase: journal.PhaseDispatched, MachineID: machine, MaxLifetimeMinutes: 10080}
}

// TestAStrayOfALiveDispatchIsTakenBack takes back a listed machine with no journal
// entry when dispatched for its dispatch id returns 204. The watch then sends
// dispatched for it as for any dispatched entry, and once the dispatch ends and the
// machine stops, it cleans up the machine and sends gone once.
func TestAStrayOfALiveDispatchIsTakenBack(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch.Add(-2*time.Hour))
	h.machines.takeCalls()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s")})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	equal(t, "the journal", h.entries(), []journal.Entry{takenBack(dispatchC, "i-s")})
	lines := h.find("took back the machine for its dispatch")
	if len(lines) != 1 || lines[0]["dispatch_id"] != dispatchC || lines[0]["machine_id"] != "i-s" || lines[0]["level"] != "INFO" {
		t.Errorf("the log lines are %v", lines)
	}
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s")})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	h.apiary.setDispatched(dispatchC, loop.ErrGone)
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s")})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	h.stopped("i-s")
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-log " + dispatchC + " false", "machine-end " + dispatchC + " gone"})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s", "delete i-s"})
	equal(t, "the journal", h.entries(), nil)
	for range 3 {
		h.tick()
	}
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), nil)
	equal(t, "the adapter's calls", h.machines.takeCalls(), nil)
	if n := len(h.find("found a machine with no journal entry")); n != 1 {
		t.Errorf("the log has %d lines for a stray", n)
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAStrayOfAnEndedDispatchStaysUntilItStops keeps a running listed machine with no
// journal entry when dispatched for its dispatch id returns 410 gone, and reads its
// log. At the watch where it is stopped, the log read while it ran is uploaded, and the
// machine is cleaned up and gone sent.
func TestAStrayOfAnEndedDispatchStaysUntilItStops(t *testing.T) {
	h := newHarness(t)
	h.apiary.setDispatched(dispatchC, fmt.Errorf("Qory Apiary returned 410 gone: %w", loop.ErrGone))
	h.start()
	h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch)
	h.machines.takeCalls()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s")})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	equal(t, "the journal", h.entries(), nil)
	if len(h.find("the dispatch of the machine ended, and the machine stays until it stops")) != 1 {
		t.Error("the log has no line for the stray that stays")
	}
	h.stopped("i-s")
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-log " + dispatchC + " false", "machine-end " + dispatchC + " gone"})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s", "delete i-s"})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchC, "boot\n", false}})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAStrayOfAnEndedDispatchIsCleanedUpAfterTheStopWait keeps a listed machine with
// no journal entry that still runs after dispatched for its dispatch id returned 410
// gone, and reads its log at each watch, until StopWait has passed since the first 410.
// The watches in between keep the time of the first 410. At that watch, the log read
// before dispatched is uploaded, the machine is deleted and gone is sent.
func TestAStrayOfAnEndedDispatchIsCleanedUpAfterTheStopWait(t *testing.T) {
	h := newHarness(t)
	h.apiary.setDispatched(dispatchC, loop.ErrGone)
	h.start()
	h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch)
	h.machines.takeCalls()
	for range loop.StopWait / loop.WatchInterval {
		h.tick()
		equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s")})
		equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
		equal(t, "the journal", h.entries(), nil)
	}
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s"), "machine-log " + dispatchC + " false", "machine-end " + dispatchC + " gone"})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s", "log i-s", "delete i-s"})
	equal(t, "the machine logs", h.apiary.takeUploads(), []upload{{dispatchC, "boot\n", false}})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAStrayOfAnEndedDispatchIsCleanedUp cleans up a listed machine with no journal
// entry when dispatched for its dispatch id returns 409 lease_expired or a signed 403
// forbidden, and sends gone.
func TestAStrayOfAnEndedDispatchIsCleanedUp(t *testing.T) {
	for name, err := range map[string]error{
		"409 lease_expired": fmt.Errorf("Qory Apiary returned 409 lease_expired: %w", loop.ErrLeaseExpired),
		"signed 403":        fmt.Errorf("Qory Apiary returned 403 forbidden: %w", loop.ErrForbidden),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.apiary.setDispatched(dispatchC, err)
			h.start()
			h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch)
			h.machines.takeCalls()
			h.tick()
			equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s"), "machine-log " + dispatchC + " false", "machine-end " + dispatchC + " gone"})
			equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s", "log i-s", "delete i-s"})
			equal(t, "the journal", h.entries(), nil)
			if n := len(h.find("took back the machine for its dispatch")); n != 0 {
				t.Errorf("the log has %d lines for a machine taken back", n)
			}
			if err := h.stop(); err != nil {
				t.Error(err)
			}
		})
	}
}

// TestAStrayIsKeptWhileDispatchedFails keeps a listed machine with no journal entry
// while dispatched for its dispatch id fails with no refusal, such as no answer, a
// server error or an answer with no valid signature, and takes it back once dispatched
// returns 204.
func TestAStrayIsKeptWhileDispatchedFails(t *testing.T) {
	h := newHarness(t)
	h.apiary.setDispatched(dispatchC, errors.New("no answer from Qory Apiary"))
	h.start()
	h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch)
	h.machines.takeCalls()
	for range 2 {
		h.tick()
		equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s")})
		equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
		equal(t, "the journal", h.entries(), nil)
	}
	if n := len(h.find("sending dispatched failed, and the machine stays until the next watch")); n != 2 {
		t.Errorf("the log has %d lines for a failed dispatched", n)
	}
	if n := len(h.find("found a machine with no journal entry")); n != 1 {
		t.Errorf("the log has %d lines for a stray, want 1 for the dispatch id", n)
	}
	h.apiary.setDispatched(dispatchC, nil)
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s")})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	equal(t, "the journal", h.entries(), []journal.Entry{takenBack(dispatchC, "i-s")})
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAStrayPastTheLongestLifetimeIsCleanedUp cleans up a listed machine with no
// journal entry when dispatched for its dispatch id fails and the machine ran longer
// than the longest lifetime and 15 minutes by its start time in the list, the bound of
// an entry taken back. A machine exactly at that bound stays.
func TestAStrayPastTheLongestLifetimeIsCleanedUp(t *testing.T) {
	h := newHarness(t)
	failed := errors.New("no answer from Qory Apiary")
	h.apiary.setDispatched(dispatchC, failed)
	h.apiary.setDispatched(dispatchD, failed)
	// The watch runs at epoch + 60 s.
	at := epoch.Add(loop.WatchInterval - journal.MaxLifetime*time.Minute - loop.LifetimeGrace)
	h.start()
	h.machines.add("i-old", dispatchC, contracts.MachineRunning, at.Add(-time.Second))
	h.machines.add("i-edge", dispatchD, contracts.MachineRunning, at)
	h.machines.takeCalls()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{
		strayDispatched(dispatchC, "i-old"), "machine-log " + dispatchC + " false", "machine-end " + dispatchC + " gone",
		strayDispatched(dispatchD, "i-edge"),
	})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-old", "log i-old", "delete i-old", "log i-edge"})
	equal(t, "the journal", h.entries(), nil)
	lines := h.find("sending dispatched failed, and the machine ran longer than the longest lifetime and 15 minutes")
	if len(lines) != 1 || lines[0]["machine_id"] != "i-old" || lines[0]["level"] != "WARN" {
		t.Errorf("the log lines are %v", lines)
	}
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAStrayWhoseTakeBackWriteFailsStays keeps a listed machine with no journal entry
// when dispatched returns 204 and the journal cannot be written. The next watch sends
// dispatched again and takes the machine back.
func TestAStrayWhoseTakeBackWriteFailsStays(t *testing.T) {
	h := newHarness(t)
	failing := &setFailure{}
	h.wrap = func(j loop.Journal) loop.Journal { failing.Journal = j; return failing }
	h.start()
	h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch)
	h.machines.takeCalls()
	failing.setFail(true)
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s")})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	equal(t, "the journal", h.entries(), nil)
	if n := len(h.find("writing the journal failed")); n != 1 {
		t.Errorf("the log has %d lines for a failed write", n)
	}
	failing.setFail(false)
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-s")})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s"})
	equal(t, "the journal", h.entries(), []journal.Entry{takenBack(dispatchC, "i-s")})
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestAStoppedStrayGetsNoDispatched cleans up a listed machine with no journal entry
// that is stopped, with no dispatched: its run is over.
func TestAStoppedStrayGetsNoDispatched(t *testing.T) {
	h := newHarness(t)
	h.start()
	h.machines.add("i-s", dispatchC, contracts.MachineStopped, epoch)
	h.machines.takeCalls()
	h.tick()
	equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{"machine-log " + dispatchC + " false", "machine-end " + dispatchC + " gone"})
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-s", "delete i-s"})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestATakenBackMachineGetsTheListGraceFromItsTakeBack takes back a machine more than
// the list grace after the start of Run, and then lists it no more. The entry counts
// the list grace from the take-back, so the watch cleans up the machine only once the
// grace has passed since then.
func TestATakenBackMachineGetsTheListGraceFromItsTakeBack(t *testing.T) {
	h := newHarness(t)
	h.start()
	for range ticksInGrace + 1 {
		h.tick()
	}
	h.machines.add("i-s", dispatchC, contracts.MachineRunning, epoch)
	h.tick()
	equal(t, "the journal", h.entries(), []journal.Entry{takenBack(dispatchC, "i-s")})
	h.machines.drop("i-s")
	h.apiary.takeCalls()
	h.machines.takeCalls()
	for range ticksInGrace - 1 {
		h.tick()
	}
	equal(t, "the adapter's calls", h.machines.takeCalls(), nil)
	calls := h.apiary.takeCalls()
	if len(calls) != ticksInGrace-1 || slices.ContainsFunc(calls, func(c string) bool { return c != strayDispatched(dispatchC, "i-s") }) {
		t.Errorf("Qory Apiary's calls are %q", calls)
	}
	equal(t, "the journal", h.entries(), []journal.Entry{takenBack(dispatchC, "i-s")})
	h.tick()
	h.tick()
	equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"delete i-s"})
	equal(t, "the journal", h.entries(), nil)
	if err := h.stop(); err != nil {
		t.Error(err)
	}
}

// TestARunningStrayComesBeforeADeletingOneOfItsDispatchID takes back the running
// machine of a live dispatch when the list also has a deleting machine with its
// dispatch id, in either order. The deleting machine gets no entry, and the dispatch
// gets no gone.
func TestARunningStrayComesBeforeADeletingOneOfItsDispatchID(t *testing.T) {
	for name, deletingFirst := range map[string]bool{"deleting first": true, "running first": false} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.machines.lingering = true
			h.start()
			if deletingFirst {
				h.machines.add("i-old", dispatchC, contracts.MachineDeleting, epoch)
			}
			h.machines.add("i-new", dispatchC, contracts.MachineRunning, epoch)
			if !deletingFirst {
				h.machines.add("i-old", dispatchC, contracts.MachineDeleting, epoch)
			}
			h.machines.takeCalls()
			for range 2 {
				h.tick()
			}
			equal(t, "Qory Apiary's calls", h.apiary.takeCalls(), []string{strayDispatched(dispatchC, "i-new"), strayDispatched(dispatchC, "i-new")})
			equal(t, "the adapter's calls", h.machines.takeCalls(), []string{"log i-new", "log i-new"})
			equal(t, "the journal", h.entries(), []journal.Entry{takenBack(dispatchC, "i-new")})
			if err := h.stop(); err != nil {
				t.Error(err)
			}
		})
	}
}
