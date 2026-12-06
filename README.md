# SIS Text Analyzer

An individual Go project for SIS. **Checkpoint 3: HTTP API, contexts and graceful shutdown.**

The app counts **words** and **runes** (letters/characters) in a text.
You send it a text over HTTP, it puts the job in a queue, a worker does the job
in the background, and later you ask for the answer.

Think of a small café:

- **The cashier** (HTTP handler) takes your order and gives you a ticket number right away.
- **The order board** (the queue) holds orders that wait. It has only 5 places.
- **The cooks** (3 workers) take orders from the board one by one and cook them.
- You come back with your ticket number and ask "is my order ready?" (`GET /tasks/{id}`).
- If the board is full, the cashier says "sorry, come back later" (HTTP 503).
- At closing time the door is locked for new customers, but the cooks finish
  the orders they already took (graceful shutdown).

## Requirements

- Go 1.27
- Standard library only (no frameworks, no database)

## Build and run

```bash
go build -o sis .     # build
./sis                 # run (or: go run .)
```

The server listens on `http://localhost:8080`.
Press **Ctrl+C** to stop it gracefully.

Settings live at the top of `main.go`:

| Setting           | Value | Meaning                                                    |
|-------------------|-------|------------------------------------------------------------|
| `workerCount`     | 3     | how many workers process tasks at the same time            |
| `queueCapacity`   | 5     | how many tasks can wait in the queue                       |
| `taskTimeout`     | 5s    | one task may take at most this long, then it fails         |
| `shutdownTimeout` | 10s   | shutdown may take at most this long                        |
| `fakeWorkDelay`   | 2s    | pretend each task is slow, so you can watch its status change |

## HTTP endpoints

### `POST /tasks` – create a task

Request:

```bash
curl -i -X POST localhost:8080/tasks -d '{"text": "Hello Go world"}'
```

Answer (comes back **immediately**, the work is not done yet):

```
HTTP/1.1 202 Accepted
Content-Type: application/json

{"id":1,"status":"Queued"}
```

### `GET /tasks/{id}` – see a task

```bash
curl localhost:8080/tasks/1
```

While a worker is busy with it:

```json
{"id":1,"status":"Processing","text":"Hello Go world"}
```

When it is done:

```json
{"id":1,"status":"Completed","text":"Hello Go world","result":{"words":3,"runes":14}}
```

If it timed out or was canceled:

```json
{"id":1,"status":"Failed","text":"Hello Go world","error":"context deadline exceeded"}
```

### Status codes

| Situation                                   | Code | Body example                                     |
|---------------------------------------------|------|--------------------------------------------------|
| Task accepted                               | 202  | `{"id":1,"status":"Queued"}`                     |
| Task found                                  | 200  | `{"id":1,"status":"Completed",...}`              |
| Broken JSON, wrong field, wrong type        | 400  | `{"error":"invalid JSON: unexpected EOF"}`       |
| Empty text or only spaces                   | 400  | `{"error":"text must not be empty"}`             |
| Id is not a positive number (`/tasks/abc`)  | 400  | `{"error":"task id must be a positive number"}`  |
| Task does not exist                         | 404  | `{"error":"task not found"}`                     |
| Queue is full                               | 503  | `{"error":"task queue is full, try again later"}` (+ `Retry-After: 1`) |
| Server is shutting down                     | 503  | `{"error":"server is shutting down"}`            |
| Wrong method (e.g. `DELETE /tasks/1`)       | 405  | (sent by Go's router)                            |

## Task statuses

```text
Pending -> Queued -> Processing -> Completed
                              \-> Failed   (timeout or cancel)
```

- `Pending` – created, not in the queue yet.
- `Queued` – waiting in the queue for a worker.
- `Processing` – a worker is working on it.
- `Completed` – done, `result` is filled.
- `Failed` – stopped by a timeout or by shutdown. It has an `error` and **no result**.
  A task is never marked `Completed` if its work was stopped.

## How the HTTP API talks to the worker pool

What happens on `POST /tasks`, step by step (`api.go`, `createTask`):

1. Read the JSON body (max 1 MB). Bad JSON → **400**.
2. `service.Create(text)` checks the text and saves a new task with a unique id. Empty text → **400**.
3. `pool.Submit(id)` puts the id into the queue (a buffered channel).
   `Submit` **never waits**: if the queue is full it returns `ErrQueueFull` right away.
4. If `Submit` failed, the task is deleted again (so no "stuck" task is left) and we answer **503**.
5. Otherwise we answer **202** with the id. We do **not** wait for the result.

In the background, each worker (`pool.go`, `worker`) does:

1. Take an id from the queue.
2. Mark the task `Processing`.
3. Run the text counting with a timeout.
4. Save the result (`Completed`) or the error (`Failed`).

The handler never counts the text itself. All work goes through the worker pool.

`GET /tasks/{id}` just reads a copy of the task from the service.

**Why is it safe with many requests at once?**
Go's HTTP server runs each request in its own goroutine. All tasks live in one map
protected by a `sync.RWMutex`. The pool's "stopped" flag is protected by a `sync.Mutex`.
The lock is **not** held while text is being counted, so reads never wait for slow work.

## Cancellation and timeouts (`context`)

There are three places where `context` is used:

1. **Timeout for each task** (`pool.go`, `runTask`):
   ```go
   ctx, cancel := context.WithTimeout(p.ctx, p.taskTimeout)
   defer cancel()
   ```
   The processor (`processor.go`) waits with `select` on either "work done" or `ctx.Done()`.
   If time runs out, it returns `context.DeadlineExceeded` and the task becomes `Failed`.

2. **Cancel all tasks** (`pool.go`, `Shutdown`):
   the pool owns its own context (`p.ctx`). If shutdown takes too long,
   `p.cancel()` is called. Every running task sees `ctx.Done()`, stops,
   and is marked `Failed` with `context canceled`. Tasks still in the queue
   start with an already-canceled context, so they fail at once.
   Workers then exit, so no goroutine is left behind.

3. **Shutdown timeout** (`main.go`): the whole shutdown gets
   `context.WithTimeout(..., 10*time.Second)`.

**Important:** the HTTP request's context (`r.Context()`) is **not** given to the task.
The request ends as soon as we answer 202. If we used that context, the task would be
canceled right after the answer. The tasks use the pool's own context instead.

## Graceful shutdown

When you press Ctrl+C (or the system sends SIGTERM):

1. `signal.NotifyContext` in `main.go` notices it.
2. A shutdown context with a **10 second** limit is created.
3. `app.Shutdown(ctx)` (`app.go`) runs:
   1. `server.Shutdown(ctx)` – the HTTP server stops taking new connections and
      waits for requests that are already running.
   2. `pool.Shutdown(ctx)` – sets `stopped = true` (new `Submit` calls get
      `ErrPoolStopped` → HTTP 503), closes the queue, and waits for workers.
      Workers finish every task already in the queue, then their `for range` loop ends
      and they exit. A `sync.WaitGroup` tells us when all have exited.
4. If everything finished in time → log `shutdown complete`, exit code 0.
5. If the 10 seconds ran out → the pool cancels its context, the unfinished tasks become
   `Failed`, workers exit, and the app logs the timeout and exits with code 1.

Why there is no panic: the queue is closed **only** while holding the same lock that
`Submit` uses, and `Submit` checks `stopped` first. So nobody can send to a closed channel.
Calling `Shutdown` twice is safe too (the second call returns `ErrPoolStopped`).

## Project structure

| File              | What is inside                                               |
|-------------------|--------------------------------------------------------------|
| `main.go`         | starts the app, waits for Ctrl+C, shuts down with a timeout  |
| `app.go`          | `App` = service + pool + HTTP server, and `App.Shutdown`     |
| `api.go`          | HTTP handlers `POST /tasks` and `GET /tasks/{id}`            |
| `pool.go`         | worker pool, bounded queue, task timeout, `Shutdown`         |
| `service.go`      | stores tasks, changes their status safely                    |
| `processor.go`    | counts words and runes, listens to the context               |
| `task.go`         | `Task`, `Status`, `Result`                                    |
| `*_test.go`       | tests                                                        |

## Running the tests

```bash
gofmt -l .          # must print nothing
go vet ./...
go test ./...
go test -race ./... # also checks for data races
go test -v -run HTTP ./...   # only the HTTP tests, with names
```

What the tests check:

- **Checkpoint 1/2 (still passing):** creating and validating tasks, word/rune counts,
  worker pool, queue full, concurrent processing, `Submit` vs `Stop` races.
- **HTTP (`api_test.go`):**
  - `POST /tasks` returns 202 with id and status, without waiting for the work.
  - Bad JSON, wrong type, unknown field, empty text → 400, and no task is saved.
  - `GET` shows `Processing` while the worker is busy, then `Completed` with the result.
  - Missing task → 404, bad id → 400, wrong method → 405.
  - Full queue → 503 with `Retry-After`, the rejected task is not kept.
  - 200 parallel HTTP requests: all ids are unique and every result is correct.
  - After shutdown, `POST` → 503.
  - Canceling the HTTP request context does **not** cancel the accepted task.
- **Context (`context_test.go`):** processor stops on cancel and on timeout;
  a task that times out becomes `Failed` (not `Completed`) and the worker keeps working;
  shutdown with time left finishes all tasks; shutdown past its deadline cancels
  tasks, marks them `Failed`, and all workers exit.
- **Whole app (`app_test.go`):** a real server on a free port. During shutdown new
  tasks are rejected and new connections fail, but already accepted tasks still finish.
  A shutdown that runs out of time returns a deadline error.

Tests use channels (a processor that waits until the test "releases" it) to control
timing, instead of `time.Sleep`.
