package webhook

import (
	"fmt"
	"maps"
	"slices"
	"sort"
	"sync"
	"time"
)

// DeadLetterStats holds aggregate stats for the dead letter store.
type DeadLetterStats struct {
	Total        int            `json:"total"`
	ByStatus     map[string]int `json:"byStatus"`
	OldestEntry  *time.Time     `json:"oldestEntry,omitempty"`
	NewestEntry  *time.Time     `json:"newestEntry,omitempty"`
	TotalRetries int            `json:"totalRetries"`
}

// DeadLetterStore is an in-memory store for failed webhook deliveries.
type DeadLetterStore struct {
	mu      sync.RWMutex
	entries map[string]*Delivery
	replays map[string]*deadLetterReplayClaim
}

// A claim belongs to the store (not a RetryManager), and is live only while
// that exact detached replay is in flight. An Add publishes independent
// successor custody even if a later Remove or Purge removes the successor.
type deadLetterReplayClaim struct {
	superseded bool
}

// NewDeadLetterStore creates a new empty DeadLetterStore.
func NewDeadLetterStore() *DeadLetterStore {
	return &DeadLetterStore{
		entries: make(map[string]*Delivery),
	}
}

// Add stores a detached delivery snapshot.
func (s *DeadLetterStore) Add(d *Delivery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[d.ID] = cloneDelivery(d)
	if claim := s.replays[d.ID]; claim != nil {
		claim.superseded = true
	}
}

// beginReplay transfers an exact dead-letter entry into an in-flight claim.
// The claim survives public Add, Remove and Purge and excludes only the same ID.
func (s *DeadLetterStore) beginReplay(id string) (*Delivery, *deadLetterReplayClaim, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replays[id] != nil {
		return nil, nil, fmt.Errorf("dead letter %q replay in progress", id)
	}
	d, ok := s.entries[id]
	if !ok {
		return nil, nil, fmt.Errorf("dead letter %q not found", id)
	}
	if d.Status != StatusDeadLetter {
		return nil, nil, fmt.Errorf("dead letter %q is not dead-lettered", id)
	}
	if s.replays == nil {
		s.replays = make(map[string]*deadLetterReplayClaim)
	}
	claim := &deadLetterReplayClaim{}
	s.replays[id] = claim
	delete(s.entries, id)
	return d, claim, nil
}

// finishReplay releases only the exact claim. On failure, restore a detached
// record only when no independent Add superseded it. The caller's result
// remains independent of the store, and public removal/purge is not undone.
func (s *DeadLetterStore) finishReplay(id string, claim *deadLetterReplayClaim, failed *Delivery) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if claim == nil || s.replays[id] != claim {
		return
	}
	delete(s.replays, id)
	if failed != nil && !claim.superseded && s.entries[id] == nil {
		s.entries[id] = cloneDelivery(failed)
	}
}

// Get retrieves a detached delivery snapshot by ID.
func (s *DeadLetterStore) Get(id string) (*Delivery, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.entries[id]
	if !ok {
		return nil, false
	}
	return cloneDelivery(d), true
}

// Remove atomically transfers ownership of a delivery out of the store.
func (s *DeadLetterStore) Remove(id string) (*Delivery, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.entries[id]
	if ok {
		delete(s.entries, id)
	}
	return d, ok
}

// List returns detached dead letter snapshots sorted by creation time (newest first).
func (s *DeadLetterStore) List() []*Delivery {
	s.mu.RLock()
	defer s.mu.RUnlock()
	result := make([]*Delivery, 0, len(s.entries))
	for _, d := range s.entries {
		result = append(result, cloneDelivery(d))
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].CreatedAt.After(result[j].CreatedAt)
	})
	return result
}

// Count returns the number of entries.
func (s *DeadLetterStore) Count() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.entries)
}

// Purge removes all entries and returns the count removed.
func (s *DeadLetterStore) Purge() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(s.entries)
	s.entries = make(map[string]*Delivery)
	return n
}

// Stats returns aggregate statistics about dead letter entries.
func (s *DeadLetterStore) Stats() DeadLetterStats {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := DeadLetterStats{
		Total:    len(s.entries),
		ByStatus: make(map[string]int),
	}

	for _, d := range s.entries {
		stats.ByStatus[string(d.Status)]++
		stats.TotalRetries += d.Attempts
		if stats.OldestEntry == nil || d.CreatedAt.Before(*stats.OldestEntry) {
			t := d.CreatedAt
			stats.OldestEntry = &t
		}
		if stats.NewestEntry == nil || d.CreatedAt.After(*stats.NewestEntry) {
			t := d.CreatedAt
			stats.NewestEntry = &t
		}
	}

	return stats
}

// Delivery contains concrete mutable collections and time pointers. Clone all
// of them so neither the producer nor a reader can change retained custody.
func cloneDelivery(d *Delivery) *Delivery {
	copy := *d
	copy.Payload = slices.Clone(d.Payload)
	copy.Headers = maps.Clone(d.Headers)
	if d.LastAttempt != nil {
		attempt := *d.LastAttempt
		copy.LastAttempt = &attempt
	}
	if d.DeliveredAt != nil {
		delivered := *d.DeliveredAt
		copy.DeliveredAt = &delivered
	}
	return &copy
}
