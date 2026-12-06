package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"
)

// Config holds all the settings of the app in one place.
type Config struct {
	Workers       int           // how many workers
	QueueCapacity int           // how many tasks can wait in the queue
	TaskTimeout   time.Duration // max time for one task
	Processor     Processor     // who does the text work
}

// App glues everything together: service + worker pool + HTTP server.
type App struct {
	Service *TaskService
	Pool    *WorkerPool
	Server  *http.Server
}

func NewApp(cfg Config) (*App, error) {
	service := NewTaskService(cfg.Processor)

	pool, err := NewWorkerPool(service, cfg.Workers, cfg.QueueCapacity, cfg.TaskTimeout)
	if err != nil {
		return nil, err
	}

	server := &http.Server{
		Handler:           NewHandler(service, pool),
		ReadHeaderTimeout: 5 * time.Second, // do not wait forever for slow clients
	}

	return &App{Service: service, Pool: pool, Server: server}, nil
}

// Serve answers HTTP requests on the listener until Shutdown is called.
// After a normal Shutdown it returns nil.
func (a *App) Serve(ln net.Listener) error {
	err := a.Server.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown stops the app nicely, in this order:
//
//  1. The HTTP server stops taking new connections and waits for
//     requests that are already running.
//  2. The worker pool stops taking tasks, finishes the queued ones,
//     and waits for all workers to exit.
//
// Both steps share ctx, so the whole shutdown has one time limit.
func (a *App) Shutdown(ctx context.Context) error {
	httpErr := a.Server.Shutdown(ctx)
	poolErr := a.Pool.Shutdown(ctx)
	return errors.Join(httpErr, poolErr)
}
