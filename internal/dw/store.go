// Package dw is the data-warehouse (DW) node: the Data, Service and
// Controller layers plus the sync service that keeps several nodes equal.
package dw

import (
	"sort"
	"sync"
	"time"

	"webproxy/internal/model"
)

// Store is the Data layer: a thread-safe collection of employees.
//
// Go has no concurrent sorted map, so a plain map is guarded by a
// sync.RWMutex (mutual exclusion): many readers may hold it at once, a writer
// holds it alone. Every request runs on its own goroutine, so without the
// lock two simultaneous PUTs would corrupt the map.
type Store struct {
	mu   sync.RWMutex
	byID map[int]model.Employee
}

func NewStore() *Store {
	return &Store{byID: make(map[int]model.Employee)}
}

func (s *Store) Get(id int) (model.Employee, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.byID[id]
	return e, ok
}

func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.byID)
}

// Page returns the records ordered by id, skipping offset and returning at
// most limit, plus the total number of records.
func (s *Store) Page(offset, limit int) ([]model.Employee, int) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	ids := make([]int, 0, len(s.byID))
	for id := range s.byID {
		ids = append(ids, id)
	}
	sort.Ints(ids)
	items := []model.Employee{}
	for i := offset; i < len(ids) && len(items) < limit; i++ {
		items = append(items, s.byID[ids[i]])
	}
	return items, len(ids)
}

// Put stores e as a local write and stamps UpdatedAt. created is false when
// an existing record was replaced.
func (s *Store) Put(e model.Employee, now time.Time) (stored model.Employee, created bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	old, exists := s.byID[e.ID]
	e.UpdatedAt = after(now, old.UpdatedAt)
	s.byID[e.ID] = e
	return e, !exists
}

// Modify applies a patch atomically: read, change and write happen under
// one lock, so two concurrent POSTs cannot lose each other's change.
func (s *Store) Modify(id int, p model.EmployeePatch, now time.Time) (model.Employee, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.byID[id]
	if !ok {
		return model.Employee{}, false
	}
	p.ApplyTo(&e)
	e.UpdatedAt = after(now, e.UpdatedAt)
	s.byID[id] = e
	return e, true
}

// Merge applies a version received from another node: last writer wins.
// It reports whether the incoming version was newer and was stored.
func (s *Store) Merge(e model.Employee) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old, ok := s.byID[e.ID]; ok && !e.UpdatedAt.After(old.UpdatedAt) {
		return false
	}
	s.byID[e.ID] = e
	return true
}

// ChangedSince returns the records modified after since, ordered by id, and
// the moment the scan was taken.
func (s *Store) ChangedSince(since time.Time) ([]model.Employee, time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	scan := time.Now().UTC()
	items := []model.Employee{}
	for _, e := range s.byID {
		if e.UpdatedAt.After(since) {
			items = append(items, e)
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	return items, scan
}

// after returns now, or prev+1ns if the clock has not moved past prev, so a
// record's versions always increase (needed for last-writer-wins).
func after(now, prev time.Time) time.Time {
	now = now.UTC()
	if !now.After(prev) {
		return prev.Add(time.Nanosecond)
	}
	return now
}
