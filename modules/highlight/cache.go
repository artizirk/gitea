// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package highlight

import (
	"container/list"
	"crypto/sha256"
	"html/template"
	"path"
	"strings"
	"sync"

	"gitea.dev/modules/util"

	"github.com/alecthomas/chroma/v3"
)

const (
	highlightCacheMaxBytes      = 32 * 1024 * 1024
	highlightCacheMaxInputBytes = 256 * 1024
)

type highlightCacheKey struct {
	fileName    string
	language    string
	mappedLang  string
	contentHash [32]byte
}

type highlightCacheEntry struct {
	key       highlightCacheKey
	rendered  template.HTML
	lexer     chroma.Lexer
	lexerName string
	sizeBytes int
}

type highlightLRUCache struct {
	mu         sync.Mutex
	lru        *list.List // front = most recently used
	items      map[highlightCacheKey]*list.Element
	totalBytes int
	maxBytes   int
}

var globalHighlightCache = newHighlightLRUCache(highlightCacheMaxBytes)

func newHighlightLRUCache(maxBytes int) *highlightLRUCache {
	return &highlightLRUCache{
		lru:      list.New(),
		items:    make(map[highlightCacheKey]*list.Element),
		maxBytes: maxBytes,
	}
}

func makeHighlightCacheKey(fileName, language, code string) highlightCacheKey {
	mappedLang := globalVars().highlightMapping[path.Ext(fileName)]
	return highlightCacheKey{
		fileName:    fileName,
		language:    language,
		mappedLang:  mappedLang,
		contentHash: sha256.Sum256(util.UnsafeStringToBytes(code)),
	}
}

func (c *highlightLRUCache) get(key highlightCacheKey) (template.HTML, chroma.Lexer, string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	elem, ok := c.items[key]
	if !ok {
		return "", nil, "", false
	}
	c.lru.MoveToFront(elem)
	entry, ok := elem.Value.(*highlightCacheEntry)
	if !ok {
		return "", nil, "", false
	}
	return entry.rendered, entry.lexer, entry.lexerName, true
}

func (c *highlightLRUCache) put(key highlightCacheKey, rendered template.HTML, lexer chroma.Lexer, lexerName string) {
	// Clone so cached strings never alias a caller's []byte or pin spare bytes.Buffer capacity.
	cloned := template.HTML(strings.Clone(string(rendered)))
	entrySize := len(cloned) + len(lexerName) + len(key.fileName) + len(key.language) + len(key.mappedLang) + 256
	if entrySize > c.maxBytes {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.items[key]; ok {
		c.lru.MoveToFront(elem)
		if entry, ok := elem.Value.(*highlightCacheEntry); ok {
			c.totalBytes -= entry.sizeBytes
			entry.rendered = cloned
			entry.lexer = lexer
			entry.lexerName = lexerName
			entry.sizeBytes = entrySize
			c.totalBytes += entrySize
		}
	} else {
		entry := &highlightCacheEntry{
			key:       key,
			rendered:  cloned,
			lexer:     lexer,
			lexerName: lexerName,
			sizeBytes: entrySize,
		}
		c.items[key] = c.lru.PushFront(entry)
		c.totalBytes += entrySize
	}

	for c.totalBytes > c.maxBytes && c.lru.Len() > 0 {
		oldest := c.lru.Back()
		c.lru.Remove(oldest)
		if entry, ok := oldest.Value.(*highlightCacheEntry); ok {
			delete(c.items, entry.key)
			c.totalBytes -= entry.sizeBytes
		}
	}
}
