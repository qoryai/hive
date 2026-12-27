package loop

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/qoryai/hive/internal/adapterio"
	"github.com/qoryai/hive/internal/journal"
	"github.com/qoryai/integrations/contracts"
)

// machineEndStopped is the record of a dispatch that gets no more machine-end. It is
// not a state of the contract.
const machineEndStopped = "stopped"

// watch runs one watch every [WatchInterval] until ctx ends.
func (l *loop) watch(ctx context.Context) {
	for {
		l.wait(ctx, WatchInterval)
		if ctx.Err() != nil {
			return
		}
		l.watchOnce(ctx)
	}
}

// watchOnce lists the pool's machines once and acts on each entry that was in the
// journal before the list, except the dispatches of the claim path:
//   - A deleting entry is cleaned up again, until the adapter's delete returns gone.
//     It gets no dispatched, and its lifetime does not count.
//   - An ended entry gets gone again, until the post is done, with the waits of
//     [loop.goneFailed] between failed posts. It gets no delete and no dispatched.
//   - A claimed entry stays after a release that did not return 204, or after a
//     release when Journal.Remove failed before the entry left the journal.
//     When the list has a machine with its dispatch id, the entry adopts the machine:
//     it becomes made with the machine's id, and the rules of a made entry apply.
//     When the machine is deleting, the entry is cleaned up with the machine's id.
//     When no machine is listed once the entry's lifetime and 15 minutes have passed
//     since the claim, or since the start of Run for an entry that the journal had at
//     the start, the entry gets gone with no delete, as [loop.sendGone] sends it.
//   - A made or dispatched entry whose machine is not listed is cleaned up only after
//     [ListGrace]. Inside the grace, it gets dispatched as usual.
//
// Then the watch acts on each pending stray, as [loop.watchPending] does. Last, it acts
// on each listed machine whose dispatch id had no journal entry, neither before the
// list nor after it: a make that starts during the list has a claimed entry after it.
// The watch acts on the machines of one dispatch id in the order of [dispatchIDOrder].
// It takes such a machine back for its dispatch when [loop.takeBack] does, and cleans
// it up otherwise. A dispatch id gets at most one dispatched per watch. The watch logs
// a dispatch id with no journal entry once, at the first of the watches in a row that
// find the dispatch id with no entry. The watch skips a machine whose dispatch id is a
// pending stray, and one whose dispatch id had gone done in the last [ListGrace],
// because a vendor's list can show a machine for a while after its delete returned
// gone. It also skips a deleting machine whose dispatch_id is not a dispatch id,
// because it has no dispatch to send machine-end for.
//
// Each machine-end is one try. After the first failure, the watch sends no more
// machine-end, and its deletes and dispatched go on. So a Qory Apiary with no
// machine-end route costs one failed post per watch.
func (l *loop) watchOnce(ctx context.Context) {
	l.setEndsPaused(false)
	before := l.Journal.List()
	list, err := l.Machines.List(ctx, l.PoolID)
	if err != nil {
		l.Log.Warn("listing the pool's machines failed", errorAttr(err, nil))
		return
	}
	// The no-record gone of a claimed entry counts from the time the list arrived.
	listedAt := l.Clock.Now()
	byDispatchID := machinesByDispatchID(list.Machines)
	for _, e := range before {
		if ctx.Err() != nil {
			return
		}
		if l.isBusy(e.DispatchID) || !l.inJournal(e) {
			continue
		}
		switch e.Phase {
		case journal.PhaseDeleting:
			l.cleanUp(ctx, e)
			continue
		case journal.PhaseEnded:
			l.watchEnded(ctx, e)
			continue
		}
		m, found := byDispatchID[e.DispatchID]
		if e.Phase == journal.PhaseClaimed {
			var ok bool
			if e, ok = l.adopt(ctx, e, m, found, listedAt); !ok {
				continue
			}
		}
		l.watchEntry(ctx, e, m, found)
	}
	known := map[string]bool{}
	for _, e := range append(before, l.Journal.List()...) {
		known[e.DispatchID] = true
	}
	l.watchPending(ctx, known)
	l.pruneGoneDone()
	strays := map[string]bool{}
	defer func() { l.strays = strays }()
	// acted are the machine ids that the stray loop acts on in this watch.
	acted := map[string]bool{}
	defer func() { l.pruneLogCounts(acted) }()
	for _, m := range dispatchIDOrder(list.Machines) {
		if ctx.Err() != nil {
			return
		}
		if known[m.DispatchID] || l.isPending(m.DispatchID) || l.goneIsRecent(m.DispatchID) || m.State == contracts.MachineDeleting && !journal.IsDispatchID(m.DispatchID) {
			continue
		}
		strays[m.DispatchID] = true
		acted[m.ID] = true
		if !l.strays[m.DispatchID] {
			l.Log.Warn("found a machine with no journal entry", slog.String("dispatch_id", m.DispatchID), slog.String("machine_id", m.ID), slog.String("state", m.State))
		}
		// Each later machine with this dispatch id waits for a later watch. While the
		// dispatch id has a journal entry, the watch acts only on the entry's machine. Once
		// the entry leaves, or when no entry was written, the next watch acts on the machines
		// of the dispatch id again, in the order of dispatchIDOrder.
		if l.takeBack(ctx, m) || l.cleanUpStray(ctx, m) {
			known[m.DispatchID] = true
		}
	}
}

// dispatchIDOrder is the machines of list grouped by dispatch id, with the dispatch ids
// in the order of their first machine in list. Within a dispatch id, each machine that
// is not deleting comes before each deleting one, so that a running machine of a live
// dispatch gets dispatched before a deleting machine with its dispatch id gets an
// entry.
func dispatchIDOrder(list []contracts.Machine) []contracts.Machine {
	first := map[string]int{}
	for i, m := range list {
		if _, ok := first[m.DispatchID]; !ok {
			first[m.DispatchID] = i
		}
	}
	deleting := func(m contracts.Machine) int {
		if m.State == contracts.MachineDeleting {
			return 1
		}
		return 0
	}
	out := slices.Clone(list)
	slices.SortStableFunc(out, func(a, b contracts.Machine) int {
		if c := cmp.Compare(first[a.DispatchID], first[b.DispatchID]); c != 0 {
			return c
		}
		return cmp.Compare(deleting(a), deleting(b))
	})
	return out
}

// adopt acts on the claimed entry e, given the lookup of its machine m in the list that
// arrived at listedAt. It returns the entry made with the machine's id and true when
// the machine is listed and not deleting. Otherwise it cleans up the machine, sends
// gone for the entry or leaves it, and returns false. Gone with no machine needs a
// list that arrived more than the entry's lifetime and 15 minutes after the claim.
func (l *loop) adopt(ctx context.Context, e journal.Entry, m contracts.Machine, found bool, listedAt time.Time) (journal.Entry, bool) {
	attrs := []any{slog.String("dispatch_id", e.DispatchID)}
	if found {
		attrs = append(attrs, slog.String("machine_id", m.ID), slog.String("state", m.State))
	}
	lifetime := time.Duration(e.MaxLifetimeMinutes)*time.Minute + LifetimeGrace
	switch {
	case found && m.State == contracts.MachineDeleting:
		l.Log.Info("the machine is deleting", attrs...)
		e.MachineID = m.ID
		l.cleanUpLogged(ctx, e)
		return e, false
	case !found && listedAt.Sub(l.claimedAt(e.DispatchID)) > lifetime:
		// The machine powered off at the end of its lifetime, if it ever started, so
		// the dispatch ends with gone and no delete.
		l.Log.Info("no machine is listed for the claimed dispatch after its lifetime and 15 minutes", attrs...)
		l.sendGone(ctx, e, attrs)
		return e, false
	case !found:
		return e, false
	}
	e.Phase, e.MachineID = journal.PhaseMade, m.ID
	if err := l.Journal.Set(e); err != nil {
		l.Log.Error("writing the journal failed", append(attrs, errorAttr(err, nil))...)
		return e, false
	}
	l.setTime(l.made, e.DispatchID)
	l.Log.Info("adopted the machine of a claimed dispatch", attrs...)
	return e, true
}

// watchEntry acts on the made or dispatched entry e, given the lookup of its machine
// m. While the machine runs, also in the [StopWait] after its dispatch ended, each
// watch reads its log first, as [loop.keepLog] does, so that the cleanup can upload the
// end of the run.
func (l *loop) watchEntry(ctx context.Context, e journal.Entry, m contracts.Machine, found bool) {
	attrs := []any{slog.String("dispatch_id", e.DispatchID), slog.String("machine_id", e.MachineID)}
	if found {
		attrs = append(attrs, slog.String("state", m.State))
	}
	switch {
	case found && m.State == contracts.MachineDeleting:
		l.Log.Info("the machine is deleting", attrs...)
		l.cleanUpLogged(ctx, e)
	case l.hasLaterLog(e.MachineID):
		// An earlier cleanup read an empty log, or failed to upload the log, and left
		// the machine for this watch.
		l.cleanUp(ctx, e)
	case !found && l.Clock.Now().Sub(l.madeAt(e.DispatchID)) > ListGrace:
		l.Log.Info("the machine is still not listed 5 minutes after its make", attrs...)
		l.cleanUpLogged(ctx, e)
	case !found:
		// Inside the list grace, the machine may exist.
		l.dispatched(ctx, e)
	case m.State == contracts.MachineStopped:
		l.Log.Info("the machine stopped", attrs...)
		l.cleanUp(ctx, e)
	case l.Clock.Now().After(adapterio.Started(m).Add(time.Duration(e.MaxLifetimeMinutes)*time.Minute + LifetimeGrace)):
		l.Log.Warn("the machine ran longer than its lifetime and 15 minutes", attrs...)
		l.keepLog(ctx, e.MachineID)
		l.cleanUp(ctx, e)
	default:
		l.keepLog(ctx, e.MachineID)
		l.dispatched(ctx, e)
	}
}

// keepLog reads the log of the running machine id, and keeps the answer in lastLogs
// when its log has text, for [loop.uploadLog]. A failed or empty read keeps the earlier
// copy, is not logged and does not count as an empty read.
func (l *loop) keepLog(ctx context.Context, machineID string) {
	if got, err := l.Machines.Log(ctx, machineID); err == nil && got.Log != "" {
		l.setLastLog(machineID, got)
	}
}

// inJournal is whether the journal has the entry e, unchanged.
func (l *loop) inJournal(e journal.Entry) bool {
	for _, x := range l.Journal.List() {
		if x == e {
			return true
		}
	}
	return false
}

// machinesByDispatchID maps each dispatch id to its machine. When two machines have one
// dispatch id, a machine that is not deleting comes first.
func machinesByDispatchID(list []contracts.Machine) map[string]contracts.Machine {
	byDispatchID := make(map[string]contracts.Machine, len(list))
	for _, m := range list {
		if old, ok := byDispatchID[m.DispatchID]; !ok || old.State == contracts.MachineDeleting {
			byDispatchID[m.DispatchID] = m
		}
	}
	return byDispatchID
}

// cleanUp uploads the log of the entry's machine, as [loop.uploadLog] does, deletes
// the machine and sends machine-end. The delete runs after a failed read of the log,
// and machine-end after a failed delete. When the delete returns gone, cleanUp sends
// gone as [loop.sendGone] does. When the delete returns deleting or fails, the entry
// moves to the phase deleting, cleanUp sends that state, and the next watch calls
// cleanUp again. After a failed write of the journal, the entry stays as it is and the
// next watch acts on it again. While [loop.uploadLog] reads or uploads the log again
// at the next watch, cleanUp deletes nothing, sends no machine-end and leaves the entry
// unchanged.
func (l *loop) cleanUp(ctx context.Context, e journal.Entry) {
	attrs := []any{slog.String("dispatch_id", e.DispatchID), slog.String("machine_id", e.MachineID)}
	state, later, err := l.deleteMachine(ctx, e.DispatchID, e.MachineID, attrs)
	if later {
		return
	}
	end := contracts.MachineEndDeleting
	switch {
	case err != nil:
		end = contracts.MachineEndDeleteFailed
	case state == contracts.MachineGone:
		l.sendGone(ctx, e, attrs)
		return
	}
	if l.setDeleting(e, attrs) {
		l.sendMachineEnd(ctx, e.DispatchID, end, attrs)
	}
}

// sendGone sends gone for the entry e, whose machine is gone or was never listed, and
// removes the entry once the post is done. When the post fails or is paused, or the
// removal fails, the entry moves to the phase ended, and the watch sends gone again
// until the post is done. A failed post starts the waits of [loop.goneFailed].
func (l *loop) sendGone(ctx context.Context, e journal.Entry, attrs []any) {
	sent := !l.endsArePaused()
	if l.sendMachineEnd(ctx, e.DispatchID, contracts.MachineEndGone, attrs) {
		if l.removeEnded(e) {
			return
		}
		sent = false
	}
	if l.setEnded(e, attrs) && sent {
		l.goneFailed(e.DispatchID)
	}
}

// watchEnded acts on the ended entry e. It sends gone and removes the entry once the
// post is done. After a failed removal, the entry stays, and the next watch acts on it
// again. After a failed post, the entry stays, and the watch sends gone again once the
// wait of [loop.goneFailed] has passed. Gone has no limit, so the entry stays until
// the post is done.
func (l *loop) watchEnded(ctx context.Context, e journal.Entry) {
	attrs := []any{slog.String("dispatch_id", e.DispatchID)}
	if e.MachineID != "" {
		attrs = append(attrs, slog.String("machine_id", e.MachineID))
	}
	if l.Clock.Now().Before(l.nextGone(e.DispatchID)) {
		return
	}
	sent := !l.endsArePaused()
	switch {
	case l.sendMachineEnd(ctx, e.DispatchID, contracts.MachineEndGone, attrs):
		l.removeEnded(e)
	case sent:
		l.goneFailed(e.DispatchID)
	}
}

// goneFailed counts a failed post of gone for the dispatch id, and sets the time of its
// next post. The first wait is [WatchInterval], and each later failure doubles it, up
// to [GoneRetryMax]: 1, 2, 4, 8, 16 and 32 minutes, and then 1 hour. A post that the
// pause skipped is not counted, so it goes out at the next watch.
func (l *loop) goneFailed(id string) {
	now := l.Clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	r := l.goneRetry[id]
	r.failures++
	wait := WatchInterval
	for i := 1; i < r.failures && wait < GoneRetryMax; i++ {
		wait *= 2
	}
	r.next = now.Add(min(wait, GoneRetryMax))
	l.goneRetry[id] = r
}

// nextGone is the time before which the watch sends no gone for the dispatch id, or
// the zero time.
func (l *loop) nextGone(id string) time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.goneRetry[id].next
}

// removeEnded removes the entry e, whose cleanup is over, and returns whether it left
// the journal.
func (l *loop) removeEnded(e journal.Entry) bool {
	if !l.remove(e.DispatchID) {
		return false
	}
	l.setLogged(e.MachineID, false)
	return true
}

// cleanUpLogged is [loop.cleanUp] with no read of the log, for a machine that an entry
// reaches with no log read: it is deleting, or it is not listed.
func (l *loop) cleanUpLogged(ctx context.Context, e journal.Entry) {
	l.setLogged(e.MachineID, true)
	l.cleanUp(ctx, e)
}

// takeBack sends dispatched with no machine type for the listed machine m, whose
// dispatch id has no journal entry, as the journal may have been lost while the machine
// runs a dispatch. It returns whether the machine stays. A machine that is deleting or
// stopped, or whose dispatch_id is not a dispatch id, gets no dispatched and does not
// stay. Before dispatched, takeBack reads the machine's log, as [loop.keepLog] does.
//   - On 204, the machine gets a dispatched entry with the lifetime
//     [journal.MaxLifetime], because the claim's lifetime is not known, and its make
//     counts from now. The watch then acts on it as on any dispatched entry.
//   - On 410 gone, the dispatch ended. The machine stays until [StopWait] has passed
//     since the first 410, as [loop.waitsForStop] counts, and then does not stay.
//     Once it stops, it gets no dispatched and does not stay.
//   - On 409 lease_expired or a signed 403 forbidden, the dispatch ended or is not
//     the pool's, and the machine does not stay.
//   - After any other failure, such as no answer, a server error or an answer with no
//     valid signature, the machine stays and the next watch sends dispatched again,
//     until the machine has run longer than [journal.MaxLifetime] and [LifetimeGrace]
//     by its start time in the list, the bound of a dispatched entry with that
//     lifetime. Then it does not stay.
//
// After a failed write of the journal, the machine stays, and the next watch sends
// dispatched again.
func (l *loop) takeBack(ctx context.Context, m contracts.Machine) bool {
	if !journal.IsDispatchID(m.DispatchID) || m.State == contracts.MachineDeleting || m.State == contracts.MachineStopped {
		return false
	}
	attrs := []any{slog.String("dispatch_id", m.DispatchID), slog.String("machine_id", m.ID)}
	l.keepLog(ctx, m.ID)
	err := l.Apiary.Dispatched(ctx, m.DispatchID, m.ID, "")
	switch {
	case err == nil:
	case errors.Is(err, ErrGone) && l.waitsForStop(m.ID):
		l.Log.Info("the dispatch of the machine ended, and the machine stays until it stops", attrs...)
		return true
	case errors.Is(err, ErrGone), errors.Is(err, ErrLeaseExpired), errors.Is(err, ErrForbidden):
		l.Log.Info("the dispatch of the machine ended or is not the pool's", append(attrs, errorAttr(err, nil))...)
		return false
	case l.Clock.Now().After(adapterio.Started(m).Add(time.Duration(journal.MaxLifetime)*time.Minute + LifetimeGrace)):
		l.Log.Warn("sending dispatched failed, and the machine ran longer than the longest lifetime and 15 minutes", append(attrs, errorAttr(err, nil))...)
		return false
	default:
		l.Log.Warn("sending dispatched failed, and the machine stays until the next watch", append(attrs, errorAttr(err, nil))...)
		return true
	}
	e := journal.Entry{DispatchID: m.DispatchID, Phase: journal.PhaseDispatched, MachineID: m.ID, MaxLifetimeMinutes: journal.MaxLifetime}
	if err := l.Journal.Set(e); err != nil {
		l.Log.Error("writing the journal failed", append(attrs, errorAttr(err, nil))...)
		return true
	}
	l.setTime(l.made, m.DispatchID)
	l.Log.Info("took back the machine for its dispatch", attrs...)
	return true
}

// cleanUpStray cleans up the listed machine m, whose dispatch id has no journal entry,
// and returns whether the journal has an entry for it. A machine that is deleting gets
// no read of its log. A dispatch_id in the shape of a dispatch id gets a deleting
// entry, and [loop.cleanUp] does the rest. After a failed write of the journal, such a
// dispatch id gets one delete with no entry, and then one try of machine-end: gone when
// the delete returns gone, deleting when it returns deleting, and delete_failed when it
// fails. Unless gone is done, the dispatch id becomes a pending stray, as
// [loop.watchPending] describes. Any other dispatch id has no dispatch, so it gets one
// delete and no machine-end, and the next watch finds the machine again if it is still
// listed and not deleting. While [loop.uploadLog] reads or uploads the log again at the
// next watch, cleanUpStray deletes nothing, sends no machine-end and writes no entry.
func (l *loop) cleanUpStray(ctx context.Context, m contracts.Machine) bool {
	attrs := []any{slog.String("dispatch_id", m.DispatchID), slog.String("machine_id", m.ID)}
	if m.State == contracts.MachineDeleting {
		l.setLogged(m.ID, true)
	}
	dispatch := journal.IsDispatchID(m.DispatchID)
	if dispatch {
		e := journal.Entry{DispatchID: m.DispatchID, Phase: journal.PhaseDeleting, MachineID: m.ID, MaxLifetimeMinutes: journal.MinLifetime}
		err := l.Journal.Set(e)
		if err == nil {
			l.cleanUp(ctx, e)
			return true
		}
		l.Log.Error("writing the journal failed", append(attrs, errorAttr(err, nil))...)
	}
	state, later, err := l.deleteMachine(ctx, m.DispatchID, m.ID, attrs)
	if later {
		return false
	}
	if err == nil {
		// The machine has no entry that would end its record. While its delete
		// fails, the record stays, so a later watch reads its log no more.
		l.setLogged(m.ID, false)
	}
	if !dispatch {
		return false
	}
	end := contracts.MachineEndDeleting
	switch {
	case err != nil:
		end = contracts.MachineEndDeleteFailed
	case state == contracts.MachineGone:
		end = contracts.MachineEndGone
	}
	sent := !l.endsArePaused()
	done := l.sendMachineEnd(ctx, m.DispatchID, end, attrs)
	// The dispatch id has no entry, so the post leaves no record.
	l.forgetEnds(m.DispatchID)
	switch {
	case end != contracts.MachineEndGone:
		l.setPending(m.DispatchID, m.ID)
	case !done:
		l.setPending(m.DispatchID, "")
		if sent {
			l.goneFailed(m.DispatchID)
		}
	}
	return false
}

// watchPending acts on each pending stray: a stray with a dispatch id whose journal
// write failed, and whose gone is not done. A pending stray with a machine id gets a
// delete with no read of its log at each watch, also when the list no longer shows the
// machine, until the delete returns gone. Then it gets gone with the waits of
// [loop.goneFailed], until the post is done, which includes a signed 400, 403 or 404.
// A pending stray whose dispatch id is known, because the journal has an entry for it,
// is dropped: the entry does the rest. Once gone is done, [loop.goneIsRecent] makes the
// stray loop skip its machine, also in the same watch.
//
// Pending strays are kept in memory only, so a restart loses them. A machine that is
// still listed is then found again as a stray. Otherwise Qory Apiary frees the
// dispatch's slot by its time limit for a slot: the dispatch's max_lifetime_minutes and
// 60 minutes after the latest of the claim and the dispatch's machine events, as
// claim.schema.json of the provisioner contract states.
func (l *loop) watchPending(ctx context.Context, known map[string]bool) {
	for _, id := range l.pendingIDs() {
		if ctx.Err() != nil {
			return
		}
		if known[id] {
			l.dropPending(id)
			continue
		}
		if machineID := l.pendingMachine(id); machineID != "" {
			attrs := []any{slog.String("dispatch_id", id), slog.String("machine_id", machineID)}
			l.setLogged(machineID, true)
			state, _, err := l.deleteMachine(ctx, id, machineID, attrs)
			l.setLogged(machineID, false)
			if err != nil || state != contracts.MachineGone {
				continue
			}
			l.setPending(id, "")
		}
		if l.Clock.Now().Before(l.nextGone(id)) {
			continue
		}
		sent := !l.endsArePaused()
		switch {
		case l.sendMachineEnd(ctx, id, contracts.MachineEndGone, []any{slog.String("dispatch_id", id)}):
			l.dropPending(id)
		case sent:
			l.goneFailed(id)
		}
	}
}

// pendingIDs is the dispatch ids of the pending strays, in sorted order.
func (l *loop) pendingIDs() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Sorted(maps.Keys(l.pending))
}

// setPending makes the dispatch id a pending stray with the machine id to delete, or
// with "" when only its gone is left.
func (l *loop) setPending(id, machineID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending[id] = machineID
}

// isPending is whether the dispatch id is a pending stray.
func (l *loop) isPending(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	_, ok := l.pending[id]
	return ok
}

// pendingMachine is the machine id that the pending stray of the dispatch id still
// deletes, or "".
func (l *loop) pendingMachine(id string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.pending[id]
}

// dropPending ends the pending stray of the dispatch id, with its waits and the record
// of its posts.
func (l *loop) dropPending(id string) {
	l.mu.Lock()
	delete(l.pending, id)
	delete(l.goneRetry, id)
	l.mu.Unlock()
	l.forgetEnds(id)
}

// goneIsRecent is whether gone was done for the dispatch id in the last [ListGrace].
func (l *loop) goneIsRecent(id string) bool {
	now := l.Clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	at, ok := l.goneDone[id]
	return ok && now.Sub(at) < ListGrace
}

// pruneGoneDone drops each time of goneDone that is [ListGrace] old or older.
func (l *loop) pruneGoneDone() {
	now := l.Clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	maps.DeleteFunc(l.goneDone, func(_ string, at time.Time) bool { return now.Sub(at) >= ListGrace })
}

// deleteMachine uploads the log of the machine, as [loop.uploadLog] does, unless it
// counts as logged, and deletes the machine. It returns the state of the delete's
// answer. After an accepted delete, the machine counts as logged. When
// [loop.uploadLog] reads or uploads the log again at the next watch, deleteMachine
// returns later and deletes nothing.
func (l *loop) deleteMachine(ctx context.Context, dispatchID, machineID string, attrs []any) (state string, later bool, err error) {
	if !l.wasLogged(machineID) && l.uploadLog(ctx, dispatchID, machineID, attrs) {
		return "", true, nil
	}
	deleted, err := l.Machines.Delete(ctx, machineID)
	if err != nil {
		l.Log.Warn("deleting a machine failed", append(attrs, errorAttr(err, nil))...)
		return "", false, err
	}
	l.Log.Info("deleted a machine", append(attrs, slog.String("state", string(deleted.State)))...)
	l.setLogged(machineID, true)
	return deleted.State, false, nil
}

// setDeleting writes the entry e in the phase deleting, and returns false when the
// write fails. An entry in that phase writes nothing.
func (l *loop) setDeleting(e journal.Entry, attrs []any) bool {
	if e.Phase == journal.PhaseDeleting {
		return true
	}
	e.Phase = journal.PhaseDeleting
	if err := l.Journal.Set(e); err != nil {
		l.Log.Error("writing the journal failed", append(attrs, errorAttr(err, nil))...)
		return false
	}
	return true
}

// setEnded writes the entry e in the phase ended, and returns whether the entry counts
// as ended. A failed write is logged. When the entry is still as it was, it stays so.
// A write can fail after the journal changed, as when syncing the folder fails, and
// then the entry counts as ended.
func (l *loop) setEnded(e journal.Entry, attrs []any) bool {
	e.Phase = journal.PhaseEnded
	if err := l.Journal.Set(e); err != nil {
		l.Log.Error("writing the journal failed", append(attrs, errorAttr(err, nil))...)
		return l.inJournal(e)
	}
	return true
}

// sendMachineEnd sends state for the dispatch, with one try, and returns whether the
// post is done. It sends a state only when it differs from the last one done for the
// dispatch. A dispatch whose posts stopped gets none. A post that is not sent for those
// reasons ends the count of any failing state. A post is done on 204 and
// [ErrMachineEndStopped], and on [ErrMachineEndUnusable] for deleting and
// delete_failed. Gone is done only on 204 or [ErrMachineEndStopped], as the contract
// requires, so [ErrMachineEndUnusable] to gone is a failure. Any other failure pauses
// machine-end until the next watch starts. While they are paused, a post is not sent
// and counts as failed. The next watch sends the state again.
func (l *loop) sendMachineEnd(ctx context.Context, dispatchID, state string, attrs []any) bool {
	last := l.lastMachineEnd(dispatchID)
	if last == machineEndStopped || last == state {
		l.mu.Lock()
		defer l.mu.Unlock()
		delete(l.failedEnd, dispatchID)
		return true
	}
	attrs = append(attrs, slog.String("state", state))
	if l.endsArePaused() {
		l.machineEndFailed(dispatchID, state, attrs)
		return false
	}
	err := l.Apiary.MachineEnd(ctx, dispatchID, state)
	record := state
	switch {
	case err == nil:
		l.Log.Info("sent machine-end", attrs...)
	case errors.Is(err, ErrMachineEndStopped):
		l.Log.Warn("sending machine-end failed, and the dispatch gets no more machine-end", append(attrs, errorAttr(err, nil))...)
		record = machineEndStopped
	case errors.Is(err, ErrMachineEndUnusable) && state != contracts.MachineEndGone:
		l.Log.Warn("sending machine-end failed, and a later try cannot change the answer", append(attrs, errorAttr(err, nil))...)
	default:
		l.Log.Warn("sending machine-end failed", append(attrs, errorAttr(err, nil))...)
		l.setEndsPaused(true)
		l.machineEndFailed(dispatchID, state, attrs)
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sentEnd[dispatchID] = record
	delete(l.failedEnd, dispatchID)
	if state == contracts.MachineEndGone {
		l.goneDone[dispatchID] = l.Clock.Now()
	}
	return true
}

// machineEndFailed counts a post of state that failed or was not sent. A deleting or
// delete_failed that has failed for [MachineEndLimit] since its first failure is logged
// once and counts as done, so it is dropped and a later state goes out as usual. Gone
// is never dropped: [loop.watchEnded] sends it again until the post is done.
func (l *loop) machineEndFailed(dispatchID, state string, attrs []any) {
	if state == contracts.MachineEndGone {
		return
	}
	now := l.Clock.Now()
	l.mu.Lock()
	f, ok := l.failedEnd[dispatchID]
	if !ok || f.state != state {
		l.failedEnd[dispatchID] = endFailure{state, now}
		l.mu.Unlock()
		return
	}
	if now.Sub(f.at) < MachineEndLimit {
		l.mu.Unlock()
		return
	}
	delete(l.failedEnd, dispatchID)
	l.sentEnd[dispatchID] = state
	l.mu.Unlock()
	l.Log.Error("stopped sending this machine-end state after 24 hours", attrs...)
}

// setEndsPaused sets whether machine-end is paused until the next watch starts.
func (l *loop) setEndsPaused(paused bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.endsPaused = paused
}

// endsArePaused is whether machine-end is paused.
func (l *loop) endsArePaused() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.endsPaused
}

// lastMachineEnd is the record of the dispatch in sentEnd, or "".
func (l *loop) lastMachineEnd(dispatchID string) string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sentEnd[dispatchID]
}

// uploadLog uploads the log of the machine for the dispatch. It reads the log once more,
// unless the copy in lastLogs is final. After a stop, a vendor can return only the console
// output from the boot, so the read takes the place of an earlier copy only when it is
// final and has text. It then becomes the copy, so an upload at a later watch reads
// nothing. With no copy, uploadLog uploads what it read, and nothing after a failed read.
// A log that the answer marks truncated, or that is at the adapter's bound of
// [adapterio.MaxLog] bytes, is uploaded as truncated. With no copy, an empty log uploads
// nothing and returns later, so the next watch reads it again, until the empty read number
// [EmptyLogReads] uploads it. A failed upload returns later too, so the next watch
// uploads the log again, until the failed upload number [LogUploads].
// [ErrMachineLogExists] counts as uploaded, and [ErrForbidden] as the last failed
// upload, because a later upload gets the same refusal. After a successful upload, or
// after the last failed one, the machine counts as logged, and its copy leaves
// lastLogs.
func (l *loop) uploadLog(ctx context.Context, dispatchID, machineID string, attrs []any) (later bool) {
	got, kept := l.lastLog(machineID)
	if !got.Final {
		read, err := l.Machines.Log(ctx, machineID)
		if err != nil {
			l.Log.Warn("reading a machine's log failed", append(attrs, errorAttr(err, nil))...)
		}
		switch {
		case err == nil && read.Final && read.Log != "":
			got = read
			l.setLastLog(machineID, read)
		case kept:
		case err != nil:
			return false
		case read.Log == "" && l.countEmptyLog(machineID) < EmptyLogReads:
			l.Log.Info("the machine's log is empty, and the next watch reads it again", attrs...)
			return true
		default:
			got = read
		}
	}
	err := l.Apiary.MachineLog(ctx, dispatchID, got.Log, got.Truncated || len(got.Log) >= adapterio.MaxLog)
	switch {
	case err == nil:
		l.Log.Info("uploaded a machine's log", attrs...)
	case errors.Is(err, ErrMachineLogExists):
		l.Log.Info("the dispatch has a machine log already", attrs...)
	case !errors.Is(err, ErrForbidden) && l.countFailedLog(machineID) < LogUploads:
		l.Log.Warn("uploading a machine's log failed, and the next watch uploads it again", append(attrs, errorAttr(err, nil))...)
		return true
	default:
		l.Log.Warn("uploading a machine's log failed", append(attrs, errorAttr(err, nil))...)
	}
	l.setLogged(machineID, true)
	return false
}

// lastLog is the copy of the machine id's log in lastLogs, and whether there is one.
func (l *loop) lastLog(machineID string) (contracts.MachinesLogAnswer, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	got, ok := l.lastLogs[machineID]
	return got, ok
}

// setLastLog makes got the copy of the machine id's log in lastLogs.
func (l *loop) setLastLog(machineID string, got contracts.MachinesLogAnswer) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lastLogs[machineID] = got
}

// hasLaterLog is whether a read of the machine id's log returned an empty log, or its
// upload failed, and left the machine for a later watch.
func (l *loop) hasLaterLog(machineID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.emptyLogs[machineID] > 0 || l.failedLogs[machineID] > 0
}

// pruneLogCounts drops the counts of empty reads and failed uploads, the times of
// [loop.waitsForStop] and the copies of lastLogs, of each machine id that neither has
// a journal entry nor is in acted, the machine ids that the stray loop acted on in
// this watch: a stray that is deleting or no longer listed. It reads the journal under
// l.mu, so a count or time that the claim path adds after its journal write is kept.
// No code holds l.mu while it calls the journal.
func (l *loop) pruneLogCounts(acted map[string]bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.Journal.List() {
		acted[e.MachineID] = true
	}
	drop := func(id string, _ int) bool { return !acted[id] }
	maps.DeleteFunc(l.emptyLogs, drop)
	maps.DeleteFunc(l.failedLogs, drop)
	maps.DeleteFunc(l.runEnds, func(id string, _ time.Time) bool { return !acted[id] })
	maps.DeleteFunc(l.lastLogs, func(id string, _ contracts.MachinesLogAnswer) bool { return !acted[id] })
}

// waitsForStop is whether the machine id, whose dispatch ended, stays for a later
// watch, because it may still run the end of its run. It stays until [StopWait] has
// passed since the first call for the machine id, which records the time. A stopped
// machine gets no call: the watch cleans it up with no dispatched. A restart loses the
// times, so the wait starts again, and a stopped machine or the lifetime still ends
// it.
func (l *loop) waitsForStop(machineID string) bool {
	now := l.Clock.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	at, ok := l.runEnds[machineID]
	if !ok {
		at = now
		l.runEnds[machineID] = now
	}
	return now.Sub(at) < StopWait
}

// countEmptyLog counts one more empty read of the machine id's log, and returns the
// count.
func (l *loop) countEmptyLog(machineID string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.emptyLogs[machineID]++
	return l.emptyLogs[machineID]
}

// countFailedLog counts one more failed upload of the machine id's log, and returns
// the count.
func (l *loop) countFailedLog(machineID string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.failedLogs[machineID]++
	return l.failedLogs[machineID]
}

// setLogged marks the machine id as logged, or no longer, and drops its counts and
// its copy in lastLogs.
func (l *loop) setLogged(machineID string, logged bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.emptyLogs, machineID)
	delete(l.failedLogs, machineID)
	delete(l.lastLogs, machineID)
	if logged {
		l.logged[machineID] = true
	} else {
		delete(l.logged, machineID)
	}
}

// wasLogged is whether the machine id gets no more log reads.
func (l *loop) wasLogged(machineID string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.logged[machineID]
}
