package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

var validVariableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)

type availabilitySync struct {
	apiBase    string
	owner      string
	repo       string
	name       string
	token      string
	client     *http.Client
	mu         sync.Mutex
	lastSynced string
}

func newAvailabilitySync(configURL, name, token string) (*availabilitySync, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	if !validVariableName.MatchString(name) {
		return nil, fmt.Errorf("invalid AVAILABILITY_VARIABLE %q", name)
	}
	parsed, err := url.Parse(strings.TrimSpace(configURL))
	if err != nil || parsed.Scheme != "https" || !strings.EqualFold(parsed.Host, "github.com") {
		return nil, fmt.Errorf("AVAILABILITY_VARIABLE requires a https://github.com/OWNER/REPO GITHUB_CONFIG_URL")
	}
	parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, fmt.Errorf("AVAILABILITY_VARIABLE requires a repository GITHUB_CONFIG_URL, got %q", configURL)
	}
	repo := strings.TrimSuffix(parts[1], ".git")
	if repo == "" {
		return nil, fmt.Errorf("AVAILABILITY_VARIABLE requires a non-empty repository name")
	}
	return &availabilitySync{
		apiBase: "https://api.github.com",
		owner:   parts[0],
		repo:    repo,
		name:    name,
		token:   token,
		client:  &http.Client{Timeout: 10 * time.Second},
	}, nil
}

func (a *availabilitySync) set(ctx context.Context, online bool) bool {
	if a == nil {
		return true
	}
	value := "false"
	if online {
		value = "true"
	}
	if err := a.put(ctx, value); err != nil {
		log.Printf("availability variable %s=%s sync failed: %v", a.name, value, err)
		return false
	}
	a.mu.Lock()
	a.lastSynced = value
	a.mu.Unlock()
	log.Printf("availability variable %s=%s", a.name, value)
	return true
}

func (a *availabilitySync) isOnlineSynced() bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastSynced == "true"
}

func (a *availabilitySync) isOfflineSynced() bool {
	if a == nil {
		return true
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastSynced == "false"
}

// ensureOnline publishes true and retries with bounded backoff until GitHub accepts it
// or the returned stop function / parent ctx cancels the loop.
func (a *availabilitySync) ensureOnline(ctx context.Context, initialRetry time.Duration) func() {
	if a == nil || a.isOnlineSynced() {
		return func() {}
	}
	if initialRetry <= 0 {
		initialRetry = 2 * time.Second
	}
	syncCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		delay := initialRetry
		for syncCtx.Err() == nil {
			if a.set(syncCtx, true) {
				return
			}
			if !pause(syncCtx, delay) {
				return
			}
			delay = min(30*time.Second, delay*2)
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

func (a *availabilitySync) setOffline(ctx context.Context) {
	if a == nil {
		return
	}
	if !a.set(ctx, false) {
		a.mu.Lock()
		a.lastSynced = ""
		a.mu.Unlock()
	}
}

func (a *availabilitySync) put(ctx context.Context, value string) error {
	payload, err := json.Marshal(map[string]string{"name": a.name, "value": value})
	if err != nil {
		return err
	}
	patchURL := fmt.Sprintf("%s/repos/%s/%s/actions/variables/%s", a.apiBase, url.PathEscape(a.owner), url.PathEscape(a.repo), url.PathEscape(a.name))
	status, err := a.send(ctx, http.MethodPatch, patchURL, payload)
	if err != nil {
		return err
	}
	if status >= 200 && status < 300 {
		return nil
	}
	if status != http.StatusNotFound {
		return fmt.Errorf("PATCH status %d", status)
	}
	postURL := fmt.Sprintf("%s/repos/%s/%s/actions/variables", a.apiBase, url.PathEscape(a.owner), url.PathEscape(a.repo))
	status, err = a.send(ctx, http.MethodPost, postURL, payload)
	if err != nil {
		return err
	}
	if status >= 200 && status < 300 {
		return nil
	}
	return fmt.Errorf("POST status %d", status)
}

func (a *availabilitySync) send(ctx context.Context, method, target string, payload []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, bytes.NewReader(payload))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer "+a.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("Content-Type", "application/json")
	resp, err := a.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, nil
}
