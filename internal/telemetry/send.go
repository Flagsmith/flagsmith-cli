package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	flagsmith "github.com/Flagsmith/flagsmith-go-client/v5"

	"github.com/Flagsmith/flagsmith-cli/v2/internal/detach"
	"github.com/Flagsmith/flagsmith-cli/v2/internal/featureflags"
)

const (
	// Backoff is how long senders wait after a failed send, so an offline
	// machine or a failing events API isn't tried on every invocation.
	Backoff = 5 * time.Minute

	// backgroundTimeout bounds a background sender's whole life, lingering
	// included, should events keep arriving.
	backgroundTimeout = 2 * time.Minute
)

// Linger is how long a background sender waits for more events after the last
// it sent, so a script running many commands starts few senders. pollInterval
// is how often it looks. Vars so tests can shorten them.
var (
	Linger       = 10 * time.Second
	pollInterval = 500 * time.Millisecond
)

// Spawn starts a detached `flagsmith self telemetry send --background`. Tests
// replace it.
var Spawn = func() error {
	return detach.Start("self", "telemetry", "send", "--background")
}

// MaybeSpawn starts a background sender when events are queued, unless one is
// alive already — it picks up the new events while it lingers — or senders are
// backing off after a failure. It never touches the network.
func MaybeSpawn(s featureflags.Settings) {
	if !Enabled(s) || !pending() || backingOff() || senderAlive() {
		return
	}
	_ = Spawn()
}

func backoffMarker() (string, error) {
	dir, err := stateDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "telemetry.backoff"), nil
}

// backingOff reports whether a send failed within Backoff.
func backingOff() bool {
	path, err := backoffMarker()
	if err != nil {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && time.Since(fi.ModTime()) < Backoff
}

// setBackoff records a failed send; its mtime is when.
func setBackoff(failed bool) {
	path, err := backoffMarker()
	if err != nil {
		return
	}
	if !failed {
		_ = os.Remove(path)
		return
	}
	if err := os.WriteFile(path, nil, 0o600); err == nil {
		now := time.Now()
		_ = os.Chtimes(path, now, now)
	}
}

// Send sends every queued event now, waiting within ctx for a background
// sender to finish first, and returns how many were delivered. It ignores the
// backoff, and lifts it on success. httpClient carries the CLI's User-Agent.
func Send(ctx context.Context, s featureflags.Settings, httpClient *http.Client) (int, error) {
	if !Enabled(s) {
		return 0, ErrDisabled
	}
	l, err := acquireWait(ctx)
	if err != nil {
		return 0, err
	}
	defer l.release()
	snd := newSender(s, httpClient)
	defer snd.close()
	n, err := snd.round(ctx)
	setBackoff(err != nil)
	return n, err
}

// SendInBackground is Send as the detached sender runs it: skipped while
// backing off or while another sender holds the lock, and then lingering for
// linger after the last events it sent, to send those that follow. It is meant
// to run silently: callers ignore the error.
func SendInBackground(ctx context.Context, s featureflags.Settings, httpClient *http.Client, linger time.Duration) error {
	if !Enabled(s) || backingOff() {
		return nil
	}
	l, err := acquire()
	if err != nil {
		return err
	}
	defer l.release()
	bounded, cancel := context.WithTimeout(ctx, backgroundTimeout)
	defer cancel()
	// Losing the lock to a sender that presumed this one dead ends this one:
	// two would send the same events.
	ctx, lost := context.WithCancel(bounded)
	defer lost()
	go l.keepAlive(ctx, lost)

	snd := newSender(s, httpClient)
	defer snd.close()
	idleSince := time.Now()
	for {
		if pending() {
			if _, err := snd.round(ctx); err != nil {
				// A lost lock is no failure to back off from: the sender that
				// took over sends what this one didn't.
				if ctx.Err() == nil || bounded.Err() != nil {
					setBackoff(true)
				}
				return err
			}
			setBackoff(false)
			idleSince = time.Now()
		}
		if time.Since(idleSince) >= linger {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

// sender sends queued events through one SDK client.
type sender struct {
	client  *flagsmith.Client
	outcome *outcomeRecorder
}

func newSender(s featureflags.Settings, httpClient *http.Client) *sender {
	outcome := &outcomeRecorder{base: httpClient.Transport}
	if outcome.base == nil {
		outcome.base = http.DefaultTransport
	}
	hc := *httpClient
	hc.Transport = outcome
	client := flagsmith.NewClient(s.EnvironmentKey,
		flagsmith.WithEvents(context.Background()),
		flagsmith.WithEventsBaseURL(s.EventsAPIURL),
		// Sent on FlushEvents only, never on a timer.
		flagsmith.WithEventsFlushInterval(0),
		flagsmith.WithHTTPClient(&hc),
		flagsmith.WithSlogLogger(slog.New(slog.DiscardHandler)),
	)
	// NewClient caps a client without a Timeout at 10s; ctx, and the SDK's own
	// per-request timeout, are the bound.
	hc.Timeout = 0
	return &sender{client: client, outcome: outcome}
}

// close stops the client. Its context is already done, so events it still
// holds — kept for retry, and still queued on disk — are dropped, not sent.
func (snd *sender) close() {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	snd.client.Close(ctx)
}

// round sends the queue as it is now and settles each event's file: deleted
// once delivered, or rejected; kept when sending failed, for a later sender.
func (snd *sender) round(ctx context.Context) (int, error) {
	events, discard, err := scan(time.Now())
	if err != nil {
		return 0, err
	}
	for _, path := range discard {
		_ = os.Remove(path)
	}
	if len(events) == 0 {
		return 0, nil
	}

	droppedBefore := snd.client.DroppedEvents()
	deliveredBefore := snd.outcome.begin()
	for _, e := range events {
		if err := snd.client.TrackEvent(e.Event.Event, &flagsmith.EventOptions{
			Identifier: e.Identifier,
			Metadata:   e.Metadata,
			Timestamp:  e.Time(),
		}); err != nil {
			return 0, err
		}
	}
	flushErr := snd.client.FlushEvents(ctx)
	dropped := int(snd.client.DroppedEvents() - droppedBefore)
	delivered, lastErr := snd.outcome.snapshot()

	// FlushEvents returns nil whether the batch was delivered or kept for a
	// retry, so the transport tells them apart: a 2xx answer means the events
	// API took the batch. It may still have rejected some events in it; those
	// are dropped, and resending them would only see them rejected again.
	switch {
	case delivered > deliveredBefore:
		removeAll(events)
		return len(events) - dropped, nil
	case dropped >= len(events):
		// Rejected outright, or the environment key was: the SDK dropped
		// them, and sending them again would fare no better.
		removeAll(events)
		return 0, fmt.Errorf("the events API rejected %d %s: %w", len(events), plural(len(events)), failure(flushErr, lastErr))
	default:
		return 0, fmt.Errorf("sending %d %s: %w", len(events), plural(len(events)), failure(flushErr, lastErr))
	}
}

func removeAll(events []Queued) {
	for _, e := range events {
		_ = os.Remove(e.path)
	}
}

func failure(flushErr, lastErr error) error {
	if flushErr != nil {
		return flushErr
	}
	if lastErr != nil {
		return lastErr
	}
	return errors.New("the events API could not be reached")
}

func plural(n int) string {
	if n == 1 {
		return "event"
	}
	return "events"
}

// outcomeRecorder notes what the events API answered, which the SDK doesn't
// report: how many requests it accepted, and why the last one that failed did.
type outcomeRecorder struct {
	base http.RoundTripper

	mu        sync.Mutex
	delivered int
	lastErr   error
}

func (o *outcomeRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := o.base.RoundTrip(req)
	o.mu.Lock()
	defer o.mu.Unlock()
	switch {
	case err != nil:
		o.lastErr = err
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		o.delivered++
	default:
		o.lastErr = fmt.Errorf("%s %s returned %s", req.Method, req.URL.Redacted(), resp.Status)
	}
	return resp, err
}

// begin starts a round: it forgets the last failure, and returns how many
// requests were accepted so far.
func (o *outcomeRecorder) begin() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lastErr = nil
	return o.delivered
}

func (o *outcomeRecorder) snapshot() (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.delivered, o.lastErr
}
