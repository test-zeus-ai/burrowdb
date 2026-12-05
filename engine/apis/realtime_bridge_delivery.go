package apis

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"github.com/pocketbase/pocketbase/tools/subscriptions"
)

// Messages for clients homed on other replicas are sent in batches, and messages that arrive for local clients are
// delivered through a bounded queue per client. Neither path ever blocks on one slow or absent party.

const (
	batchPrefix        = "@batch|"
	bridgeClientQueue  = 256
	bridgeSenderIdle   = time.Minute
	bridgeBatchMaxSize = 256 << 10 // bytes of JSON per notification (larger ones are parked in the overflow table)
	bridgeBatchMaxN    = 500
)

// bridgeBatchWindow is how long outgoing messages wait to be sent together; bridgeSendTimeout how long a local client
// has to take a message before it is dropped (it reconnects and refetches). Variables so tests can shorten them.
var (
	bridgeBatchWindow = 5 * time.Millisecond
	bridgeSendTimeout = 10 * time.Second
)

type bridgeItem struct {
	Client string `json:"c"`
	Name   string `json:"n"`
	Data   string `json:"d"`
}

type outboundQueue struct {
	items   []bridgeItem
	running bool
}

func (t *RealtimeBridge) enqueueOutbound(channelId string, item bridgeItem) {
	t.outMu.Lock()
	if t.out == nil {
		t.out = map[string]*outboundQueue{}
	}
	q := t.out[channelId]
	if q == nil {
		q = &outboundQueue{}
		t.out[channelId] = q
	}
	q.items = append(q.items, item)
	start := !q.running
	q.running = true
	t.outMu.Unlock()
	if start {
		go t.flushOutbound(channelId, q)
	}
}

// flushOutbound sends what is queued for one channel every batch window until the queue is empty.
func (t *RealtimeBridge) flushOutbound(channelId string, q *outboundQueue) {
	for {
		time.Sleep(bridgeBatchWindow)
		t.outMu.Lock()
		items := q.items
		q.items = nil
		if len(items) == 0 {
			q.running = false
			t.outMu.Unlock()
			return
		}
		t.outMu.Unlock()
		t.sendBatches(channelId, items)
	}
}

func (t *RealtimeBridge) sendBatches(channelId string, items []bridgeItem) {
	for len(items) > 0 {
		n, size := 0, 2
		for n < len(items) && n < bridgeBatchMaxN && (n == 0 || size+len(items[n].Data)+len(items[n].Name)+len(items[n].Client) < bridgeBatchMaxSize) {
			size += len(items[n].Data) + len(items[n].Name) + len(items[n].Client) + 32
			n++
		}
		raw, err := json.Marshal(items[:n])
		items = items[n:]
		if err != nil {
			fmt.Fprintln(os.Stderr, "Error encoding a realtime batch:", err)
			continue
		}
		// a lost realtime message must never take the replica down
		if err := t.notify(channelId, batchPrefix+string(raw)); err != nil {
			t.app.Logger().Error("Error sending bridged realtime messages", "channel", channelId, "count", n, "error", err)
		}
	}
}

type bridgeSender struct {
	ch     chan subscriptions.Message
	client IBridgedClient
}

// enqueueDelivery queues a message for a local client. A client whose queue is full is discarded: the SDK reconnects and
// refetches, which is cheaper than replaying what it missed, and the listener goes on with everyone else.
func (t *RealtimeBridge) enqueueDelivery(client IBridgedClient, m subscriptions.Message) {
	t.recvMu.Lock()
	if t.senders == nil {
		t.senders = map[string]*bridgeSender{}
	}
	s := t.senders[client.Id()]
	if s == nil || s.client != client {
		s = &bridgeSender{ch: make(chan subscriptions.Message, bridgeClientQueue), client: client}
		t.senders[client.Id()] = s
		go t.runSender(s)
	}
	select {
	case s.ch <- m:
		t.recvMu.Unlock()
	default:
		t.recvMu.Unlock()
		client.Discard()
	}
}

func (t *RealtimeBridge) runSender(s *bridgeSender) {
	idle := time.NewTimer(bridgeSenderIdle)
	defer idle.Stop()
	for {
		select {
		case m := <-s.ch:
			if !s.deliver(m) {
				t.removeSender(s)
				return
			}
			if !idle.Stop() {
				select {
				case <-idle.C:
				default:
				}
			}
			idle.Reset(bridgeSenderIdle)
		case <-idle.C:
			t.recvMu.Lock()
			if len(s.ch) > 0 {
				t.recvMu.Unlock()
				idle.Reset(bridgeSenderIdle)
				continue
			}
			if t.senders[s.client.Id()] == s {
				delete(t.senders, s.client.Id())
			}
			t.recvMu.Unlock()
			return
		}
	}
}

func (t *RealtimeBridge) removeSender(s *bridgeSender) {
	t.recvMu.Lock()
	if t.senders[s.client.Id()] == s {
		delete(t.senders, s.client.Id())
	}
	t.recvMu.Unlock()
}

// deliver writes to the client's channel with a deadline. False means the client was discarded.
func (s *bridgeSender) deliver(m subscriptions.Message) (ok bool) {
	// the channel is closed when the client disconnects during a send
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	if s.client.IsDiscarded() {
		return false
	}
	timer := time.NewTimer(bridgeSendTimeout)
	defer timer.Stop()
	select {
	case s.client.Channel() <- m:
		return true
	case <-timer.C:
		s.client.Discard()
		return false
	}
}
