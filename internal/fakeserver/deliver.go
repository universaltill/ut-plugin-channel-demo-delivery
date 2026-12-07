//go:build !wasip1

package fakeserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"sync"

	"github.com/universaltill/ut-plugin-channel-demo-delivery/internal/fakeplatform"
)

// DeliveryRecord is what the harness may read about one webhook: ids and
// codes only, never a body, a note or a signature.
type DeliveryRecord struct {
	Seq     int    `json:"seq"`
	EventID string `json:"event_id"`
	Event   string `json:"event"`
	OrderID string `json:"order_id"`
	Status  int    `json:"status"`
	Error   string `json:"error"`
}

// deliverer posts the platform's webhooks to the callback from one worker, in
// emission order. enqueue never blocks the platform: a full queue is recorded
// as queue_full and the webhook is dropped. There is no retry (the
// duplicate_webhook trigger is the retry scenario).
type item struct {
	del fakeplatform.Delivery
	seq int
}

type deliverer struct {
	url    string
	client *http.Client
	logf   func(format string, args ...any)

	mu      sync.Mutex
	q       chan item
	started bool
	seq     int
	closed  bool
	recs    []DeliveryRecord
	done    chan struct{}
	meta    map[int]fakeplatform.Event
}

func newDeliverer(url string, client *http.Client, queue int) *deliverer {
	return &deliverer{url: url, client: client, q: make(chan item, queue),
		done: make(chan struct{}), meta: map[int]fakeplatform.Event{}, logf: func(string, ...any) {}}
}

func eventOf(body []byte) fakeplatform.Event {
	var e fakeplatform.Event // a doorbell: ids and codes, no customer data
	_ = json.Unmarshal(body, &e)
	return e
}

func (d *deliverer) enqueue(del fakeplatform.Delivery) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return
	}
	d.seq++
	ev := eventOf(del.Body)
	d.meta[d.seq] = ev
	select {
	case d.q <- item{del: fakeplatform.Delivery{Header: del.Header.Clone(), Body: append([]byte(nil), del.Body...)}, seq: d.seq}:
	default:
		delete(d.meta, d.seq)
		d.recs = append(d.recs, record(d.seq, ev, 0, "queue_full"))
		d.logf("delivery_failed seq=%d code=queue_full", d.seq)
	}
}

func record(seq int, ev fakeplatform.Event, status int, code string) DeliveryRecord {
	return DeliveryRecord{Seq: seq, EventID: ev.EventID, Event: ev.Event, OrderID: ev.OrderID, Status: status, Error: code}
}

// start runs the worker.
func (d *deliverer) start() {
	d.mu.Lock()
	d.started = true
	d.mu.Unlock()
	go d.work()
}

func (d *deliverer) work() {
	defer close(d.done)
	for it := range d.q {
		d.mu.Lock()
		ev := d.meta[it.seq]
		delete(d.meta, it.seq)
		d.mu.Unlock()
		status, code := d.post(it.del)
		d.mu.Lock()
		d.recs = append(d.recs, record(it.seq, ev, status, code))
		d.mu.Unlock()
		if code != "" {
			d.logf("delivery_failed seq=%d status=%d code=%s", it.seq, status, code)
		}
	}
}

func (d *deliverer) post(del fakeplatform.Delivery) (int, string) {
	req, err := http.NewRequest(http.MethodPost, d.url, bytes.NewReader(del.Body))
	if err != nil {
		return 0, "callback_unreachable"
	}
	req.Header = del.Header.Clone()
	resp, err := d.client.Do(req)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return 0, "callback_timeout"
		}
		return 0, "callback_unreachable"
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, "callback_status"
	}
	return resp.StatusCode, ""
}

// stop drains what is queued, then ends the worker.
func (d *deliverer) stop() {
	d.mu.Lock()
	if !d.closed {
		d.closed = true
		close(d.q)
	}
	started := d.started
	d.mu.Unlock()
	if started {
		<-d.done
	}
}

func (d *deliverer) log() []DeliveryRecord {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]DeliveryRecord(nil), d.recs...)
}
