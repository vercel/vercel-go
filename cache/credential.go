package cache

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/vercel/vercel-go/oidc"
)

const (
	// audience is the audience Runtime Cache requires of a Vercel OIDC token.
	// The workload's own token has another one, so the service rejects it.
	audience = "https://runtime-cache.vercel.com"
	// exchangeTimeout bounds one token exchange. An exchange isn't bound to
	// the operation that started it, so it needs a limit of its own.
	exchangeTimeout = 10 * time.Second
	// expiryMargin is how long before its expiry a token stops being reused,
	// so that a request sent with it arrives while the service still accepts
	// it.
	expiryMargin = time.Minute
)

// workloadCredential authenticates requests as the running workload, where the
// environment configures no request headers. It exchanges the Vercel OIDC
// token of the workload for one whose audience is Runtime Cache, and reuses
// that token until shortly before it expires.
type workloadCredential struct {
	// httpClient sends the token exchange requests.
	httpClient *http.Client

	mu sync.Mutex
	// token authenticates the operations that start before reuseUntil.
	token      string
	reuseUntil time.Time
	// pending is the exchange in progress, which every operation that needs a
	// new token waits for. It is nil when none is in progress.
	pending *tokenExchange
}

// tokenExchange is one token exchange and, once done is closed, its outcome.
type tokenExchange struct {
	done  chan struct{}
	token string
	err   error
}

// bearerToken returns the token that authenticates one request.
//
// Operations that need a new token at the same time share one exchange. The
// exchange is detached from ctx: when an operation times out or is canceled
// while it waits, the exchange carries on for the operations after it.
// Otherwise an exchange that takes longer than the client's timeout would
// never finish, and the client would never get a token.
func (w *workloadCredential) bearerToken(ctx context.Context) (string, error) {
	w.mu.Lock()
	if time.Now().Before(w.reuseUntil) {
		token := w.token
		w.mu.Unlock()
		return token, nil
	}
	// An operation that is already over neither starts an exchange nor waits
	// for one.
	err := ctx.Err()
	if err != nil {
		w.mu.Unlock()
		//nolint:wrapcheck // request adds the operation, and there is nothing else to say.
		return "", err
	}
	pending := w.pending
	if pending == nil {
		pending = &tokenExchange{done: make(chan struct{})}
		w.pending = pending
		go w.exchange(context.WithoutCancel(ctx), pending)
	}
	w.mu.Unlock()
	select {
	case <-pending.done:
		return pending.token, pending.err
	case <-ctx.Done():
		//nolint:wrapcheck // request adds the operation, and there is nothing else to say.
		return "", ctx.Err()
	}
}

// exchange obtains a new token, keeps it for later operations, and hands the
// outcome to the operations that wait for pending.
func (w *workloadCredential) exchange(ctx context.Context, pending *tokenExchange) {
	ctx, cancel := context.WithTimeout(ctx, exchangeTimeout)
	defer cancel()
	token, expiresAt, err := w.newToken(ctx)
	w.mu.Lock()
	if err == nil {
		w.token = token
		w.reuseUntil = reuseUntil(time.Now(), expiresAt)
	}
	w.pending = nil
	w.mu.Unlock()
	pending.token = token
	pending.err = err
	close(pending.done)
}

// newToken reads the token of the workload, which the platform replaces as it
// nears its expiry, and exchanges it.
func (w *workloadCredential) newToken(ctx context.Context) (string, time.Time, error) {
	token, err := oidc.GetToken(ctx, nil)
	if err != nil {
		//nolint:wrapcheck // The error names the token at fault, and request adds the operation.
		return "", time.Time{}, err
	}
	result, err := oidc.ExchangeToken(ctx, token, audience, &oidc.ExchangeTokenOptions{HTTPClient: w.httpClient})
	if err != nil {
		//nolint:wrapcheck // The error says that the exchange failed, and request adds the operation.
		return "", time.Time{}, err
	}
	return result.Token, result.ExpiresAt, nil
}

// reuseUntil returns the time at which a token obtained at now, which expires
// at expiresAt, stops being reused. The margin is at most half of the
// lifetime of the token, so that a short-lived token is still reused, and a
// new token that expires no later than the one it replaces doesn't lead to an
// exchange for every operation. A token that has expired, or whose expiry is
// unknown, is not reused: it only serves the operations that waited for it.
func reuseUntil(now, expiresAt time.Time) time.Time {
	lifetime := expiresAt.Sub(now)
	if lifetime <= 0 {
		return time.Time{}
	}
	return expiresAt.Add(-min(expiryMargin, lifetime/2))
}
