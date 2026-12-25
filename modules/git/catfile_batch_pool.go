// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"container/list"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/git/gitrepo"
)

const (
	catFilePoolMaxTotal   = 64
	catFilePoolMaxPerRepo = 4
	catFilePoolIdleTTL    = 30 * time.Second
	catFilePoolMaxAge     = 5 * time.Minute
)

type pooledCatFileEntry struct {
	repoPath  string
	dirInfo   os.FileInfo
	batch     *catFileBatchCommunicator
	createdAt time.Time
	lastUsed  time.Time
}

type evictionRecord struct {
	gen uint64
	at  time.Time
}

type catFileBatchPool struct {
	mu               sync.Mutex
	lru              *list.List // front = most recently used
	byRepo           map[string][]*list.Element
	generation       uint64
	evictedGenByRepo map[string]evictionRecord
	globalEvictedGen uint64
	reaperActive     bool
}

var globalCatFilePool = &catFileBatchPool{
	lru:              list.New(),
	byRepo:           make(map[string][]*list.Element),
	evictedGenByRepo: make(map[string]evictionRecord),
}

func isPoolableRepo(repo RepositoryFacade) bool {
	if r, ok := repo.(*Repository); ok {
		return r.IsManaged()
	}
	return !gitrepo.IsUnmanaged(repo)
}

func (p *catFileBatchPool) get(repo RepositoryFacade, callerInfo string) (*catFileBatchCommunicator, os.FileInfo, time.Time, uint64) {
	repoPath := filepath.Clean(gitrepo.RepoLocalPath(repo))
	curInfo, statErr := os.Stat(repoPath)
	now := time.Now()

	p.mu.Lock()
	for elems := p.byRepo[repoPath]; len(elems) > 0; elems = p.byRepo[repoPath] {
		elem := elems[len(elems)-1]
		entry := p.removeElemLocked(elem)
		if entry == nil {
			continue
		}
		valid := statErr == nil &&
			entry.dirInfo != nil &&
			os.SameFile(entry.dirInfo, curInfo) &&
			entry.batch.isAlive() &&
			now.Sub(entry.createdAt) < catFilePoolMaxAge
		if valid {
			gen := p.generation
			p.mu.Unlock()
			return entry.batch, entry.dirInfo, entry.createdAt, gen
		}
		p.mu.Unlock()
		entry.batch.Close()
		p.mu.Lock()
	}
	gen := p.generation
	p.mu.Unlock()

	// Pooled processes outlive individual HTTP requests, so bind them to context.Background().
	batch := newCatFileBatch(context.Background(), repo, gitcmd.NewCommand("cat-file", "--batch-command").WithParentCallerInfo(callerInfo))
	return batch, curInfo, now, gen
}

func (p *catFileBatchPool) put(repo RepositoryFacade, batch *catFileBatchCommunicator, dirInfo os.FileInfo, createdAt time.Time, checkoutGen uint64) {
	if batch == nil || dirInfo == nil || !batch.isAlive() || time.Since(createdAt) >= catFilePoolMaxAge || batch.respReader.Buffered() != 0 {
		if batch != nil {
			batch.Close()
		}
		return
	}

	repoPath := filepath.Clean(gitrepo.RepoLocalPath(repo))
	curInfo, err := os.Stat(repoPath)
	if err != nil || !os.SameFile(dirInfo, curInfo) {
		batch.Close()
		return
	}

	var toClose []*catFileBatchCommunicator

	p.mu.Lock()
	if checkoutGen < p.globalEvictedGen || checkoutGen < p.evictedGenByRepo[repoPath].gen {
		p.mu.Unlock()
		batch.Close()
		return
	}

	entry := &pooledCatFileEntry{
		repoPath:  repoPath,
		dirInfo:   dirInfo,
		batch:     batch,
		createdAt: createdAt,
		lastUsed:  time.Now(),
	}
	elem := p.lru.PushFront(entry)
	p.byRepo[repoPath] = append(p.byRepo[repoPath], elem)

	for len(p.byRepo[repoPath]) > catFilePoolMaxPerRepo {
		oldest := p.byRepo[repoPath][0]
		if e := p.removeElemLocked(oldest); e != nil {
			toClose = append(toClose, e.batch)
		}
	}
	for p.lru.Len() > catFilePoolMaxTotal {
		oldest := p.lru.Back()
		if e := p.removeElemLocked(oldest); e != nil {
			toClose = append(toClose, e.batch)
		}
	}
	if !p.reaperActive {
		p.reaperActive = true
		go p.reapLoop()
	}
	p.mu.Unlock()

	for _, b := range toClose {
		b.Close()
	}
}

// EvictCatFilePool closes all idle pooled cat-file processes for repoPath and prevents
// any currently checked-out processes for that path from returning to the pool.
func EvictCatFilePool(repoPath string) {
	repoPath = filepath.Clean(repoPath)
	var toClose []*catFileBatchCommunicator

	now := time.Now()
	globalCatFilePool.mu.Lock()
	globalCatFilePool.generation++
	globalCatFilePool.evictedGenByRepo[repoPath] = evictionRecord{gen: globalCatFilePool.generation, at: now}
	for path, rec := range globalCatFilePool.evictedGenByRepo {
		if now.Sub(rec.at) >= catFilePoolMaxAge {
			delete(globalCatFilePool.evictedGenByRepo, path)
		}
	}
	for elems := globalCatFilePool.byRepo[repoPath]; len(elems) > 0; elems = globalCatFilePool.byRepo[repoPath] {
		if e := globalCatFilePool.removeElemLocked(elems[0]); e != nil {
			toClose = append(toClose, e.batch)
		}
	}
	globalCatFilePool.mu.Unlock()

	for _, b := range toClose {
		b.Close()
	}
}

// EvictCatFilePoolPrefix closes all idle pooled cat-file processes whose repo path
// is equal to or under dirPrefix (e.g., before renaming a user directory).
func EvictCatFilePoolPrefix(dirPrefix string) {
	dirPrefix = filepath.Clean(dirPrefix)
	prefixWithSep := dirPrefix + string(filepath.Separator)
	var toClose []*catFileBatchCommunicator

	globalCatFilePool.mu.Lock()
	globalCatFilePool.generation++
	globalCatFilePool.globalEvictedGen = globalCatFilePool.generation
	for repoPath := range globalCatFilePool.byRepo {
		if repoPath == dirPrefix || strings.HasPrefix(repoPath, prefixWithSep) {
			for elems := globalCatFilePool.byRepo[repoPath]; len(elems) > 0; elems = globalCatFilePool.byRepo[repoPath] {
				if e := globalCatFilePool.removeElemLocked(elems[0]); e != nil {
					toClose = append(toClose, e.batch)
				}
			}
		}
	}
	globalCatFilePool.mu.Unlock()

	for _, b := range toClose {
		b.Close()
	}
}

func (p *catFileBatchPool) removeElemLocked(elem *list.Element) *pooledCatFileEntry {
	entry, ok := elem.Value.(*pooledCatFileEntry)
	if !ok {
		return nil
	}
	p.lru.Remove(elem)
	elems := p.byRepo[entry.repoPath]
	for i, e := range elems {
		if e == elem {
			elems = append(elems[:i], elems[i+1:]...)
			break
		}
	}
	if len(elems) == 0 {
		delete(p.byRepo, entry.repoPath)
	} else {
		p.byRepo[entry.repoPath] = elems
	}
	return entry
}

func (p *catFileBatchPool) reapLoop() {
	ticker := time.NewTicker(catFilePoolIdleTTL / 2)
	defer ticker.Stop()

	for range ticker.C {
		var toClose []*catFileBatchCommunicator
		now := time.Now()

		p.mu.Lock()
		for elem := p.lru.Back(); elem != nil; {
			prev := elem.Prev()
			entry, ok := elem.Value.(*pooledCatFileEntry)
			if ok && (now.Sub(entry.lastUsed) >= catFilePoolIdleTTL || now.Sub(entry.createdAt) >= catFilePoolMaxAge || !entry.batch.isAlive()) {
				p.removeElemLocked(elem)
				toClose = append(toClose, entry.batch)
			}
			elem = prev
		}
		for path, rec := range p.evictedGenByRepo {
			if now.Sub(rec.at) >= catFilePoolMaxAge {
				delete(p.evictedGenByRepo, path)
			}
		}
		if p.lru.Len() == 0 {
			p.reaperActive = false
			p.mu.Unlock()
			for _, b := range toClose {
				b.Close()
			}
			return
		}
		p.mu.Unlock()

		for _, b := range toClose {
			b.Close()
		}
	}
}

func (b *catFileBatchCommunicator) isAlive() bool {
	select {
	case <-b.closed:
		return false
	default:
		return true
	}
}
