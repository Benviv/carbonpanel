// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package operation

import (
	"errors"
	"sync"
)

var (
	// ErrDataBeingReplaced refuses work on a server whose data a backup restore
	// is replacing, or whose saves an interrupted backup is turning on again.
	ErrDataBeingReplaced = errors.New("a backup restore is replacing the server's data, or an interrupted backup is being finished")
	// ErrDataInUse refuses either of them while a task works on the server.
	ErrDataInUse = errors.New("a task is working on the server")
)

// serverData counts the task attempts at work on each server. dataReplaced in
// place of a count means that a restore is replacing the data, or that an
// interrupted backup is being finished.
var serverData = struct {
	sync.Mutex
	work map[string]int
}{work: make(map[string]int)}

const dataReplaced = -1

// BeginDataWork registers a task attempt on serverID until end is called.
func BeginDataWork(serverID string) (end func(), err error) {
	serverData.Lock()
	defer serverData.Unlock()
	if serverData.work[serverID] == dataReplaced {
		return nil, ErrDataBeingReplaced
	}
	serverData.work[serverID]++
	return sync.OnceFunc(func() {
		serverData.Lock()
		defer serverData.Unlock()
		serverData.work[serverID]--
		if serverData.work[serverID] == 0 {
			delete(serverData.work, serverID)
		}
	}), nil
}

// BeginDataReplacement refuses task attempts on serverID until end is called. It
// fails if one is at work.
func BeginDataReplacement(serverID string) (end func(), err error) {
	serverData.Lock()
	defer serverData.Unlock()
	if serverData.work[serverID] != 0 {
		return nil, ErrDataInUse
	}
	serverData.work[serverID] = dataReplaced
	return sync.OnceFunc(func() {
		serverData.Lock()
		defer serverData.Unlock()
		delete(serverData.work, serverID)
	}), nil
}
