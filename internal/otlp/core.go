package otlp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Settings is how much is queued, and how often and how much of it is sent.
// Java: Telemetry.Settings.
type Settings struct {
	Capacity int
	Batch    int
	Interval time.Duration
}

// DefaultSettings is 4096 queued, 512 a batch, every 5 s.
func DefaultSettings() Settings {
	return Settings{Capacity: 4096, Batch: 512, Interval: 5 * time.Second}
}

// Bearer is the runner's access token for a batch; an error sends nothing.
type Bearer func(ctx context.Context) (string, error)

// voice is what a shipper's owner says, each at most once per state change.
// Java: OtlpShipper.Voice.
type voice interface {
	started(url string)
	failing(count int, url, problem string)
	recovered(url string)
	dropped(count int64, nowNanos int64) entry
}

// core is the shipping core under one OTLP resource: a bounded queue, a timer
// goroutine, one request in flight. Java: OtlpShipper. The rules:
//   - offer never blocks and does no I/O on the caller's goroutine; a full
//     queue drops its oldest entry, and the count is shipped as one WARN record
//     at the head of the next batch;
//   - a batch that fails is dropped, never retried: a collector that is down
//     costs the memory the queue already bounds, not a backlog;
//   - one log line when shipping starts failing and one when it recovers;
//   - entries offered before start wait in the queue for the bearer.
type core struct {
	client   *http.Client
	url      string // "" ships nothing and queues nothing
	resource []Attr
	version  string
	settings Settings
	now      func() int64
	voice    voice
	// timeout bounds one batch: the bearer and the POST together.
	timeout time.Duration

	mu      sync.Mutex
	ring    []entry
	head, n int
	dropped int64
	bearer  Bearer
	stopped bool
	quit    chan struct{}
	done    chan struct{}

	sending sync.Mutex // one request in flight
	failing atomic.Bool
}

func newCore(client *http.Client, url string, resource []Attr, version string, s Settings,
	now func() int64, timeout time.Duration, v voice) *core {
	if s.Capacity < 1 {
		s.Capacity = 1
	}
	if s.Batch < 1 {
		s.Batch = 1
	}
	if s.Interval <= 0 {
		s.Interval = DefaultSettings().Interval
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	c := &core{client: client, url: url, resource: append([]Attr(nil), resource...), version: version,
		settings: s, now: now, voice: v, timeout: timeout}
	if url != "" {
		c.ring = make([]entry, s.Capacity)
	}
	return c
}

func (c *core) enabled() bool { return c.url != "" }

// offer queues one entry, dropping the oldest when full. Nothing else.
func (c *core) offer(e entry) {
	if !c.enabled() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.n == len(c.ring) {
		c.head = (c.head + 1) % len(c.ring)
		c.n--
		c.dropped++
	}
	c.ring[(c.head+c.n)%len(c.ring)] = e
	c.n++
}

func (c *core) queued() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// take is the next batch: the dropped-count record first, then up to Batch entries.
func (c *core) take() []entry {
	c.mu.Lock()
	lost := c.dropped
	c.dropped = 0
	var batch []entry
	room := c.settings.Batch
	if lost > 0 {
		room--
	}
	for ; room > 0 && c.n > 0; room-- {
		batch = append(batch, c.ring[c.head])
		c.ring[c.head] = entry{}
		c.head = (c.head + 1) % len(c.ring)
		c.n--
	}
	c.mu.Unlock()
	if lost > 0 {
		batch = append([]entry{c.voice.dropped(lost, c.now())}, batch...)
	}
	return batch
}

// start begins sending with bearer. Idempotent; a no-op when not enabled or stopped.
func (c *core) start(bearer Bearer) {
	if !c.enabled() || bearer == nil {
		return
	}
	c.mu.Lock()
	if c.bearer != nil || c.stopped {
		c.mu.Unlock()
		return
	}
	c.bearer = bearer
	c.quit, c.done = make(chan struct{}), make(chan struct{})
	c.mu.Unlock()
	go c.loop()
	c.voice.started(c.url)
}

func (c *core) loop() {
	defer close(c.done)
	t := time.NewTicker(c.settings.Interval)
	defer t.Stop()
	for {
		select {
		case <-c.quit:
			return
		case <-t.C:
			c.send(context.Background())
		}
	}
}

// stop ends the timer and sends one last batch, within ctx. Never fails.
func (c *core) stop(ctx context.Context) {
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.stopped = true
	quit, done, started := c.quit, c.done, c.bearer != nil
	c.mu.Unlock()
	if !started {
		return
	}
	close(quit)
	select {
	case <-done:
	case <-ctx.Done():
		return
	}
	c.send(ctx)
}

// send sends batches now, if none is in flight and there is a bearer: one,
// and further full ones straight after while the collector takes them.
// Returns when they are answered (or dropped). Never fails.
func (c *core) send(ctx context.Context) {
	c.mu.Lock()
	bearer := c.bearer
	c.mu.Unlock()
	if bearer == nil || !c.sending.TryLock() {
		return
	}
	defer c.sending.Unlock()
	for {
		batch := c.take()
		if len(batch) == 0 {
			return
		}
		problem := c.post(ctx, bearer, encode(c.resource, Scope, c.version, batch))
		c.report(problem, len(batch))
		if problem != "" || c.queued() < c.settings.Batch || ctx.Err() != nil {
			return
		}
	}
}

// post is one batch; "" when the collector took it, else what went wrong.
func (c *core) post(parent context.Context, bearer Bearer, body []byte) string {
	ctx, cancel := context.WithTimeout(parent, c.timeout)
	defer cancel()
	token, err := bearer(ctx)
	if err != nil {
		return err.Error()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return err.Error()
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.client.Do(req)
	if err != nil {
		return err.Error()
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Sprintf("the collector answered %d", resp.StatusCode)
	}
	return ""
}

func (c *core) report(problem string, count int) {
	if problem != "" && c.failing.CompareAndSwap(false, true) {
		c.voice.failing(count, c.url, problem)
	} else if problem == "" && c.failing.CompareAndSwap(true, false) {
		c.voice.recovered(c.url)
	}
}
