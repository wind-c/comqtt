// SPDX-License-Identifier: MIT
// SPDX-FileCopyrightText: 2022 wind
// SPDX-FileContributor: wind (573966@qq.com)

package raft

import (
	"encoding/gob"
	"io"
	"sync"

	"github.com/wind-c/comqtt/v2/cluster/message"
	"github.com/wind-c/comqtt/v2/cluster/utils"
)

type IPeer interface {
	Join(nodeID, addr string) error
	Leave(nodeID string) error
	Propose(msg *message.Message) error
	Lookup(key string) []string
	IsApplyRight() bool
	GetLeader() (addr, id string)
	GenPeersFile(file string) error
	Stop()
}

// DeparturePeer reconciles a departed broker on the elected leader and can
// confirm that both its registrations and membership have been removed.
type DeparturePeer interface {
	CleanupDeparture(nodeID string) error
	DepartureComplete(nodeID string) bool
}

type data map[string][]string

type KV struct {
	data data
	sync.RWMutex
}

func NewKV() *KV {
	return &KV{
		data: make(map[string][]string),
	}
}

func (k *KV) GetAll() *data {
	k.RLock()
	defer k.RUnlock()
	cp := make(data, len(k.data))
	for k, v := range k.data {
		cp[k] = append([]string(nil), v...)
	}
	return &cp
}

// Restore replaces the store contents with gob-encoded data read from r.
// A raft snapshot holds the complete state up to its index, so existing
// entries are discarded rather than merged.
func (k *KV) Restore(r io.Reader) error {
	var d data
	if err := gob.NewDecoder(r).Decode(&d); err != nil {
		return err
	}
	if d == nil {
		d = make(data)
	}
	k.Lock()
	defer k.Unlock()
	k.data = d
	return nil
}

func (k *KV) Get(key string) []string {
	k.RLock()
	defer k.RUnlock()
	// hand out a copy, not the backing array: callers iterate it while
	// Add/Del may be rewriting it under the write lock
	return append([]string(nil), k.data[key]...)
}

// Add return true if key is set for the first time
func (k *KV) Add(key, value string) (new bool) {
	k.Lock()
	defer k.Unlock()
	if vs, ok := k.data[key]; ok {
		if utils.Contains(vs, value) {
			return
		}
		k.data[key] = append(vs, value)
	} else {
		k.data[key] = []string{value}
		new = true
	}
	return
}

// Del return true if the array corresponding to key is deleted
// If the value is "", the key-values pair is deleted
func (k *KV) Del(key, value string) (empty bool) {
	k.Lock()
	defer k.Unlock()
	if vs, ok := k.data[key]; ok {
		if utils.Contains(vs, value) {
			for i, item := range vs {
				if item == value {
					k.data[key] = append(vs[:i], vs[i+1:]...)
				}
			}
		}

		if value == "" || len(k.data[key]) == 0 {
			delete(k.data, key)
			empty = true
		}
	}
	return
}

func (k *KV) HasValue(value string) bool {
	k.RLock()
	defer k.RUnlock()
	for _, values := range k.data {
		if utils.Contains(values, value) {
			return true
		}
	}
	return false
}

// DelByValue deletes the specified value from every key-value array, and
// deletes the key-value pair entirely if the array becomes empty. It returns
// the keys whose pairs were deleted.
func (k *KV) DelByValue(value string) (removed []string) {
	k.Lock()
	defer k.Unlock()
	if value == "" {
		return nil
	}

	for f, vs := range k.data {
		for i, v := range vs {
			if v == value {
				k.data[f] = append(vs[:i], vs[i+1:]...)
			}
		}
		if len(k.data[f]) == 0 {
			delete(k.data, f)
			removed = append(removed, f)
		}
	}
	return
}
