// SPDX-License-Identifier: MPL-2.0
// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package operation

import (
	"errors"
	"sync"
	"sync/atomic"
	"testing"
)

func TestDataWorkAndReplacementExcludeEachOther(t *testing.T) {
	must := func(end func(), err error) func() {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return end
	}
	first, second := must(BeginDataWork("srv")), must(BeginDataWork("srv"))
	first()
	first()
	if _, err := BeginDataReplacement("srv"); !errors.Is(err, ErrDataInUse) {
		t.Fatalf("replacement with one attempt left = %v", err)
	}
	second()
	replaced := must(BeginDataReplacement("srv"))
	if _, err := BeginDataWork("srv"); !errors.Is(err, ErrDataBeingReplaced) {
		t.Fatalf("work during the replacement = %v", err)
	}
	if _, err := BeginDataReplacement("srv"); !errors.Is(err, ErrDataInUse) {
		t.Fatalf("a second replacement = %v", err)
	}
	must(BeginDataWork("other"))()
	replaced()
	later := must(BeginDataWork("srv"))
	replaced()
	if _, err := BeginDataReplacement("srv"); !errors.Is(err, ErrDataInUse) {
		t.Fatalf("ending a replacement twice removed later work: %v", err)
	}
	later()
	if len(serverData.work) != 0 {
		t.Fatalf("left behind: %v", serverData.work)
	}
}

// Many attempts and replacements at once. Never may both have the server.
func TestDataWorkAndReplacementRace(t *testing.T) {
	var working, replacing atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 100000 {
				begin, mine, other := BeginDataWork, &working, &replacing
				if i < 2 {
					begin, mine, other = BeginDataReplacement, &replacing, &working
				}
				end, err := begin("srv-race")
				if err != nil {
					continue
				}
				mine.Add(1)
				if other.Load() != 0 {
					t.Error("work and a replacement at the same time")
				}
				mine.Add(-1)
				end()
			}
		})
	}
	wg.Wait()
	if len(serverData.work) != 0 {
		t.Fatalf("left behind: %v", serverData.work)
	}
}
