package main

import (
	"context"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"
)

const (
	address         = ":8080"
	workerCount     = 3
	queueCapacity   = 5
	taskTimeout     = 5 * time.Second  // one task may take at most 5s
	shutdownTimeout = 10 * time.Second // shutdown may take at most 10s
	fakeWorkDelay   = 2 * time.Second  // pretend each task is slow, so you can watch it
)

func main() {
	if err := run(); err != nil {
		log.Println("error:", err)
		os.Exit(1)
	}
}

func run() error {
	app, err := NewApp(Config{
		Workers:       workerCount,
		QueueCapacity: queueCapacity,
		TaskTimeout:   taskTimeout,
		Processor:     TextProcessor{Delay: fakeWorkDelay},
	})
	if err != nil {
		return err
	}

	ln, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}

	// ctx is canceled when you press Ctrl+C (SIGINT) or the system sends SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Run the server in its own goroutine so main can wait for Ctrl+C.
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- app.Serve(ln)
	}()
	log.Printf("listening on %s (workers=%d, queue=%d)", address, workerCount, queueCapacity)

	select {
	case <-ctx.Done():
		log.Println("shutdown signal received")
	case err := <-serveErr:
		// The server broke by itself. Still stop the workers.
		_ = app.Pool.Stop()
		return err
	}

	// Give the whole shutdown at most shutdownTimeout.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()

	if err := app.Shutdown(shutdownCtx); err != nil {
		log.Println("shutdown did not finish in time, unfinished tasks were canceled:", err)
		return err
	}

	if err := <-serveErr; err != nil {
		return err
	}
	log.Println("shutdown complete, all accepted tasks finished")
	return nil
}
