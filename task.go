package main

// Status tells where a task is in its life.
//
//	Pending -> Queued -> Processing -> Completed
//	                               \-> Failed (timeout or canceled)
type Status string

const (
	StatusPending    Status = "Pending"    // created, not in the queue yet
	StatusQueued     Status = "Queued"     // waiting in the queue for a worker
	StatusProcessing Status = "Processing" // a worker is working on it now
	StatusCompleted  Status = "Completed"  // done, the result is ready
	StatusFailed     Status = "Failed"     // stopped by a timeout or cancel, no result
)

// Result is what we count in the text.
type Result struct {
	Words int
	Runes int
}

// Task is one piece of work: "please count this text".
type Task struct {
	ID     int
	Input  string
	Status Status
	Result Result
	Error  string // why the task failed (empty if it did not fail)
}
