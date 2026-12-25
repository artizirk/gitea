// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"context"
	"testing"

	"gitea.dev/modules/git"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBlameLRUCacheAndSemaphore(t *testing.T) {
	c := newBlameLRUCache(450)
	k1 := blameCacheKey{repoManagedID: "repo-1", lastCommitID: "aaa", filePath: "a.go"}
	k2 := blameCacheKey{repoManagedID: "repo-1", lastCommitID: "bbb", filePath: "b.go"}
	r1 := &blameResult{Parts: []*git.BlamePart{{Sha: "aaa", Lines: []string{"line1"}}}}
	r2 := &blameResult{Parts: []*git.BlamePart{{Sha: "bbb", Lines: []string{"line2"}}}}

	c.put(k1, r1)
	got, ok := c.get(k1)
	require.True(t, ok)
	assert.Equal(t, r1, got)

	c.put(k2, r2)
	_, ok1 := c.get(k1)
	_, ok2 := c.get(k2)
	assert.True(t, ok2)
	assert.False(t, ok1)

	// Cancelled context fails fast without blocking on semaphore.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// Fill semaphore temporarily.
	var releases []func()
	for range cap(blameSem) {
		rel, err := acquireBlameSlot(t.Context())
		require.NoError(t, err)
		releases = append(releases, rel)
	}
	defer func() {
		for _, rel := range releases {
			rel()
		}
	}()
	_, err := acquireBlameSlot(ctx)
	assert.ErrorIs(t, err, context.Canceled)
}
