package workspacesvc

import (
	"context"
	"net/http"
	"time"
)

func (t *testInstance) Status() Status { return t.status }

func (t *testInstance) HandleHTTP(w http.ResponseWriter, r *http.Request, subpath string) bool {
	if t.handleHTTP == nil {
		return false
	}
	return t.handleHTTP(w, r, subpath)
}

func (t *testInstance) Tick(context.Context, time.Time) {}

func (t *testInstance) Close() error {
	t.closed = true
	return t.closeErr
}
