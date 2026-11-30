// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package mock

import (
	"context"
	"strings"
	"sync"

	"github.com/linuxfoundation/lfx-v2-committee-service/internal/domain/port"
)

var _ port.B2BOrgResolver = (*MockB2BOrgResolver)(nil)

// MockB2BOrgResolver is a configurable port.B2BOrgResolver: ids in Orgs resolve to their mapped
// SFID, ids in Errors fail with the mapped error, and every other id is not found. It counts calls
// per id so tests can assert memoization.
type MockB2BOrgResolver struct {
	mu     sync.Mutex
	Orgs   map[string]string
	Errors map[string]error
	Calls  map[string]int
}

// NewMockB2BOrgResolver returns a resolver that resolves each of the given SFIDs to itself.
func NewMockB2BOrgResolver(sfids ...string) *MockB2BOrgResolver {
	r := &MockB2BOrgResolver{Orgs: map[string]string{}, Errors: map[string]error{}, Calls: map[string]int{}}
	for _, sfid := range sfids {
		r.Orgs[sfid] = sfid
	}
	return r
}

// ResolveByUID implements port.B2BOrgResolver.
func (r *MockB2BOrgResolver) ResolveByUID(_ context.Context, uid string) (string, bool, error) {
	uid = strings.TrimSpace(uid)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.Calls == nil {
		r.Calls = map[string]int{}
	}
	r.Calls[uid]++
	if err, ok := r.Errors[uid]; ok {
		return "", false, err
	}
	if sfid, ok := r.Orgs[uid]; ok {
		return sfid, true, nil
	}
	return "", false, nil
}

// CallCount returns how many times uid was looked up.
func (r *MockB2BOrgResolver) CallCount(uid string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.Calls[strings.TrimSpace(uid)]
}
