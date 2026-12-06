package main

import (
	"context"
	"errors"
	"sync"
	"time"
)

var (
	ErrQueueFull     = errors.New("task queue is full")
	ErrPoolStopped   = errors.New("worker pool is stopped")
	ErrInvalidConfig = errors.New("workers, queue capacity and task timeout must be positive")
)

// WorkerPool is a small team of workers.
//
// Tasks wait in a queue (a buffered channel with a fixed size).
// Each worker takes one task ID from the queue, does the work, and takes the next one.
type WorkerPool struct {
	service     *TaskService
	queue       chan int
	workers     int
	taskTimeout time.Duration // max time one task may take

	// ctx belongs to the pool, NOT to any HTTP request.
	// cancel() tells every running task "stop now" (used only when shutdown is too slow).
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	stopped bool

	wg sync.WaitGroup // counts running workers
}

func NewWorkerPool(service *TaskService, workers, queueCapacity int, taskTimeout time.Duration) (*WorkerPool, error) {
	if workers <= 0 || queueCapacity <= 0 || taskTimeout <= 0 {
		return nil, ErrInvalidConfig
	}

	ctx, cancel := context.WithCancel(context.Background())

	p := &WorkerPool{
		service:     service,
		queue:       make(chan int, queueCapacity),
		workers:     workers,
		taskTimeout: taskTimeout,
		ctx:         ctx,
		cancel:      cancel,
	}

	p.wg.Add(workers)
	for i := 0; i < workers; i++ {
		go p.worker()
	}

	return p, nil
}

// worker runs until the queue is closed and empty.
func (p *WorkerPool) worker() {
	defer p.wg.Done()

	for id := range p.queue {
		p.runTask(id)
	}
}

// runTask processes one task with a timeout.
func (p *WorkerPool) runTask(id int) {
	input, err := p.service.startProcessing(id, StatusQueued)
	if err != nil {
		return
	}

	// The task gets at most taskTimeout to finish.
	// It also stops early if the pool's context is canceled.
	ctx, cancel := context.WithTimeout(p.ctx, p.taskTimeout)
	defer cancel()

	_, _ = p.service.runAndComplete(ctx, id, input)
}

// Submit puts a task in the queue and returns right away.
// It never waits: if the queue is full it returns ErrQueueFull.
func (p *WorkerPool) Submit(id int) error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.stopped {
		return ErrPoolStopped
	}

	if err := p.service.markQueued(id); err != nil {
		return err
	}

	select {
	case p.queue <- id:
		return nil
	default:
		p.service.unmarkQueued(id) // Queued -> Pending
		return ErrQueueFull
	}
}

// Shutdown stops the pool nicely.
//
//  1. No new tasks are accepted.
//  2. The queue is closed, so workers finish the tasks already in it and exit.
//  3. We wait for all workers.
//  4. If ctx runs out first, we cancel the running tasks (they become Failed),
//     wait for the workers to exit, and return the ctx error.
func (p *WorkerPool) Shutdown(ctx context.Context) error {
	p.mu.Lock()
	if p.stopped {
		p.mu.Unlock()
		return ErrPoolStopped
	}
	p.stopped = true
	close(p.queue) // safe: Submit checks "stopped" under the same lock
	p.mu.Unlock()

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		p.cancel() // free the context
		return nil
	case <-ctx.Done():
		// Too slow. Tell every task to stop. Processors listen to their
		// context, so the workers finish quickly and nothing is leaked.
		p.cancel()
		<-done
		return ctx.Err()
	}
}

// Stop is Shutdown without a time limit (kept from Checkpoint 2).
func (p *WorkerPool) Stop() error {
	return p.Shutdown(context.Background())
}

func (p *WorkerPool) Workers() int {
	return p.workers
}

func (p *WorkerPool) QueueCapacity() int {
	return cap(p.queue)
}
