package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// newTestServer starts the real HTTP handler on a test server.
func newTestServer(t *testing.T, processor Processor, workers, capacity int) (*TaskService, *WorkerPool, *httptest.Server) {
	t.Helper()
	service := NewTaskService(processor)
	pool := newPool(t, service, workers, capacity)
	server := httptest.NewServer(NewHandler(service, pool))
	t.Cleanup(server.Close)
	return service, pool, server
}

// call sends one HTTP request and decodes the JSON answer.
// taskResponse also has an "error" field, so it fits error answers too.
func call(t *testing.T, method, url, body string) (int, taskResponse, http.Header) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	var data taskResponse
	if resp.StatusCode != http.StatusMethodNotAllowed {
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("expected JSON answer, got Content-Type %q", ct)
		}
		if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
			t.Fatalf("answer is not valid JSON: %v", err)
		}
	}
	return resp.StatusCode, data, resp.Header
}

func TestHTTPCreateTask(t *testing.T) {
	processor := newBlockingProcessor()
	service, pool, server := newTestServer(t, processor, 2, 5)

	status, data, _ := call(t, "POST", server.URL+"/tasks", `{"text": "Hello Go world"}`)

	// The answer comes back while the worker is still blocked:
	// the handler did not wait for the work.
	if status != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", status)
	}
	if data.ID != 1 || data.Status != StatusQueued {
		t.Errorf("unexpected answer: %+v", data)
	}

	task := mustGet(t, service, data.ID)
	if task.Input != "Hello Go world" {
		t.Errorf("wrong input saved: %q", task.Input)
	}
	if task.Status == StatusCompleted {
		t.Error("task must not be completed before the worker is released")
	}

	close(processor.release)
	if err := pool.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPCreateTaskBadInput(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"malformed JSON", `{"text": `},
		{"not JSON at all", `hello`},
		{"empty body", ``},
		{"wrong type", `{"text": 5}`},
		{"unknown field", `{"txt": "hello"}`},
		{"empty text", `{"text": ""}`},
		{"only spaces", `{"text": "   "}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			service, _, server := newTestServer(t, TextProcessor{}, 1, 1)

			status, data, _ := call(t, "POST", server.URL+"/tasks", tt.body)
			if status != http.StatusBadRequest {
				t.Errorf("expected 400, got %d", status)
			}
			if data.Error == "" {
				t.Error("expected an error message")
			}
			if _, err := service.Get(1); err == nil {
				t.Error("bad input must not create a task")
			}
		})
	}
}

func TestHTTPGetTaskFollowsProcessing(t *testing.T) {
	processor := newBlockingProcessor()
	_, pool, server := newTestServer(t, processor, 2, 5)

	_, created, _ := call(t, "POST", server.URL+"/tasks", `{"text": "Hello Go world"}`)
	url := fmt.Sprintf("%s/tasks/%d", server.URL, created.ID)

	// A worker picked it up: GET shows Processing and no result yet.
	waitStarted(t, processor, 1)
	status, data, _ := call(t, "GET", url, "")
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	if data.Status != StatusProcessing || data.Result != nil {
		t.Errorf("expected Processing without result, got %+v", data)
	}

	// Let the worker finish, then GET shows the result.
	close(processor.release)
	if err := pool.Stop(); err != nil {
		t.Fatal(err)
	}

	status, data, _ = call(t, "GET", url, "")
	if status != http.StatusOK {
		t.Fatalf("expected 200, got %d", status)
	}
	if data.ID != created.ID || data.Status != StatusCompleted || data.Text != "Hello Go world" {
		t.Errorf("unexpected answer: %+v", data)
	}
	if data.Result == nil || *data.Result != (resultResponse{Words: 3, Runes: 14}) {
		t.Errorf("wrong result: %+v", data.Result)
	}
}

func TestHTTPGetTaskErrors(t *testing.T) {
	_, _, server := newTestServer(t, TextProcessor{}, 1, 1)

	tests := []struct {
		path string
		want int
	}{
		{"/tasks/999", http.StatusNotFound},
		{"/tasks/abc", http.StatusBadRequest},
		{"/tasks/0", http.StatusBadRequest},
		{"/tasks/-1", http.StatusBadRequest},
	}
	for _, tt := range tests {
		status, data, _ := call(t, "GET", server.URL+tt.path, "")
		if status != tt.want {
			t.Errorf("GET %s: expected %d, got %d", tt.path, tt.want, status)
		}
		if data.Error == "" {
			t.Errorf("GET %s: expected an error message", tt.path)
		}
	}
}

func TestHTTPWrongMethod(t *testing.T) {
	_, _, server := newTestServer(t, TextProcessor{}, 1, 1)

	for _, req := range []struct{ method, path string }{
		{"GET", "/tasks"},
		{"DELETE", "/tasks/1"},
		{"PUT", "/tasks/1"},
	} {
		status, _, _ := call(t, req.method, server.URL+req.path, "")
		if status != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: expected 405, got %d", req.method, req.path, status)
		}
	}
}

func TestHTTPQueueFull(t *testing.T) {
	processor := newBlockingProcessor()
	service, pool, server := newTestServer(t, processor, 1, 1)

	// Task 1 keeps the only worker busy.
	if status, _, _ := call(t, "POST", server.URL+"/tasks", `{"text": "one"}`); status != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", status)
	}
	waitStarted(t, processor, 1)

	// Task 2 takes the only queue slot.
	if status, _, _ := call(t, "POST", server.URL+"/tasks", `{"text": "two"}`); status != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", status)
	}

	// Task 3 has no room.
	status, data, header := call(t, "POST", server.URL+"/tasks", `{"text": "three"}`)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", status)
	}
	if !strings.Contains(data.Error, "queue is full") {
		t.Errorf("unexpected error message: %q", data.Error)
	}
	if header.Get("Retry-After") == "" {
		t.Error("expected a Retry-After header")
	}

	// The rejected task was not kept.
	if _, err := service.Get(3); err == nil {
		t.Error("rejected task must not be stored")
	}

	close(processor.release)
	if err := pool.Stop(); err != nil {
		t.Fatal(err)
	}
}

func TestHTTPConcurrentRequests(t *testing.T) {
	service, pool, server := newTestServer(t, TextProcessor{}, 4, 500)

	const clients = 20
	const perClient = 10

	type created struct {
		id   int
		text string
	}
	results := make(chan created, clients*perClient)

	var wg sync.WaitGroup
	for c := 0; c < clients; c++ {
		wg.Add(1)
		go func(c int) {
			defer wg.Done()
			for i := 0; i < perClient; i++ {
				text := fmt.Sprintf("client %d request %d", c, i)
				body := fmt.Sprintf(`{"text": %q}`, text)

				resp, err := http.Post(server.URL+"/tasks", "application/json", strings.NewReader(body))
				if err != nil {
					t.Error(err)
					return
				}
				var data taskResponse
				err = json.NewDecoder(resp.Body).Decode(&data)
				resp.Body.Close()
				if err != nil || resp.StatusCode != http.StatusAccepted {
					t.Errorf("POST failed: status %d, err %v", resp.StatusCode, err)
					return
				}
				results <- created{id: data.ID, text: text}
			}
		}(c)
	}
	wg.Wait()
	close(results)

	// Wait for all workers to finish.
	if err := pool.Stop(); err != nil {
		t.Fatal(err)
	}

	seen := make(map[int]bool)
	for r := range results {
		if seen[r.id] {
			t.Errorf("duplicate id %d", r.id)
		}
		seen[r.id] = true

		got := mustGet(t, service, r.id)
		// Each task keeps its own text and its own result ("client C request I" = 4 words).
		if got.Input != r.text || got.Status != StatusCompleted ||
			got.Result != (Result{Words: 4, Runes: len(r.text)}) {
			t.Errorf("task %d is wrong: %+v", r.id, got)
		}
	}
	if len(seen) != clients*perClient {
		t.Errorf("expected %d tasks, got %d", clients*perClient, len(seen))
	}
}

func TestHTTPRejectsAfterShutdown(t *testing.T) {
	service, pool, server := newTestServer(t, TextProcessor{}, 1, 5)

	if err := pool.Stop(); err != nil {
		t.Fatal(err)
	}

	status, data, _ := call(t, "POST", server.URL+"/tasks", `{"text": "too late"}`)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", status)
	}
	if !strings.Contains(data.Error, "shutting down") {
		t.Errorf("unexpected error message: %q", data.Error)
	}
	if _, err := service.Get(1); err == nil {
		t.Error("rejected task must not be stored")
	}
}

// The HTTP request ends right after the 202 answer. Its context is canceled
// then. That must NOT cancel the task that is already in the worker pool.
func TestHTTPRequestContextDoesNotCancelTask(t *testing.T) {
	processor := newBlockingProcessor()
	service := NewTaskService(processor)
	pool := newPool(t, service, 1, 5)
	handler := NewHandler(service, pool)

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/tasks", strings.NewReader(`{"text": "keep going"}`)).WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", rec.Code)
	}

	waitStarted(t, processor, 1)
	cancel() // the client is gone

	close(processor.release)
	if err := pool.Stop(); err != nil {
		t.Fatal(err)
	}

	if got := mustGet(t, service, 1); got.Status != StatusCompleted {
		t.Errorf("expected Completed, got %s (%s)", got.Status, got.Error)
	}
}
