package dw

import (
	"errors"
	"time"

	"webproxy/internal/model"
)

const (
	DefaultLimit = 10
	MaxLimit     = 100

	// syncSlack moves the pull watermark back by one second. HTTP dates
	// have one-second precision, and a version replicated from another node
	// keeps its original (slightly older) timestamp; the slack makes sure
	// such records are not skipped. The price is that a record may be
	// returned by two consecutive pulls, which is harmless.
	syncSlack = time.Second
)

var ErrNotFound = errors.New("employee not found")

// ValidationError means the client sent data that breaks a rule (400).
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

// Service is the business layer between the Controller (HTTP) and the
// Store (data). It knows nothing about HTTP.
type Service struct {
	store    *Store
	now      func() time.Time
	onChange func(model.Employee) // set by Sync: replicate local writes
}

func NewService(store *Store) *Service {
	return &Service{store: store, now: time.Now}
}

func (s *Service) Get(id int) (model.Employee, error) {
	e, ok := s.store.Get(id)
	if !ok {
		return model.Employee{}, ErrNotFound
	}
	return e, nil
}

func (s *Service) List(offset, limit int) (model.EmployeeList, error) {
	if offset < 0 {
		return model.EmployeeList{}, &ValidationError{"offset cannot be negative"}
	}
	if limit < 1 || limit > MaxLimit {
		return model.EmployeeList{}, &ValidationError{"limit must be between 1 and 100"}
	}
	items, total := s.store.Page(offset, limit)
	return model.EmployeeList{Total: total, Offset: offset, Limit: limit, Items: items}, nil
}

// Put creates or replaces a record (sent by a data-source node).
func (s *Service) Put(e model.Employee, source string) (model.Employee, bool, error) {
	e.Normalize()
	if err := e.Validate(); err != nil {
		return model.Employee{}, false, &ValidationError{err.Error()}
	}
	e.Source = source
	stored, created := s.store.Put(e, s.now())
	s.changed(stored)
	return stored, created, nil
}

// Modify changes some fields of an existing record (sent by a client).
func (s *Service) Modify(id int, p model.EmployeePatch) (model.Employee, error) {
	if err := p.Validate(id); err != nil {
		return model.Employee{}, &ValidationError{err.Error()}
	}
	e, ok := s.store.Modify(id, p, s.now())
	if !ok {
		return model.Employee{}, ErrNotFound
	}
	s.changed(e)
	return e, nil
}

// Changes answers the pull request: what changed after since.
func (s *Service) Changes(since time.Time) model.Changes {
	items, scan := s.store.ChangedSince(since)
	asOf := scan.Truncate(time.Second).Add(-syncSlack)
	if asOf.Before(since) {
		asOf = since
	}
	return model.Changes{Since: since, AsOf: asOf, Items: items}
}

// Merge stores a version received from another node (no re-replication).
func (s *Service) Merge(e model.Employee) (bool, error) {
	if err := e.Validate(); err != nil {
		return false, &ValidationError{err.Error()}
	}
	if e.UpdatedAt.IsZero() {
		return false, &ValidationError{"a replicated record needs updatedAt"}
	}
	return s.store.Merge(e), nil
}

func (s *Service) Count() int { return s.store.Len() }

func (s *Service) changed(e model.Employee) {
	if s.onChange != nil {
		s.onChange(e)
	}
}
