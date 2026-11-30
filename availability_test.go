package main

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/actions/scaleset"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestAvailabilitySyncConfigValidation(t *testing.T) {
	a, err := newAvailabilitySync("https://github.com/owner/repo", "", "tok")
	if err != nil || a != nil {
		t.Fatalf("empty name should disable sync, got a=%v err=%v", a, err)
	}
	if _, err := newAvailabilitySync("https://github.com/owner/repo", "bad-name", "tok"); err == nil {
		t.Fatal("expected invalid variable name error")
	}
	if _, err := newAvailabilitySync("https://github.com/owner", "PRIVATE_RUNNER_ONLINE", "tok"); err == nil {
		t.Fatal("expected org-only URL error")
	}
	a, err = newAvailabilitySync("https://github.com/owner/repo.git", "PRIVATE_RUNNER_ONLINE", "tok")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if a.owner != "owner" || a.repo != "repo" || a.name != "PRIVATE_RUNNER_ONLINE" {
		t.Fatalf("unexpected parsed config: %+v", a)
	}
}

func TestAvailabilitySyncPatchAndCreateOn404(t *testing.T) {
	var methods []string
	var paths []string
	var bodies []map[string]string
	created := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret-tok" {
			t.Errorf("unexpected auth header: %q", r.Header.Get("Authorization"))
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
		}
		methods = append(methods, r.Method)
		paths = append(paths, r.URL.Path)
		bodies = append(bodies, body)
		switch {
		case r.Method == http.MethodPatch && !created:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost:
			created = true
			w.WriteHeader(http.StatusCreated)
		case r.Method == http.MethodPatch && created:
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	a, err := newAvailabilitySync("https://github.com/creekxi2026/closet-ai", "PRIVATE_RUNNER_ONLINE", "secret-tok")
	if err != nil {
		t.Fatal(err)
	}
	a.apiBase = srv.URL
	a.client = srv.Client()

	if err := a.put(context.Background(), "true"); err != nil {
		t.Fatalf("first put (404 -> create) failed: %v", err)
	}
	if err := a.put(context.Background(), "false"); err != nil {
		t.Fatalf("second put (patch) failed: %v", err)
	}
	if len(methods) != 3 || methods[0] != "PATCH" || methods[1] != "POST" || methods[2] != "PATCH" {
		t.Fatalf("unexpected method sequence: %v", methods)
	}
	if paths[0] != "/repos/creekxi2026/closet-ai/actions/variables/PRIVATE_RUNNER_ONLINE" ||
		paths[1] != "/repos/creekxi2026/closet-ai/actions/variables" ||
		paths[2] != "/repos/creekxi2026/closet-ai/actions/variables/PRIVATE_RUNNER_ONLINE" {
		t.Fatalf("unexpected paths: %v", paths)
	}
	if bodies[1]["value"] != "true" || bodies[2]["value"] != "false" {
		t.Fatalf("unexpected bodies: %v", bodies)
	}
}

type managedTestSession struct {
	fakeSession
	getFn  func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error)
	closed bool
}

func (s *managedTestSession) GetMessage(ctx context.Context, last, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	return s.getFn(ctx, last, capacity)
}

func (s *managedTestSession) Close(context.Context) error {
	s.closed = true
	return nil
}

func newTestAvailability(t *testing.T, handler http.HandlerFunc) *availabilitySync {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	a, err := newAvailabilitySync("https://github.com/acme/repo", "PRIVATE_RUNNER_ONLINE", "tok")
	if err != nil {
		t.Fatal(err)
	}
	a.apiBase = srv.URL
	a.client = srv.Client()
	return a
}

func TestAvailabilityDoesNotFlapOnHealthyReacquireAndRetriesFailedOnlineSync(t *testing.T) {
	var mu sync.Mutex
	var values []string
	firstTrueFails := true
	onlineSynced := make(chan struct{}, 1)

	avail := newTestAvailability(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		val := body["value"]
		if val == "true" && firstTrueFails {
			firstTrueFails = false
			mu.Unlock()
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		values = append(values, val)
		if val == "true" {
			select {
			case onlineSynced <- struct{}{}:
			default:
			}
		}
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sessionsCreated := 0
	f := &fleet{jobs: map[string]string{}}
	runSessionLoop(ctx, f, avail, func(ctx context.Context) (int, managedSession, error) {
		sessionsCreated++
		num := sessionsCreated
		polls := 0
		return 42, &managedTestSession{
			getFn: func(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
				polls++
				if num == 1 {
					if polls == 1 {
						// Wait for the retried "true" sync to succeed before rotating session.
						select {
						case <-onlineSynced:
						case <-time.After(time.Second):
							t.Error("online availability retry did not succeed")
						}
						return nil, nil
					}
					return nil, errPollTimeout // Healthy session rotation.
				}
				// Second session: wait briefly then cancel for graceful shutdown.
				cancel()
				return nil, context.Canceled
			},
		}, nil
	}, time.Millisecond, 5*time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	// Expected sequence: ["true", "false"] — NO "false" flap between session 1 and session 2!
	if sessionsCreated != 2 {
		t.Fatalf("expected 2 sessions, got %d", sessionsCreated)
	}
	if len(values) != 2 || values[0] != "true" || values[1] != "false" {
		t.Fatalf("unexpected availability transitions (flapped or stuck): %v", values)
	}
}

func TestAvailabilityPublishesOfflineOnSustainedAcquireFailuresAndResetsBackoff(t *testing.T) {
	var mu sync.Mutex
	var values []string
	avail := newTestAvailability(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		values = append(values, body["value"])
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Fail 3 consecutive acquires (triggers offline), then succeed cleanly, then rotate, then cancel.
	attempts := 0
	var rotateTimes []time.Time
	f := &fleet{jobs: map[string]string{}}
	runSessionLoop(ctx, f, avail, func(ctx context.Context) (int, managedSession, error) {
		attempts++
		if attempts <= 3 {
			return 0, nil, errors.New("network unreachable")
		}
		rotateTimes = append(rotateTimes, time.Now())
		if attempts == 4 {
			polls := 0
			return 42, &managedTestSession{
				getFn: func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
					polls++
					if polls == 1 {
						return nil, nil // Marks session healthy -> resets backoff!
					}
					return nil, scaleset.NotFoundError
				},
			}, nil
		}
		cancel()
		return 42, &managedTestSession{
			getFn: func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
				return nil, context.Canceled
			},
		}, nil
	}, 5*time.Millisecond, 5*time.Millisecond)

	if len(rotateTimes) != 2 {
		t.Fatalf("expected 2 session acquisitions after outage, got %d", len(rotateTimes))
	}
	// If backoff had NOT reset after the healthy session, delay would have grown to 40ms+;
	// with reset it stays at ~5ms.
	if gap := rotateTimes[1].Sub(rotateTimes[0]); gap > 30*time.Millisecond {
		t.Fatalf("backoff did not reset after healthy session: gap=%v", gap)
	}
	mu.Lock()
	defer mu.Unlock()
	// Should have published false on 3rd failure, then true on recovery (or shutdown false).
	if len(values) < 2 || values[0] != "false" || values[len(values)-1] != "false" {
		t.Fatalf("expected offline on sustained failure and shutdown: %v", values)
	}
}
