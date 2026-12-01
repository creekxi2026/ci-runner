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
	sess   *scaleset.RunnerScaleSetSession
	getFn  func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error)
	mu     sync.Mutex
	closed bool
}

func (s *managedTestSession) Session() scaleset.RunnerScaleSetSession {
	if s.sess != nil {
		return *s.sess
	}
	return scaleset.RunnerScaleSetSession{
		MessageQueueURL:         "https://pipelines.actions.githubusercontent.com/messages",
		MessageQueueAccessToken: "test-token",
	}
}

func (s *managedTestSession) GetMessage(ctx context.Context, last, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	return s.getFn(ctx, last, capacity)
}

func (s *managedTestSession) Close(context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}

func (s *managedTestSession) wasClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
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

func waitOnlineSynced(t *testing.T, a *availabilitySync, ch <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	select {
	case <-ch:
	case <-time.After(time.Until(deadline)):
		t.Error("online availability sync did not reach server")
		return
	}
	for !a.isOnlineSynced() {
		if time.Now().After(deadline) {
			t.Error("availabilitySync did not finish updating lastSynced=true")
			return
		}
		time.Sleep(time.Millisecond)
	}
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
						// Online sync must NOT begin until the first GetMessage succeeds.
						select {
						case <-onlineSynced:
							t.Error("online availability synced before first healthy GetMessage")
						case <-time.After(15 * time.Millisecond):
						}
						return nil, nil
					}
					// Wait for the retried "true" sync to succeed before rotating session.
					waitOnlineSynced(t, avail, onlineSynced)
					return nil, errPollTimeout // Healthy session rotation.
				}
				// Second session completes a healthy poll without re-publishing "true", then cancels.
				if polls == 1 {
					return nil, nil
				}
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

func TestValidateSession(t *testing.T) {
	tests := []struct {
		name    string
		session scaleset.RunnerScaleSetSession
		wantErr bool
	}{
		{
			name: "valid https",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "https://pipelines.actions.githubusercontent.com/_apis/messages?sessionId=abc",
				MessageQueueAccessToken: "jwt-token",
			},
		},
		{
			name: "valid http",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "http://127.0.0.1:8080/messages",
				MessageQueueAccessToken: "jwt-token",
			},
		},
		{
			name: "empty messageQueueUrl",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "",
				MessageQueueAccessToken: "jwt-token",
			},
			wantErr: true,
		},
		{
			name: "whitespace messageQueueUrl",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "   ",
				MessageQueueAccessToken: "jwt-token",
			},
			wantErr: true,
		},
		{
			name: "surrounding whitespace in messageQueueUrl",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "https://pipelines.actions.githubusercontent.com/messages ",
				MessageQueueAccessToken: "jwt-token",
			},
			wantErr: true,
		},
		{
			name: "invalid scheme",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "ftp://pipelines.actions.githubusercontent.com/messages",
				MessageQueueAccessToken: "jwt-token",
			},
			wantErr: true,
		},
		{
			name: "relative url",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "/messages",
				MessageQueueAccessToken: "jwt-token",
			},
			wantErr: true,
		},
		{
			name: "missing host",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "https:///messages",
				MessageQueueAccessToken: "jwt-token",
			},
			wantErr: true,
		},
		{
			name: "port without hostname",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "https://:443/messages",
				MessageQueueAccessToken: "jwt-token",
			},
			wantErr: true,
		},
		{
			name: "malformed url",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "https://[::1",
				MessageQueueAccessToken: "jwt-token",
			},
			wantErr: true,
		},
		{
			name: "empty access token",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "https://pipelines.actions.githubusercontent.com/messages",
				MessageQueueAccessToken: "",
			},
			wantErr: true,
		},
		{
			name: "whitespace access token",
			session: scaleset.RunnerScaleSetSession{
				MessageQueueURL:         "https://pipelines.actions.githubusercontent.com/messages",
				MessageQueueAccessToken: "   ",
			},
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateSession(tc.session)
			if tc.wantErr && err == nil {
				t.Fatalf("expected error for %+v", tc.session)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("unexpected error for %+v: %v", tc.session, err)
			}
		})
	}
}

func TestRunSessionLoopRejectsInvalidSessionsClosesAndPublishesOffline(t *testing.T) {
	var mu sync.Mutex
	var values []string
	onlineSynced := make(chan struct{}, 2)

	avail := newTestAvailability(t, func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		val := body["value"]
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

	invalidSpecs := []scaleset.RunnerScaleSetSession{
		{MessageQueueURL: "", MessageQueueAccessToken: "tok"},
		{MessageQueueURL: "ftp://broker.invalid/queue", MessageQueueAccessToken: "tok"},
		{MessageQueueURL: "https://pipelines.actions.githubusercontent.com/messages", MessageQueueAccessToken: ""},
	}
	var invalidSessions []*managedTestSession
	attempts := 0
	f := &fleet{jobs: map[string]string{}}
	runSessionLoop(ctx, f, avail, func(ctx context.Context) (int, managedSession, error) {
		attempts++
		if attempts <= len(invalidSpecs) {
			spec := invalidSpecs[attempts-1]
			s := &managedTestSession{
				sess: &spec,
				getFn: func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
					t.Errorf("GetMessage called on invalid session attempt %d", attempts)
					return nil, errors.New("unexpected poll")
				},
			}
			invalidSessions = append(invalidSessions, s)
			return 42, s, nil
		}
		polls := 0
		return 42, &managedTestSession{
			getFn: func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
				polls++
				if polls == 1 {
					return nil, nil
				}
				waitOnlineSynced(t, avail, onlineSynced)
				cancel()
				return nil, context.Canceled
			},
		}, nil
	}, time.Millisecond, 2*time.Millisecond)

	if len(invalidSessions) != len(invalidSpecs) {
		t.Fatalf("expected %d invalid attempts, got %d", len(invalidSpecs), len(invalidSessions))
	}
	for i, s := range invalidSessions {
		if !s.wasClosed() {
			t.Fatalf("invalid session %d was not closed", i+1)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	// 3 invalid sessions -> offline ("false"), then valid session healthy -> online ("true"), then shutdown -> offline ("false").
	if len(values) != 3 || values[0] != "false" || values[1] != "true" || values[2] != "false" {
		t.Fatalf("unexpected availability sequence: %v", values)
	}
}

func TestRunSessionLoopHealthGatedAvailabilityOnUnhealthySessions(t *testing.T) {
	t.Run("cold start 400 on first poll flips offline then recovers", func(t *testing.T) {
		var mu sync.Mutex
		var values []string
		onlineSynced := make(chan struct{}, 2)

		avail := newTestAvailability(t, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			val := body["value"]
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

		var sessions []*managedTestSession
		attempts := 0
		f := &fleet{jobs: map[string]string{}}
		runSessionLoop(ctx, f, avail, func(ctx context.Context) (int, managedSession, error) {
			attempts++
			if attempts <= sustainedAcquireFailureLimit {
				s := &managedTestSession{
					getFn: func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
						return nil, scaleset.BadRequestError
					},
				}
				sessions = append(sessions, s)
				return 42, s, nil
			}
			polls := 0
			s := &managedTestSession{
				getFn: func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
					polls++
					if polls == 1 {
						return nil, nil
					}
					waitOnlineSynced(t, avail, onlineSynced)
					cancel()
					return nil, context.Canceled
				},
			}
			sessions = append(sessions, s)
			return 42, s, nil
		}, time.Millisecond, 2*time.Millisecond)

		for i, s := range sessions {
			if !s.wasClosed() {
				t.Fatalf("session %d was not closed", i+1)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if len(values) != 3 || values[0] != "false" || values[1] != "true" || values[2] != "false" {
			t.Fatalf("unexpected availability transitions: %v", values)
		}
	})

	t.Run("healthy session degrades to sustained 400 then flips offline and recovers", func(t *testing.T) {
		var mu sync.Mutex
		var values []string
		onlineSynced := make(chan struct{}, 4)

		avail := newTestAvailability(t, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			val := body["value"]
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

		attempts := 0
		f := &fleet{jobs: map[string]string{}}
		runSessionLoop(ctx, f, avail, func(ctx context.Context) (int, managedSession, error) {
			attempts++
			num := attempts
			polls := 0
			return 42, &managedTestSession{
				getFn: func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
					polls++
					switch {
					case num == 1:
						if polls == 1 {
							return nil, nil // Healthy startup -> publishes "true".
						}
						waitOnlineSynced(t, avail, onlineSynced)
						return nil, scaleset.BadRequestError // Poisoned refreshed JWT -> reacquire.
					case num >= 2 && num < 2+sustainedAcquireFailureLimit:
						// Replacement sessions immediately fail before becoming healthy.
						return nil, scaleset.BadRequestError
					default:
						// Broker recovered!
						if polls == 1 {
							return nil, nil
						}
						waitOnlineSynced(t, avail, onlineSynced)
						cancel()
						return nil, context.Canceled
					}
				},
			}, nil
		}, time.Millisecond, 2*time.Millisecond)

		mu.Lock()
		defer mu.Unlock()
		// Expected: initial "true", then "false" after 3 unhealthy replacement sessions,
		// then "true" on recovery, then "false" on graceful shutdown.
		want := []string{"true", "false", "true", "false"}
		if len(values) != len(want) {
			t.Fatalf("unexpected availability transitions: got %v want %v", values, want)
		}
		for i := range want {
			if values[i] != want[i] {
				t.Fatalf("unexpected availability transitions: got %v want %v", values, want)
			}
		}
	})
}
