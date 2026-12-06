package main

import (
	"context"
	"errors"
	"strings"
	"sync"
)

var (
	ErrEmptyInput   = errors.New("text must not be empty")
	ErrTaskNotFound = errors.New("task not found")
	ErrInvalidState = errors.New("task is not in a valid state for this operation")
)

// TaskService keeps all tasks in memory (in a map).
// The mutex makes it safe to use from many goroutines at once.
type TaskService struct {
	mu     sync.RWMutex
	tasks  map[int]*Task
	nextID int

	processor Processor
}

func NewTaskService(processor Processor) *TaskService {
	return &TaskService{
		tasks:     make(map[int]*Task),
		nextID:    1,
		processor: processor,
	}
}

// Create checks the text and saves a new Pending task.
func (s *TaskService) Create(text string) (Task, error) {
	if strings.TrimSpace(text) == "" {
		return Task{}, ErrEmptyInput
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	task := &Task{
		ID:     s.nextID,
		Input:  text,
		Status: StatusPending,
	}

	s.tasks[task.ID] = task
	s.nextID++

	return *task, nil
}

// Get returns a copy of the task, so nobody can change it from outside.
func (s *TaskService) Get(id int) (Task, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	task, ok := s.tasks[id]
	if !ok {
		return Task{}, ErrTaskNotFound
	}

	return *task, nil
}

// Delete removes a task that was never started (still Pending).
// The HTTP API uses it when the queue is full, so no "lost" task is left behind.
func (s *TaskService) Delete(id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	task, ok := s.tasks[id]
	if !ok {
		return ErrTaskNotFound
	}
	if task.Status != StatusPending {
		return ErrInvalidState
	}

	delete(s.tasks, id)
	return nil
}

// Process is the old synchronous way from Checkpoint 1:
// do the work right now, in the caller's goroutine.
func (s *TaskService) Process(id int) (Task, error) {
	input, err := s.startProcessing(id, StatusPending)
	if err != nil {
		return Task{}, err
	}

	return s.runAndComplete(context.Background(), id, input)
}

// changeStatus moves a task from one status to another.
// The caller must hold s.mu.
func (s *TaskService) changeStatus(id int, from, to Status) (*Task, error) {
	task, ok := s.tasks[id]
	if !ok {
		return nil, ErrTaskNotFound
	}

	if task.Status != from {
		return nil, ErrInvalidState
	}

	task.Status = to
	return task, nil
}

func (s *TaskService) markQueued(id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, err := s.changeStatus(id, StatusPending, StatusQueued)
	return err
}

func (s *TaskService) unmarkQueued(id int) {
	s.mu.Lock()
	defer s.mu.Unlock()

	_, _ = s.changeStatus(id, StatusQueued, StatusPending)
}

func (s *TaskService) startProcessing(id int, from Status) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	task, err := s.changeStatus(id, from, StatusProcessing)
	if err != nil {
		return "", err
	}

	return task.Input, nil
}

// runAndComplete does the work and saves the answer.
//
// The lock is NOT held while the processor works, so other goroutines
// can still read and create tasks.
//
// If the processor returns an error (timeout or cancel), the task becomes
// Failed. It is never marked Completed without a real result.
func (s *TaskService) runAndComplete(ctx context.Context, id int, input string) (Task, error) {
	result, procErr := s.processor.Process(ctx, input)

	s.mu.Lock()
	defer s.mu.Unlock()

	if procErr != nil {
		task, err := s.changeStatus(id, StatusProcessing, StatusFailed)
		if err != nil {
			return Task{}, err
		}
		task.Error = procErr.Error()
		return *task, procErr
	}

	task, err := s.changeStatus(id, StatusProcessing, StatusCompleted)
	if err != nil {
		return Task{}, err
	}

	task.Result = result
	return *task, nil
}
