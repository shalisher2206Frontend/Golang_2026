package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// startApp runs the whole app on a free local port.
func startApp(t *testing.T, processor Processor, workers, capacity int) (*App, string, chan error) {
	t.Helper()
	app, err := NewApp(Config{
		Workers:       workers,
		QueueCapacity: capacity,
		TaskTimeout:   time.Minute,
		Processor:     processor,
	})
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	serveErr := make(chan error, 1)
	go func() { serveErr <- app.Serve(ln) }()

	return app, "http://" + ln.Addr().String(), serveErr
}

func postText(t *testing.T, client *http.Client, baseURL, text string) {
	t.Helper()
	resp, err := client.Post(baseURL+"/tasks", "application/json",
		strings.NewReader(fmt.Sprintf(`{"text": %q}`, text)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", resp.StatusCode)
	}
}

// waitResult waits for a value from ch, or fails after 5s (protects from hanging).
func waitResult(t *testing.T, ch chan error, what string) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not finish", what)
		return nil
	}
}

func TestAppGracefulShutdown(t *testing.T) {
	processor := newBlockingProcessor()
	// 1 worker and a queue of 1: easy to fill up.
	app, baseURL, serveErr := startApp(t, processor, 1, 1)
	client := &http.Client{}
	defer client.CloseIdleConnections()

	postText(t, client, baseURL, "first task") // id 1: worker is busy with it
	waitStarted(t, processor, 1)
	postText(t, client, baseURL, "second task") // id 2: waits in the queue (now full)

	// Start the shutdown in the background.
	shutdownDone := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		shutdownDone <- app.Shutdown(ctx)
	}()

	// Wait until the pool says "stopped". Before that, Submit says "queue full"
	// (the queue is full), so the probe task is never accepted by mistake.
	probe := mustCreate(t, app.Service, "probe")
	deadline := time.Now().Add(5 * time.Second)
	for {
		err := app.Pool.Submit(probe.ID)
		if errors.Is(err, ErrPoolStopped) {
			break
		}
		if !errors.Is(err, ErrQueueFull) {
			t.Fatalf("unexpected Submit error: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("pool never stopped accepting tasks")
		}
		time.Sleep(time.Millisecond) // only to retry; the result does not depend on it
	}

	// The worker is still blocked inside task 1, so shutdown cannot be done yet.
	select {
	case err := <-shutdownDone:
		t.Fatalf("shutdown finished before accepted tasks: %v", err)
	default:
	}

	// The HTTP server is already closed for new connections.
	if _, err := http.Get(baseURL + "/tasks/1"); err == nil {
		t.Error("server still accepts connections during shutdown")
	}

	// Let the work finish. Shutdown must now complete without errors.
	close(processor.release)
	if err := waitResult(t, shutdownDone, "shutdown"); err != nil {
		t.Fatalf("expected clean shutdown, got %v", err)
	}
	if err := waitResult(t, serveErr, "server"); err != nil {
		t.Fatalf("Serve returned %v", err)
	}

	// Both accepted tasks were finished. The probe was never accepted.
	for _, id := range []int{1, 2} {
		if got := mustGet(t, app.Service, id); got.Status != StatusCompleted {
			t.Errorf("task %d: expected Completed, got %s", id, got.Status)
		}
	}
	if got := mustGet(t, app.Service, probe.ID); got.Status != StatusPending {
		t.Errorf("probe: expected Pending, got %s", got.Status)
	}

	// All workers have stopped: nobody is processing.
	if active := processor.active.Load(); active != 0 {
		t.Errorf("expected 0 running tasks, got %d", active)
	}
}

func TestAppShutdownTimeout(t *testing.T) {
	processor := newBlockingProcessor() // never released: the task "hangs"
	app, baseURL, serveErr := startApp(t, processor, 1, 5)
	client := &http.Client{}
	defer client.CloseIdleConnections()

	postText(t, client, baseURL, "stuck task")
	waitStarted(t, processor, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := app.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected a deadline error, got %v", err)
	}
	if err := waitResult(t, serveErr, "server"); err != nil {
		t.Fatalf("Serve returned %v", err)
	}

	// The stuck task was canceled, so it is Failed and not Completed.
	if got := mustGet(t, app.Service, 1); got.Status != StatusFailed {
		t.Errorf("expected Failed, got %s", got.Status)
	}
}
