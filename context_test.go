package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestTextProcessorStopsWhenCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // canceled before we even start

	result, err := TextProcessor{}.Process(ctx, "Hello Go world")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if result != (Result{}) {
		t.Errorf("canceled work must not return a result, got %+v", result)
	}
}

func TestTextProcessorTimeout(t *testing.T) {
	// The work would take an hour, but we only allow 20ms.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, err := TextProcessor{Delay: time.Hour}.Process(ctx, "slow text")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}
}

func TestTextProcessorDelayFinishes(t *testing.T) {
	result, err := TextProcessor{Delay: time.Millisecond}.Process(context.Background(), "Hello Go world")
	if err != nil {
		t.Fatal(err)
	}
	if result != (Result{Words: 3, Runes: 14}) {
		t.Errorf("wrong result: %+v", result)
	}
}

func TestTaskTimeoutMarksTaskFailed(t *testing.T) {
	processor := newBlockingProcessor()
	service := NewTaskService(processor)

	// 1 worker, each task may take only 50ms.
	pool, err := NewWorkerPool(service, 1, 5, 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}

	slow := mustCreate(t, service, "slow task")
	next := mustCreate(t, service, "next task")
	for _, id := range []int{slow.ID, next.ID} {
		if err := pool.Submit(id); err != nil {
			t.Fatal(err)
		}
	}

	// "slow" is never released, so it must time out. Only after that can the
	// single worker start "next". When "next" has started, "slow" is finished.
	waitStarted(t, processor, 2)
	close(processor.release) // let "next" finish normally

	if err := pool.Stop(); err != nil {
		t.Fatal(err)
	}

	got := mustGet(t, service, slow.ID)
	if got.Status != StatusFailed {
		t.Errorf("timed out task: expected Failed, got %s", got.Status)
	}
	if !strings.Contains(got.Error, "deadline exceeded") {
		t.Errorf("expected a deadline error, got %q", got.Error)
	}
	if got.Result != (Result{}) {
		t.Errorf("timed out task must not have a result, got %+v", got.Result)
	}

	// The worker survived the timeout and processed the next task.
	if got := mustGet(t, service, next.ID); got.Status != StatusCompleted {
		t.Errorf("next task: expected Completed, got %s", got.Status)
	}
}

func TestShutdownWithTimeLeftFinishesTasks(t *testing.T) {
	processor := newBlockingProcessor()
	service := NewTaskService(processor)
	pool := newPool(t, service, 2, 10)

	var ids []int
	for _, text := range []string{"a", "b", "c", "d"} {
		task := mustCreate(t, service, text)
		if err := pool.Submit(task.ID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, task.ID)
	}
	waitStarted(t, processor, 2)
	close(processor.release)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.Shutdown(ctx); err != nil {
		t.Fatalf("expected clean shutdown, got %v", err)
	}

	for _, id := range ids {
		if got := mustGet(t, service, id); got.Status != StatusCompleted {
			t.Errorf("task %d: expected Completed, got %s", id, got.Status)
		}
	}
}

func TestShutdownDeadlineCancelsTasks(t *testing.T) {
	processor := newBlockingProcessor()
	service := NewTaskService(processor)
	pool := newPool(t, service, 1, 5)

	running := mustCreate(t, service, "running")
	waiting := mustCreate(t, service, "waiting")
	if err := pool.Submit(running.ID); err != nil {
		t.Fatal(err)
	}
	waitStarted(t, processor, 1)
	if err := pool.Submit(waiting.ID); err != nil {
		t.Fatal(err)
	}

	// Nobody releases the processor, so shutdown cannot finish in 50ms.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	err := pool.Shutdown(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded, got %v", err)
	}

	// Shutdown returned, so all workers have exited (no goroutine leak)
	// and nobody is still inside Process.
	if active := processor.active.Load(); active != 0 {
		t.Errorf("expected no running tasks, got %d", active)
	}

	// Canceled tasks are Failed, never Completed.
	for _, id := range []int{running.ID, waiting.ID} {
		got := mustGet(t, service, id)
		if got.Status != StatusFailed {
			t.Errorf("task %d: expected Failed, got %s", id, got.Status)
		}
		if !strings.Contains(got.Error, "canceled") {
			t.Errorf("task %d: expected a cancel error, got %q", id, got.Error)
		}
	}

	// New work is rejected after shutdown.
	late := mustCreate(t, service, "late")
	if err := pool.Submit(late.ID); !errors.Is(err, ErrPoolStopped) {
		t.Errorf("expected ErrPoolStopped, got %v", err)
	}
}
