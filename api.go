package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

// API is the HTTP part of the app.
// It only talks to the service (to save/read tasks) and the pool (to queue tasks).
// It never does the text work itself.
type API struct {
	service *TaskService
	pool    *WorkerPool
}

// createTaskRequest is the JSON we expect in POST /tasks.
//
//	{"text": "Hello Go world"}
type createTaskRequest struct {
	Text string `json:"text"`
}

// taskResponse is the JSON we send back about a task.
type taskResponse struct {
	ID     int             `json:"id"`
	Status Status          `json:"status"`
	Text   string          `json:"text,omitempty"`
	Result *resultResponse `json:"result,omitempty"` // only when Completed
	Error  string          `json:"error,omitempty"`  // only when Failed
}

type resultResponse struct {
	Words int `json:"words"`
	Runes int `json:"runes"`
}

type errorResponse struct {
	Error string `json:"error"`
}

// maxBodySize stops clients from sending us huge bodies (1 MB is plenty for text).
const maxBodySize = 1 << 20

// NewHandler builds the router:
//
//	POST /tasks       -> create a task
//	GET  /tasks/{id}  -> read a task
//
// Any other method on these paths gets "405 Method Not Allowed" automatically.
func NewHandler(service *TaskService, pool *WorkerPool) http.Handler {
	api := &API{service: service, pool: pool}

	mux := http.NewServeMux()
	mux.HandleFunc("POST /tasks", api.createTask)
	mux.HandleFunc("GET /tasks/{id}", api.getTask)
	return mux
}

// createTask: read JSON -> check it -> save task -> put it in the queue -> answer 202.
// We do NOT wait for the work to finish.
func (a *API) createTask(w http.ResponseWriter, r *http.Request) {
	// 1. Read the JSON body.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodySize)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	var req createTaskRequest
	if err := decoder.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}

	// 2 + 3. Check the text and create the task (it gets a unique ID).
	task, err := a.service.Create(req.Text)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// 4. Give it to the worker pool.
	//
	// Note: we do NOT pass r.Context() to the pool. The request ends as soon
	// as we answer, and that must not cancel the background work.
	if err := a.pool.Submit(task.ID); err != nil {
		// The task never got into the queue, so remove it again.
		_ = a.service.Delete(task.ID)

		switch {
		case errors.Is(err, ErrQueueFull):
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "task queue is full, try again later")
		case errors.Is(err, ErrPoolStopped):
			writeError(w, http.StatusServiceUnavailable, "server is shutting down")
		default:
			writeError(w, http.StatusInternalServerError, err.Error())
		}
		return
	}

	// 5. Answer right away: "got it, it is in the queue".
	writeJSON(w, http.StatusAccepted, taskResponse{
		ID:     task.ID,
		Status: StatusQueued,
	})
}

// getTask: read the {id} from the URL and return the task.
func (a *API) getTask(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "task id must be a positive number")
		return
	}

	task, err := a.service.Get(id)
	if errors.Is(err, ErrTaskNotFound) {
		writeError(w, http.StatusNotFound, "task not found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, toResponse(task))
}

func toResponse(task Task) taskResponse {
	resp := taskResponse{
		ID:     task.ID,
		Status: task.Status,
		Text:   task.Input,
		Error:  task.Error,
	}
	if task.Status == StatusCompleted {
		resp.Result = &resultResponse{Words: task.Result.Words, Runes: task.Result.Runes}
	}
	return resp
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, errorResponse{Error: message})
}
