// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package exportgate bounds how many bulk exports one process answers
// at a time.
//
// An export is the one read whose cost the data decides rather than the
// request, so the request rate limit does not bound it. A slot is held
// until the answer has been WRITTEN: a caller reading slowly still holds
// what was built for it.
package exportgate

import (
	"bytes"
	"errors"
	"sync"

	"github.com/gofiber/fiber/v3"

	"github.com/yousysadmin/mailyard/internal/core/response"
)

const (
	// MaxPerOwner is how many exports one project, or one account on
	// its own trail, runs at a time.
	MaxPerOwner = 2

	// MaxPerProcess is how many run at a time on this node.
	MaxPerProcess = 8
)

// The two refusals Enter answers with.
var (
	ErrOwnerBusy   = errors.New("too many exports are already running here, wait for one to finish")
	ErrProcessBusy = errors.New("the server is running as many exports as it can, retry shortly")
)

// Gate counts the exports in progress. The zero value is ready to use.
type Gate struct {
	mu      sync.Mutex
	running int
	byOwner map[string]int
}

// Enter takes a slot for owner. The returned function gives it back and
// is safe to call more than once.
func (g *Gate) Enter(owner string) (func(), error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if g.byOwner[owner] >= MaxPerOwner {
		return nil, ErrOwnerBusy
	}

	if g.running >= MaxPerProcess {
		return nil, ErrProcessBusy
	}

	if g.byOwner == nil {
		g.byOwner = map[string]int{}
	}

	g.running++
	g.byOwner[owner]++

	return sync.OnceFunc(func() { g.leave(owner) }), nil
}

func (g *Gate) leave(owner string) {
	g.mu.Lock()
	defer g.mu.Unlock()

	g.running--
	if g.byOwner[owner]--; g.byOwner[owner] <= 0 {
		delete(g.byOwner, owner)
	}
}

// Refuse answers an error from Enter: 429 where the caller's own exports
// are in the way, 503 where everybody's are.
func Refuse(c fiber.Ctx, err error) error {
	c.Set(fiber.HeaderRetryAfter, "10")
	if errors.Is(err, ErrOwnerBusy) {
		return response.TooManyRequests(c, err.Error())
	}

	return response.Unavailable(c, err.Error())
}

// body is a finished answer that gives the slot back once written.
type body struct {
	*bytes.Reader
	release func()
}

// Close is called by the HTTP server when the response is done with.
func (b body) Close() error {
	b.release()

	return nil
}

// SendJSON answers data and holds the slot until it has been written.
// The path has to be one the access log does not read the body of.
func SendJSON(c fiber.Ctx, data any, release func()) error {
	raw, err := response.Marshal(data)
	if err != nil {
		release()

		return response.Internal(c, err)
	}

	c.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSONCharsetUTF8)

	return c.SendStream(body{Reader: bytes.NewReader(raw), release: release}, len(raw))
}
