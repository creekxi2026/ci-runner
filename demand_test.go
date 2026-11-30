package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/actions/scaleset"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func withProvisioningEngine(t *testing.T) {
	networks := map[string]string{}
	withEngine(t, func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		switch {
		case strings.HasSuffix(p, "/containers/create"):
			var body struct{ HostConfig map[string]any }
			json.NewDecoder(r.Body).Decode(&body)
			networks[r.URL.Query().Get("name")] = body.HostConfig["NetworkMode"].(string)
			w.WriteHeader(201)
		case strings.HasSuffix(p, "/json"):
			name := strings.TrimSuffix(strings.TrimPrefix(p, "/v1.47/containers/"), "/json")
			json.NewEncoder(w).Encode(obj{"State": obj{"Running": true}, "NetworkSettings": obj{"Networks": obj{networks[name]: obj{"IPAddress": "172.20.0.3"}}}})
		case strings.HasSuffix(p, "/exec"):
			io.WriteString(w, `{"Id":"ready"}`)
		case strings.Contains(p, "/wait"):
			io.WriteString(w, `{"StatusCode":0}`)
		default:
			w.WriteHeader(200)
		}
	})
}

type pendingSession struct {
	freshSession
	reads   int
	pending *scaleset.RunnerScaleSetMessage
}

func (s *pendingSession) GetMessage(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
	s.reads++
	if s.reads > 1 {
		s.cancel()
		return nil, context.Canceled
	}
	return s.pending, nil
}
func (s *pendingSession) DeleteMessage(context.Context, int) error { return nil }

func TestNewSessionDoesNotDuplicatePendingCreationPlan(t *testing.T) {
	withProvisioningEngine(t)
	api := &fakeRunners{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := &fleet{client: api, set: 42, jobs: map[string]string{"busy": "busy-net"}, messages: map[int]*messageProgress{7: {acquired: true}}, demandSource: func(context.Context) (int, error) { return 2, nil }}
	f.session = &pendingSession{freshSession: freshSession{fakeSession: fakeSession{cancel: cancel}, stats: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}}, pending: &scaleset.RunnerScaleSetMessage{MessageID: 7, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}}}
	_ = f.listen(ctx, time.Millisecond)
	if api.generated != 1 || len(f.snapshot()) != 2 {
		t.Fatalf("duplicated pending plan: JIT=%d jobs=%d", api.generated, len(f.snapshot()))
	}
}

func TestRetiredSnapshotCannotResurrectState(t *testing.T) {
	f := &fleet{jobs: map[string]string{"retired": "net"}}
	_ = f.state("retired")
	f.mu.Lock()
	delete(f.jobs, "retired")
	delete(f.states, "retired")
	f.mu.Unlock()
	if f.state("retired") != nil || len(f.states) != 0 {
		t.Fatal("stale snapshot resurrected retired state")
	}
}

func TestLocalCleanupRechecksUnservedDemand(t *testing.T) {
	withProvisioningEngine(t)
	api := &fakeRunners{}
	f := &fleet{client: api, set: 42, jobs: map[string]string{"tombstone": "dead-net"}, changes: make(chan struct{}, 1), demandSource: func(context.Context) (int, error) { return 1, nil }}
	f.state("tombstone").cleaning = true
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() { defer close(done); f.coordinate(ctx, time.Millisecond) }()
	f.maintain(ctx, time.Millisecond)
	<-done
	if api.generated != 1 || len(f.snapshot()) != 1 {
		t.Fatalf("cleanup lost assigned demand: JIT=%d jobs=%d", api.generated, len(f.snapshot()))
	}
}

// Retained from the former diagnostics-equivalence test: a transient bootstrap
// demand failure must be retried before the session proceeds.
func TestBootstrapDemandFailureRetries(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	session := &fakeSession{cancel: cancel, msg: &scaleset.RunnerScaleSetMessage{MessageID: 8}}
	calls := 0
	fleet := &fleet{session: session, jobs: map[string]string{}, demandSource: func(context.Context) (int, error) {
		calls++
		if calls == 1 {
			return 0, errors.New("fixture demand unavailable")
		}
		return 0, nil
	}}
	err := fleet.listen(ctx, time.Millisecond)
	if calls < 2 || !errors.Is(err, context.Canceled) {
		t.Fatalf("bootstrap demand retry: calls=%d error=%v", calls, err)
	}
}

func TestCoordinateReactsImmediatelyToChangesWithoutIntervalDelay(t *testing.T) {
	reconciled := make(chan struct{}, 4)
	f := &fleet{
		jobs:    map[string]string{},
		changes: make(chan struct{}, 1),
		demandSource: func(context.Context) (int, error) {
			select {
			case reconciled <- struct{}{}:
			default:
			}
			return 0, nil
		},
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	// Use a large 10s interval; signaling f.changes twice back-to-back must wake immediately both times.
	go func() {
		defer close(done)
		f.coordinate(ctx, 10*time.Second)
	}()

	for i := range 2 {
		start := time.Now()
		f.changed()
		select {
		case <-reconciled:
			if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
				t.Fatalf("iteration %d delayed by %v", i, elapsed)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatalf("iteration %d did not reconcile immediately on f.changes", i)
		}
	}
	cancel()
	<-done
}

func TestCoordinatePausesOnCapacityInsteadOfHotLooping(t *testing.T) {
	// Fill sharedWork capacity (limit=1) with an existing lease while f.jobs is empty,
	// so additions(want=1, len(f.jobs)=0, limit=1) == 1 and f.start() hits errCapacity.
	work, err := openSharedWork(t.TempDir(), "vol", "owner", 1)
	if err != nil {
		t.Fatal(err)
	}
	defer work.Close()
	if err := work.reserve("ci-job-12345678-123", false); err != nil {
		t.Fatal(err)
	}

	calls := 0
	f := &fleet{
		maxJobs: 1,
		work:    work,
		jobs:    map[string]string{},
		changes: make(chan struct{}, 1),
		demandSource: func(context.Context) (int, error) {
			calls++
			return 1, nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()
	f.changed()
	f.coordinate(ctx, 40*time.Millisecond)
	// With a 40ms pause over 120ms, coordinate should probe at most ~4 times, never thousands.
	if calls < 1 || calls > 5 {
		t.Fatalf("expected bounded backoff on errCapacity, got %d demand calls in 120ms", calls)
	}
}
