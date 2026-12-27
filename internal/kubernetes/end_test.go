package kubernetes

import (
	"context"
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"github.com/qoryai/hive/internal/journal"
	"github.com/qoryai/hive/internal/loop"
	"github.com/qoryai/integrations/contracts"
)

// endClock is the clock of a loop in which only the watch waits. Each wait of the watch
// arrives in waits.
type endClock struct {
	now   time.Time
	waits chan chan time.Time
}

func (c *endClock) Now() time.Time { return c.now }

func (c *endClock) After(time.Duration) <-chan time.Time {
	ch := make(chan time.Time, 1)
	c.waits <- ch
	return ch
}

// endApiary is a Qory Apiary with no work, which records each machine log and machine-end.
type endApiary struct {
	loop.Apiary
	logs, ends []string
}

func (a *endApiary) Claim(ctx context.Context, _ []contracts.MachineSpec) (loop.Claim, bool, error) {
	<-ctx.Done()
	return loop.Claim{}, false, ctx.Err()
}

func (a *endApiary) Dispatched(context.Context, string, string, string) error { return nil }

func (a *endApiary) MachineLog(_ context.Context, _, log string, _ bool) error {
	a.logs = append(a.logs, log)
	return nil
}

func (a *endApiary) MachineEnd(_ context.Context, _, state string) error {
	a.ends = append(a.ends, state)
	return nil
}

// endMachines runs the adapter's commands for the loop, with the settings file at path.
type endMachines struct {
	loop.Machines
	h    *Handler
	path string
}

func (m endMachines) Check(ctx context.Context) ([]contracts.MachineSpec, error) {
	a, err := m.h.Check(ctx, m.path, contracts.MachinesCheck{})
	return a.Offers, err
}

func (m endMachines) List(ctx context.Context, pool string) (contracts.MachinesListAnswer, error) {
	return m.h.List(ctx, m.path, contracts.MachinesList{Pool: pool})
}

func (m endMachines) Log(ctx context.Context, id string) (contracts.MachinesLogAnswer, error) {
	return m.h.Log(ctx, m.path, contracts.MachinesLog{ID: id})
}

func (m endMachines) Delete(ctx context.Context, id string) (contracts.MachinesDeleteAnswer, error) {
	return m.h.Delete(ctx, m.path, contracts.MachinesDelete{ID: id})
}

// TestAFinishedPodIsGoneAtTheNextWatch runs the provisioner's loop with the adapter. A pod
// ends one second after a watch read its log. The next watch uploads the log with the
// lines written after that read, deletes the pod and sends gone, so the pool has the place
// again.
func TestAFinishedPodIsGoneAtTheNextWatch(t *testing.T) {
	f := newAPI(t)
	h, _ := testHandler()
	f.set(t, testPod, testDispatchID, `{"phase": "Running", "containerStatuses": [{"name": "run", "state": {"running": {}}}]}`)
	f.logs["run"] = "the run works\n"
	clock := &endClock{now: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), waits: make(chan chan time.Time, 4)}
	j, err := journal.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Set(journal.Entry{DispatchID: testDispatchID, Phase: journal.PhaseDispatched, MachineID: testPod, MaxLifetimeMinutes: 60}); err != nil {
		t.Fatal(err)
	}
	apiary := &endApiary{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- loop.Run(ctx, loop.Config{PoolID: testPool, GatewayAddress: netip.MustParseAddr("192.0.2.10"), Apiary: apiary,
			Machines: endMachines{h: h, path: f.settings(t)}, Journal: j, Clock: clock, Log: slog.New(slog.DiscardHandler)})
	}()
	wait := <-clock.waits
	watch := func() {
		clock.now = clock.now.Add(loop.WatchInterval)
		wait <- clock.now
		wait = <-clock.waits
	}
	watch()
	f.logs["run"] += "the end of the run\n"
	f.set(t, testPod, testDispatchID, `{"phase": "Succeeded", "containerStatuses": [{"name": "run", "state": {"terminated": {"exitCode": 0, "reason": "Completed", "finishedAt": "`+clock.now.Add(time.Second).Format(time.RFC3339)+`"}}}]}`)
	rounds := 0
	for len(j.List()) > 0 && rounds < 10 {
		watch()
		rounds++
	}
	cancel()
	if err := <-done; err != nil {
		t.Error(err)
	}
	if rounds != 1 {
		t.Errorf("%d watches from the end of the pod to gone, want 1", rounds)
	}
	if want := "the run works\nthe end of the run\n"; len(apiary.logs) != 1 || apiary.logs[0] != want {
		t.Errorf("machine logs %q, want %q", apiary.logs, want)
	}
	if len(apiary.ends) != 1 || apiary.ends[0] != contracts.MachineEndGone {
		t.Errorf("machine-end %q, want one gone", apiary.ends)
	}
}
