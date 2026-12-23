package functions

import (
	"context"
	"log"
	"net/http"
	"runtime/debug"
	"strconv"
	"sync"
	"time"
)

const (
	invocationIDHeader = "X-Vercel-Internal-Invocation-Id"
	requestIDHeader    = "X-Vercel-Internal-Request-Id"
	deadlineHeader     = "X-Vercel-Internal-Deadline"
	requestEndHeader   = "X-Vercel-Internal-Request-End"
)

// taskDeadlineMargin is how long before the invocation's deadline a task's
// context expires. Vercel stops waiting at the deadline, so a task that stops
// when its context expires still has time to report that the request ended.
const taskDeadlineMargin = time.Second

type (
	scopeKey    struct{}
	deadlineKey struct{}
)

// Handler returns a handler that ties each request to its Vercel invocation, so
// WaitUntil can keep the invocation active after next has responded. Wrap your
// server's outermost handler with it.
//
// Handler removes the internal request headers it reads, which carry the
// invocation, the request, and its deadline, before calling next. It leaves
// every other request header and the request context's cancellation alone, and
// it does not wrap the http.ResponseWriter. When Vercel keeps invocations active,
// it adds an internal response header that Vercel removes before the response
// reaches the client.
//
// Handler only keeps invocations active, and only uses the invocation's
// deadline, when Vercel supports it for your function. Elsewhere, such as in
// local development, Deadline reports false and WaitUntil runs tasks without
// holding anything, so a client can't set a deadline by sending the header.
//
// Handler connects to Vercel when it serves its first request, once per
// process, so all handlers it returns share the connection. It waits until then
// because Vercel stops the instance when that connection closes; a process that
// only builds a handler, such as a migration step, never connects. next must
// not be nil.
func Handler(next http.Handler) http.Handler {
	return handlerWithIPC(next, processIPC)
}

func newHandler(next http.Handler, ipc *ipcClient) http.Handler {
	return handlerWithIPC(next, func() *ipcClient { return ipc })
}

func handlerWithIPC(next http.Handler, connect func() *ipcClient) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ipc := connect()
		invocationID := takeHeader(r.Header, invocationIDHeader)
		requestID := takeHeader(r.Header, requestIDHeader)
		deadline := takeHeader(r.Header, deadlineHeader)

		ctx := r.Context()
		// Only Vercel sends the deadline, so trust it only where Vercel
		// advertises support. Elsewhere a client could cancel every task.
		parsedDeadline, err := time.Parse(time.RFC3339, deadline)
		if ipc != nil && err == nil {
			ctx = context.WithValue(ctx, deadlineKey{}, parsedDeadline)
		}

		// The platform identifies requests with 32-bit ids.
		id, err := strconv.ParseUint(requestID, 10, 32)
		if ipc.usable() && invocationID != "" && err == nil {
			scope := &requestScope{ipc: ipc, invocationID: invocationID, requestID: id, pending: 1, config: parseGlobalConfigMetadata(r.Header)}
			ctx = context.WithValue(ctx, scopeKey{}, scope)
			w.Header().Set(requestEndHeader, "1")
			defer scope.release()
		}

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func takeHeader(header http.Header, name string) string {
	value := header.Get(name)
	header.Del(name)
	return value
}

// WaitUntil runs task in a new goroutine and keeps the invocation of the request
// that ctx belongs to active until task returns, even after the response is
// sent. Vercel stops the invocation at its Deadline, whether or not task has
// returned.
//
// ctx must come from a handler wrapped by Handler, or be derived from such a
// context, and must not be nil. Pass the context that task receives when it
// schedules more work, so the invocation stays active until that work returns
// too.
//
// task receives a context with ctx's values, such as those WithHeaders stores.
// It is not canceled when ctx is canceled, which happens when the request ends,
// and it drops any deadline ctx has. When the request has a Deadline, it
// expires one second before it, so a task that stops then still ends in time. A
// task scheduled with less than a second left starts with an expired context.
// It is canceled when task returns.
//
// WaitUntil recovers a panic in task and logs it with a stack trace through the
// standard log package. A nil task does nothing.
//
// Without Handler, such as in local development, WaitUntil still runs task in a
// goroutine with the same context, but nothing keeps the process alive. The same
// applies once the invocation has already ended: a call that arrives after the
// last task and the handler have returned runs task without holding anything.
func WaitUntil(ctx context.Context, task func(ctx context.Context)) {
	if task == nil {
		return
	}

	scope, _ := ctx.Value(scopeKey{}).(*requestScope)
	held := scope != nil && scope.acquire()

	base := context.WithoutCancel(ctx)
	var taskCtx context.Context
	var cancel context.CancelFunc
	if deadline, ok := Deadline(ctx); ok {
		taskCtx, cancel = context.WithDeadline(base, deadline.Add(-taskDeadlineMargin))
	} else {
		taskCtx, cancel = context.WithCancel(base)
	}

	go func() {
		if held {
			defer scope.release()
		}
		defer cancel()
		defer func() {
			if recovered := recover(); recovered != nil {
				log.Printf("functions: WaitUntil task panicked: %v\n%s", recovered, debug.Stack())
			}
		}()

		task(taskCtx)
	}()
}

// Deadline reports when Vercel will stop the invocation of the request that ctx
// belongs to, taken from the request's headers by Handler. It reports false
// when ctx doesn't come from a handler wrapped by Handler, Vercel doesn't
// support keeping the function's invocations active, or the request has no
// valid deadline. ctx must not be nil.
func Deadline(ctx context.Context) (time.Time, bool) {
	deadline, ok := ctx.Value(deadlineKey{}).(time.Time)
	return deadline, ok
}

// requestScope counts the work that keeps one request active: the handler and
// each scheduled task. The request ends when the count reaches zero.
type requestScope struct {
	ipc          *ipcClient
	invocationID string
	requestID    uint64
	config       globalConfigMetadata

	mu      sync.Mutex
	pending int
	ended   bool
}

// acquire adds one unit of work, unless the request has already ended.
func (s *requestScope) acquire() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.ended {
		return false
	}
	s.pending++

	return true
}

// release removes one unit of work. The call that removes the last one sends the
// request's end message, which happens exactly once.
func (s *requestScope) release() {
	s.mu.Lock()
	s.pending--
	last := s.pending == 0
	if last {
		s.ended = true
	}
	s.mu.Unlock()

	if last {
		s.ipc.sendEnd(s.invocationID, s.requestID)
	}
}
