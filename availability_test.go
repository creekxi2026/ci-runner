package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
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
