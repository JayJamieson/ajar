// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"sync"
	"time"
)

// Store is the consumer's database. Every key belongs to one object id, and
// each object has at most one alarm time.
type Store interface {
	Get(id, key string) (value json.RawMessage, ok bool, err error)
	Put(id, key string, value json.RawMessage) error
	Remove(id, key string) (removed bool, err error)
	SetAlarm(id string, at time.Time) error
	DeleteAlarm(id string) error
	// NextAlarm returns the earliest alarm time of any object.
	NextAlarm() (at time.Time, ok bool, err error)
	// TakeDue deletes the alarms at or before now and returns their ids.
	TakeDue(now time.Time) ([]string, error)
}

// MemStore is a Store in memory, standing in for a real database.
type MemStore struct {
	mu     sync.Mutex
	values map[string]map[string]json.RawMessage
	alarms map[string]time.Time
}

func NewMemStore() *MemStore {
	return &MemStore{values: map[string]map[string]json.RawMessage{}, alarms: map[string]time.Time{}}
}

func (s *MemStore) Get(id, key string) (json.RawMessage, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.values[id][key]
	return v, ok, nil
}

func (s *MemStore) Put(id, key string, value json.RawMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.values[id] == nil {
		s.values[id] = map[string]json.RawMessage{}
	}
	s.values[id][key] = value
	return nil
}

func (s *MemStore) Remove(id, key string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.values[id][key]
	delete(s.values[id], key)
	return ok, nil
}

func (s *MemStore) SetAlarm(id string, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.alarms[id] = at
	return nil
}

func (s *MemStore) DeleteAlarm(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.alarms, id)
	return nil
}

func (s *MemStore) NextAlarm() (time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var next time.Time
	ok := false
	for _, at := range s.alarms {
		if !ok || at.Before(next) {
			next, ok = at, true
		}
	}
	return next, ok, nil
}

func (s *MemStore) TakeDue(now time.Time) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var due []string
	for id, at := range s.alarms {
		if !at.After(now) {
			due = append(due, id)
			delete(s.alarms, id)
		}
	}
	return due, nil
}
