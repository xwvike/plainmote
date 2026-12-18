package runner

import (
	"context"
	"errors"
	"log"
	"math/rand/v2"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

type task struct {
	ID       string `json:"task_id"`
	Resource string
	Version  int `json:"base_version"`
	Revision int64
	State    string
}
type Handler func(context.Context, string) (string, error)

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// Run serializes all MCP calls. Only the handler runs concurrently, never
// receiving the client, identifiers, tokens or lease metadata.
func (c *Client) Run(ctx context.Context, handle Handler) error {
	delay := time.Second
	verified := false
	var starts []time.Time
	limited := func(ctx context.Context, text string) (string, error) {
		starts = append(starts, time.Now())
		log.Print("task started")
		return handle(ctx, text)
	}
	for ctx.Err() == nil {
		// Never reserve a task while waiting for the rolling model budget.
		if len(starts) == 12 {
			pause(ctx, time.Until(starts[0].Add(time.Hour)))
			starts = starts[1:]
			if ctx.Err() != nil {
				break
			}
		}
		start := time.Now()
		var err error
		if !verified {
			err = c.verify(ctx)
			verified = err == nil
		}
		var batch struct{ Tasks []task }
		if err == nil {
			err = c.call(ctx, "discover_tasks", object{"wait_seconds": 8}, &batch)
		}
		if err == nil && len(batch.Tasks) > 0 {
			err = c.work(ctx, batch.Tasks[0], limited, 2*time.Minute)
			if err == nil {
				log.Print("task completed")
			}
		}
		if ctx.Err() != nil {
			break
		}
		if errors.Is(err, ErrAuth) {
			return err
		}
		if err != nil {
			if delay == time.Second {
				log.Print("task or connection unavailable, backing off")
			}
			pause(ctx, delay+rand.N(time.Second))
			delay = min(delay*2, time.Minute)
			continue
		}
		delay = time.Second
		// Avoid a tight loop if the remote server cannot hold a long poll.
		if len(batch.Tasks) == 0 {
			pause(ctx, time.Second-time.Since(start))
		}
	}
	return ctx.Err()
}

func (c *Client) transition(ctx context.Context, name string, t task, text string) (task, error) {
	args := object{"task_id": t.ID, "resource": t.Resource, "revision": t.Revision, "request_id": uuid.NewString(), "instance_id": c.instance}
	if name == "complete_task" {
		args["text"] = text
	}
	var next task
	for i := 0; ; i++ {
		err := c.call(ctx, name, args, &next)
		if err == errRetry && i < 2 && pause(ctx, time.Second<<i) {
			continue
		}
		if err != nil {
			return task{}, err
		}
		if name != "complete_task" && (next.ID != t.ID || next.Resource != t.Resource || next.Version != t.Version || next.Revision != t.Revision+1 || name != "release_task" && next.State != "leased") {
			return task{}, errRemote
		}
		return next, nil
	}
}

func (c *Client) work(ctx context.Context, t task, handle Handler, heartbeat time.Duration) error {
	if !canonical(t.ID) || !canonical(t.Resource) || t.State != "ready" || t.Version < 1 || t.Revision < 1 {
		return errRemote
	}
	lease, err := c.transition(ctx, "claim_task", t, "")
	if err != nil {
		return err
	}
	// On processing failure leave the lease to expire. Immediate release of
	// poison inputs would burn model quota across every connected worker.
	defer func() {
		if ctx.Err() != nil {
			stop, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			c.transition(stop, "release_task", lease, "")
		}
	}()
	var doc struct {
		ID, Text string
		Version  int
		Current  int  `json:"current_version"`
		Next     *int `json:"next_offset"`
	}
	if err = c.call(ctx, "read_resource", object{"resource": t.Resource, "version": t.Version, "limit": 32768}, &doc); err != nil {
		return err
	}
	if doc.ID != t.Resource || doc.Version != t.Version || doc.Current != t.Version || doc.Next != nil || doc.Text == "" || len(doc.Text) > 32768 {
		return errRemote
	}
	job, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	type result struct {
		text string
		err  error
	}
	done := make(chan result, 1)
	go func() { text, err := handle(job, doc.Text); done <- result{text, err} }()
	tick := time.NewTicker(heartbeat)
	defer tick.Stop()
	for {
		select {
		case <-job.Done():
			<-done
			return job.Err()
		case <-tick.C:
			next, err := c.transition(job, "renew_task", lease, "")
			if err != nil {
				cancel()
				<-done
				return err
			}
			lease = next
		case r := <-done:
			if job.Err() != nil {
				return job.Err()
			}
			if r.err != nil || r.text == "" || len(r.text) > 65536 || !utf8.ValidString(r.text) {
				return errRemote
			}
			_, err = c.transition(ctx, "complete_task", lease, r.text)
			return err
		}
	}
}
