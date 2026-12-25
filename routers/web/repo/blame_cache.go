// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package repo

import (
	"container/list"
	gocontext "context"
	"runtime"
	"sync"
	"time"

	"gitea.dev/modules/git"
)

const (
	blameCacheMaxBytes      = 32 * 1024 * 1024
	blameCacheMaxEntryBytes = 2 * 1024 * 1024
	blameCacheMaxParts      = 5000
	blameSemWaitTimeout     = 10 * time.Second
)

type blameCacheKey struct {
	repoManagedID   string
	lastCommitID    string
	filePath        string
	ignoreRevsState string // blob OID, "" if absent, or "-bypass-" if bypassed
}

type blameCacheEntry struct {
	key       blameCacheKey
	result    *blameResult
	sizeBytes int
}

type blameLRUCache struct {
	mu         sync.Mutex
	lru        *list.List // front = most recently used
	items      map[blameCacheKey]*list.Element
	totalBytes int
	maxBytes   int
}

var (
	globalBlameCache = newBlameLRUCache(blameCacheMaxBytes)
	blameSem         = make(chan struct{}, max(4, min(8, runtime.GOMAXPROCS(0)/2)))
)

func newBlameLRUCache(maxBytes int) *blameLRUCache {
	return &blameLRUCache{
		lru:      list.New(),
		items:    make(map[blameCacheKey]*list.Element),
		maxBytes: maxBytes,
	}
}

func estimateBlameResultBytes(key blameCacheKey, r *blameResult) int {
	if r == nil {
		return 0
	}
	size := 256 + len(key.repoManagedID) + len(key.lastCommitID) + len(key.filePath) + len(key.ignoreRevsState)
	for _, p := range r.Parts {
		size += 96 + len(p.Sha) + len(p.PreviousSha) + len(p.PreviousPath)
		for _, line := range p.Lines {
			size += 16 + len(line)
		}
	}
	return size
}

func (c *blameLRUCache) get(key blameCacheKey) (*blameResult, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return nil, false
	}
	c.lru.MoveToFront(elem)
	entry, ok := elem.Value.(*blameCacheEntry)
	if !ok {
		return nil, false
	}
	return entry.result, true
}

func (c *blameLRUCache) put(key blameCacheKey, r *blameResult) {
	if r == nil || len(r.Parts) > blameCacheMaxParts {
		return
	}
	entrySize := estimateBlameResultBytes(key, r)
	if entrySize > blameCacheMaxEntryBytes || entrySize > c.maxBytes {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.items[key]; ok {
		c.lru.MoveToFront(elem)
		if entry, ok := elem.Value.(*blameCacheEntry); ok {
			c.totalBytes -= entry.sizeBytes
			entry.result = r
			entry.sizeBytes = entrySize
			c.totalBytes += entrySize
		}
	} else {
		entry := &blameCacheEntry{
			key:       key,
			result:    r,
			sizeBytes: entrySize,
		}
		c.items[key] = c.lru.PushFront(entry)
		c.totalBytes += entrySize
	}

	for c.totalBytes > c.maxBytes && c.lru.Len() > 0 {
		oldest := c.lru.Back()
		c.lru.Remove(oldest)
		if entry, ok := oldest.Value.(*blameCacheEntry); ok {
			delete(c.items, entry.key)
			c.totalBytes -= entry.sizeBytes
		}
	}
}

func resolveBlameCacheKey(ctx gocontext.Context, gitRepo *git.Repository, commit *git.Commit, file string, bypassBlameIgnore bool) (blameCacheKey, bool) {
	if gitRepo == nil || !gitRepo.IsManaged() || commit == nil {
		return blameCacheKey{}, false
	}
	// Bypass LastCommitCache because directory walks can record a side-branch commit dropped in a merge.
	lastCommit, err := gitRepo.GetCommitByPathNoCache(ctx, commit.ID, file)
	if err != nil || lastCommit == nil {
		return blameCacheKey{}, false
	}
	ignoreRevsState := ""
	if bypassBlameIgnore {
		ignoreRevsState = "-bypass-"
	} else {
		blob, err := commit.GetBlobByPath(ctx, gitRepo, ".git-blame-ignore-revs")
		if err == nil {
			ignoreRevsState = blob.ID.String()
		} else if !git.IsErrNotExist(err) {
			return blameCacheKey{}, false
		}
	}
	return blameCacheKey{
		repoManagedID:   gitRepo.GitRepoManagedID(),
		lastCommitID:    lastCommit.ID.String(),
		filePath:        file,
		ignoreRevsState: ignoreRevsState,
	}, true
}

func acquireBlameSlot(ctx gocontext.Context) (func(), error) {
	waitCtx, cancel := gocontext.WithTimeout(ctx, blameSemWaitTimeout)
	defer cancel()
	select {
	case blameSem <- struct{}{}:
		return func() { <-blameSem }, nil
	case <-waitCtx.Done():
		return nil, waitCtx.Err()
	}
}
