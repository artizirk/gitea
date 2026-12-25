// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"container/list"
	"context"
	"sync"
	"time"

	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/git/gitrepo"
)

const (
	catFilePoolMaxTotal   = 64
	catFilePoolMaxPerRepo = 4
	catFilePoolIdleTTL    = 30 * time.Second
)

type pooledCatFileEntry struct {
	repoPath string
	batch    *catFileBatchCommunicator
	lastUsed time.Time
}

type catFileBatchPool struct {
	mu           sync.Mutex
	lru          *list.List // front = most recently used
	byRepo       map[string][]*list.Element
	reaperActive bool
}

var globalCatFilePool = &catFileBatchPool{
	lru:    list.New(),
	byRepo: make(map[string][]*list.Element),
}

func isPoolableRepo(repo RepositoryFacade) bool {
	if r, ok := repo.(*Repository); ok {
		return r.IsManaged()
	}
	return !gitrepo.IsUnmanaged(repo)
}

func (p *catFileBatchPool) get(repo RepositoryFacade, callerInfo string) *catFileBatchCommunicator {
	repoPath := gitrepo.RepoLocalPath(repo)

	p.mu.Lock()
	for elems := p.byRepo[repoPath]; len(elems) > 0; elems = p.byRepo[repoPath] {
		elem := elems[len(elems)-1]
		entry := p.removeElemLocked(elem)
		if entry.batch.isAlive() {
			p.mu.Unlock()
			return entry.batch
		}
		p.mu.Unlock()
		entry.batch.Close()
		p.mu.Lock()
	}
	p.mu.Unlock()

	// Pooled processes outlive individual HTTP requests, so bind them to context.Background().
	return newCatFileBatch(context.Background(), repo, gitcmd.NewCommand("cat-file", "--batch-command").WithParentCallerInfo(callerInfo))
}

func (p *catFileBatchPool) put(repo RepositoryFacade, batch *catFileBatchCommunicator) {
	if batch == nil || !batch.isAlive() || !batch.isClean() {
		if batch != nil {
			batch.Close()
		}
		return
	}

	repoPath := gitrepo.RepoLocalPath(repo)
	var toClose []*catFileBatchCommunicator

	p.mu.Lock()
	entry := &pooledCatFileEntry{
		repoPath: repoPath,
		batch:    batch,
		lastUsed: time.Now(),
	}
	elem := p.lru.PushFront(entry)
	p.byRepo[repoPath] = append(p.byRepo[repoPath], elem)

	for len(p.byRepo[repoPath]) > catFilePoolMaxPerRepo {
		oldest := p.byRepo[repoPath][0]
		toClose = append(toClose, p.removeElemLocked(oldest).batch)
	}
	for p.lru.Len() > catFilePoolMaxTotal {
		oldest := p.lru.Back()
		toClose = append(toClose, p.removeElemLocked(oldest).batch)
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
			if ok && (now.Sub(entry.lastUsed) >= catFilePoolIdleTTL || !entry.batch.isAlive()) {
				p.removeElemLocked(elem)
				toClose = append(toClose, entry.batch)
			}
			elem = prev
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

// isClean verifies no unread object bytes remain in respReader, discarding a single trailing LF if present.
func (b *catFileBatchCommunicator) isClean() bool {
	n := b.respReader.Buffered()
	if n == 0 {
		return true
	}
	if n == 1 {
		if peek, err := b.respReader.Peek(1); err == nil && peek[0] == '\n' {
			_, err = b.respReader.Discard(1)
			return err == nil
		}
	}
	return false
}
