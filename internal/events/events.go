// Package events provides a small in-process fan-out broker for server-sent
// UI hints. Events never carry message content, credentials or cursors.
package events

import "sync"

// Event is one broadcast hint. Data is JSON-serializable and intentionally
// limited to identifiers and state categories.
type Event struct {
	ID   uint64
	Kind string
	Data map[string]any
}

// Broker fans events out to current subscribers without persistence. A slow
// subscriber loses events rather than blocking publishers; clients refresh
// authoritative state after reconnecting.
type Broker struct {
	mu     sync.Mutex
	nextID uint64
	next   int
	subs   map[int]chan Event
}

func New() *Broker {
	return &Broker{subs: make(map[int]chan Event)}
}

func (b *Broker) Subscribe() (<-chan Event, func()) {
	ch := make(chan Event, 16)
	b.mu.Lock()
	b.next++
	id := b.next
	b.subs[id] = ch
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		if cur, ok := b.subs[id]; ok {
			delete(b.subs, id)
			close(cur)
		}
		b.mu.Unlock()
	}
}

func (b *Broker) Publish(kind string, data map[string]any) {
	if b == nil || kind == "" {
		return
	}
	b.mu.Lock()
	b.nextID++
	ev := Event{ID: b.nextID, Kind: kind, Data: data}
	for id, ch := range b.subs {
		select {
		case ch <- ev:
		default:
			// Drop one stale hint for this subscriber; the next reconnect or
			// authoritative refresh catches up.
			select {
			case <-ch:
			default:
			}
			_ = id
		}
	}
	b.mu.Unlock()
}
