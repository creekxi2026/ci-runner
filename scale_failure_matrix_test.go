package main

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/actions/scaleset"
)

type localRejectTransport struct{ trace *[]string }

func (r localRejectTransport) RoundTrip(q *http.Request) (*http.Response, error) {
	*r.trace = append(*r.trace, q.Method+" "+q.URL.Path)
	return nil, errors.New("transport-error")
}

type localAcquireFailure struct {
	fakeSession
	err error
}

func (s *localAcquireFailure) AcquireJobs(context.Context, []int64) ([]int64, error) {
	s.acquired++
	return nil, s.err
}

func TestScaleLocalFailureBranches(t *testing.T) {
	cases := []struct {
		name    string
		failure bool
	}{
		{"completion-pending", true},
		{"acquire-error", true},
		{"demand-success", false},
		{"demand-error", true},
	}
	sentinel := errors.New("injected-error")
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			n := "ci-job-01234567-abc"
			f := &fleet{owner: "unit", jobs: map[string]string{}}
			msg := &scaleset.RunnerScaleSetMessage{MessageID: 31, JobAvailableMessages: []*scaleset.JobAvailable{nil}}
			switch tc.name {
			case "completion-pending":
				f.jobs[n] = "net"
				msg.JobCompletedMessages = []*scaleset.JobCompleted{nil, {RunnerName: n, RunnerID: 42, Result: "failed"}}
			case "acquire-error":
				msg.JobAvailableMessages = append(msg.JobAvailableMessages, &scaleset.JobAvailable{JobMessageBase: scaleset.JobMessageBase{EventName: "workflow_dispatch", RunnerRequestID: 1}})
				f.session = &localAcquireFailure{err: sentinel}
			}
			demandCalls := 0
			if tc.name == "demand-success" || tc.name == "demand-error" {
				f.demandSource = func(context.Context) (int, error) {
					demandCalls++
					if tc.name == "demand-error" {
						return 0, sentinel
					}
					return 0, nil
				}
			}
			var trace []string
			old := engine.Transport
			engine.Transport = localRejectTransport{&trace}
			defer func() { engine.Transport = old }()
			for i := 0; i < 2; i++ {
				err := f.Scale(context.Background(), msg)
				if (err != nil) != tc.failure {
					t.Fatalf("attempt %d: expected failure=%v, got %v", i, tc.failure, err)
				}
				if (tc.name == "acquire-error" || tc.name == "demand-error") && err != sentinel {
					t.Fatalf("error identity changed: %v", err)
				}
			}
			if tc.name == "demand-success" && demandCalls != 1 {
				t.Fatalf("expected 1 demand call, got %d", demandCalls)
			}
			if tc.name == "demand-error" && demandCalls != 2 {
				t.Fatalf("expected 2 demand calls on retry, got %d", demandCalls)
			}
			if f.messages[31].done == tc.failure {
				t.Fatalf("unexpected message done state: %+v", f.messages[31])
			}
			if tc.name == "acquire-error" {
				s := f.session.(*localAcquireFailure)
				if f.messages[31].acquired || s.acquired != 2 {
					t.Fatalf("acquire failure was committed or not retried: %+v", s)
				}
			} else if tc.failure && !f.messages[31].acquired {
				t.Fatalf("successful acquire lost on handler failure")
			}
			if tc.name == "completion-pending" && len(f.jobs) != 1 {
				t.Fatalf("pending cleanup lost its job")
			}
		})
	}
}

func TestScaleCancellationAndNil(t *testing.T) {
	f := &fleet{}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if e := f.Scale(ctx, &scaleset.RunnerScaleSetMessage{MessageID: 1}); e != context.Canceled {
		t.Fatal(e)
	}
	if e := f.Scale(context.Background(), nil); e != nil {
		t.Fatal(e)
	}
}
