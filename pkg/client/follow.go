package client

import (
	"context"
	"errors"
	"io"
	"math/rand"
	"net/http"
	"time"
)

// FollowOptions configure Follow. The zero value follows the whole store.
type FollowOptions struct {
	Prefix string
	// Cursor resumes from the ID of the last event an earlier call handled.
	Cursor string
	// MinBackoff and MaxBackoff bound the wait between attempts: half a second
	// and thirty seconds when zero. The wait doubles, with jitter, until a
	// connection outlives it.
	MinBackoff, MaxBackoff time.Duration
	// IdleTimeout is how long a connection may be silent before it counts as
	// dead: a minute when zero. The gateway writes something every 20 seconds.
	IdleTimeout time.Duration
	// OnDisconnect, if set, is told why each connection ended and how long the
	// wait before the next attempt is.
	OnDisconnect func(err error, wait time.Duration)
}

// errResnapshot ends a connection whose cursor is of no more use.
var errResnapshot = errors.New("the node no longer holds the events after this point")

// Follow watches a prefix and reconnects for as long as ctx allows. It calls
// handle for one event at a time, with Name "snapshot" or "kv".
//
// The position moves only once handle has returned, so an event whose handling
// was cut short is delivered again. When the node cannot replay what was missed
// — it restarted, or too much has happened — the next event is a snapshot with
// Resnapshot set: whatever was built from earlier events has to be replaced by
// it, and the changes in between are not listed.
//
// It returns the error handle returned, ctx's error, or the node's when trying
// again cannot help, such as a refused token.
func (c *Client) Follow(ctx context.Context, opt FollowOptions, handle func(WatchEvent) error) error {
	if opt.MinBackoff <= 0 {
		opt.MinBackoff = 500 * time.Millisecond
	}
	if opt.MaxBackoff <= 0 {
		opt.MaxBackoff = 30 * time.Second
	}
	opt.MaxBackoff = max(opt.MaxBackoff, opt.MinBackoff)
	if opt.IdleTimeout <= 0 {
		opt.IdleTimeout = time.Minute
	}

	cursor := opt.Cursor
	reset, dropped := false, uint64(0)
	var refused error // by handle
	backoff := opt.MinBackoff
	for {
		started := time.Now()
		err := c.stream(ctx, opt.Prefix, cursor, opt.IdleTimeout, func(ev WatchEvent) error {
			switch ev.Name {
			case "ready": // the replay is complete; nothing to apply
			case "dropped":
				dropped = ev.Dropped
				return nil // carries no position
			case "resnapshot":
				return errResnapshot
			default:
				if ev.Name == "snapshot" {
					ev.Resnapshot, ev.Dropped = reset, dropped
				}
				if refused = handle(ev); refused != nil {
					return refused
				}
				if ev.Name == "snapshot" {
					reset, dropped = false, 0
				}
			}
			if ev.ID != "" {
				cursor = ev.ID
			}
			return nil
		})
		switch {
		case refused != nil:
			return refused
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(err, errResnapshot), Status(err) == http.StatusConflict:
			cursor, reset = "", true
		case permanent(Status(err)):
			return err
		}

		if time.Since(started) > backoff {
			backoff = opt.MinBackoff
		}
		wait := backoff/2 + time.Duration(rand.Int63n(int64(backoff/2)+1))
		backoff = min(backoff*2, opt.MaxBackoff)
		if opt.OnDisconnect != nil {
			opt.OnDisconnect(err, wait)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// permanent reports whether a status will be the same next time.
func permanent(status int) bool {
	switch status {
	case http.StatusRequestTimeout, http.StatusConflict, http.StatusTooEarly, http.StatusTooManyRequests:
		return false
	}
	return status >= 300 && status < 500
}

// stream opens one watch and emits its events until it ends. A positive idle is
// the longest it waits for the node to say anything.
func (c *Client) stream(ctx context.Context, prefix, cursor string, idle time.Duration, emit func(WatchEvent) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	path := "/kv?watch=1"
	if prefix != "" {
		path += "&prefix=" + queryEscape(prefix)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return err
	}
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "text/event-stream")
	if cursor != "" {
		req.Header.Set("Last-Event-ID", cursor)
	}
	body := &idleReader{idle: idle}
	if idle > 0 {
		body.timer = time.AfterFunc(idle, func() { cancel(errIdle) })
		defer body.timer.Stop()
	}

	// A watch has no deadline by nature; the client's own timeout would
	// end a healthy stream on a quiet prefix.
	resp, err := (&http.Client{Transport: c.http.Transport}).Do(req)
	if err == nil {
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			return readError(resp)
		}
		body.r = resp.Body
		err = scanEvents(body, emit)
	}
	if errors.Is(context.Cause(ctx), errIdle) {
		return errIdle
	}
	return err
}

var errIdle = errors.New("the node went silent")

// idleReader runs its timer only while it is waiting for the other end, so that
// a slow consumer is not taken for a dead connection.
type idleReader struct {
	r     io.Reader
	idle  time.Duration
	timer *time.Timer
}

func (r *idleReader) Read(p []byte) (int, error) {
	if r.timer != nil {
		r.timer.Reset(r.idle)
		defer r.timer.Stop()
	}
	return r.r.Read(p)
}
