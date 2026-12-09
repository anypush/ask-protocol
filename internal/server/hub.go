package server

import "sync"

// Event is what the hub tells an inbox stream: a message arrived, or an ask changed.
type Event struct {
	Kind      string // "message" or "ask"
	MessageID int64
}

// hub wakes whoever waits on an ask (a held send, a status wait, an MCP wait) and feeds the inbox streams.
type hub struct {
	mu      sync.Mutex
	waiters map[int64][]chan struct{}
	streams map[chan Event]struct{}
	holds   map[int64]int // held calls per channel
	total   int
}

func newHub() *hub {
	return &hub{waiters: map[int64][]chan struct{}{}, streams: map[chan Event]struct{}{}, holds: map[int64]int{}}
}

// wait returns a channel closed when the ask of message id changes, and a function that stops waiting.
func (h *hub) wait(id int64) (<-chan struct{}, func()) {
	c := make(chan struct{})
	h.mu.Lock()
	h.waiters[id] = append(h.waiters[id], c)
	h.mu.Unlock()
	return c, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		ws := h.waiters[id]
		for i, w := range ws {
			if w == c {
				h.waiters[id] = append(ws[:i], ws[i+1:]...)
				break
			}
		}
		if len(h.waiters[id]) == 0 {
			delete(h.waiters, id)
		}
	}
}

// changed wakes the waiters of message id and tells the streams.
func (h *hub) changed(id int64) {
	h.mu.Lock()
	for _, c := range h.waiters[id] {
		close(c)
	}
	delete(h.waiters, id)
	h.mu.Unlock()
	h.publish(Event{Kind: "ask", MessageID: id})
}

func (h *hub) publish(e Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.streams {
		select {
		case s <- e:
		default: // a stream that does not keep up reconnects and replays (api.go)
		}
	}
}

func (h *hub) subscribe() (<-chan Event, func()) {
	c := make(chan Event, 64)
	h.mu.Lock()
	h.streams[c] = struct{}{}
	h.mu.Unlock()
	return c, func() {
		h.mu.Lock()
		delete(h.streams, c)
		h.mu.Unlock()
	}
}

// hold takes one of the held calls a channel may have (section 7.3); ok is false past the limit.
func (h *hub) hold(channelID int64, perChannel, total int) (release func(), ok bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.holds[channelID] >= perChannel || h.total >= total {
		return nil, false
	}
	h.holds[channelID]++
	h.total++
	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.total--
			if h.holds[channelID]--; h.holds[channelID] <= 0 {
				delete(h.holds, channelID)
			}
		})
	}, true
}
